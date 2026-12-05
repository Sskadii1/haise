#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TMP_BASE="$(mktemp -d)"
HAISE_BIN="$TMP_BASE/haise"
DEMO_DATA="$TMP_BASE/data"
DEMO_REPO="$TMP_BASE/repo"
TOKEN="p3-e2e-secret-token"
SERVER_LOG="$TMP_BASE/server.log"
SERVER_PID=""
PORT=$((18500 + RANDOM % 1000))
API_URL="http://127.0.0.1:$PORT"

cleanup() {
  if [[ -n "$SERVER_PID" ]] && kill -0 "$SERVER_PID" 2>/dev/null; then
    kill "$SERVER_PID" 2>/dev/null || true
    wait "$SERVER_PID" 2>/dev/null || true
  fi
  rm -rf "$TMP_BASE"
}
trap cleanup EXIT

read_vm_rss_kb() {
  local pid="$1"
  local v
  v="$(awk '/^VmRSS:/ {print $2}' "/proc/$pid/status" 2>/dev/null || true)"
  echo "${v:-0}"
}

read_tree_rss_kb() {
  local pid="$1"
  local total
  total="$(read_vm_rss_kb "$pid")"
  local kids
  kids="$({ ps -o rss= --ppid "$pid" 2>/dev/null || true; } | awk '{s+=$1} END {print s+0}')"
  echo $((total + kids))
}

echo "=== [1/8] Building temporary HAISE binary ($HAISE_BIN) ==="
go build -o "$HAISE_BIN" "$ROOT_DIR/cmd/haise"

echo "=== [2/8] Running haise doctor --json (cgroup, pool capacity, linux-ns) ==="
DOCTOR_JSON="$("$HAISE_BIN" doctor --data-dir "$DEMO_DATA" --json)"
echo "$DOCTOR_JSON" | jq -e '.sandboxes[] | select(.kind == "linux-ns" and .available == true and .aggregate_limits_enforced == false)' >/dev/null
echo "$DOCTOR_JSON" | jq -e '.pool_capacity.effective_cpu_cap >= 1 and .pool_capacity.effective_io_cap >= 1' >/dev/null
echo "Doctor verified: linux-ns=READY (per-process limit scope), pool_capacity=$(echo "$DOCTOR_JSON" | jq -c '.pool_capacity')"

echo "=== [3/8] Creating Go demo repo for 4-child P3 Diamond DAG ==="
mkdir -p "$DEMO_REPO"
git -C "$DEMO_REPO" init -b main >/dev/null
git -C "$DEMO_REPO" config user.name "HAISE P3"
git -C "$DEMO_REPO" config user.email "haise-p3@example.com"

cat >"$DEMO_REPO/go.mod" <<'EOF'
module example.com/p3e2e

go 1.24
EOF

cat >"$DEMO_REPO/base.go" <<'EOF'
package p3e2e
EOF

git -C "$DEMO_REPO" add go.mod base.go
git -C "$DEMO_REPO" commit -m "initial baseline" >/dev/null
BASELINE_SHA="$(git -C "$DEMO_REPO" rev-parse HEAD)"
GOMOD_SHA="$(sha256sum "$DEMO_REPO/go.mod" | awk '{print $1}')"
echo "Baseline SHA: $BASELINE_SHA"

echo "=== [4/8] Starting haise serve --workers 4 ==="
"$HAISE_BIN" serve \
  --listen "127.0.0.1:$PORT" \
  --data-dir "$DEMO_DATA" \
  --workers 4 \
  --auth-token "$TOKEN" \
  >"$SERVER_LOG" 2>&1 &
SERVER_PID=$!

for _ in $(seq 1 40); do
  if curl -sf -H "Authorization: Bearer $TOKEN" "$API_URL/api/v1/health" >/dev/null 2>&1; then
    break
  fi
  sleep 0.15
done
curl -sf -H "Authorization: Bearer $TOKEN" "$API_URL/api/v1/health" >/dev/null
IDLE_RSS_KB="$(read_vm_rss_kb "$SERVER_PID")"
echo "Idle Server VmRSS: ${IDLE_RSS_KB} KiB"

# Verify unauthenticated rejection & CLI `haise pool`
UNAUTH_CODE="$(curl -s -o /dev/null -w "%{http_code}" "$API_URL/api/v1/pool")"
[[ "$UNAUTH_CODE" == "401" ]]
POOL_JSON="$("$HAISE_BIN" pool --api "$API_URL" --token "$TOKEN")"
echo "$POOL_JSON" | jq -e '.requested_concurrency == 4 and (.slots | length) == 4' >/dev/null
echo "haise pool CLI & API verified (requested=4, slots=4, eff_cap=$(echo "$POOL_JSON" | jq '.effective_max_admitted'))"

