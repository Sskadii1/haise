#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
HAISE_BIN="$ROOT_DIR/bin/haise"
API_URL="http://127.0.0.1:18373"
DEMO_REPO="/tmp/haise-p2-demo-repo-$$"
DEMO_DATA="/tmp/haise-p2-demo-data-$$"
SERVER_PID=""

cleanup() {
  if [[ -n "$SERVER_PID" ]] && kill -0 "$SERVER_PID" 2>/dev/null; then
    kill -TERM "$SERVER_PID" 2>/dev/null || true
    wait "$SERVER_PID" 2>/dev/null || true
  fi
  rm -rf "$DEMO_REPO" "$DEMO_DATA"
}
trap cleanup EXIT

echo "Building $HAISE_BIN..."
go -C "$ROOT_DIR" build -o "$HAISE_BIN" ./cmd/haise

echo "=== 1. Creating sample Go repository at $DEMO_REPO ==="
mkdir -p "$DEMO_REPO" "$DEMO_DATA"
cat > "$DEMO_REPO/go.mod" <<'EOF'
module example.com/p2demo

go 1.24
EOF
cat > "$DEMO_REPO/calc.go" <<'EOF'
package p2demo

func Add(a, b int) int {
	return a + b
}
EOF
cat > "$DEMO_REPO/calc_test.go" <<'EOF'
package p2demo

import "testing"

func TestAdd(t *testing.T) {
	if Add(2, 3) != 5 {
		t.Fatalf("expected 5")
	}
}
EOF
git -C "$DEMO_REPO" init -b main >/dev/null
git -C "$DEMO_REPO" config user.name "HAISE P2 Demo"
git -C "$DEMO_REPO" config user.email "haise@example.com"
git -C "$DEMO_REPO" add .
git -C "$DEMO_REPO" commit -m "initial p2 baseline" >/dev/null
BASE_SHA="$(git -C "$DEMO_REPO" rev-parse HEAD)"
echo "Baseline SHA: $BASE_SHA"

echo "=== 2. Starting HAISE control plane & verifying auth.token (0600) ==="
"$HAISE_BIN" serve --listen 127.0.0.1:18373 --data-dir "$DEMO_DATA" --workers 2 >"$DEMO_DATA/server.log" 2>&1 &
SERVER_PID=$!

for _ in $(seq 1 50); do
  if [[ -s "$DEMO_DATA/auth.token" ]]; then
    break
  fi
  sleep 0.1
done
[[ -s "$DEMO_DATA/auth.token" ]]
TOKEN_PERM="$(stat -c '%a' "$DEMO_DATA/auth.token")"
echo "Auto-generated auth.token permissions: $TOKEN_PERM"
[[ "$TOKEN_PERM" == "600" ]]
AUTH_TOKEN="$(cat "$DEMO_DATA/auth.token")"

for _ in $(seq 1 50); do
  if curl -sf -H "Authorization: Bearer $AUTH_TOKEN" "$API_URL/api/v1/health" >/dev/null; then
    break
  fi
  sleep 0.1
done
curl -sf -H "Authorization: Bearer $AUTH_TOKEN" "$API_URL/api/v1/health" >/dev/null

UNAUTH_CODE="$(curl -s -o /dev/null -w '%{http_code}' "$API_URL/api/v1/health")"
echo "Unauthenticated GET /api/v1/health status: $UNAUTH_CODE"
[[ "$UNAUTH_CODE" == "401" ]]

IDLE_PROC_KB="$(awk '/VmRSS:/ {print $2}' "/proc/$SERVER_PID/status")"
echo "Idle /proc VmRSS: ${IDLE_PROC_KB} KiB"
(( IDLE_PROC_KB < 153600 ))

echo "=== 3. Registering project ==="
PROJ_JSON="$("$HAISE_BIN" project add --api "$API_URL" --data-dir "$DEMO_DATA" --name p2-demo --repo "$DEMO_REPO" --verify-cmd "go test -v ./...")"
PROJ_ID="$(echo "$PROJ_JSON" | jq -r '.id')"
echo "Registered project: $PROJ_ID"

