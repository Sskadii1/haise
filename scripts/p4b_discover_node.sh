#!/usr/bin/env bash
set -euo pipefail

JSON_OUT=0
SHOW_TS_IP=0
CP_URL=""
CA_CERT=""

while [[ $# -gt 0 ]]; do
  case "$1" in
    --json) JSON_OUT=1; shift ;;
    --show-tailscale-ip) SHOW_TS_IP=1; shift ;;
    --cp-url) CP_URL="${2:-}"; shift 2 ;;
    --ca-cert) CA_CERT="${2:-}"; shift 2 ;;
    -h|--help)
      cat <<USAGE
Usage: $0 [--json] [--show-tailscale-ip] [--cp-url https://host:port] [--ca-cert /path/to/ca.crt]
Strictly read-only hardware, sandbox, cgroup v2, and CLI discovery. Never installs software or prints secrets.
USAGE
      exit 0
      ;;
    *)
      echo "Unknown flag: $1" >&2
      exit 2
      ;;
  esac
done

json_str() {
  local s="${1:-}"
  s="${s//\\/\\\\}"
  s="${s//\"/\\\"}"
  s="${s//$'\n'/ }"
  s="${s//$'\r'/}"
  printf '"%s"' "$s"
}

OS_NAME="$(uname -s 2>/dev/null || echo unknown)"
KERNEL_REL="$(uname -r 2>/dev/null || echo unknown)"
ARCH_NAME="$(uname -m 2>/dev/null || echo unknown)"
HOST_NAME="$(hostname 2>/dev/null || echo unknown)"
LOCAL_UTC_EPOCH="$(date -u +%s)"
LOCAL_UTC_ISO="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
OS_PRETTY="$OS_NAME $KERNEL_REL"
WSL_MODE="native_linux"

if [[ "$OS_NAME" != "Linux" ]]; then
  WSL_MODE="non_linux"
elif [[ -r /etc/os-release ]]; then
  PRETTY_VAL="$(awk -F= '/^PRETTY_NAME=/ {gsub(/^"|"$/, "", $2); print $2; exit}' /etc/os-release || true)"
  [[ -n "$PRETTY_VAL" ]] && OS_PRETTY="$PRETTY_VAL ($KERNEL_REL)"
fi

if [[ "$OS_NAME" == "Linux" ]] && grep -qiE "microsoft|wsl" /proc/version 2>/dev/null; then
  if [[ "$KERNEL_REL" == *WSL2* || -d /run/WSL || -e /dev/vsock ]]; then
    WSL_MODE="wsl2"
  else
    WSL_MODE="wsl1"
  fi
fi

CPU_MODEL="unknown"
CPU_CORES=0
TOTAL_RAM_MB=0
AVAIL_RAM_MB=0
GPU_MODEL="none"
GPU_VRAM_MB=0
NS_TOOLS="false"
USERNS_WORKS="false"
USERNS_NOTE="untested"
APPARMOR_RESTRICT_USERNS="unknown"
UNPRIV_USERNS_CLONE="unknown"
CGROUP_V2_PRESENT="false"
CGROUP_DELEGATED="false"
CGROUP_CONTROLLERS=""
CGROUP_NOTE="non-linux or no cgroup v2 detected"

