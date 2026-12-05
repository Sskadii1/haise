#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
HAISE_BIN="$ROOT_DIR/bin/haise"
API_URL="http://127.0.0.1:18372"
DEMO_REPO="/tmp/haise-p1-demo-repo-$$"
DEMO_DATA="/tmp/haise-p1-demo-data-$$"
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
module example.com/p1demo

go 1.24
EOF
cat > "$DEMO_REPO/calc.go" <<'EOF'
package p1demo

func Add(a, b int) int {
	return a + b
}
EOF
cat > "$DEMO_REPO/calc_test.go" <<'EOF'
package p1demo

import "testing"

func TestAdd(t *testing.T) {
	if Add(2, 3) != 5 {
		t.Fatalf("expected 5")
	}
}
EOF
git -C "$DEMO_REPO" init -b main >/dev/null
git -C "$DEMO_REPO" config user.name "HAISE Demo"
git -C "$DEMO_REPO" config user.email "haise@example.com"
git -C "$DEMO_REPO" add .
git -C "$DEMO_REPO" commit -m "initial demo commit" >/dev/null
BASE_SHA="$(git -C "$DEMO_REPO" rev-parse HEAD)"
echo "Baseline SHA: $BASE_SHA"

echo "=== 2. Starting HAISE control plane ==="
"$HAISE_BIN" serve --listen 127.0.0.1:18372 --data-dir "$DEMO_DATA" --workers 2 >"$DEMO_DATA/server.log" 2>&1 &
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
IDLE_HEALTH="$(curl -sf -H "Authorization: Bearer $AUTH_TOKEN" "$API_URL/api/v1/health")"
echo "Idle /proc VmRSS: ${IDLE_PROC_KB} KiB"
echo "Idle /api/v1/health resources: $(echo "$IDLE_HEALTH" | jq -c '.resources')"

echo "=== 3. Checking dashboard UI ==="
UI_CODE="$(curl -s -o /dev/null -w '%{http_code}' "$API_URL/")"
echo "Dashboard GET / HTTP status: $UI_CODE"
[[ "$UI_CODE" == "200" ]]

echo "=== 4. Registering project ==="
PROJ_JSON="$("$HAISE_BIN" project add --api "$API_URL" --data-dir "$DEMO_DATA" --name p1-demo --repo "$DEMO_REPO" --verify-cmd "go test -v ./..." --require-approval)"
PROJ_ID="$(echo "$PROJ_JSON" | jq -r '.id')"
echo "Registered project: $PROJ_ID"

echo "=== 5. Submitting complex task ==="
SPEC_JSON='{"summary":"Add Multiply and TestMultiply","files":[{"path":"calc.go","content":"package p1demo\n\nfunc Add(a, b int) int {\n\treturn a + b\n}\n\nfunc Multiply(a, b int) int {\n\treturn a * b\n}\n"},{"path":"calc_test.go","content":"package p1demo\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif Add(2, 3) != 5 {\n\t\tt.Fatalf(\"expected 5\")\n\t}\n}\n\nfunc TestMultiply(t *testing.T) {\n\tif Multiply(6, 7) != 42 {\n\t\tt.Fatalf(\"expected 42\")\n\t}\n}\n"}]}'
T_START_MS="$(date +%s%3N)"
TASK_JSON="$("$HAISE_BIN" task submit --api "$API_URL" --data-dir "$DEMO_DATA" --project "$PROJ_ID" --title "Implement Multiply" --description "Add Multiply and TestMultiply" --complexity complex --provider mock --sublead-a-provider mock --sublead-b-provider mock --require-approval --spec "$SPEC_JSON")"
TASK_ID="$(echo "$TASK_JSON" | jq -r '.id')"
echo "Submitted task: $TASK_ID"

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
if [[ "$STATE" != "AWAITING_APPROVAL" ]]; then
  echo "Timed out waiting for AWAITING_APPROVAL (state=$STATE)"
  curl -sf -H "Authorization: Bearer $AUTH_TOKEN" "$API_URL/api/v1/tasks/$TASK_ID" | jq .
  exit 1
fi
T_END_MS="$(date +%s%3N)"
ELAPSED_MS="$((T_END_MS - T_START_MS))"
echo "Reached AWAITING_APPROVAL in ${ELAPSED_MS} ms"

ACTIVE_PROC_KB="$(awk '/VmRSS:/ {print $2}' "/proc/$SERVER_PID/status")"
ACTIVE_HEALTH="$(curl -sf -H "Authorization: Bearer $AUTH_TOKEN" "$API_URL/api/v1/health")"
echo "Active /proc VmRSS: ${ACTIVE_PROC_KB} KiB"
echo "Active /api/v1/health resources: $(echo "$ACTIVE_HEALTH" | jq -c '.resources')"

echo "=== 6. Inspecting diff and verification evidence ==="
DIFF_OUT="$("$HAISE_BIN" task diff --api "$API_URL" --data-dir "$DEMO_DATA" "$TASK_ID")"
grep -q "Multiply" <<<"$DIFF_OUT"
EVIDENCE_OUT="$("$HAISE_BIN" task evidence --api "$API_URL" --data-dir "$DEMO_DATA" "$TASK_ID")"
echo "Evidence: $(jq -c '.[0] | {step, commit_sha, artifact_hash, exit_code, verified, duration_ms}' <<<"$EVIDENCE_OUT")"
[[ "$(jq -r '.[0].verified' <<<"$EVIDENCE_OUT")" == "true" ]]
[[ "$(jq -r '.[0].exit_code' <<<"$EVIDENCE_OUT")" == "0" ]]

echo "=== 7. Approving task ==="
APPROVED_JSON="$("$HAISE_BIN" task approve --api "$API_URL" --data-dir "$DEMO_DATA" "$TASK_ID" --reason "P1 E2E verification passed")"
APPROVED_STATE="$(jq -r '.state' <<<"$APPROVED_JSON")"
echo "State after approve: $APPROVED_STATE"
[[ "$APPROVED_STATE" == "COMPLETED" ]]

echo "=== 8. Verifying SSE Last-Event-ID replay ==="
SSE_OUT="$(curl -sN --max-time 2 -H "Authorization: Bearer $AUTH_TOKEN" -H "Last-Event-ID: 1" "$API_URL/api/v1/events" || true)"
grep -q "^id: 2" <<<"$SSE_OUT"
! grep -q "^id: 1$" <<<"$SSE_OUT"
echo "SSE replay verified (skipped id: 1, replayed from id: 2)."

echo "=== 9. Restarting daemon to verify durable state persistence ==="
kill -TERM "$SERVER_PID"
wait "$SERVER_PID"
SERVER_PID=""

"$HAISE_BIN" serve --listen 127.0.0.1:18372 --data-dir "$DEMO_DATA" --workers 2 >"$DEMO_DATA/server_restart.log" 2>&1 &
SERVER_PID=$!
for _ in $(seq 1 50); do
  if curl -sf -H "Authorization: Bearer $AUTH_TOKEN" "$API_URL/api/v1/health" >/dev/null; then
    break
  fi
  sleep 0.1
done
PERSISTED_STATE="$(curl -sf -H "Authorization: Bearer $AUTH_TOKEN" "$API_URL/api/v1/tasks/$TASK_ID" | jq -r '.task.state')"
echo "Persisted task state after restart: $PERSISTED_STATE"
[[ "$PERSISTED_STATE" == "COMPLETED" ]]

echo "=== P1 E2E VERIFICATION PASSED ==="
