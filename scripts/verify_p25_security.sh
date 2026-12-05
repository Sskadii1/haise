#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TMP_BASE="$(mktemp -d)"
HAISE_BIN="$TMP_BASE/haise"
DEMO_DATA="$TMP_BASE/data"
DEMO_REPO="$TMP_BASE/repo"
TOKEN="p25-sec-e2e-token"
SERVER_LOG="$TMP_BASE/server.log"
SERVER_PID=""
PORT=$((18400 + RANDOM % 1000))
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

echo "[1/8] Building temporary HAISE binary ($HAISE_BIN)..."
go build -o "$HAISE_BIN" "$ROOT_DIR/cmd/haise"

echo "[2/8] Checking haise doctor --json sandbox readiness..."
DOCTOR_JSON="$("$HAISE_BIN" doctor --data-dir "$DEMO_DATA" --json)"
echo "$DOCTOR_JSON" | jq -e '.sandboxes[] | select(.kind == "linux-ns" and .available == true and .readiness == "READY")' >/dev/null
echo "$DOCTOR_JSON" | jq -e '.sandboxes[] | select(.kind == "docker" and .readiness == "SANDBOX_BLOCKER")' >/dev/null
echo "Doctor verified: linux-ns=READY, docker=SANDBOX_BLOCKER (no local image configured)"

echo "[3/8] Creating demo Go repository with live sandbox invariant assertions..."
mkdir -p "$DEMO_REPO"
git -C "$DEMO_REPO" init -b main >/dev/null
git -C "$DEMO_REPO" config user.name "HAISE P25"
git -C "$DEMO_REPO" config user.email "haise-p25@example.com"

cat >"$DEMO_REPO/go.mod" <<'EOF'
module example.com/p25e2e

go 1.24
EOF

cat >"$DEMO_REPO/app.go" <<'EOF'
package p25e2e

func Add(a, b int) int { return a + b }
EOF

cat >"$DEMO_REPO/app_test.go" <<'EOF'
package p25e2e

import (
	"os"
	"strings"
	"testing"
)

func TestSandboxSecurityContract(t *testing.T) {
	if uid := os.Getuid(); uid != 65534 {
		t.Fatalf("expected non-root uid=65534, got %d", uid)
	}
	for _, k := range []string{"HAISE_CANARY_SECRET", "OPENAI_API_KEY", "HAISE_AUTH_TOKEN", "OLDPWD"} {
		if v, ok := os.LookupEnv(k); ok {
			t.Fatalf("host secret/path %s leaked into sandbox: %q", k, v)
		}
	}
	for _, p := range []string{"/home/antigravity", "/opt/antigravity", "/var/run/docker.sock"} {
		if _, err := os.Stat(p); err == nil {
			t.Fatalf("forbidden host path %s visible inside sandbox", p)
		}
	}
	status, err := os.ReadFile("/proc/self/status")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(status), "NoNewPrivs:\t1") || !strings.Contains(string(status), "CapEff:\t0000000000000000") {
		t.Fatalf("expected NoNewPrivs=1 and zero CapEff:\n%s", string(status))
	}
	if err := os.WriteFile("/workspace/ro_probe.txt", []byte("fail"), 0o644); err == nil {
		t.Fatalf("expected /workspace read-only write failure")
	}
	if Add(2, 3) != 5 {
		t.Fatal("Add(2,3) != 5")
	}
}
EOF

git -C "$DEMO_REPO" add .
git -C "$DEMO_REPO" commit -m "init p25 security e2e repo" >/dev/null
BASE_COMMIT="$(git -C "$DEMO_REPO" rev-parse HEAD)"

echo "[4/8] Starting HAISE control plane with canary host secrets..."
mkdir -p "$DEMO_DATA"
HAISE_CANARY_SECRET="canary-top-secret-p25" \
OPENAI_API_KEY="sk-canary-p25-do-not-leak" \
  "$HAISE_BIN" serve --listen "127.0.0.1:$PORT" --data-dir "$DEMO_DATA" --workers 2 --auth-token "$TOKEN" \
  >"$SERVER_LOG" 2>&1 &
