#!/usr/bin/env bash
set -euo pipefail

API_URL=""
OP_TOKEN=""
TOKEN_FILE=""
DATA_DIR=""
CA_CERT="${HAISE_CA_CERT:-}"
MIN_WORKERS=1
WORKER_ID=""

usage() {
  cat <<'EOF'
Usage:
  p4b_smoke_check.sh --api https://cp-host:8443 --ca-cert /path/to/ca.crt (--data-dir DIR | --token-file FILE | --token TOKEN) [--min-workers 1] [--worker-id NODE_ID]

Preferred token input is --data-dir (reads <dir>/auth.token) or --token-file so secrets stay off process argv.
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --api) API_URL="${2:-}"; shift 2 ;;
    --data-dir) DATA_DIR="${2:-}"; shift 2 ;;
    --token-file) TOKEN_FILE="${2:-}"; shift 2 ;;
    --token) OP_TOKEN="${2:-}"; shift 2 ;;
    --ca-cert) CA_CERT="${2:-}"; shift 2 ;;
    --min-workers) MIN_WORKERS="${2:-1}"; shift 2 ;;
    --worker-id) WORKER_ID="${2:-}"; shift 2 ;;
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

if [[ -n "$DATA_DIR" && -z "$TOKEN_FILE" ]]; then
  TOKEN_FILE="${DATA_DIR%/}/auth.token"
fi

if [[ -z "$OP_TOKEN" && -n "$TOKEN_FILE" ]]; then
  if [[ ! -r "$TOKEN_FILE" ]]; then
    echo "ERROR: unreadable token file: $TOKEN_FILE" >&2
    exit 2
  fi
  OP_TOKEN="$(tr -d '\r\n' < "$TOKEN_FILE")"
fi

if [[ -z "$API_URL" || -z "$OP_TOKEN" || -z "$CA_CERT" ]]; then
  echo "ERROR: --api, --ca-cert, and one of --data-dir / --token-file / --token are required" >&2
  usage >&2
  exit 2
fi

if [[ ! -r "$CA_CERT" ]]; then
  echo "ERROR: CA cert not readable: $CA_CERT" >&2
  exit 2
fi

for cmd in curl jq; do
  if ! command -v "$cmd" >/dev/null 2>&1; then
    echo "ERROR: required command missing: $cmd" >&2
    exit 2
  fi
done

CURL_CFG="$(mktemp)"
cleanup() {
  rm -f "$CURL_CFG"
}
trap cleanup EXIT
chmod 600 "$CURL_CFG"
printf 'header = "Authorization: Bearer %s"\n' "$OP_TOKEN" > "$CURL_CFG"
unset OP_TOKEN

echo "=== 1. Verifying strict TLS 1.3 fail-closed unauthenticated boundary ==="
UNAUTH_CODE="$(curl -s --tlsv1.3 --cacert "$CA_CERT" -o /dev/null -w '%{http_code}' "${API_URL%/}/api/v1/health")"
echo "Unauthenticated HTTPS (TLS 1.3) GET /api/v1/health -> HTTP $UNAUTH_CODE"
if [[ "$UNAUTH_CODE" != "401" ]]; then
  echo "ERROR: expected HTTP 401 on unauthenticated request, got $UNAUTH_CODE" >&2
  exit 1
fi

echo "=== 2. Querying /api/v1/health, /api/v1/pool, and /api/v1/cluster ==="
HEALTH_JSON="$(curl -sf --tlsv1.3 --cacert "$CA_CERT" -K "$CURL_CFG" "${API_URL%/}/api/v1/health")"
POOL_JSON="$(curl -sf --tlsv1.3 --cacert "$CA_CERT" -K "$CURL_CFG" "${API_URL%/}/api/v1/pool")"
CLUSTER_JSON="$(curl -sf --tlsv1.3 --cacert "$CA_CERT" -K "$CURL_CFG" "${API_URL%/}/api/v1/cluster")"

HEALTH_STATUS="$(jq -r '.status // "unknown"' <<<"$HEALTH_JSON")"
if [[ "$HEALTH_STATUS" != "ok" ]]; then
  echo "ERROR: unexpected /api/v1/health status: $HEALTH_STATUS" >&2
  exit 1
fi

