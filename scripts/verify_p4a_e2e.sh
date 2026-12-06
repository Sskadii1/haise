#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
HAISE_BIN="$ROOT_DIR/bin/haise"
PORT="18472"
API_URL="https://127.0.0.1:${PORT}"
PKI_DIR="/tmp/haise-p4a-pki-$$"
DEMO_REPO="/tmp/haise-p4a-repo-$$"
CP_DATA="/tmp/haise-p4a-cp-$$"
RA_DATA="/tmp/haise-p4a-ra-$$"
RB_DATA="/tmp/haise-p4a-rb-$$"
CP_PID=""
RA_PID=""
RB_PID=""

cleanup() {
  for p in "$RA_PID" "$RB_PID" "$CP_PID"; do
    if [[ -n "$p" ]] && kill -0 "$p" 2>/dev/null; then
      kill -TERM "$p" 2>/dev/null || true
      wait "$p" 2>/dev/null || true
    fi
  done
  rm -rf "$PKI_DIR" "$DEMO_REPO" "$CP_DATA" "$RA_DATA" "$RB_DATA"
}
trap cleanup EXIT

rss_kb() {
  local pid="$1"
  awk '/VmRSS:/ {print $2}' "/proc/$pid/status" 2>/dev/null || echo "0"
}

echo "Building $HAISE_BIN..."
go -C "$ROOT_DIR" build -o "$HAISE_BIN" ./cmd/haise

echo "=== 1. Generating ephemeral TLS 1.3 PKI and baseline Go repo ==="
mkdir -p "$PKI_DIR" "$DEMO_REPO" "$CP_DATA" "$RA_DATA" "$RB_DATA"
PKI_JSON="$("$HAISE_BIN" pki generate --dir "$PKI_DIR" --hosts "127.0.0.1,localhost")"
CA_CERT="$(jq -r '.ca_cert' <<<"$PKI_JSON")"
SRV_CERT="$(jq -r '.server_cert' <<<"$PKI_JSON")"
SRV_KEY="$(jq -r '.server_key' <<<"$PKI_JSON")"
[[ -s "$CA_CERT" && -s "$SRV_CERT" && -s "$SRV_KEY" ]]
export HAISE_CA_CERT="$CA_CERT"

cat > "$DEMO_REPO/go.mod" <<'EOF'
module example.com/p4demo

go 1.24
EOF
cat > "$DEMO_REPO/base.go" <<'EOF'
package p4demo

func BaselineOK() bool { return true }
EOF
git -C "$DEMO_REPO" init -b main >/dev/null
git -C "$DEMO_REPO" config user.name "HAISE P4A E2E"
git -C "$DEMO_REPO" config user.email "haise-p4a@example.com"
git -C "$DEMO_REPO" add .
git -C "$DEMO_REPO" commit -m "initial p4a baseline" >/dev/null
BASE_SHA="$(git -C "$DEMO_REPO" rev-parse HEAD)"
GOMOD_SHA="$(sha256sum "$DEMO_REPO/go.mod" | awk '{print $1}')"
echo "Baseline SHA: $BASE_SHA (go.mod sha256: $GOMOD_SHA)"

echo "=== 2. Starting TLS 1.3 control plane (--local-workers 0 --workers 4) ==="
"$HAISE_BIN" serve \
  --listen "127.0.0.1:${PORT}" \
  --data-dir "$CP_DATA" \
  --workers 4 \
  --local-workers 0 \
  --heartbeat-timeout 5s \
  --lease-ttl 6s \
  --tls-cert "$SRV_CERT" \
  --tls-key "$SRV_KEY" >"$CP_DATA/cp.log" 2>&1 &
CP_PID=$!

for _ in $(seq 1 60); do
  [[ -s "$CP_DATA/auth.token" ]] && break
  sleep 0.1
done
[[ -s "$CP_DATA/auth.token" ]]
[[ "$(stat -c '%a' "$CP_DATA/auth.token")" == "600" ]]
OP_TOKEN="$(cat "$CP_DATA/auth.token")"