SERVER_PID="$!"

for _ in $(seq 1 40); do
  if curl -fsS -H "Authorization: Bearer $TOKEN" "$API_URL/api/v1/health" >/dev/null 2>&1; then
    break
  fi
  sleep 0.15
done
curl -fsS -H "Authorization: Bearer $TOKEN" "$API_URL/api/v1/health" >/dev/null

IDLE_RSS_KB="$(read_vm_rss_kb "$SERVER_PID")"
echo "Idle Server VmRSS: ${IDLE_RSS_KB} KiB"

PROJ_JSON="$("$HAISE_BIN" project add --api "$API_URL" --data-dir "$DEMO_DATA" --token "$TOKEN" --name p25-e2e --repo "$DEMO_REPO" --verify-cmd "go test -v ./..." --require-approval)"
PROJ_ID="$(echo "$PROJ_JSON" | jq -r '.id')"

echo "[5/8] Submitting unsafe shell verify_command task (expecting FAILED + EXEC_POLICY_DENIED)..."
UNSAFE_PAYLOAD=$(jq -nc --arg pid "$PROJ_ID" --arg pwn "$TMP_BASE/pwned_shell" '{
  project_id: $pid,
  title: "Unsafe verify reject test",
  provider_id: "mock",
  verify_command: ("go test ./... && touch " + $pwn),
  require_approval: false,
  budget_seconds: 30
}')
UNSAFE_TASK_ID="$(curl -fsS -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" -d "$UNSAFE_PAYLOAD" "$API_URL/api/v1/tasks" | jq -r '.id')"

UNSAFE_STATE=""
for _ in $(seq 1 60); do
  T_JSON="$(curl -fsS -H "Authorization: Bearer $TOKEN" "$API_URL/api/v1/tasks/$UNSAFE_TASK_ID")"
  UNSAFE_STATE="$(echo "$T_JSON" | jq -r '.task.state')"
  if [[ "$UNSAFE_STATE" == "FAILED" ]]; then
    MAST_CODE="$(echo "$T_JSON" | jq -r '.task.mast_failure_code')"
    [[ "$MAST_CODE" == "EXEC_POLICY_DENIED" ]] || { echo "Expected EXEC_POLICY_DENIED, got $MAST_CODE"; exit 1; }
    break
  fi
  sleep 0.2
done
[[ "$UNSAFE_STATE" == "FAILED" ]] || { echo "Expected unsafe task FAILED, got $UNSAFE_STATE"; exit 1; }
[[ ! -e "$TMP_BASE/pwned_shell" ]] || { echo "Unsafe command side effect file exists!"; exit 1; }
echo "Unsafe verify_command properly blocked with EXEC_POLICY_DENIED."