CP_RSS_BYTES="$(jq -r '.resources.process_rss_bytes // 0' <<<"$HEALTH_JSON")"
CP_RSS_MB="$(awk -v b="$CP_RSS_BYTES" 'BEGIN { printf "%.2f", b/1048576 }')"
CP_HOST="$(jq -r '.hardware.hostname // "unknown"' <<<"$HEALTH_JSON")"
CP_AVAIL_MB="$(jq -r '(.hardware.avail_ram_bytes // 0) / 1048576 | floor' <<<"$HEALTH_JSON")"
CP_TOTAL_MB="$(jq -r '(.hardware.total_ram_bytes // 0) / 1048576 | floor' <<<"$HEALTH_JSON")"
CP_SANDBOXES="$(jq -r '[.sandbox_backends[]? | "\(.kind):available=\(.available)(\(.readiness // "unknown"),agg=\(.aggregate_limits_enforced // false))"] | join(", ")' <<<"$HEALTH_JSON")"

POOL_ACTIVE="$(jq -r '.active_workers // 0' <<<"$POOL_JSON")"
POOL_EFF_MAX="$(jq -r '.effective_max_admitted // 0' <<<"$POOL_JSON")"
POOL_AVAIL_MB="$(jq -r '.available_host_ram_mb // 0' <<<"$POOL_JSON")"
POOL_RES_MB="$(jq -r '.reserved_memory_mb // 0' <<<"$POOL_JSON")"

LOCAL_CAP="$(jq -r '.local_workers_cap // 0' <<<"$CLUSTER_JSON")"
GLOBAL_CAP="$(jq -r '.global_max_workers // 0' <<<"$CLUSTER_JSON")"
ONLINE_WORKERS="$(jq '[.nodes[]? | select(.role=="worker" and .status=="online")] | length' <<<"$CLUSTER_JSON")"

echo "Control Plane: host=$CP_HOST status=$HEALTH_STATUS rss=${CP_RSS_MB} MiB ram=${CP_AVAIL_MB}/${CP_TOTAL_MB} MiB local_workers_cap=$LOCAL_CAP global_max_workers=$GLOBAL_CAP"
echo "CP Sandboxes:  ${CP_SANDBOXES:-none}"
echo "Governor Pool: active=$POOL_ACTIVE effective_max_admitted=$POOL_EFF_MAX avail_ram=${POOL_AVAIL_MB} MB reserved=${POOL_RES_MB} MB"
echo "Online Workers: $ONLINE_WORKERS (required >= $MIN_WORKERS)"

if (( ONLINE_WORKERS < MIN_WORKERS )); then
  echo "ERROR: fewer online workers ($ONLINE_WORKERS) than --min-workers ($MIN_WORKERS)" >&2
  exit 1
fi

if [[ -n "$WORKER_ID" ]]; then
  FOUND_WORKER="$(jq -r --arg id "$WORKER_ID" '[.nodes[]? | select(.id==$id and .role=="worker" and .status=="online")] | length' <<<"$CLUSTER_JSON")"
  if [[ "$FOUND_WORKER" -lt 1 ]]; then
    echo "ERROR: target worker $WORKER_ID is not online" >&2
    exit 1
  fi
fi

echo "=== 3. Worker Nodes Telemetry & Policy ==="
jq -r '
  .nodes[]? | select(.role=="worker") |
  "  - id=\(.id) name=\(.name) status=\(.status) max_workers=\(.authorized_policy.max_workers) providers=\((.authorized_policy.allowed_providers // []) | join(",")) avail_ram_mb=\(.telemetry.avail_ram_mb // 0) primary_sandbox=\(.telemetry.primary_sandbox // "none") aggregate_limits_enforced=\(.telemetry.aggregate_limits_enforced // false) runner_rss_mb=\(((.telemetry.runner_rss_bytes // 0) / 1048576 * 100 | floor) / 100) tree_rss_mb=\(((.telemetry.sampled_tree_rss_bytes // 0) / 1048576 * 100 | floor) / 100)"
' <<<"$CLUSTER_JSON"

echo "=== 4. Cluster Metrics ==="
jq -c '.metrics' <<<"$CLUSTER_JSON"

echo "=== P4B SMOKE CHECK PASSED ==="