for _ in $(seq 1 60); do
  if curl -sf --cacert "$CA_CERT" -H "Authorization: Bearer $OP_TOKEN" "$API_URL/api/v1/health" >/dev/null; then
    break
  fi
  sleep 0.1
done
curl -sf --cacert "$CA_CERT" -H "Authorization: Bearer $OP_TOKEN" "$API_URL/api/v1/health" >/dev/null

UNAUTH_CODE="$(curl -s --cacert "$CA_CERT" -o /dev/null -w '%{http_code}' "$API_URL/api/v1/health")"
echo "Unauthenticated HTTPS /api/v1/health status: $UNAUTH_CODE"
[[ "$UNAUTH_CODE" == "401" ]]

IDLE_CP_KB="$(rss_kb "$CP_PID")"
echo "Idle CP VmRSS: ${IDLE_CP_KB} KiB"

echo "=== 3. Enrolling and launching two real worker runners (runner-a, runner-b) ==="
TOK_A_JSON="$("$HAISE_BIN" node enroll-token --api "$API_URL" --token "$OP_TOKEN" --ca-cert "$CA_CERT" --name runner-a --max-workers 2)"
ENR_A="$(jq -r '.enrollment_token' <<<"$TOK_A_JSON")"
"$HAISE_BIN" node enroll --control-plane "$API_URL" --enrollment-token "$ENR_A" --name runner-a --data-dir "$RA_DATA" --credentials "$RA_DATA/credentials.json" --ca-cert "$CA_CERT" >/dev/null
[[ "$(stat -c '%a' "$RA_DATA/credentials.json")" == "600" ]]
RA_ID="$(jq -r '.node_id' "$RA_DATA/credentials.json")"
RA_TOK="$(jq -r '.node_token' "$RA_DATA/credentials.json")"

TOK_B_JSON="$("$HAISE_BIN" node enroll-token --api "$API_URL" --token "$OP_TOKEN" --ca-cert "$CA_CERT" --name runner-b --max-workers 2)"
ENR_B="$(jq -r '.enrollment_token' <<<"$TOK_B_JSON")"
"$HAISE_BIN" node enroll --control-plane "$API_URL" --enrollment-token "$ENR_B" --name runner-b --data-dir "$RB_DATA" --credentials "$RB_DATA/credentials.json" --ca-cert "$CA_CERT" >/dev/null
[[ "$(stat -c '%a' "$RB_DATA/credentials.json")" == "600" ]]
RB_ID="$(jq -r '.node_id' "$RB_DATA/credentials.json")"
RB_TOK="$(jq -r '.node_token' "$RB_DATA/credentials.json")"

"$HAISE_BIN" node run --data-dir "$RA_DATA" --credentials "$RA_DATA/credentials.json" --workers 2 --heartbeat-interval 400ms --poll-interval 40ms >"$RA_DATA/runner.log" 2>&1 &
RA_PID=$!
"$HAISE_BIN" node run --data-dir "$RB_DATA" --credentials "$RB_DATA/credentials.json" --workers 2 --heartbeat-interval 400ms --poll-interval 40ms >"$RB_DATA/runner.log" 2>&1 &
RB_PID=$!

wait_workers_online() {
  local want="$1"
  for _ in $(seq 1 100); do
    local cnt
    cnt="$("$HAISE_BIN" node list --api "$API_URL" --data-dir "$CP_DATA" --ca-cert "$CA_CERT" | jq '[.nodes[] | select(.role=="worker" and .status=="online")] | length')"
    if [[ "$cnt" == "$want" ]]; then
      return 0
    fi
    sleep 0.1
  done
  echo "ERROR: timed out waiting for $want online workers"
  return 1
}

wait_workers_online 2
IDLE_RA_KB="$(rss_kb "$RA_PID")"
IDLE_RB_KB="$(rss_kb "$RB_PID")"
echo "Two runners online ($RA_ID, $RB_ID); idle VmRSS runner-a=${IDLE_RA_KB} KiB runner-b=${IDLE_RB_KB} KiB"