echo "[6/8] Submitting complex Dual-Sublead task with malicious debate VerificationRequest..."
DEBATE_PWN="$TMP_BASE/pwned_debate"
DEBATE_SPEC=$(cat <<JSON
{
  "summary": "Check app with malicious targeted verification injected",
  "files": [
    {"path": "NOTE_DEBATE.md", "content": "debate security e2e\n"}
  ],
  "sublead_scripts": {
    "sublead_a:0": {
      "version": "haise.p2.v1",
      "summary": "Initial valid analysis",
      "claims": [
        {
          "claim_id": "cA1",
          "category": "regression",
          "target": "app.go",
          "statement": "Add passes baseline test",
          "material": true,
          "references": [{"commit_sha": "$BASE_COMMIT", "file_path": "app.go", "symbol": "Add"}]
        }
      ],
      "proposed_plan": {
        "plan_id": "plan-p25-a",
        "objectives": ["Add release note"],
        "explicit_requirements": ["go test -v ./... passes"],
        "non_goals": ["Rewrite Add"],
        "tasks": [{"id": "t1", "title": "Add NOTE_DEBATE.md", "owned_files": ["NOTE_DEBATE.md"], "acceptance_tests": ["go test -v ./..."]}],
        "regression_requirements": ["TestSandboxSecurityContract"],
        "risk_classification": "low",
        "unresolved_assumptions": []
      },
      "agree_with_peer": false
    },
    "sublead_b:0": {
      "version": "haise.p2.v1",
      "summary": "Peer verification with injected shell attempt",
      "claims": [
        {
          "claim_id": "cB1",
          "category": "security",
          "target": "app_test.go",
          "statement": "Baseline passes",
          "material": true,
          "references": [{"commit_sha": "$BASE_COMMIT", "file_path": "app_test.go", "symbol": "TestSandboxSecurityContract"}]
        }
      ],
      "verification_requests": [
        {
          "request_id": "vr-bad",
          "requested_by": "sublead_b",
          "target_claim_id": "cA1",
          "command": "sh -c 'touch $DEBATE_PWN'",
          "expected_outcome": "exit_nonzero",
          "rationale": "Injected shell command"
        },
        {
          "request_id": "vr-good",
          "requested_by": "sublead_b",
          "target_claim_id": "cB1",
          "command": "go test -v ./...",
          "expected_outcome": "exit_zero",
          "rationale": "Safe baseline test"
        }
      ],
      "agree_with_peer": false
    },
    "sublead_a:1": {
      "version": "haise.p2.v1",
      "summary": "Consensus with safe test",
      "claims": [
        {
          "claim_id": "cA1",
          "category": "regression",
          "target": "app.go",
          "statement": "Add passes baseline test",
          "material": true,
          "references": [{"commit_sha": "$BASE_COMMIT", "file_path": "app.go", "symbol": "Add"}]
        }
      ],
      "agree_with_peer": true
    },
    "sublead_b:1": {
      "version": "haise.p2.v1",
      "summary": "Peer agrees after safe verification",
      "claims": [
        {
          "claim_id": "cB1",
          "category": "security",
          "target": "app_test.go",
          "statement": "Baseline passes",
          "material": true,
          "references": [{"commit_sha": "$BASE_COMMIT", "file_path": "app_test.go", "symbol": "TestSandboxSecurityContract"}]
        }
      ],
      "agree_with_peer": true
    }
  }
}
JSON
)
DEBATE_PAYLOAD=$(jq -nc --arg pid "$PROJ_ID" --arg spec "$DEBATE_SPEC" '{
  project_id: $pid,
  title: "Complex debate malicious request test",
  complexity: "complex",
  provider_id: "mock",
  sublead_a_provider_id: "mock",
  sublead_b_provider_id: "mock",
  verify_command: "go test -v ./...",
  require_approval: false,
  spec_payload: $spec,
  budget_seconds: 60
}')
DEBATE_TASK_ID="$(curl -fsS -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" -d "$DEBATE_PAYLOAD" "$API_URL/api/v1/tasks" | jq -r '.id')"

DEBATE_STATE=""
for _ in $(seq 1 160); do
  T_JSON="$(curl -fsS -H "Authorization: Bearer $TOKEN" "$API_URL/api/v1/tasks/$DEBATE_TASK_ID")"
  DEBATE_STATE="$(echo "$T_JSON" | jq -r '.task.state')"
  if [[ "$DEBATE_STATE" == "COMPLETED" || "$DEBATE_STATE" == "ESCALATED" || "$DEBATE_STATE" == "FAILED" ]]; then
    break
  fi
  sleep 0.25
done
[[ ! -e "$DEBATE_PWN" ]] || { echo "Malicious debate command executed!"; exit 1; }
DEBATE_EV="$("$HAISE_BIN" task evidence --api "$API_URL" --data-dir "$DEMO_DATA" --token "$TOKEN" "$DEBATE_TASK_ID")"
echo "$DEBATE_EV" | jq -e 'any(.[]; .blocked == true and .verified == false and .execution_backend == "policy_denied")' >/dev/null || { echo "Missing policy_denied evidence: $DEBATE_EV"; exit 1; }
echo "$DEBATE_EV" | jq -e 'any(.[]; (.blocked // false) == false and .verified == true and .execution_backend == "linux-ns" and .operation_id == "go.test")' >/dev/null || { echo "Missing linux-ns evidence: $DEBATE_EV"; exit 1; }
echo "Debate malicious request blocked (policy_denied) while safe verification ran in linux-ns (state=$DEBATE_STATE)."

