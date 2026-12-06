#!/usr/bin/env bash
set -euo pipefail

API_URL=""
DATA_DIR="${HAISE_DATA_DIR:-}"
CA_CERT="${HAISE_CA_CERT:-}"
WORKER_ID=""
HAISE_BIN=""
CP_PID=""
MODE="core"
TIMEOUT_SEC="120"

usage() {
  cat <<'EOF'
Usage:
  p4b_physical_acceptance.sh --api https://cp-host:8443 --data-dir /var/lib/haise --ca-cert /path/to/ca.crt [options]

Options:
  --worker-id ID     Target worker node ID (auto-detected if exactly one online worker exists)
  --haise-bin PATH   Path to haise binary (defaults to 'haise' in PATH or ./bin/haise)
  --cp-pid PID       Control-plane PID on Legion for /proc VmRSS measurement (optional)
  --mode core|full   'core' runs non-interactive checks 1-5; 'full' adds interactive CP restart & worker kill/failover
  --timeout-sec N    Per-step timeout in seconds (default: 120)
  -h, --help         Show this help message
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --api) API_URL="${2:-}"; shift 2 ;;
    --data-dir) DATA_DIR="${2:-}"; shift 2 ;;
    --ca-cert) CA_CERT="${2:-}"; shift 2 ;;
    --worker-id) WORKER_ID="${2:-}"; shift 2 ;;
    --haise-bin) HAISE_BIN="${2:-}"; shift 2 ;;
    --cp-pid) CP_PID="${2:-}"; shift 2 ;;
    --mode) MODE="${2:-core}"; shift 2 ;;
    --timeout-sec) TIMEOUT_SEC="${2:-120}"; shift 2 ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "Unknown flag: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

if [[ -z "$API_URL" || -z "$DATA_DIR" || -z "$CA_CERT" ]]; then
  echo "ERROR: --api, --data-dir, and --ca-cert are required" >&2
  usage >&2
  exit 2
fi

if [[ "$MODE" != "core" && "$MODE" != "full" ]]; then
  echo "ERROR: --mode must be 'core' or 'full'" >&2
  exit 2
fi

if [[ ! -r "$CA_CERT" ]]; then
  echo "ERROR: CA certificate not readable: $CA_CERT" >&2
  exit 2
fi

TOKEN_FILE="${DATA_DIR%/}/auth.token"
if [[ ! -r "$TOKEN_FILE" ]]; then
  echo "ERROR: operator token file not readable: $TOKEN_FILE" >&2
  exit 2
fi

if [[ -z "$HAISE_BIN" ]]; then
  if command -v haise >/dev/null 2>&1; then
    HAISE_BIN="$(command -v haise)"
  elif [[ -x "./bin/haise" ]]; then
    HAISE_BIN="./bin/haise"
  else
    echo "ERROR: haise binary not found; pass --haise-bin PATH" >&2
    exit 2
  fi
fi

if [[ ! -x "$HAISE_BIN" ]]; then
  echo "ERROR: --haise-bin is not executable: $HAISE_BIN" >&2
  exit 2
fi

for cmd in curl jq git sha256sum awk; do
  if ! command -v "$cmd" >/dev/null 2>&1; then
    echo "ERROR: required command missing: $cmd" >&2
    exit 2
  fi
done

export HAISE_CA_CERT="$CA_CERT"
API_BASE="${API_URL%/}"

CURL_CFG="$(mktemp)"
DEMO_REPO="/tmp/haise-p4b-accept-repo-$$"
cleanup() {
  rm -f "$CURL_CFG"
  rm -rf "$DEMO_REPO"
}
trap cleanup EXIT

chmod 600 "$CURL_CFG"
printf 'header = "Authorization: Bearer %s"\n' "$(tr -d '\r\n' < "$TOKEN_FILE")" > "$CURL_CFG"

api_get() {
  curl -sf --tlsv1.3 --cacert "$CA_CERT" -K "$CURL_CFG" "${API_BASE}$1"
}

bytes_to_mib() {
  awk -v b="${1:-0}" 'BEGIN { printf "%.2f", b/1048576 }'
}

proc_rss_kb() {
  local pid="$1"
  if [[ -n "$pid" ]] && [[ -r "/proc/${pid}/status" ]]; then
    awk '/VmRSS:/ {print $2}' "/proc/${pid}/status" 2>/dev/null || echo "0"
  else
    echo "0"
  fi
}

wait_task_state() {
  local tid="$1"
  local target="$2"
  local iters=$(( TIMEOUT_SEC * 5 ))
  for _ in $(seq 1 "$iters"); do
    local st
    st="$(api_get "/api/v1/tasks/$tid" | jq -r '.task.state // ""' 2>/dev/null || true)"
    if [[ "$st" == "$target" ]]; then
      return 0
    fi
    if [[ "$st" == "FAILED" || "$st" == "ESCALATED" || "$st" == "CANCELLED" ]]; then
      echo "ERROR: task $tid entered terminal failure state $st:" >&2
      api_get "/api/v1/tasks/$tid" | jq . >&2 || true
      return 1
    fi
    sleep 0.2
  done
  echo "ERROR: timed out after ${TIMEOUT_SEC}s waiting for task $tid -> $target" >&2
  api_get "/api/v1/tasks/$tid" | jq . >&2 || true
  return 1
}