echo "=== 4. Registering project ==="
PROJ_JSON="$("$HAISE_BIN" project add --api "$API_URL" --data-dir "$CP_DATA" --name p4a-e2e --repo "$DEMO_REPO" --verify-cmd "go test -v ./...")"
PROJ_ID="$(jq -r '.id' <<<"$PROJ_JSON")"
echo "Project ID: $PROJ_ID"

wait_task_state() {
  local tid="$1"
  local target="$2"
  for _ in $(seq 1 300); do
    local st
    st="$(curl -sf --cacert "$CA_CERT" -H "Authorization: Bearer $OP_TOKEN" "$API_URL/api/v1/tasks/$tid" | jq -r '.task.state')"
    if [[ "$st" == "$target" ]]; then
      return 0
    fi
    if [[ "$st" == "FAILED" || "$st" == "ESCALATED" ]]; then
      echo "ERROR: task $tid entered terminal failure $st:"
      curl -sf --cacert "$CA_CERT" -H "Authorization: Bearer $OP_TOKEN" "$API_URL/api/v1/tasks/$tid" | jq .
      return 1
    fi
    sleep 0.1
  done
  echo "ERROR: timed out waiting for task $tid -> $target"
  return 1
}

echo "=== 5. Scenario A: Distributed Diamond DAG across both runners + bound approval ==="
DIAMOND_SPEC="$(cat <<JSON
{
  "summary": "Diamond DAG over HTTPS across runner-a and runner-b",
  "sublead_scripts": {
    "sublead_a:0": {
      "version": "haise.p2.v1",
      "summary": "Diamond DAG plan",
      "claims": [{"claim_id":"cA1","category":"architecture","target":"go.mod","statement":"Verified go.mod baseline","material":true,"references":[{"commit_sha":"$BASE_SHA","file_path":"go.mod","sha256":"$GOMOD_SHA"}]}],
      "proposed_plan": {
        "plan_id": "plan-p4a-diamond",
        "objectives": ["Run diamond DAG across two runners"],
        "explicit_requirements": ["go test -v ./... passes"],
        "non_goals": ["Modify go.mod"],
        "tasks": [
          {"id": "root", "title": "Root", "owned_files": ["pkg/root.go"], "acceptance_tests": []},
          {"id": "left", "title": "Left", "owned_files": ["pkg/left.go"], "depends_on": ["root"], "acceptance_tests": []},
          {"id": "right", "title": "Right", "owned_files": ["pkg/right.go"], "depends_on": ["root"], "acceptance_tests": []},
          {"id": "join", "title": "Join", "owned_files": ["pkg/join.go", "pkg/join_test.go"], "depends_on": ["left", "right"], "acceptance_tests": ["TestJoin"]}
        ],
        "regression_requirements": ["baseline passes"],
        "risk_classification": "low",
        "unresolved_assumptions": []
      },
      "agree_with_peer": true
    },
    "sublead_b:0": {
      "version": "haise.p2.v1",
      "summary": "Diamond DAG plan",
      "claims": [{"claim_id":"cA1","category":"architecture","target":"go.mod","statement":"Verified go.mod baseline","material":true,"references":[{"commit_sha":"$BASE_SHA","file_path":"go.mod","sha256":"$GOMOD_SHA"}]}],
      "proposed_plan": {
        "plan_id": "plan-p4a-diamond",
        "objectives": ["Run diamond DAG across two runners"],
        "explicit_requirements": ["go test -v ./... passes"],
        "non_goals": ["Modify go.mod"],
        "tasks": [
          {"id": "root", "title": "Root", "owned_files": ["pkg/root.go"], "acceptance_tests": []},
          {"id": "left", "title": "Left", "owned_files": ["pkg/left.go"], "depends_on": ["root"], "acceptance_tests": []},
          {"id": "right", "title": "Right", "owned_files": ["pkg/right.go"], "depends_on": ["root"], "acceptance_tests": []},
          {"id": "join", "title": "Join", "owned_files": ["pkg/join.go", "pkg/join_test.go"], "depends_on": ["left", "right"], "acceptance_tests": ["TestJoin"]}
        ],
        "regression_requirements": ["baseline passes"],
        "risk_classification": "low",
        "unresolved_assumptions": []
      },
      "agree_with_peer": true
    }
  },
  "p3_child_configs": {
    "left":  {"target_node_id": "$RA_ID", "memory_mb": 256, "cpu_milli": 500},
    "right": {"target_node_id": "$RB_ID", "memory_mb": 256, "cpu_milli": 500}
  },
  "child_specs": {
    "root": {"files": [{"path": "pkg/root.go", "content": "package pkg\n\nfunc RootVal() int { return 10 }\n"}]},
    "left": {"require_files_present": ["pkg/root.go"], "files": [{"path": "pkg/left.go", "content": "package pkg\n\nfunc LeftVal() int { return RootVal() + 1 }\n"}]},
    "right": {"require_files_present": ["pkg/root.go"], "files": [{"path": "pkg/right.go", "content": "package pkg\n\nfunc RightVal() int { return RootVal() + 2 }\n"}]},
    "join": {"require_files_present": ["pkg/root.go", "pkg/left.go", "pkg/right.go"], "files": [{"path": "pkg/join.go", "content": "package pkg\n\nfunc JoinVal() int { return LeftVal() + RightVal() }\n"}, {"path": "pkg/join_test.go", "content": "package pkg\n\nimport \"testing\"\n\nfunc TestJoin(t *testing.T) {\n\tif JoinVal() != 23 { t.Fatalf(\"want 23, got %d\", JoinVal()) }\n}\n"}]}
  }
}
JSON
)"