if [[ "$OS_NAME" == "Linux" ]]; then
  CPU_CORES="$(nproc 2>/dev/null || echo 0)"
  if [[ -r /proc/cpuinfo ]]; then
    M="$(awk -F: '/^(model name|Hardware|Processor)[[:space:]]*:/ {gsub(/^[[:space:]]+/, "", $2); print $2; exit}' /proc/cpuinfo || true)"
    [[ -n "$M" ]] && CPU_MODEL="$M"
  fi
  if [[ -r /proc/meminfo ]]; then
    TOTAL_RAM_MB="$(awk '/^MemTotal:/ {printf "%d", $2/1024}' /proc/meminfo)"
    AVAIL_RAM_MB="$(awk '/^MemAvailable:/ {printf "%d", $2/1024}' /proc/meminfo)"
  fi

  if command -v nvidia-smi >/dev/null 2>&1; then
    NV_LINE="$(nvidia-smi --query-gpu=name,memory.total --format=csv,noheader,nounits 2>/dev/null | head -n1 || true)"
    if [[ -n "$NV_LINE" ]]; then
      GPU_MODEL="$(cut -d, -f1 <<<"$NV_LINE" | xargs)"
      VRAM_RAW="$(cut -d, -f2 <<<"$NV_LINE" | xargs)"
      [[ "$VRAM_RAW" =~ ^[0-9]+$ ]] && GPU_VRAM_MB="$VRAM_RAW"
    fi
  elif command -v lspci >/dev/null 2>&1; then
    LSPCI_LINE="$(lspci 2>/dev/null | grep -iE 'vga|3d|display' | head -n1 || true)"
    [[ -n "$LSPCI_LINE" ]] && GPU_MODEL="$LSPCI_LINE"
  fi

  if command -v unshare >/dev/null 2>&1 && command -v pivot_root >/dev/null 2>&1 && command -v setpriv >/dev/null 2>&1 && command -v prlimit >/dev/null 2>&1; then
    NS_TOOLS="true"
  fi
  if [[ -r /proc/sys/kernel/apparmor_restrict_unprivileged_userns ]]; then
    APPARMOR_RESTRICT_USERNS="$(cat /proc/sys/kernel/apparmor_restrict_unprivileged_userns 2>/dev/null || echo unknown)"
  fi
  if [[ -r /proc/sys/kernel/unprivileged_userns_clone ]]; then
    UNPRIV_USERNS_CLONE="$(cat /proc/sys/kernel/unprivileged_userns_clone 2>/dev/null || echo unknown)"
  fi
  if command -v unshare >/dev/null 2>&1; then
    if NS_ERR="$(unshare --user --map-root-user --mount --pid --fork true 2>&1)"; then
      USERNS_WORKS="true"
      USERNS_NOTE="unprivileged user+mount+pid namespace check passed"
    else
      USERNS_WORKS="false"
      USERNS_NOTE="unshare check failed: ${NS_ERR:-permission denied}"
    fi
  else
    USERNS_NOTE="unshare binary missing"
  fi

  if [[ -r /proc/self/cgroup ]]; then
    CG_REL="$(awk -F: '$1=="0"{print $3; exit}' /proc/self/cgroup || true)"
    if [[ -n "$CG_REL" ]]; then
      CGROUP_V2_PRESENT="true"
      CG_DIR="/sys/fs/cgroup${CG_REL}"
      if [[ -r "$CG_DIR/cgroup.controllers" ]]; then
        CGROUP_CONTROLLERS="$(xargs <"$CG_DIR/cgroup.controllers" || true)"
      fi
      if [[ -d "$CG_DIR" && -w "$CG_DIR/cgroup.procs" ]]; then
        if grep -qw "memory" <<<"$CGROUP_CONTROLLERS" && grep -qw "cpu" <<<"$CGROUP_CONTROLLERS" && grep -qw "pids" <<<"$CGROUP_CONTROLLERS"; then
          PROBE_DIR=""
          if PROBE_DIR="$(mktemp -d "$CG_DIR/haise-probe-XXXXXX" 2>/dev/null)"; then
            rmdir "$PROBE_DIR" 2>/dev/null || true
            CGROUP_DELEGATED="true"
            CGROUP_NOTE="writable delegated cgroup v2 subtree ($CG_DIR)"
          else
            CGROUP_NOTE="cannot mkdir child cgroup under $CG_DIR (requires systemd Delegate=yes)"
          fi
        else
          CGROUP_NOTE="cgroup v2 missing one or more required controllers (memory/cpu/pids) in '$CGROUP_CONTROLLERS'"
        fi
      else
        CGROUP_NOTE="not writable/delegated ($CG_DIR); aggregate limits require systemd Delegate=yes or Docker"
      fi
    else
      CGROUP_NOTE="process is not on cgroup v2 hierarchy"
    fi
  fi
elif [[ "$OS_NAME" == "Darwin" ]]; then
  CPU_CORES="$(sysctl -n hw.ncpu 2>/dev/null || echo 0)"
  CPU_MODEL="$(sysctl -n machdep.cpu.brand_string 2>/dev/null || echo AppleSilicon)"
  MEM_BYTES="$(sysctl -n hw.memsize 2>/dev/null || echo 0)"
  TOTAL_RAM_MB="$((MEM_BYTES / 1024 / 1024))"
  AVAIL_RAM_MB="$TOTAL_RAM_MB"
  CGROUP_NOTE="macOS unsupported for HAISE worker/control-plane Linux sandbox"