wait_worker_status() {
  local nid="$1"
  local want="$2"
  local iters=$(( TIMEOUT_SEC * 5 ))
  for _ in $(seq 1 "$iters"); do
    local st
    st="$(api_get "/api/v1/cluster" | jq -r --arg id "$nid" '.nodes[]? | select(.id==$id) | .status // ""' 2>/dev/null || true)"
    if [[ "$st" == "$want" ]]; then
      return 0
    fi
    sleep 0.2
  done
  echo "ERROR: timed out waiting for worker $nid status=$want" >&2
  return 1
}

echo "=== 0. Pre-flight Cluster & Target Worker Validation ==="
UNAUTH_CODE="$(curl -s --tlsv1.3 --cacert "$CA_CERT" -o /dev/null -w '%{http_code}' "${API_BASE}/api/v1/health")"
if [[ "$UNAUTH_CODE" != "401" ]]; then
  echo "ERROR: expected unauthenticated HTTPS TLS 1.3 GET /api/v1/health -> 401, got $UNAUTH_CODE" >&2
  exit 1
fi

HEALTH0="$(api_get "/api/v1/health")"
CLUSTER0="$(api_get "/api/v1/cluster")"

if [[ -z "$WORKER_ID" ]]; then
  ONLINE_IDS=()
  while IFS= read -r line; do
    [[ -n "$line" ]] && ONLINE_IDS+=("$line")
  done < <(jq -r '.nodes[]? | select(.role=="worker" and .status=="online") | .id' <<<"$CLUSTER0")
  if [[ "${#ONLINE_IDS[@]}" -eq 0 ]]; then
    echo "ERROR: no online worker nodes found; pass --worker-id after enrolling runner" >&2
    exit 1
  elif [[ "${#ONLINE_IDS[@]}" -gt 1 ]]; then
    echo "ERROR: multiple online workers found (${ONLINE_IDS[*]}); pass --worker-id explicitly" >&2
    exit 1
  fi
  WORKER_ID="${ONLINE_IDS[0]}"
fi

WORKER_JSON="$(jq -c --arg id "$WORKER_ID" '.nodes[]? | select(.id==$id and .role=="worker")' <<<"$CLUSTER0")"
if [[ -z "$WORKER_JSON" ]]; then
  echo "ERROR: worker ID $WORKER_ID not found in /api/v1/cluster" >&2
  exit 1
fi
if [[ "$(jq -r '.status' <<<"$WORKER_JSON")" != "online" ]]; then
  echo "ERROR: worker $WORKER_ID is not online (status=$(jq -r '.status' <<<"$WORKER_JSON"))" >&2
  exit 1
fi
MOCK_ALLOWED="$(jq -r '[.authorized_policy.allowed_providers[]? | ascii_downcase] | index("mock") != null' <<<"$WORKER_JSON")"
if [[ "$MOCK_ALLOWED" != "true" ]]; then
  echo "ERROR: worker $WORKER_ID policy does not allow 'mock' provider for safe P4B synthetic validation" >&2
  exit 1
fi

WORKER_NAME="$(jq -r '.name' <<<"$WORKER_JSON")"
PRIMARY_SANDBOX="$(jq -r '.telemetry.primary_sandbox // "none"' <<<"$WORKER_JSON")"
AGG_LIMITS="$(jq -r '.telemetry.aggregate_limits_enforced // false' <<<"$WORKER_JSON")"

CP_IDLE_RSS_BYTES="$(jq -r '.resources.process_rss_bytes // 0' <<<"$HEALTH0")"
CP_IDLE_PROC_KB="$(proc_rss_kb "$CP_PID")"
WORKER_IDLE_RSS_BYTES="$(jq -r '.telemetry.runner_rss_bytes // 0' <<<"$WORKER_JSON")"

SRC_BYTES_0="$(jq -r '.metrics.source_bytes_transferred // 0' <<<"$CLUSTER0")"
ART_BYTES_0="$(jq -r '.metrics.artifact_bytes_transferred // 0' <<<"$CLUSTER0")"
ASG_CREATED_0="$(jq -r '.metrics.assignments_created // 0' <<<"$CLUSTER0")"
ASG_EXPIRED_0="$(jq -r '.metrics.assignments_expired // 0' <<<"$CLUSTER0")"
ASG_REASS_0="$(jq -r '.metrics.assignments_reassigned // 0' <<<"$CLUSTER0")"