T_DIAMOND_JSON="$("$HAISE_BIN" task submit --api "$API_URL" --data-dir "$CP_DATA" --project "$PROJ_ID" --title "P4A Diamond DAG" --complexity complex --provider mock --sublead-a-provider mock --sublead-b-provider mock --require-approval --spec "$DIAMOND_SPEC")"
T_DIAMOND_ID="$(jq -r '.id' <<<"$T_DIAMOND_JSON")"
wait_task_state "$T_DIAMOND_ID" "AWAITING_APPROVAL"

ACTIVE_CP_KB="$(rss_kb "$CP_PID")"
ACTIVE_RA_KB="$(rss_kb "$RA_PID")"
ACTIVE_RB_KB="$(rss_kb "$RB_PID")"
echo "Active VmRSS: CP=${ACTIVE_CP_KB} KiB, runner-a=${ACTIVE_RA_KB} KiB, runner-b=${ACTIVE_RB_KB} KiB"

ASGS_A="$(curl -sf --cacert "$CA_CERT" -H "Authorization: Bearer $OP_TOKEN" "$API_URL/api/v1/cluster/assignments")"
[[ "$(jq --arg tid "$T_DIAMOND_ID" --arg nid "$RA_ID" '[.[] | select(.parent_task_id==$tid and .node_id==$nid and .state=="COMPLETED")] | length' <<<"$ASGS_A")" -ge 1 ]]
[[ "$(jq --arg tid "$T_DIAMOND_ID" --arg nid "$RB_ID" '[.[] | select(.parent_task_id==$tid and .node_id==$nid and .state=="COMPLETED")] | length' <<<"$ASGS_A")" -ge 1 ]]
[[ -z "$(git -C "$DEMO_REPO" status --porcelain)" ]]

DIFF_OUT="$("$HAISE_BIN" task diff --api "$API_URL" --data-dir "$CP_DATA" "$T_DIAMOND_ID")"
grep -q "JoinVal" <<<"$DIFF_OUT"
ART_HASH="$("$HAISE_BIN" task evidence --api "$API_URL" --data-dir "$CP_DATA" "$T_DIAMOND_ID" | jq -r 'map(select(.step=="verify" and .artifact_hash != "")) | last | .artifact_hash')"
[[ -n "$ART_HASH" && "$ART_HASH" != "null" ]]

if "$HAISE_BIN" task approve --api "$API_URL" --data-dir "$CP_DATA" "$T_DIAMOND_ID" --expected-commit "deadbeef000000" --reason "wrong commit" >/dev/null 2>&1; then
  echo "ERROR: mismatched bound commit approval unexpectedly succeeded"
  exit 1
