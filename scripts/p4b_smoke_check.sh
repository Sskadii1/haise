#!/usr/bin/env bash
set -euo pipefail

API_URL=""
OP_TOKEN=""
CA_CERT=""
MIN_WORKERS=1

while [[ $# -gt 0 ]]; do
  case "$1" in
    --api) API_URL="${2:-}"; shift 2 ;;
    --token) OP_TOKEN="${2:-}"; shift 2 ;;
    --ca-cert) CA_CERT="${2:-}"; shift 2 ;;
    --min-workers) MIN_WORKERS="${2:-1}"; shift 2 ;;
    -h|--help)
      echo "Usage: $0 --api https://cp-host:8443 --token <operator-token> --ca-cert /path/to/ca.crt [--min-workers 1]"
      exit 0
      ;;
    *)
      echo "Unknown flag: $1" >&2
      exit 2
      ;;
  esac
done

if [[ -z "$API_URL" || -z "$OP_TOKEN" || -z "$CA_CERT" ]]; then
  echo "ERROR: --api, --token, and --ca-cert are required" >&2
  exit 2
fi
if [[ ! -r "$CA_CERT" ]]; then
  echo "ERROR: CA certificate not readable: $CA_CERT" >&2
  exit 1
fi
if ! command -v jq >/dev/null 2>&1; then
  echo "ERROR: jq is required" >&2
  exit 1
fi

echo "=== 1. Verifying strict TLS 1.3 fail-closed unauthenticated boundary ==="
UNAUTH_CODE="$(curl -s --tlsv1.3 --cacert "$CA_CERT" -o /dev/null -w '%{http_code}' "${API_URL%/}/api/v1/health")"
if [[ "$UNAUTH_CODE" != "401" ]]; then
  echo "ERROR: expected unauthenticated HTTPS /api/v1/health to return 401, got $UNAUTH_CODE" >&2
  exit 1
fi
echo "Unauthenticated HTTPS /api/v1/health -> 401 (strict TLS 1.3 verified)"

echo "=== 2. Querying authenticated control-plane /api/v1/health & /api/v1/cluster ==="
HEALTH_JSON="$(curl -sf --tlsv1.3 --cacert "$CA_CERT" -H "Authorization: Bearer $OP_TOKEN" "${API_URL%/}/api/v1/health")"
CLUSTER_JSON="$(curl -sf --tlsv1.3 --cacert "$CA_CERT" -H "Authorization: Bearer $OP_TOKEN" "${API_URL%/}/api/v1/cluster")"

ONLINE_WORKERS="$(jq '[.nodes[] | select(.role=="worker" and .status=="online")] | length' <<<"$CLUSTER_JSON")"
GLOBAL_MAX="$(jq -r '.global_max_workers' <<<"$CLUSTER_JSON")"
LOCAL_CAP="$(jq -r '.local_workers_cap' <<<"$CLUSTER_JSON")"
AGG_REQ="$(jq -r '.aggregate_limits_required // false' <<<"$CLUSTER_JSON")"

echo "CP status=$(jq -r '.status' <<<"$HEALTH_JSON") global_max_workers=$GLOBAL_MAX local_workers_cap=$LOCAL_CAP aggregate_limits_required=$AGG_REQ online_workers=$ONLINE_WORKERS"
jq -r '.nodes[] | select(.role=="worker") | "  worker \(.id) (\(.name)): status=\(.status) max_workers=\(.authorized_policy.max_workers // 0) agg_enforced=\(.telemetry.aggregate_limits_enforced // false) sandbox=\(.telemetry.primary_sandbox // "unknown") last_hb=\(.last_heartbeat)"' <<<"$CLUSTER_JSON"

if (( ONLINE_WORKERS < MIN_WORKERS )); then
  echo "ERROR: expected at least $MIN_WORKERS online worker(s), found $ONLINE_WORKERS" >&2
  exit 1
fi

echo "P4 metrics: $(jq -c '.metrics' <<<"$CLUSTER_JSON")"
echo "=== P4B PHYSICAL SMOKE CHECK PASSED ==="