echo "Target worker: id=$WORKER_ID name=$WORKER_NAME sandbox=$PRIMARY_SANDBOX aggregate_limits=$AGG_LIMITS"
echo "Idle RSS: CP=$(bytes_to_mib "$CP_IDLE_RSS_BYTES") MiB (proc=${CP_IDLE_PROC_KB} KiB) | Worker=$(bytes_to_mib "$WORKER_IDLE_RSS_BYTES") MiB"

echo "=== 1. Creating synthetic baseline Go repo and registering test project ==="
mkdir -p "$DEMO_REPO"
cat > "$DEMO_REPO/go.mod" <<'EOF'
module example.com/p4baccept

go 1.22
EOF
cat > "$DEMO_REPO/base.go" <<'EOF'
package p4baccept

func BaselineOK() bool { return true }
EOF
git -C "$DEMO_REPO" init -b main >/dev/null
git -C "$DEMO_REPO" config user.name "HAISE P4B Acceptance"
git -C "$DEMO_REPO" config user.email "haise-p4b@example.com"
git -C "$DEMO_REPO" add .
git -C "$DEMO_REPO" commit -m "initial p4b acceptance baseline" >/dev/null
BASE_SHA="$(git -C "$DEMO_REPO" rev-parse HEAD)"
GOMOD_SHA="$(sha256sum "$DEMO_REPO/go.mod" | awk '{print $1}')"

PROJ_NAME="p4b-accept-$(date -u +%Y%m%d%H%M%S)-$$"
PROJ_JSON="$("$HAISE_BIN" project add --api "$API_BASE" --data-dir "$DATA_DIR" --name "$PROJ_NAME" --repo "$DEMO_REPO" --verify-cmd "go test -v ./...")"
PROJ_ID="$(jq -r '.id' <<<"$PROJ_JSON")"
echo "Registered temporary project: $PROJ_NAME ($PROJ_ID) base_sha=$BASE_SHA"

echo "=== 2. Check A: Remote DAG (t1 -> t2), sandboxed test, clean CP repo, and bound approval ==="
DAG_SPEC="$(cat <<JSON
{
  "summary": "P4B synthetic two-step Go DAG on worker $WORKER_NAME",
  "sublead_scripts": {
    "sublead_a:0": {
      "version": "haise.p2.v1",
      "summary": "Two-step Go verification DAG",
      "claims": [{"claim_id":"c1","category":"architecture","target":"go.mod","statement":"Verified go.mod","material":true,"references":[{"commit_sha":"$BASE_SHA","file_path":"go.mod","sha256":"$GOMOD_SHA"}]}],
      "proposed_plan": {
        "plan_id": "plan-p4b-dag",
        "objectives": ["Verify remote DAG execution over TLS 1.3"],
        "explicit_requirements": ["go test -v ./... passes in sandbox"],
        "non_goals": ["Modify go.mod"],
        "tasks": [
          {"id": "t1", "title": "Step 1 base helper", "owned_files": ["pkg/step1.go"], "acceptance_tests": []},
          {"id": "t2", "title": "Step 2 consumer and test", "owned_files": ["pkg/step2.go", "pkg/step2_test.go"], "depends_on": ["t1"], "acceptance_tests": ["TestStep2"]}
        ],
        "regression_requirements": ["baseline passes"],
        "risk_classification": "low",
        "unresolved_assumptions": []
      },
      "agree_with_peer": true
    },
    "sublead_b:0": {
      "version": "haise.p2.v1",
      "summary": "Two-step Go verification DAG",
      "claims": [{"claim_id":"c1","category":"architecture","target":"go.mod","statement":"Verified go.mod","material":true,"references":[{"commit_sha":"$BASE_SHA","file_path":"go.mod","sha256":"$GOMOD_SHA"}]}],
      "proposed_plan": {
        "plan_id": "plan-p4b-dag",
        "objectives": ["Verify remote DAG execution over TLS 1.3"],
        "explicit_requirements": ["go test -v ./... passes in sandbox"],
        "non_goals": ["Modify go.mod"],
        "tasks": [
          {"id": "t1", "title": "Step 1 base helper", "owned_files": ["pkg/step1.go"], "acceptance_tests": []},
          {"id": "t2", "title": "Step 2 consumer and test", "owned_files": ["pkg/step2.go", "pkg/step2_test.go"], "depends_on": ["t1"], "acceptance_tests": ["TestStep2"]}
        ],
        "regression_requirements": ["baseline passes"],
        "risk_classification": "low",
        "unresolved_assumptions": []
      },
      "agree_with_peer": true
    }
  },
  "p3_child_configs": {
    "t1": {"target_node_id": "$WORKER_ID", "memory_mb": 256, "cpu_milli": 500},
    "t2": {"target_node_id": "$WORKER_ID", "memory_mb": 256, "cpu_milli": 500}
  },
  "child_specs": {
    "t1": {"files": [{"path": "pkg/step1.go", "content": "package pkg\n\nfunc Step1Val() int { return 19 }\n"}]},
    "t2": {"require_files_present": ["pkg/step1.go"], "files": [{"path": "pkg/step2.go", "content": "package pkg\n\nfunc Step2Val() int { return Step1Val() + 23 }\n"}, {"path": "pkg/step2_test.go", "content": "package pkg\n\nimport \"testing\"\n\nfunc TestStep2(t *testing.T) {\n\tif Step2Val() != 42 { t.Fatalf(\"want 42, got %d\", Step2Val()) }\n}\n"}]}
  }
}
JSON
)"