fi
APP_OUT="$("$HAISE_BIN" task approve --api "$API_URL" --data-dir "$CP_DATA" "$T_DIAMOND_ID" --expected-commit "$BASE_SHA" --expected-artifact-hash "$ART_HASH" --reason "P4A E2E bound approval")"
[[ "$(jq -r '.state' <<<"$APP_OUT")" == "COMPLETED" ]]
echo "Scenario A passed (Diamond DAG executed across both runners, clean repo preserved, bound approval succeeded)."

echo "=== 6. Scenario B: Control-plane restart mid-flight + runner auto-reconnect ==="
RESTART_SPEC="$(cat <<JSON
{
  "summary": "Mid-flight CP restart recovery",
  "sublead_scripts": {
    "sublead_a:0": {
      "version": "haise.p2.v1",
      "summary": "Restart survival plan",
      "claims": [{"claim_id":"cA1","category":"architecture","target":"go.mod","statement":"Verified go.mod","material":true,"references":[{"commit_sha":"$BASE_SHA","file_path":"go.mod","sha256":"$GOMOD_SHA"}]}],
      "proposed_plan": {
        "plan_id": "plan-p4a-restart",
        "objectives": ["Survive CP restart"],
        "explicit_requirements": ["go test -v ./... passes"],
        "non_goals": ["Modify go.mod"],
        "tasks": [{"id": "rst1", "title": "Restart survival", "owned_files": ["pkg/rst.go", "pkg/rst_test.go"], "acceptance_tests": ["TestRst"]}],
        "regression_requirements": ["baseline passes"],
        "risk_classification": "low",
        "unresolved_assumptions": []
      },
      "agree_with_peer": true
    },
    "sublead_b:0": {
      "version": "haise.p2.v1",
      "summary": "Restart survival plan",
      "claims": [{"claim_id":"cA1","category":"architecture","target":"go.mod","statement":"Verified go.mod","material":true,"references":[{"commit_sha":"$BASE_SHA","file_path":"go.mod","sha256":"$GOMOD_SHA"}]}],
      "proposed_plan": {
        "plan_id": "plan-p4a-restart",
        "objectives": ["Survive CP restart"],
        "explicit_requirements": ["go test -v ./... passes"],
        "non_goals": ["Modify go.mod"],
        "tasks": [{"id": "rst1", "title": "Restart survival", "owned_files": ["pkg/rst.go", "pkg/rst_test.go"], "acceptance_tests": ["TestRst"]}],
        "regression_requirements": ["baseline passes"],
        "risk_classification": "low",
        "unresolved_assumptions": []
      },
      "agree_with_peer": true
    }
  },
  "child_specs": {
    "rst1": {"delay_ms": 2200, "files": [{"path": "pkg/rst.go", "content": "package pkg\n\nfunc RstVal() int { return 7 }\n"}, {"path": "pkg/rst_test.go", "content": "package pkg\n\nimport \"testing\"\n\nfunc TestRst(t *testing.T) {\n\tif RstVal() != 7 { t.Fatal(\"fail\") }\n}\n"}]}
  }
}
JSON
)"

T_RST_JSON="$("$HAISE_BIN" task submit --api "$API_URL" --data-dir "$CP_DATA" --project "$PROJ_ID" --title "CP Restart Mid-Flight" --complexity complex --provider mock --sublead-a-provider mock --sublead-b-provider mock --spec "$RESTART_SPEC")"
T_RST_ID="$(jq -r '.id' <<<"$T_RST_JSON")"

for _ in $(seq 1 150); do
  ASGN_CNT="$(curl -sf --cacert "$CA_CERT" -H "Authorization: Bearer $OP_TOKEN" "$API_URL/api/v1/cluster/assignments" | jq --arg tid "$T_RST_ID" '[.[] | select(.parent_task_id==$tid)] | length')"
  (( ASGN_CNT >= 1 )) && break
  sleep 0.05
done

kill -TERM "$CP_PID"
wait "$CP_PID"
CP_PID=""

