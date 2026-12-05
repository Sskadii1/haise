#!/usr/bin/env bash
set -euo pipefail

JSON_OUT=0
CP_URL=""
CA_CERT=""

while [[ $# -gt 0 ]]; do
  case "$1" in
    --json) JSON_OUT=1; shift ;;
    --cp-url) CP_URL="${2:-}"; shift 2 ;;
    --ca-cert) CA_CERT="${2:-}"; shift 2 ;;
    -h|--help)
      echo "Usage: $0 [--json] [--cp-url https://host:port] [--ca-cert /path/to/ca.crt]"
      exit 0
      ;;
    *)
      echo "Unknown flag: $1" >&2
      exit 2
      ;;
  esac
done

OS_NAME="$(uname -s 2>/dev/null || echo unknown)"
ARCH_NAME="$(uname -m 2>/dev/null || echo unknown)"
HOST_NAME="$(hostname 2>/dev/null || echo unknown)"
LOCAL_UTC_EPOCH="$(date -u +%s)"
LOCAL_UTC_ISO="$(date -u +%Y-%m-%dT%H:%M:%SZ)"

CPU_CORES=0
TOTAL_RAM_MB=0
AVAIL_RAM_MB=0
CGROUP_DELEGATED="false"
CGROUP_NOTE="non-linux or no cgroup v2 detected"
UNSHARE_READY="false"

if [[ "$OS_NAME" == "Linux" ]]; then
  CPU_CORES="$(nproc 2>/dev/null || echo 0)"
  if [[ -r /proc/meminfo ]]; then
    TOTAL_RAM_MB="$(awk '/^MemTotal:/ {printf "%d", $2/1024}' /proc/meminfo)"
    AVAIL_RAM_MB="$(awk '/^MemAvailable:/ {printf "%d", $2/1024}' /proc/meminfo)"
  fi
  if command -v unshare >/dev/null 2>&1; then
    UNSHARE_READY="true"
  fi
  if [[ -r /proc/self/cgroup ]]; then
    CG_REL="$(awk -F: '$1=="0"{print $3; exit}' /proc/self/cgroup || true)"
    CG_DIR="/sys/fs/cgroup${CG_REL}"
    if [[ -d "$CG_DIR" && -w "$CG_DIR/cgroup.procs" ]]; then
      if [[ -r "$CG_DIR/cgroup.controllers" ]] && grep -q "memory" "$CG_DIR/cgroup.controllers"; then
        CGROUP_DELEGATED="true"
        CGROUP_NOTE="writable delegated cgroup v2 subtree ($CG_DIR)"
      else
        CGROUP_NOTE="writable cgroup dir ($CG_DIR) without memory controller enabled"
      fi
    else
      CGROUP_NOTE="not writable/delegated ($CG_DIR); aggregate limits require systemd Delegate=yes or Docker"
    fi
  fi
elif [[ "$OS_NAME" == "Darwin" ]]; then
  CPU_CORES="$(sysctl -n hw.ncpu 2>/dev/null || echo 0)"
  MEM_BYTES="$(sysctl -n hw.memsize 2>/dev/null || echo 0)"
  TOTAL_RAM_MB="$((MEM_BYTES / 1024 / 1024))"
  AVAIL_RAM_MB="$TOTAL_RAM_MB"
  CGROUP_NOTE="macOS host (no Linux cgroups; Darwin sandbox/rlimit applies)"
fi

DISK_AVAIL_MB="$(df -Pm . 2>/dev/null | awk 'NR==2 {print $4}' || echo 0)"

GO_VER="$(command -v go >/dev/null 2>&1 && go version | awk '{print $3}' || echo missing)"
GIT_VER="$(command -v git >/dev/null 2>&1 && git --version | awk '{print $3}' || echo missing)"
DOCKER_VER="$(command -v docker >/dev/null 2>&1 && docker --version 2>/dev/null | tr -d '\n' || echo missing)"
TS_IP="$(command -v tailscale >/dev/null 2>&1 && tailscale ip -4 2>/dev/null | head -n1 || echo missing)"
LAN_IPS="$(hostname -I 2>/dev/null | xargs || echo "")"

CLOCK_SKEW_SEC="null"
if [[ -n "$CP_URL" ]] && command -v curl >/dev/null 2>&1; then
  CURL_CA=()
  [[ -n "$CA_CERT" ]] && CURL_CA=(--cacert "$CA_CERT")
  SRV_DATE="$(curl -sI --max-time 5 "${CURL_CA[@]}" "$CP_URL/api/v1/health" 2>/dev/null | awk -F': ' '/^[Dd]ate:/ {print $2; exit}' | tr -d '\r' || true)"
  if [[ -n "$SRV_DATE" ]]; then
    CP_EPOCH="$(date -u -d "$SRV_DATE" +%s 2>/dev/null || echo "")"
    if [[ -n "$CP_EPOCH" ]]; then
      CLOCK_SKEW_SEC="$((LOCAL_UTC_EPOCH - CP_EPOCH))"
    fi
  fi
fi

if [[ "$JSON_OUT" == "1" ]]; then
  cat <<JSON
{
  "hostname": "$HOST_NAME",
  "os": "$OS_NAME",
  "arch": "$ARCH_NAME",
  "utc_time": "$LOCAL_UTC_ISO",
  "cpu_cores": $CPU_CORES,
  "total_ram_mb": $TOTAL_RAM_MB,
  "avail_ram_mb": $AVAIL_RAM_MB,
  "disk_avail_mb": $DISK_AVAIL_MB,
  "go_version": "$GO_VER",
  "git_version": "$GIT_VER",
  "docker": "$DOCKER_VER",
  "linux_unshare_present": $UNSHARE_READY,
  "cgroup_v2_delegated": $CGROUP_DELEGATED,
  "cgroup_note": "$CGROUP_NOTE",
  "tailscale_ipv4": "$TS_IP",
  "lan_ips": "$LAN_IPS",
  "clock_skew_sec": $CLOCK_SKEW_SEC
}
JSON
else
  echo "HAISE P4B Physical Node Discovery ($LOCAL_UTC_ISO)"
  echo "  Host:        $HOST_NAME ($OS_NAME/$ARCH_NAME)"
  echo "  CPU / RAM:   ${CPU_CORES} cores | ${AVAIL_RAM_MB} MB avail / ${TOTAL_RAM_MB} MB total"
  echo "  Disk Free:   ${DISK_AVAIL_MB} MB"
  echo "  Toolchains:  go=$GO_VER git=$GIT_VER docker=[$DOCKER_VER]"
  echo "  Sandboxing:  unshare=$UNSHARE_READY cgroup_v2_delegated=$CGROUP_DELEGATED ($CGROUP_NOTE)"
  echo "  Network:     tailscale_ipv4=$TS_IP lan_ips=[$LAN_IPS]"
  echo "  Clock Skew:  ${CLOCK_SKEW_SEC}s vs CP"
fi