echo "=== 4. Trivial task skips Dual-Sublead (SKIPPED_TRIVIAL) ==="
TRIVIAL_SPEC='{"summary":"Add README","files":[{"path":"README.md","content":"# P2 Demo\n"}]}'
TRIVIAL_JSON="$("$HAISE_BIN" task submit --api "$API_URL" --data-dir "$DEMO_DATA" --project "$PROJ_ID" --title "Trivial README update" --complexity trivial --provider mock --spec "$TRIVIAL_SPEC")"
TRIVIAL_ID="$(echo "$TRIVIAL_JSON" | jq -r '.id')"
for _ in $(seq 1 150); do
  T_STATE="$(curl -sf -H "Authorization: Bearer $AUTH_TOKEN" "$API_URL/api/v1/tasks/$TRIVIAL_ID" | jq -r '.task.state')"
  if [[ "$T_STATE" == "COMPLETED" ]]; then
    break
  fi
  if [[ "$T_STATE" == "FAILED" || "$T_STATE" == "ESCALATED" ]]; then
    curl -sf -H "Authorization: Bearer $AUTH_TOKEN" "$API_URL/api/v1/tasks/$TRIVIAL_ID" | jq .
    exit 1
  fi
  sleep 0.1
done
[[ "$T_STATE" == "COMPLETED" ]]
TRIVIAL_DEBATE="$("$HAISE_BIN" task debate --api "$API_URL" --data-dir "$DEMO_DATA" "$TRIVIAL_ID")"
[[ "$(jq -r '.telemetry.plan_acceptance_outcome' <<<"$TRIVIAL_DEBATE")" == "SKIPPED_TRIVIAL" ]]
[[ "$(jq -r '.telemetry.provider_calls' <<<"$TRIVIAL_DEBATE")" == "0" ]]
[[ "$(jq -r '.submissions | length' <<<"$TRIVIAL_DEBATE")" == "0" ]]
echo "Trivial fast-path verified: outcome=SKIPPED_TRIVIAL provider_calls=0"

echo "=== 5. Complex Dual-Sublead task with conflicting claim settled by VerificationRequest ==="
COMPLEX_SPEC="$(cat <<'JSON'
{
  "summary": "Add Multiply and TestMultiply after resolving disagreement via verification",
  "files": [
    {
      "path": "calc.go",
      "content": "package p2demo\n\nfunc Add(a, b int) int {\n\treturn a + b\n}\n\nfunc Multiply(a, b int) int {\n\treturn a * b\n}\n"
    },
    {
      "path": "calc_test.go",
      "content": "package p2demo\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif Add(2, 3) != 5 {\n\t\tt.Fatalf(\"expected 5\")\n\t}\n}\n\nfunc TestMultiply(t *testing.T) {\n\tif Multiply(6, 7) != 42 {\n\t\tt.Fatalf(\"expected 42\")\n\t}\n}\n"
    }
  ],
  "sublead_scripts": {
    "sublead_a:0": {
      "version": "haise.p2.v1",
      "summary": "Constructive plan assuming baseline Add passes tests",
      "claims": [
        {
          "claim_id": "cA1",
          "category": "architecture",
          "target": "calc.go",
          "statement": "Add in calc.go is deterministic and passes baseline unit tests",
          "material": true,
          "references": [
            {"commit_sha": "__BASELINE__", "file_path": "calc.go", "symbol": "Add"}
          ]
        }
      ],
      "proposed_plan": {
        "plan_id": "plan-a0",
        "objectives": ["Implement Multiply cleanly"],
        "explicit_requirements": ["go test -v ./... passes"],
        "non_goals": ["Rewrite Add"],
        "tasks": [
          {"id": "t1", "title": "Add Multiply", "owned_files": ["calc.go"], "acceptance_tests": ["TestAdd"]},
          {"id": "t2", "title": "Add TestMultiply", "owned_files": ["calc_test.go"], "depends_on": ["t1"], "acceptance_tests": ["TestMultiply"]}
        ],
        "regression_requirements": ["TestAdd remains green"],
        "risk_classification": "low",
        "unresolved_assumptions": []
      },
      "agree_with_peer": false
    },
    "sublead_b:0": {
      "version": "haise.p2.v1",
      "summary": "Adversarial challenge requesting baseline test verification",
      "claims": [
        {
          "claim_id": "cB1",
          "category": "architecture",
          "target": "calc.go",
          "statement": "Baseline calc.go suite behavior requires live test execution before extending",
          "material": true,
          "references": [
            {"commit_sha": "__BASELINE__", "file_path": "calc_test.go", "symbol": "TestAdd"}
          ]
        }
      ],
      "challenges": [
        {
          "challenge_id": "ch1",
          "challenger_role": "sublead_b",
          "target_claim_id": "cA1",
          "severity": "blocking",
          "rationale": "Static file read is not proof; run go test at baseline commit",
          "references": [
            {"commit_sha": "__BASELINE__", "file_path": "calc_test.go", "symbol": "TestAdd"}
          ],
          "resolved": false
        }
      ],
      "verification_requests": [
        {
          "request_id": "vr1",
          "requested_by": "sublead_b",
          "target_claim_id": "cA1",
          "command": "go test ./...",
          "expected_outcome": "exit_zero",
          "rationale": "Confirm baseline calc.go passes TestAdd"
        }
      ],
      "agree_with_peer": false
    },
    "sublead_a:1": {
      "version": "haise.p2.v1",
      "summary": "Reconciled plan backed by baseline verification",
      "claims": [
        {
          "claim_id": "cA1",
          "category": "architecture",
          "target": "calc.go",
          "statement": "Add in calc.go is deterministic and passes baseline unit tests",
          "material": true,
          "references": [
            {"commit_sha": "__BASELINE__", "file_path": "calc.go", "symbol": "Add"}
          ]
        }
      ],
      "proposed_plan": {
        "plan_id": "plan-final",
        "objectives": ["Implement Multiply cleanly"],
        "explicit_requirements": ["go test -v ./... passes"],
        "non_goals": ["Rewrite Add"],
        "tasks": [
          {"id": "t1", "title": "Add Multiply", "owned_files": ["calc.go"], "acceptance_tests": ["TestAdd"]},
          {"id": "t2", "title": "Add TestMultiply", "owned_files": ["calc_test.go"], "depends_on": ["t1"], "acceptance_tests": ["TestMultiply"]}
        ],
        "regression_requirements": ["TestAdd remains green"],
        "risk_classification": "low",
        "unresolved_assumptions": []
      },
      "agree_with_peer": true
    },
    "sublead_b:1": {
      "version": "haise.p2.v1",
      "summary": "Verification succeeded; blocking challenge resolved",
      "claims": [
        {
          "claim_id": "cB1",
          "category": "architecture",
          "target": "calc.go",
          "statement": "Add in calc.go is deterministic and passes baseline unit tests",
          "material": true,
          "references": [
            {"commit_sha": "__BASELINE__", "file_path": "calc_test.go", "symbol": "TestAdd"}
          ]
        }
      ],
      "challenges": [
        {
          "challenge_id": "ch1",
          "challenger_role": "sublead_b",
          "target_claim_id": "cA1",
          "severity": "blocking",
          "rationale": "Verified via vr1 (go test ./... exit=0)",
          "references": [
            {"commit_sha": "__BASELINE__", "file_path": "calc_test.go", "symbol": "TestAdd"}
          ],
          "resolved": true,
          "resolution_note": "Settled by VerificationRequest vr1"
        }
      ],
      "agree_with_peer": true
    }
  }
}
JSON
)"