T_DAG_JSON="$("$HAISE_BIN" task submit --api "$API_BASE" --data-dir "$DATA_DIR" --project "$PROJ_ID" --title "P4B Remote DAG Check" --complexity complex --provider mock --sublead-a-provider mock --sublead-b-provider mock --require-approval --spec "$DAG_SPEC")"
T_DAG_ID="$(jq -r '.id' <<<"$T_DAG_JSON")"
wait_task_state "$T_DAG_ID" "AWAITING_APPROVAL"

HEALTH_ACT="$(api_get "/api/v1/health")"
CLUSTER_ACT="$(api_get "/api/v1/cluster")"
CP_ACT_RSS_BYTES="$(jq -r '.resources.process_rss_bytes // 0' <<<"$HEALTH_ACT")"
CP_ACT_PROC_KB="$(proc_rss_kb "$CP_PID")"
WORKER_ACT_RSS_BYTES="$(jq -r --arg id "$WORKER_ID" '.nodes[]? | select(.id==$id) | .telemetry.runner_rss_bytes // 0' <<<"$CLUSTER_ACT")"

ASGS_DAG="$(api_get "/api/v1/cluster/assignments")"
COMPLETED_ON_WORKER="$(jq --arg tid "$T_DAG_ID" --arg nid "$WORKER_ID" '[.[] | select(.parent_task_id==$tid and .node_id==$nid and .state=="COMPLETED")] | length' <<<"$ASGS_DAG")"
if (( COMPLETED_ON_WORKER < 2 )); then
  echo "ERROR: expected 2 completed assignments on $WORKER_ID for DAG task $T_DAG_ID, got $COMPLETED_ON_WORKER" >&2
  exit 1
fi

if [[ -n "$(git -C "$DEMO_REPO" status --porcelain)" ]]; then
  echo "ERROR: control-plane repository working tree was mutated before approval!" >&2
  git -C "$DEMO_REPO" status --short >&2
  exit 1
fi

DIFF_OUT="$("$HAISE_BIN" task diff --api "$API_BASE" --data-dir "$DATA_DIR" "$T_DAG_ID")"
if ! grep -q "Step2Val" <<<"$DIFF_OUT"; then
  echo "ERROR: task diff did not contain expected Step2Val output" >&2
  exit 1
fi

ART_HASH="$("$HAISE_BIN" task evidence --api "$API_BASE" --data-dir "$DATA_DIR" "$T_DAG_ID" | jq -r 'map(select(.step=="verify" and .artifact_hash != "")) | last | .artifact_hash')"
if [[ -z "$ART_HASH" || "$ART_HASH" == "null" ]]; then
  echo "ERROR: missing verify artifact_hash in task evidence" >&2
  exit 1
fi

if "$HAISE_BIN" task approve --api "$API_BASE" --data-dir "$DATA_DIR" "$T_DAG_ID" --expected-commit "deadbeef000000" --reason "p4b mismatch probe" >/dev/null 2>&1; then
  echo "ERROR: bound approval unexpectedly succeeded with wrong commit SHA" >&2
  exit 1
fi

APP_JSON="$("$HAISE_BIN" task approve --api "$API_BASE" --data-dir "$DATA_DIR" "$T_DAG_ID" --expected-commit "$BASE_SHA" --expected-artifact-hash "$ART_HASH" --reason "P4B exact bound approval")"
if [[ "$(jq -r '.state' <<<"$APP_JSON")" != "COMPLETED" ]]; then
  echo "ERROR: exact bound approval did not transition task to COMPLETED" >&2
  exit 1
fi
echo "Check A PASSED: DAG t1->t2 ran on $WORKER_ID, CP repo clean pre-approval, wrong SHA rejected, exact bound SHA+artifact approved."

echo "=== 3. Check B: Drain -> Queue While Drained -> Resume Execution ==="
"$HAISE_BIN" node drain --api "$API_BASE" --data-dir "$DATA_DIR" --ca-cert "$CA_CERT" "$WORKER_ID" --reason "p4b drain queue check" >/dev/null
wait_worker_status "$WORKER_ID" "draining"