"$HAISE_BIN" serve \
  --listen "127.0.0.1:${PORT}" \
  --data-dir "$CP_DATA" \
  --workers 4 \
  --local-workers 0 \
  --heartbeat-timeout 5s \
  --lease-ttl 6s \
  --tls-cert "$SRV_CERT" \
  --tls-key "$SRV_KEY" >"$CP_DATA/cp2.log" 2>&1 &
CP_PID=$!
for _ in $(seq 1 60); do
  if curl -sf --cacert "$CA_CERT" -H "Authorization: Bearer $OP_TOKEN" "$API_URL/api/v1/health" >/dev/null; then
    break
  fi
  sleep 0.1
done

wait_task_state "$T_RST_ID" "COMPLETED"
wait_workers_online 2
echo "Scenario B passed (CP restarted mid-flight; runners reconnected cleanly without re-enrollment)."

echo "=== 7. Scenario C: SIGKILL runner failover + stale late result rejection ==="
KILL_SPEC="$(cat <<JSON
{
  "summary": "SIGKILL runner failover",
  "sublead_scripts": {
    "sublead_a:0": {
      "version": "haise.p2.v1",
      "summary": "Failover plan",
      "claims": [{"claim_id":"cA1","category":"architecture","target":"go.mod","statement":"Verified go.mod","material":true,"references":[{"commit_sha":"$BASE_SHA","file_path":"go.mod","sha256":"$GOMOD_SHA"}]}],
      "proposed_plan": {
        "plan_id": "plan-p4a-kill",
        "objectives": ["Failover on SIGKILL"],
        "explicit_requirements": ["go test -v ./... passes"],
        "non_goals": ["Modify go.mod"],
        "tasks": [{"id": "k1", "title": "Kill target", "owned_files": ["pkg/k1.go", "pkg/k1_test.go"], "acceptance_tests": ["TestK1"]}],
        "regression_requirements": ["baseline passes"],
        "risk_classification": "low",
        "unresolved_assumptions": []
      },
      "agree_with_peer": true
    },
    "sublead_b:0": {
      "version": "haise.p2.v1",
      "summary": "Failover plan",
      "claims": [{"claim_id":"cA1","category":"architecture","target":"go.mod","statement":"Verified go.mod","material":true,"references":[{"commit_sha":"$BASE_SHA","file_path":"go.mod","sha256":"$GOMOD_SHA"}]}],
      "proposed_plan": {
        "plan_id": "plan-p4a-kill",
        "objectives": ["Failover on SIGKILL"],
        "explicit_requirements": ["go test -v ./... passes"],
        "non_goals": ["Modify go.mod"],
        "tasks": [{"id": "k1", "title": "Kill target", "owned_files": ["pkg/k1.go", "pkg/k1_test.go"], "acceptance_tests": ["TestK1"]}],
        "regression_requirements": ["baseline passes"],
        "risk_classification": "low",
        "unresolved_assumptions": []
      },
      "agree_with_peer": true
    }
  },
  "p3_child_configs": {"k1": {"max_retries": 2}},
  "child_specs": {
    "k1": {"delay_ms": 2200, "files": [{"path": "pkg/k1.go", "content": "package pkg\n\nfunc K1OK() bool { return true }\n"}, {"path": "pkg/k1_test.go", "content": "package pkg\n\nimport \"testing\"\n\nfunc TestK1(t *testing.T) {\n\tif !K1OK() { t.Fatal(\"fail\") }\n}\n"}]}
  }
}
JSON
)"

T_KILL_JSON="$("$HAISE_BIN" task submit --api "$API_URL" --data-dir "$CP_DATA" --project "$PROJ_ID" --title "SIGKILL Failover" --complexity complex --provider mock --sublead-a-provider mock --sublead-b-provider mock --spec "$KILL_SPEC")"
T_KILL_ID="$(jq -r '.id' <<<"$T_KILL_JSON")"

ASGN1_JSON=""
for _ in $(seq 1 200); do
  ASGN1_JSON="$(curl -sf --cacert "$CA_CERT" -H "Authorization: Bearer $OP_TOKEN" "$API_URL/api/v1/cluster/assignments" | jq -c --arg tid "$T_KILL_ID" '[.[] | select(.parent_task_id==$tid and .attempt_number==1)] | .[0] // empty')"
  [[ -n "$ASGN1_JSON" ]] && break
  sleep 0.04