T_START_MS="$(date +%s%3N)"
COMPLEX_JSON="$("$HAISE_BIN" task submit --api "$API_URL" --data-dir "$DEMO_DATA" --project "$PROJ_ID" --title "Implement Multiply with Dual-Sublead" --complexity complex --provider mock --sublead-a-provider mock --sublead-b-provider mock --require-approval --spec "$COMPLEX_SPEC")"
TASK_ID="$(echo "$COMPLEX_JSON" | jq -r '.id')"
echo "Submitted complex task: $TASK_ID"

for _ in $(seq 1 300); do
  STATE="$(curl -sf -H "Authorization: Bearer $AUTH_TOKEN" "$API_URL/api/v1/tasks/$TASK_ID" | jq -r '.task.state')"
  if [[ "$STATE" == "AWAITING_APPROVAL" ]]; then
    break
  fi
  if [[ "$STATE" == "FAILED" || "$STATE" == "ESCALATED" ]]; then
    curl -sf -H "Authorization: Bearer $AUTH_TOKEN" "$API_URL/api/v1/tasks/$TASK_ID" | jq .
    exit 1
  fi
  sleep 0.1
done
[[ "$STATE" == "AWAITING_APPROVAL" ]]
T_END_MS="$(date +%s%3N)"
echo "Complex task reached AWAITING_APPROVAL in $((T_END_MS - T_START_MS)) ms"

ACTIVE_PROC_KB="$(awk '/VmRSS:/ {print $2}' "/proc/$SERVER_PID/status")"
echo "Active /proc VmRSS: ${ACTIVE_PROC_KB} KiB"
(( ACTIVE_PROC_KB < 307200 ))