DRAIN_SPEC="$(cat <<JSON
{
  "summary": "Queued while worker draining, runs upon resume",
  "sublead_scripts": {
    "sublead_a:0": {
      "version": "haise.p2.v1",
      "summary": "Drain wait task",
      "claims": [{"claim_id":"c1","category":"architecture","target":"go.mod","statement":"Verified go.mod","material":true,"references":[{"commit_sha":"$BASE_SHA","file_path":"go.mod","sha256":"$GOMOD_SHA"}]}],
      "proposed_plan": {
        "plan_id": "plan-p4b-drain",
        "objectives": ["Remain queued while worker drained"],
        "explicit_requirements": ["go test -v ./... passes"],
        "non_goals": ["Modify go.mod"],
        "tasks": [{"id": "dr1", "title": "Drain resume check", "owned_files": ["pkg/drain_ok.go", "pkg/drain_ok_test.go"], "acceptance_tests": ["TestDrainOK"]}],
        "regression_requirements": ["baseline passes"],
        "risk_classification": "low",
        "unresolved_assumptions": []
      },
      "agree_with_peer": true
    },
    "sublead_b:0": {
      "version": "haise.p2.v1",
      "summary": "Drain wait task",
      "claims": [{"claim_id":"c1","category":"architecture","target":"go.mod","statement":"Verified go.mod","material":true,"references":[{"commit_sha":"$BASE_SHA","file_path":"go.mod","sha256":"$GOMOD_SHA"}]}],
      "proposed_plan": {
        "plan_id": "plan-p4b-drain",
        "objectives": ["Remain queued while worker drained"],
        "explicit_requirements": ["go test -v ./... passes"],
        "non_goals": ["Modify go.mod"],
        "tasks": [{"id": "dr1", "title": "Drain resume check", "owned_files": ["pkg/drain_ok.go", "pkg/drain_ok_test.go"], "acceptance_tests": ["TestDrainOK"]}],
        "regression_requirements": ["baseline passes"],
        "risk_classification": "low",
        "unresolved_assumptions": []
      },
      "agree_with_peer": true
    }
  },
  "child_specs": {
    "dr1": {"files": [{"path": "pkg/drain_ok.go", "content": "package pkg\n\nfunc DrainResumed() bool { return true }\n"}, {"path": "pkg/drain_ok_test.go", "content": "package pkg\n\nimport \"testing\"\n\nfunc TestDrainOK(t *testing.T) {\n\tif !DrainResumed() { t.Fatal(\"fail\") }\n}\n"}]}
  }
}
JSON
)"

T_DR_JSON="$("$HAISE_BIN" task submit --api "$API_BASE" --data-dir "$DATA_DIR" --project "$PROJ_ID" --title "P4B Drain Queue Check" --complexity complex --provider mock --sublead-a-provider mock --sublead-b-provider mock --spec "$DRAIN_SPEC")"
T_DR_ID="$(jq -r '.id' <<<"$T_DR_JSON")"

sleep 3
DR_ASG_DRAINED="$(api_get "/api/v1/cluster/assignments" | jq --arg tid "$T_DR_ID" '[.[] | select(.parent_task_id==$tid)] | length')"
DR_STATE_DRAINED="$(api_get "/api/v1/tasks/$T_DR_ID" | jq -r '.task.state')"
if (( DR_ASG_DRAINED != 0 )) || [[ "$DR_STATE_DRAINED" == "COMPLETED" ]]; then
  echo "ERROR: task $T_DR_ID executed while worker $WORKER_ID was draining (assignments=$DR_ASG_DRAINED state=$DR_STATE_DRAINED)" >&2
  exit 1
fi
echo "Confirmed task $T_DR_ID stayed queued without assignment while $WORKER_ID drained (state=$DR_STATE_DRAINED)."

"$HAISE_BIN" node resume --api "$API_BASE" --data-dir "$DATA_DIR" --ca-cert "$CA_CERT" "$WORKER_ID" --reason "p4b resume acceptance" >/dev/null
wait_worker_status "$WORKER_ID" "online"
wait_task_state "$T_DR_ID" "COMPLETED"
echo "Check B PASSED: Drained node held queued task; resumed node completed it."