done
[[ -n "$ASGN1_JSON" ]]
ASGN1_ID="$(jq -r '.id' <<<"$ASGN1_JSON")"
KILLED_NID="$(jq -r '.node_id' <<<"$ASGN1_JSON")"
ASGN1_LTOK="$(jq -r '.lease_token' <<<"$ASGN1_JSON")"
ASGN1_PHASH="$(jq -r '.plan_hash' <<<"$ASGN1_JSON")"
ASGN1_BASE="$(jq -r '.baseline_commit' <<<"$ASGN1_JSON")"
ASGN1_DEPHASH="$(jq -r '.dependency_candidate_hash' <<<"$ASGN1_JSON")"

KILLED_TOK="$RA_TOK"
if [[ "$KILLED_NID" == "$RB_ID" ]]; then
  KILLED_TOK="$RB_TOK"
  kill -9 "$RB_PID"
  wait "$RB_PID" 2>/dev/null || true
  RB_PID=""
else
  kill -9 "$RA_PID"
  wait "$RA_PID" 2>/dev/null || true
  RA_PID=""
fi

wait_task_state "$T_KILL_ID" "COMPLETED"

STALE_HTTP="$(curl -s -o /dev/null -w '%{http_code}' --cacert "$CA_CERT" \
  -X POST \
  -H "Authorization: Bearer $KILLED_TOK" \
  -H "X-HAISE-Node-ID: $KILLED_NID" \
  -H "X-HAISE-Protocol-Version: haise.node.v1" \
  -H "Content-Type: application/json" \
  -d "{\"protocol_version\":\"haise.node.v1\",\"node_id\":\"$KILLED_NID\",\"lease_token\":$ASGN1_LTOK,\"attempt_number\":1,\"plan_hash\":\"$ASGN1_PHASH\",\"baseline_commit\":\"$ASGN1_BASE\",\"dependency_candidate_hash\":\"$ASGN1_DEPHASH\",\"status\":\"SUCCEEDED\"}" \
  "$API_URL/api/v1/node/v1/assignments/$ASGN1_ID/result")"
echo "Stale attempt 1 submission HTTP status after failover: $STALE_HTTP"
[[ "$STALE_HTTP" != "200" && "$STALE_HTTP" != "201" ]]
echo "Scenario C passed (SIGKILL failover completed on survivor; stale late result rejected HTTP $STALE_HTTP)."

echo "=== 8. Scenario D: Drain -> single-runner fallback -> Resume + SSE replay + metrics ==="
if [[ -z "$RA_PID" ]]; then
  "$HAISE_BIN" node run --data-dir "$RA_DATA" --credentials "$RA_DATA/credentials.json" --workers 2 --heartbeat-interval 400ms --poll-interval 40ms >"$RA_DATA/runner_rejoin.log" 2>&1 &
  RA_PID=$!
fi
if [[ -z "$RB_PID" ]]; then
  "$HAISE_BIN" node run --data-dir "$RB_DATA" --credentials "$RB_DATA/credentials.json" --workers 2 --heartbeat-interval 400ms --poll-interval 40ms >"$RB_DATA/runner_rejoin.log" 2>&1 &
  RB_PID=$!
fi
wait_workers_online 2

"$HAISE_BIN" node drain --api "$API_URL" --data-dir "$CP_DATA" --ca-cert "$CA_CERT" "$RA_ID" --reason "e2e drain" >/dev/null