echo "=== 6. Inspecting /debate telemetry and commit-reveal commitments ==="
DEBATE_JSON="$("$HAISE_BIN" task debate --api "$API_URL" --data-dir "$DEMO_DATA" "$TASK_ID")"
[[ "$(jq -r '.validated' <<<"$DEBATE_JSON")" == "true" ]]
[[ "$(jq -r '.resolution_decision.accepted' <<<"$DEBATE_JSON")" == "true" ]]
[[ "$(jq -r '.telemetry.observable_token_usage' <<<"$DEBATE_JSON")" == "UNKNOWN" ]]
(( $(jq -r '.telemetry.verification_actions' <<<"$DEBATE_JSON") >= 1 ))
(( $(jq -r '.telemetry.debate_rounds' <<<"$DEBATE_JSON") >= 1 ))
(( $(jq -r '.submissions | length' <<<"$DEBATE_JSON") >= 4 ))
UNREV_COUNT="$(jq '[.submissions[] | select(.revealed != true or (.canonical_sha256 | length) != 64)] | length' <<<"$DEBATE_JSON")"
[[ "$UNREV_COUNT" == "0" ]]
echo "Debate telemetry: $(jq -c '{outcome: .resolution_decision.outcome, rounds: .telemetry.debate_rounds, calls: .telemetry.provider_calls, verifications: .telemetry.verification_actions, tokens: .telemetry.observable_token_usage}' <<<"$DEBATE_JSON")"

echo "=== 7. Verifying diff, evidence, and bound approval mismatch rejection ==="
DIFF_OUT="$("$HAISE_BIN" task diff --api "$API_URL" --data-dir "$DEMO_DATA" "$TASK_ID")"
grep -q "Multiply" <<<"$DIFF_OUT"
EVIDENCE_OUT="$("$HAISE_BIN" task evidence --api "$API_URL" --data-dir "$DEMO_DATA" "$TASK_ID")"
ART_HASH="$(jq -r 'map(select(.step == "verify")) | .[0].artifact_hash' <<<"$EVIDENCE_OUT")"
[[ -n "$ART_HASH" && "$ART_HASH" != "null" ]]

if "$HAISE_BIN" task approve --api "$API_URL" --data-dir "$DEMO_DATA" "$TASK_ID" --expected-commit "deadbeef000000" --reason "wrong commit" >/dev/null 2>&1; then
  echo "ERROR: expected mismatched commit approval to fail"
  exit 1
fi
STILL_STATE="$(curl -sf -H "Authorization: Bearer $AUTH_TOKEN" "$API_URL/api/v1/tasks/$TASK_ID" | jq -r '.task.state')"
[[ "$STILL_STATE" == "AWAITING_APPROVAL" ]]
echo "Rejected mismatched commit approval (task remained AWAITING_APPROVAL)"

APPROVED_JSON="$("$HAISE_BIN" task approve --api "$API_URL" --data-dir "$DEMO_DATA" "$TASK_ID" --expected-commit "$BASE_SHA" --expected-artifact-hash "$ART_HASH" --reason "Bound P2 E2E approval")"
[[ "$(jq -r '.state' <<<"$APPROVED_JSON")" == "COMPLETED" ]]
echo "Bound approval accepted -> COMPLETED"

echo "=== 8. Verifying SSE Last-Event-ID replay and daemon restart persistence ==="
SSE_OUT="$(curl -sN --max-time 2 -H "Authorization: Bearer $AUTH_TOKEN" -H "Last-Event-ID: 1" "$API_URL/api/v1/events" || true)"
grep -q "^id: 2" <<<"$SSE_OUT"
! grep -q "^id: 1$" <<<"$SSE_OUT"

kill -TERM "$SERVER_PID"
wait "$SERVER_PID"
SERVER_PID=""

"$HAISE_BIN" serve --listen 127.0.0.1:18373 --data-dir "$DEMO_DATA" --workers 2 >"$DEMO_DATA/server_restart.log" 2>&1 &
SERVER_PID=$!
for _ in $(seq 1 50); do
  if curl -sf -H "Authorization: Bearer $AUTH_TOKEN" "$API_URL/api/v1/health" >/dev/null; then
    break
  fi
  sleep 0.1
done
PERSISTED_STATE="$(curl -sf -H "Authorization: Bearer $AUTH_TOKEN" "$API_URL/api/v1/tasks/$TASK_ID" | jq -r '.task.state')"
[[ "$PERSISTED_STATE" == "COMPLETED" ]]
echo "Persisted task state after restart: $PERSISTED_STATE"
echo "=== P2 E2E VERIFICATION PASSED ==="