if [[ "$MODE" == "full" ]]; then
  echo "=== 4. Full Mode Check C: Interactive Control-Plane Restart Mid-Flight ==="
  RST_SPEC="$(cat <<JSON
{
  "summary": "P4B mid-flight CP restart persistence check",
  "sublead_scripts": {
    "sublead_a:0": {
      "version": "haise.p2.v1",
      "summary": "CP restart survival",
      "claims": [{"claim_id":"c1","category":"architecture","target":"go.mod","statement":"Verified go.mod","material":true,"references":[{"commit_sha":"$BASE_SHA","file_path":"go.mod","sha256":"$GOMOD_SHA"}]}],
      "proposed_plan": {
        "plan_id": "plan-p4b-cp-restart",
        "objectives": ["Survive CP restart mid-flight"],
        "explicit_requirements": ["go test -v ./... passes"],
        "non_goals": ["Modify go.mod"],
        "tasks": [{"id": "rst1", "title": "Restart survival", "owned_files": ["pkg/rst_ok.go", "pkg/rst_ok_test.go"], "acceptance_tests": ["TestRstOK"]}],
        "regression_requirements": ["baseline passes"],
        "risk_classification": "low",
        "unresolved_assumptions": []
      },
      "agree_with_peer": true
    },
    "sublead_b:0": {
      "version": "haise.p2.v1",
      "summary": "CP restart survival",
      "claims": [{"claim_id":"c1","category":"architecture","target":"go.mod","statement":"Verified go.mod","material":true,"references":[{"commit_sha":"$BASE_SHA","file_path":"go.mod","sha256":"$GOMOD_SHA"}]}],
      "proposed_plan": {
        "plan_id": "plan-p4b-cp-restart",
        "objectives": ["Survive CP restart mid-flight"],
        "explicit_requirements": ["go test -v ./... passes"],
        "non_goals": ["Modify go.mod"],
        "tasks": [{"id": "rst1", "title": "Restart survival", "owned_files": ["pkg/rst_ok.go", "pkg/rst_ok_test.go"], "acceptance_tests": ["TestRstOK"]}],
        "regression_requirements": ["baseline passes"],
        "risk_classification": "low",
        "unresolved_assumptions": []
      },
      "agree_with_peer": true
    }
  },
  "child_specs": {
    "rst1": {"delay_ms": 15000, "files": [{"path": "pkg/rst_ok.go", "content": "package pkg\n\nfunc RstOK() bool { return true }\n"}, {"path": "pkg/rst_ok_test.go", "content": "package pkg\n\nimport \"testing\"\n\nfunc TestRstOK(t *testing.T) {\n\tif !RstOK() { t.Fatal(\"fail\") }\n}\n"}]}
  }
}
JSON
)"
  T_RST_JSON="$("$HAISE_BIN" task submit --api "$API_BASE" --data-dir "$DATA_DIR" --project "$PROJ_ID" --title "P4B CP Restart Mid-Flight" --complexity complex --provider mock --sublead-a-provider mock --sublead-b-provider mock --spec "$RST_SPEC")"
  T_RST_ID="$(jq -r '.id' <<<"$T_RST_JSON")"

  echo "Waiting for assignment on $WORKER_ID before prompt..."
  for _ in $(seq 1 $(( TIMEOUT_SEC * 5 ))); do
    RST_CNT="$(api_get "/api/v1/cluster/assignments" 2>/dev/null | jq --arg tid "$T_RST_ID" '[.[] | select(.parent_task_id==$tid)] | length' || echo 0)"
    (( RST_CNT >= 1 )) && break
    sleep 0.2
  done
  echo "ACTION REQUIRED: Assignment dispatched (task=$T_RST_ID)."
  echo "  1) Stop and restart the Legion control-plane 'haise serve' process cleanly now (keep same --data-dir and --auth-token)."
  read -r -p "  2) Press ENTER once you have restarted Legion CP (the worker should reconnect automatically)..." _

  for _ in $(seq 1 $(( TIMEOUT_SEC * 5 ))); do
    if api_get "/api/v1/health" >/dev/null 2>&1; then
      break
    fi
    sleep 0.5
  done
  wait_worker_status "$WORKER_ID" "online"
  wait_task_state "$T_RST_ID" "COMPLETED"
  echo "Check C PASSED: CP restarted cleanly, worker reconnected without re-enrollment, and task $T_RST_ID completed."

  echo "=== 5. Full Mode Check D: Interactive Worker Disconnect / Lease Expiry / Requeue / Stale Check ==="
  EXP_BEFORE="$(api_get "/api/v1/cluster" | jq -r '.metrics.assignments_expired // 0')"
  REASS_BEFORE="$(api_get "/api/v1/cluster" | jq -r '.metrics.assignments_reassigned // 0')"

  FAILOVER_SPEC="$(cat <<JSON
{
  "summary": "P4B runner kill/disconnect lease expiry and recovery",
  "sublead_scripts": {
    "sublead_a:0": {
      "version": "haise.p2.v1",
      "summary": "Runner failover check",
      "claims": [{"claim_id":"c1","category":"architecture","target":"go.mod","statement":"Verified go.mod","material":true,"references":[{"commit_sha":"$BASE_SHA","file_path":"go.mod","sha256":"$GOMOD_SHA"}]}],
      "proposed_plan": {
        "plan_id": "plan-p4b-failover",
        "objectives": ["Expire stale lease and recover on worker reconnect"],
        "explicit_requirements": ["go test -v ./... passes"],
        "non_goals": ["Modify go.mod"],
        "tasks": [{"id": "fo1", "title": "Failover target", "owned_files": ["pkg/fo_ok.go", "pkg/fo_ok_test.go"], "acceptance_tests": ["TestFoOK"]}],
        "regression_requirements": ["baseline passes"],
        "risk_classification": "low",
        "unresolved_assumptions": []
      },
      "agree_with_peer": true
    },
    "sublead_b:0": {
      "version": "haise.p2.v1",
      "summary": "Runner failover check",
      "claims": [{"claim_id":"c1","category":"architecture","target":"go.mod","statement":"Verified go.mod","material":true,"references":[{"commit_sha":"$BASE_SHA","file_path":"go.mod","sha256":"$GOMOD_SHA"}]}],
      "proposed_plan": {
        "plan_id": "plan-p4b-failover",
        "objectives": ["Expire stale lease and recover on worker reconnect"],
        "explicit_requirements": ["go test -v ./... passes"],
        "non_goals": ["Modify go.mod"],
        "tasks": [{"id": "fo1", "title": "Failover target", "owned_files": ["pkg/fo_ok.go", "pkg/fo_ok_test.go"], "acceptance_tests": ["TestFoOK"]}],
        "regression_requirements": ["baseline passes"],
        "risk_classification": "low",
        "unresolved_assumptions": []
      },
      "agree_with_peer": true
    }
  },
  "p3_child_configs": {"fo1": {"max_retries": 2}},
  "child_specs": {
    "fo1": {"delay_ms": 15000, "files": [{"path": "pkg/fo_ok.go", "content": "package pkg\n\nfunc FoOK() bool { return true }\n"}, {"path": "pkg/fo_ok_test.go", "content": "package pkg\n\nimport \"testing\"\n\nfunc TestFoOK(t *testing.T) {\n\tif !FoOK() { t.Fatal(\"fail\") }\n}\n"}]}
  }
}
JSON
)"

  T_FO_JSON="$("$HAISE_BIN" task submit --api "$API_BASE" --data-dir "$DATA_DIR" --project "$PROJ_ID" --title "P4B Worker Kill Failover" --complexity complex --provider mock --sublead-a-provider mock --sublead-b-provider mock --spec "$FAILOVER_SPEC")"
  T_FO_ID="$(jq -r '.id' <<<"$T_FO_JSON")"

  ASGN1_JSON=""
  for _ in $(seq 1 $(( TIMEOUT_SEC * 5 ))); do
    ASGN1_JSON="$(api_get "/api/v1/cluster/assignments" 2>/dev/null | jq -c --arg tid "$T_FO_ID" '[.[] | select(.parent_task_id==$tid and .attempt_number==1)] | .[0] // empty' || true)"
    [[ -n "$ASGN1_JSON" ]] && break
    sleep 0.2
  done
  if [[ -z "$ASGN1_JSON" ]]; then
    echo "ERROR: timed out waiting for attempt 1 assignment of $T_FO_ID" >&2
    exit 1
  fi
  ASGN1_ID="$(jq -r '.id' <<<"$ASGN1_JSON")"
  ASGN1_LTOK="$(jq -r '.lease_token' <<<"$ASGN1_JSON")"
  ASGN1_PHASH="$(jq -r '.plan_hash' <<<"$ASGN1_JSON")"
  ASGN1_BASE="$(jq -r '.baseline_commit' <<<"$ASGN1_JSON")"
  ASGN1_DEPHASH="$(jq -r '.dependency_candidate_hash' <<<"$ASGN1_JSON")"

  echo "ACTION REQUIRED: Attempt 1 leased ($ASGN1_ID, lease_token=$ASGN1_LTOK)."
  echo "  1) Abruptly stop/kill the Desktop worker runner (SIGKILL / Stop-Process) or disconnect its network now."
  echo "  2) Wait for heartbeat_timeout / lease_ttl to expire below, then restart Desktop worker runner."
  read -r -p "  3) Press ENTER right after killing/stopping the Desktop runner (do NOT restart it yet)..." _

  echo "Waiting for worker $WORKER_ID -> offline and lease expiry (assignments_expired > $EXP_BEFORE)..."
  wait_worker_status "$WORKER_ID" "offline"
  for _ in $(seq 1 $(( TIMEOUT_SEC * 2 ))); do
    EXP_NOW="$(api_get "/api/v1/cluster" | jq -r '.metrics.assignments_expired // 0')"
    if (( EXP_NOW > EXP_BEFORE )); then
      break
    fi
    sleep 0.5
  done
  EXP_NOW="$(api_get "/api/v1/cluster" | jq -r '.metrics.assignments_expired // 0')"
  if (( EXP_NOW <= EXP_BEFORE )); then
    echo "ERROR: lease expiry counter did not increase ($EXP_BEFORE -> $EXP_NOW)" >&2
    exit 1
  fi
  echo "Confirmed lease expired while worker offline (assignments_expired: $EXP_BEFORE -> $EXP_NOW)."
  read -r -p "  4) Now restart the Desktop worker runner ('haise node run ...'), then press ENTER..." _

  wait_worker_status "$WORKER_ID" "online"
  wait_task_state "$T_FO_ID" "COMPLETED"
  REASS_NOW="$(api_get "/api/v1/cluster" | jq -r '.metrics.assignments_reassigned // 0')"
  if (( REASS_NOW <= REASS_BEFORE )); then
    echo "ERROR: reassignment counter did not increase ($REASS_BEFORE -> $REASS_NOW)" >&2
    exit 1
  fi
  echo "Check D PASSED: Requeued attempt completed after worker restart (assignments_reassigned: $REASS_BEFORE -> $REASS_NOW)."
  echo "To verify stale-lease HTTP rejection from Desktop WITHOUT copying node_token to Legion, run on Desktop:"
  cat <<STALECMD
  STALE_CODE=\$(curl -s -o /dev/null -w '%{http_code}' --tlsv1.3 --cacert \$HOME/.haise-runner/ca.crt \\
    -X POST -H "Authorization: Bearer \$(jq -r .node_token \$HOME/.haise-runner/credentials.json)" \\
    -H "X-HAISE-Node-ID: $WORKER_ID" -H "X-HAISE-Protocol-Version: haise.node.v1" \\
    -H "Content-Type: application/json" \\
    -d '{"protocol_version":"haise.node.v1","node_id":"$WORKER_ID","lease_token":$ASGN1_LTOK,"attempt_number":1,"plan_hash":"$ASGN1_PHASH","baseline_commit":"$ASGN1_BASE","dependency_candidate_hash":"$ASGN1_DEPHASH","status":"SUCCEEDED"}' \\
    "$API_BASE/api/v1/node/v1/assignments/$ASGN1_ID/result") && echo "Stale result HTTP=\$STALE_CODE (must be non-2xx)"