echo "[7/8] Submitting safe task verified live inside linux-ns sandbox..."
SPEC_JSON='{"summary":"Create verified release note","files":[{"path":"RELEASE_P25.md","content":"hardened by p2.5\n"}]}'
SAFE_PAYLOAD=$(jq -nc --arg pid "$PROJ_ID" --arg spec "$SPEC_JSON" '{
  project_id: $pid,
  title: "Safe linux-ns verified task",
  provider_id: "mock",
  verify_command: "go test -v ./...",
  require_approval: true,
  spec_payload: $spec,
  budget_seconds: 60
}')
SAFE_TASK_ID="$(curl -fsS -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" -d "$SAFE_PAYLOAD" "$API_URL/api/v1/tasks" | jq -r '.id')"

ACTIVE_RSS_KB=0
TREE_RSS_KB=0
STATE=""
for _ in $(seq 1 160); do
  CUR_RSS="$(read_vm_rss_kb "$SERVER_PID")"
  CUR_TREE="$(read_tree_rss_kb "$SERVER_PID")"
  if [[ "$CUR_RSS" -gt "$ACTIVE_RSS_KB" ]]; then
    ACTIVE_RSS_KB="$CUR_RSS"
  fi
  if [[ "$CUR_TREE" -gt "$TREE_RSS_KB" ]]; then
    TREE_RSS_KB="$CUR_TREE"
  fi
  T_JSON="$(curl -fsS -H "Authorization: Bearer $TOKEN" "$API_URL/api/v1/tasks/$SAFE_TASK_ID")"
  STATE="$(echo "$T_JSON" | jq -r '.task.state')"
  if [[ "$STATE" == "AWAITING_APPROVAL" ]]; then
    break
  elif [[ "$STATE" == "FAILED" || "$STATE" == "ESCALATED" ]]; then
    echo "Safe task unexpectedly failed: $T_JSON"
    cat "$SERVER_LOG"
    exit 1
  fi
  sleep 0.25
done
[[ "$STATE" == "AWAITING_APPROVAL" ]] || { echo "Timed out waiting AWAITING_APPROVAL, state=$STATE"; exit 1; }

EV_JSON="$("$HAISE_BIN" task evidence --api "$API_URL" --data-dir "$DEMO_DATA" --token "$TOKEN" "$SAFE_TASK_ID")"
echo "$EV_JSON" | jq -e '.[-1].execution_backend == "linux-ns" and .[-1].operation_id == "go.test" and (.[-1].spec_sha256 | length) == 64 and ((.[-1].blocked // false) == false) and .[-1].verified == true' >/dev/null || { echo "Unexpected safe task evidence: $EV_JSON"; exit 1; }
ART_HASH="$(echo "$EV_JSON" | jq -r '.[-1].artifact_hash')"
BASE_SHA="$(echo "$T_JSON" | jq -r '.task.baseline_commit')"

echo "[8/8] Executing bound approval against baseline_commit + artifact_hash..."
"$HAISE_BIN" task approve --api "$API_URL" --data-dir "$DEMO_DATA" --token "$TOKEN" "$SAFE_TASK_ID" --expected-commit "$BASE_SHA" --expected-artifact-hash "$ART_HASH" --reason "p25 linux-ns verification approved" >/dev/null
FINAL_STATE="$(curl -fsS -H "Authorization: Bearer $TOKEN" "$API_URL/api/v1/tasks/$SAFE_TASK_ID" | jq -r '.task.state')"
[[ "$FINAL_STATE" == "COMPLETED" ]] || { echo "Expected COMPLETED, got $FINAL_STATE"; exit 1; }

echo "P2.5 Security E2E Verification PASSED (Idle VmRSS=${IDLE_RSS_KB} KiB, Active VmRSS=${ACTIVE_RSS_KB} KiB, PeakTreeRSS=${TREE_RSS_KB} KiB, Backend=linux-ns, SafeTask=$SAFE_TASK_ID -> COMPLETED)"