echo "=== [5/8] Registering project and submitting 4-child P3 Diamond DAG (T1 -> T2,T3 -> T4) ==="
PROJ_JSON="$("$HAISE_BIN" project add \
  --api "$API_URL" --token "$TOKEN" \
  --name "p3-e2e-demo" \
  --repo "$DEMO_REPO" \
  --branch "main" \
  --verify-cmd "go test -v ./..." \
  --require-approval)"
PROJ_ID="$(echo "$PROJ_JSON" | jq -r '.id')"

SUB_SCRIPT_A="$(jq -nc --arg sha "$GOMOD_SHA" '{
  version: "haise.p2.v1",
  task_id: "__TASK_ID__",
  round: 1,
  agent_role: "__ROLE__",
  provider_id: "__PROVIDER__",
  baseline_commit: "__BASELINE__",
  summary: "Construct 4-child diamond DAG",
  agree_with_peer: true,
  claims: [{
    claim_id: "c-a1",
    author_role: "__ROLE__",
    category: "architecture",
    target: "go.mod",
    statement: "go.mod defines module example.com/p3e2e for isolated Go verification",
    material: true,
    references: [{
      commit_sha: "__BASELINE__",
      file_path: "go.mod",
      start_line: 1,
      end_line: 3,
      file_sha256: $sha
    }]
  }],
  proposed_plan: {
    plan_id: "plan-p3-diamond",
    objectives: ["Implement diamond DAG modules and verify combined Go tests"],
    explicit_requirements: ["All children run in isolated workspaces"],
    non_goals: ["Modify user main branch directly"],
    tasks: [
      {id: "T1", title: "Base package function", module: "base", owned_files: ["base.go"], acceptance_tests: ["BaseTag compiles"]},
      {id: "T2", title: "Alpha component", module: "alpha", owned_files: ["alpha.go"], depends_on: ["T1"], acceptance_tests: ["Alpha works"]},
      {id: "T3", title: "Beta component", module: "beta", owned_files: ["beta.go"], depends_on: ["T1"], acceptance_tests: ["Beta works"]},
      {id: "T4", title: "Combined integration tests", module: "tests", owned_files: ["app_test.go"], depends_on: ["T2", "T3"], acceptance_tests: ["go test passes"], verification_cmd: "go test -v ./..."}
    ],
    regression_requirements: ["go test -v ./... passes"],
    risk_classification: "low",
    unresolved_assumptions: []
  }
}')"

SUB_SCRIPT_B="$(echo "$SUB_SCRIPT_A" | jq -c '.claims[0].claim_id = "c-b1"')"

SPEC_PAYLOAD="$(jq -nc --argjson sa "$SUB_SCRIPT_A" --argjson sb "$SUB_SCRIPT_B" '{
  summary: "4-child P3 Diamond DAG with linux-ns Go tests",
  sublead_scripts: {
    sublead_a: $sa,
    sublead_b: $sb
  },
  p3_default_resources: {
    workload_class: "cpu",
    memory_mb: 256
  },
  child_specs: {
    T1: {
      delay_ms: 80,
      files: [{
        path: "base.go",
        content: "package p3e2e\n\nfunc BaseTag() string { return \"haise-p3\" }\n"
      }]
    },
    T2: {
      delay_ms: 150,
      require_files_present: ["base.go"],
      require_content_contains: {"base.go": "BaseTag"},
      files: [{
        path: "alpha.go",
        content: "package p3e2e\n\nfunc Alpha() string { return BaseTag() + \":alpha\" }\n"
      }]
    },
    T3: {
      delay_ms: 150,
      require_files_present: ["base.go"],
      require_content_contains: {"base.go": "BaseTag"},
      files: [{
        path: "beta.go",
        content: "package p3e2e\n\nfunc Beta() string { return BaseTag() + \":beta\" }\n"
      }]
    },
    T4: {
      require_files_present: ["base.go", "alpha.go", "beta.go"],
      files: [{
        path: "app_test.go",
        content: "package p3e2e\n\nimport \"testing\"\n\nfunc TestCombinedDAG(t *testing.T) {\n\tif Alpha() != \"haise-p3:alpha\" || Beta() != \"haise-p3:beta\" {\n\t\tt.Fatalf(\"unexpected outputs %s %s\", Alpha(), Beta())\n\t}\n}\n"
      }]
    }
  }
}')"