STALECMD
fi

echo "=== Section 11 Physical Measurement Summary ==="
CLUSTER_END="$(api_get "/api/v1/cluster")"
HEALTH_END="$(api_get "/api/v1/health")"
SRC_BYTES_1="$(jq -r '.metrics.source_bytes_transferred // 0' <<<"$CLUSTER_END")"
ART_BYTES_1="$(jq -r '.metrics.artifact_bytes_transferred // 0' <<<"$CLUSTER_END")"
ASG_CREATED_1="$(jq -r '.metrics.assignments_created // 0' <<<"$CLUSTER_END")"
ASG_EXPIRED_1="$(jq -r '.metrics.assignments_expired // 0' <<<"$CLUSTER_END")"
ASG_REASS_1="$(jq -r '.metrics.assignments_reassigned // 0' <<<"$CLUSTER_END")"
SCHED_MS="$(jq -r '.metrics.scheduling_latency_ms_last // 0' <<<"$CLUSTER_END")"
ASGN_MS="$(jq -r '.metrics.assignment_latency_ms_last // 0' <<<"$CLUSTER_END")"
ART_MS="$(jq -r '.metrics.artifact_transfer_ms_last // 0' <<<"$CLUSTER_END")"
REC_MS="$(jq -r '.metrics.recovery_duration_ms_last // 0' <<<"$CLUSTER_END")"