DRAIN_SPEC="$(cat <<JSON
{
  "summary": "Single runner fallback while runner-a drained",
  "sublead_scripts": {
    "sublead_a:0": {
      "version": "haise.p2.v1",
      "summary": "Drain fallback plan",
      "claims": [{"claim_id":"cA1","category":"architecture","target":"go.mod","statement":"Verified go.mod","material":true,"references":[{"commit_sha":"$BASE_SHA","file_path":"go.mod","sha256":"$GOMOD_SHA"}]}],
      "proposed_plan": {
        "plan_id": "plan-p4a-drain",
        "objectives": ["Execute on survivor while runner-a drained"],
        "explicit_requirements": ["go test -v ./... passes"],
        "non_goals": ["Modify go.mod"],
        "tasks": [{"id": "dr1", "title": "Survivor execution", "owned_files": ["pkg/dr.go", "pkg/dr_test.go"], "acceptance_tests": ["TestDr"]}],
        "regression_requirements": ["baseline passes"],
        "risk_classification": "low",
        "unresolved_assumptions": []
      },
      "agree_with_peer": true
    },
    "sublead_b:0": {
      "version": "haise.p2.v1",
      "summary": "Drain fallback plan",
      "claims": [{"claim_id":"cA1","category":"architecture","target":"go.mod","statement":"Verified go.mod","material":true,"references":[{"commit_sha":"$BASE_SHA","file_path":"go.mod","sha256":"$GOMOD_SHA"}]}],
      "proposed_plan": {
        "plan_id": "plan-p4a-drain",
        "objectives": ["Execute on survivor while runner-a drained"],
        "explicit_requirements": ["go test -v ./... passes"],
        "non_goals": ["Modify go.mod"],
        "tasks": [{"id": "dr1", "title": "Survivor execution", "owned_files": ["pkg/dr.go", "pkg/dr_test.go"], "acceptance_tests": ["TestDr"]}],
        "regression_requirements": ["baseline passes"],
        "risk_classification": "low",
        "unresolved_assumptions": []
      },
      "agree_with_peer": true
    }
  },
  "child_specs": {
    "dr1": {"files": [{"path": "pkg/dr.go", "content": "package pkg\n\nfunc DrVal() int { return 8 }\n"}, {"path": "pkg/dr_test.go", "content": "package pkg\n\nimport \"testing\"\n\nfunc TestDr(t *testing.T) {\n\tif DrVal() != 8 { t.Fatal(\"fail\") }\n}\n"}]}
  }
}
JSON
)"

T_DR_JSON="$("$HAISE_BIN" task submit --api "$API_URL" --data-dir "$CP_DATA" --project "$PROJ_ID" --title "Drain Single Runner Fallback" --complexity complex --provider mock --sublead-a-provider mock --sublead-b-provider mock --spec "$DRAIN_SPEC")"
T_DR_ID="$(jq -r '.id' <<<"$T_DR_JSON")"
wait_task_state "$T_DR_ID" "COMPLETED"

DR_NODES="$(curl -sf --cacert "$CA_CERT" -H "Authorization: Bearer $OP_TOKEN" "$API_URL/api/v1/cluster/assignments" | jq -r --arg tid "$T_DR_ID" '[.[] | select(.parent_task_id==$tid) | .node_id] | unique | join(",")')"
echo "Drain task executed on node(s): $DR_NODES"
[[ "$DR_NODES" == "$RB_ID" ]]

"$HAISE_BIN" node resume --api "$API_URL" --data-dir "$CP_DATA" --ca-cert "$CA_CERT" "$RA_ID" --reason "e2e resume" >/dev/null
wait_workers_online 2

SSE_OUT="$(curl -sN --max-time 2 --cacert "$CA_CERT" -H "Authorization: Bearer $OP_TOKEN" -H "Last-Event-ID: 1" "$API_URL/api/v1/events" || true)"
grep -q "^id: 2" <<<"$SSE_OUT"
! grep -q "^id: 1$" <<<"$SSE_OUT"

SNAP_JSON="$("$HAISE_BIN" node list --api "$API_URL" --data-dir "$CP_DATA" --ca-cert "$CA_CERT")"
echo "Final P4 metrics: $(jq -c '.metrics' <<<"$SNAP_JSON")"
(( $(jq -r '.metrics.assignments_created' <<<"$SNAP_JSON") >= 7 ))
(( $(jq -r '.metrics.assignments_reassigned' <<<"$SNAP_JSON") >= 1 ))

echo "=== P4A E2E VERIFICATION PASSED ==="