REQ_BODY="$(jq -nc --arg pid "$PROJ_ID" --arg spec "$SPEC_PAYLOAD" '{
  project_id: $pid,
  title: "P3 Diamond DAG E2E",
  description: "Verify parallel P3 execution, transitive dependency merge, serialized linux-ns integration, and bound approval",
  complexity: "complex",
  provider_id: "mock",
  sublead_a_provider_id: "mock",
  sublead_b_provider_id: "mock",
  verify_command: "go test -v ./...",
  require_approval: true,
  spec_payload: $spec
}')"

TASK_RESP="$(curl -sf -X POST \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d "$REQ_BODY" \
  "$API_URL/api/v1/tasks")"
TASK_ID="$(echo "$TASK_RESP" | jq -r '.id')"
echo "Submitted task: $TASK_ID"

echo "=== [6/8] Waiting for DAG execution, integration, and final linux-ns verification ==="
ACTIVE_PEAK_KB=0
TREE_PEAK_KB=0
CUR_STATE=""
for _ in $(seq 1 160); do
  RSS_NOW="$(read_vm_rss_kb "$SERVER_PID")"
  TREE_NOW="$(read_tree_rss_kb "$SERVER_PID")"
  (( RSS_NOW > ACTIVE_PEAK_KB )) && ACTIVE_PEAK_KB=$RSS_NOW
  (( TREE_NOW > TREE_PEAK_KB )) && TREE_PEAK_KB=$TREE_NOW

  DETAIL_JSON="$(curl -sf -H "Authorization: Bearer $TOKEN" "$API_URL/api/v1/tasks/$TASK_ID")"
  CUR_STATE="$(echo "$DETAIL_JSON" | jq -r '.task.state')"
  if [[ "$CUR_STATE" == "AWAITING_APPROVAL" || "$CUR_STATE" == "FAILED" || "$CUR_STATE" == "ESCALATED" ]]; then
    break
  fi
  sleep 0.25
done
[[ "$CUR_STATE" == "AWAITING_APPROVAL" ]] || {
  echo "Unexpected terminal state $CUR_STATE:"
  curl -sf -H "Authorization: Bearer $TOKEN" "$API_URL/api/v1/tasks/$TASK_ID" | jq .
  exit 1
}

echo "=== [7/8] Inspecting haise task graph & integration endpoints ==="
GRAPH_JSON="$("$HAISE_BIN" task graph "$TASK_ID" --api "$API_URL" --token "$TOKEN")"
echo "$GRAPH_JSON" | jq -e '(.children | length) == 4' >/dev/null
echo "$GRAPH_JSON" | jq -e '[.children[] | select(.state == "COMPLETED")] | length == 4' >/dev/null
echo "$GRAPH_JSON" | jq -e '(.integration | length) == 4 and ([.integration[] | select(.state == "ACCEPTED")] | length == 4)' >/dev/null
echo "$GRAPH_JSON" | jq -e '.telemetry.sandbox_backend == "linux-ns" and .telemetry.peak_concurrent_workers >= 2' >/dev/null
echo "Task graph summary: $(echo "$GRAPH_JSON" | jq -c '{children: (.children | length), completed: .telemetry.completed_children, peak_workers: .telemetry.peak_concurrent_workers, eff_cap: .telemetry.effective_concurrency, backend: .telemetry.sandbox_backend}')"

# Ensure user repo main untouched
POST_HEAD="$(git -C "$DEMO_REPO" rev-parse HEAD)"
[[ "$POST_HEAD" == "$BASELINE_SHA" ]]
[[ -z "$(git -C "$DEMO_REPO" status --porcelain)" ]]

echo "=== [8/8] Performing bound approval -> COMPLETED ==="
EV_JSON="$(curl -sf -H "Authorization: Bearer $TOKEN" "$API_URL/api/v1/tasks/$TASK_ID/evidence")"
ART_HASH="$(echo "$EV_JSON" | jq -r '.[-1].artifact_hash')"
BACKEND_USED="$(echo "$EV_JSON" | jq -r '.[-1].execution_backend')"
[[ "$BACKEND_USED" == "linux-ns" ]]

APPROVE_OUT="$("$HAISE_BIN" task approve "$TASK_ID" --api "$API_URL" --token "$TOKEN" --expected-commit "$BASELINE_SHA" --expected-artifact-hash "$ART_HASH" --reason "p3 e2e bound signoff")"
FINAL_STATE="$(echo "$APPROVE_OUT" | jq -r '.state')"
[[ "$FINAL_STATE" == "COMPLETED" ]]

echo "P3 E2E VERIFICATION PASSED (Idle VmRSS=${IDLE_RSS_KB} KiB, Active Peak VmRSS=${ACTIVE_PEAK_KB} KiB, Peak TreeRSS=${TREE_PEAK_KB} KiB, Backend=${BACKEND_USED}, Task=${TASK_ID} -> COMPLETED)"