cat <<SUMMARY
  Mode:                        $MODE
  Target Worker:               $WORKER_ID ($WORKER_NAME)
  Primary Sandbox Backend:     $PRIMARY_SANDBOX
  Aggregate Limits Enforced:   $AGG_LIMITS
  Control-Plane Idle VmRSS:    $(bytes_to_mib "$CP_IDLE_RSS_BYTES") MiB (proc=${CP_IDLE_PROC_KB} KiB)
  Control-Plane Active VmRSS:  $(bytes_to_mib "$CP_ACT_RSS_BYTES") MiB (proc=${CP_ACT_PROC_KB} KiB)
  Worker Idle / Active RSS:    $(bytes_to_mib "$WORKER_IDLE_RSS_BYTES") MiB / $(bytes_to_mib "$WORKER_ACT_RSS_BYTES") MiB
  Assignments Created Delta:   +$(( ASG_CREATED_1 - ASG_CREATED_0 )) (total=$ASG_CREATED_1)
  Assignments Expired Delta:   +$(( ASG_EXPIRED_1 - ASG_EXPIRED_0 )) (total=$ASG_EXPIRED_1)
  Assignments Reassigned Delta:+$(( ASG_REASS_1 - ASG_REASS_0 )) (total=$ASG_REASS_1)
  Source Bytes Transferred:    +$(( SRC_BYTES_1 - SRC_BYTES_0 )) bytes (total=$SRC_BYTES_1)
  Artifact Bytes Transferred:  +$(( ART_BYTES_1 - ART_BYTES_0 )) bytes (total=$ART_BYTES_1)
  Latencies (last ms):         scheduling=$SCHED_MS assignment=$ASGN_MS artifact_transfer=$ART_MS recovery=$REC_MS
=== P4B PHYSICAL ACCEPTANCE (${MODE}) PASSED ===
SUMMARY