fi

DISK_WORKDIR_AVAIL_MB="$(df -Pm . 2>/dev/null | awk 'NR==2 {print $4}' || echo 0)"
DISK_HOME_AVAIL_MB="$(df -Pm "$HOME" 2>/dev/null | awk 'NR==2 {print $4}' || echo 0)"

GO_BIN="$(command -v go 2>/dev/null || true)"
GO_VER="missing"
GO_IN_HOME="false"
if [[ -n "$GO_BIN" ]]; then
  GO_VER="$(go version 2>/dev/null | awk '{print $3}' || echo unknown)"
  if [[ "$GO_BIN" == "$HOME"* || "$GO_BIN" == /home/* ]]; then
    GO_IN_HOME="true"
  fi
fi

GIT_VER="missing"
if command -v git >/dev/null 2>&1; then
  GIT_VER="$(git --version 2>/dev/null | awk '{print $3}' || echo unknown)"
fi

DOCKER_VER="missing"
DOCKER_DAEMON="false"
if command -v docker >/dev/null 2>&1; then
  DOCKER_VER="$(docker --version 2>/dev/null || echo installed)"
  if docker info --format '{{.ServerVersion}}' >/dev/null 2>&1; then
    DOCKER_DAEMON="true"
  fi
fi

PODMAN_VER="missing"
if command -v podman >/dev/null 2>&1; then
  PODMAN_VER="$(podman --version 2>/dev/null || echo installed)"
fi

TAILSCALE_BIN="missing"
TAILSCALE_STATE="missing"
TAILSCALE_IP=""
if command -v tailscale >/dev/null 2>&1; then
  TAILSCALE_BIN="$(tailscale version 2>/dev/null | head -n1 || echo installed)"
  if command -v python3 >/dev/null 2>&1; then
    TAILSCALE_STATE="$(tailscale status --json 2>/dev/null | python3 -c 'import sys,json; print(json.load(sys.stdin).get("BackendState","unknown"))' 2>/dev/null || echo stopped)"
  elif command -v jq >/dev/null 2>&1; then
    TAILSCALE_STATE="$(tailscale status --json 2>/dev/null | jq -r '.BackendState // "unknown"' 2>/dev/null || echo stopped)"
  else
    TAILSCALE_STATE="installed_status_unknown"
  fi
  if [[ "$SHOW_TS_IP" == "1" ]]; then
    TAILSCALE_IP="$(tailscale ip -4 2>/dev/null | head -n1 || true)"
  else
    TAILSCALE_IP="hidden (pass --show-tailscale-ip to print)"
  fi
fi

CODEX_STATUS="missing"
AGY_STATUS="missing"
COPILOT_STATUS="missing"
command -v codex >/dev/null 2>&1 && CODEX_STATUS="installed"
command -v agy >/dev/null 2>&1 && AGY_STATUS="installed"
command -v copilot >/dev/null 2>&1 && COPILOT_STATUS="installed"

CLOCK_SKEW_SEC="null"
if [[ -n "$CP_URL" ]] && command -v curl >/dev/null 2>&1; then
  CURL_CA=()
  [[ -n "$CA_CERT" ]] && CURL_CA=(--cacert "$CA_CERT")
  SRV_DATE="$(curl -sI --max-time 5 "${CURL_CA[@]}" "${CP_URL%/}/api/v1/health" 2>/dev/null | awk -F': ' '/^[Dd]ate:/ {print $2; exit}' | tr -d '\r' || true)"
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
  "hostname": $(json_str "$HOST_NAME"),
  "os": $(json_str "$OS_NAME"),
  "os_pretty": $(json_str "$OS_PRETTY"),
  "kernel": $(json_str "$KERNEL_REL"),
  "wsl_mode": $(json_str "$WSL_MODE"),
  "arch": $(json_str "$ARCH_NAME"),
  "utc_time": $(json_str "$LOCAL_UTC_ISO"),
  "cpu_model": $(json_str "$CPU_MODEL"),
  "cpu_cores": $CPU_CORES,
  "total_ram_mb": $TOTAL_RAM_MB,
  "avail_ram_mb": $AVAIL_RAM_MB,
  "gpu_model": $(json_str "$GPU_MODEL"),
  "gpu_vram_mb": $GPU_VRAM_MB,
  "disk_workdir_avail_mb": $DISK_WORKDIR_AVAIL_MB,
  "disk_home_avail_mb": $DISK_HOME_AVAIL_MB,
  "go_version": $(json_str "$GO_VER"),
  "go_path": $(json_str "$GO_BIN"),
  "go_in_home_warning": $GO_IN_HOME,
  "git_version": $(json_str "$GIT_VER"),
  "tailscale_version": $(json_str "$TAILSCALE_BIN"),
  "tailscale_state": $(json_str "$TAILSCALE_STATE"),
  "tailscale_ipv4": $(json_str "$TAILSCALE_IP"),
  "docker": $(json_str "$DOCKER_VER"),
  "docker_daemon_reachable": $DOCKER_DAEMON,
  "podman": $(json_str "$PODMAN_VER"),
  "ns_tools_present": $NS_TOOLS,
  "user_namespace_ready": $USERNS_WORKS,
  "user_namespace_note": $(json_str "$USERNS_NOTE"),
  "apparmor_restrict_unprivileged_userns": $(json_str "$APPARMOR_RESTRICT_USERNS"),
  "unprivileged_userns_clone": $(json_str "$UNPRIV_USERNS_CLONE"),
  "cgroup_v2_present": $CGROUP_V2_PRESENT,
  "cgroup_v2_controllers": $(json_str "$CGROUP_CONTROLLERS"),
  "cgroup_v2_delegated": $CGROUP_DELEGATED,
  "cgroup_note": $(json_str "$CGROUP_NOTE"),
  "cli_codex": $(json_str "$CODEX_STATUS"),
  "cli_agy": $(json_str "$AGY_STATUS"),
  "cli_copilot": $(json_str "$COPILOT_STATUS"),
  "clock_skew_sec": $CLOCK_SKEW_SEC
}
JSON
else
  echo "HAISE P4B Read-Only Node Discovery ($LOCAL_UTC_ISO)"
  echo "  Host / OS:     $HOST_NAME | $OS_PRETTY | wsl_mode=$WSL_MODE | arch=$ARCH_NAME"
  echo "  CPU:           $CPU_MODEL (${CPU_CORES} logical CPUs)"
  echo "  Memory:        ${AVAIL_RAM_MB} MB avail / ${TOTAL_RAM_MB} MB total"
  echo "  GPU:           $GPU_MODEL (${GPU_VRAM_MB} MB VRAM)"
  echo "  Storage Free:  workdir=${DISK_WORKDIR_AVAIL_MB} MB | HOME=${DISK_HOME_AVAIL_MB} MB"
  echo "  Go / Git:      go=$GO_VER (${GO_BIN:-missing}) | git=$GIT_VER"
  if [[ "$GO_IN_HOME" == "true" ]]; then
    echo "  WARNING:       Go is installed under HOME ($GO_BIN); linux-ns excludes /home — install Go under /usr/local/go"
  fi
  echo "  Tailscale:     version=$TAILSCALE_BIN | state=$TAILSCALE_STATE | ipv4=${TAILSCALE_IP:-none}"
  echo "  Containers:    docker=[$DOCKER_VER] daemon=$DOCKER_DAEMON | podman=[$PODMAN_VER]"
  echo "  Namespaces:    tools=$NS_TOOLS | userns_ready=$USERNS_WORKS ($USERNS_NOTE) | apparmor_restrict=$APPARMOR_RESTRICT_USERNS | userns_clone=$UNPRIV_USERNS_CLONE"
  echo "  Cgroup v2:     present=$CGROUP_V2_PRESENT | delegated=$CGROUP_DELEGATED | controllers=[$CGROUP_CONTROLLERS] | $CGROUP_NOTE"
  echo "  Provider CLIs: codex=$CODEX_STATUS | agy=$AGY_STATUS | copilot=$COPILOT_STATUS"
  if [[ "$CLOCK_SKEW_SEC" == "null" ]]; then
    if [[ -n "$CP_URL" ]]; then
      echo "  Clock Skew:    unavailable (check --control-plane / --ca-cert)"
    else
      echo "  Clock Skew:    not_checked (pass --control-plane URL to compare)"
    fi
  else
    echo "  Clock Skew:    ${CLOCK_SKEW_SEC}s vs CP"
  fi
fi
