<#
.SYNOPSIS
Windows PowerShell 5.1-compatible one-command HAISE Control Plane launcher and diagnostic verifier for Lenovo Legion 5 (Windows 11 + WSL2 Ubuntu 24.04).

.DESCRIPTION
Starts or attaches to the WSL2 HAISE Control Plane while preserving existing SQLite state (haise.db),
operator credentials (auth.token), and PKI certificates/keys (never silently overwrites keys/certs).
Verifies binary SHA-256, X.509 validity and Windows CA trust, unauthenticated fail-closed 401 boundaries,
query-string SSE token rejection, and all authenticated dashboard API routes without ever printing bearer tokens.

NOTE: Designed for Windows PowerShell 5.1+. Physical Windows 11 execution remains
P4B1_HOTFIX_CANDIDATE_PHYSICAL_VALIDATION_PENDING until verified directly on the physical Legion host.

.EXAMPLE
powershell -NoProfile -ExecutionPolicy Bypass -File .\scripts\p4b_legion_launcher.ps1

.EXAMPLE
powershell -NoProfile -ExecutionPolicy Bypass -File .\scripts\p4b_legion_launcher.ps1 -StatusOnly

.EXAMPLE
powershell -NoProfile -ExecutionPolicy Bypass -File .\scripts\p4b_legion_launcher.ps1 -InstallUserRootCA -OpenBrowser
#>
param(
    [string]$Distro = "",
    [string]$BinaryPath = "/usr/local/bin/haise",
    [string]$ExpectedSha256 = "b947cfac42f01e46d90e6f03cffe5da6d94c94478282b24c92df2cd061031f1b",
    [string]$DataDir = '$HOME/.haise-cp',
    [string]$PkiDir = '$HOME/.haise-cp/pki',
    [string]$Listen = "127.0.0.1:8443",
    [int]$Workers = 1,
    [int]$LocalWorkers = 0,
    [string]$ProviderPolicy = "mock",
    [string]$NodeName = "legion-cp",
    [switch]$StatusOnly,
    [switch]$Stop,
    [switch]$InstallUserRootCA,
    [switch]$OpenBrowser
)

Set-StrictMode -Version Latest
$ErrorActionPreference = "Stop"

function Write-Section([string]$Title) {
    Write-Host ""
    Write-Host ("=== " + $Title + " ===") -ForegroundColor Cyan
}

function Write-Ok([string]$Msg) {
    Write-Host ("  [OK]   " + $Msg) -ForegroundColor Green
}

function Write-WarnLine([string]$Msg) {
    Write-Host ("  [WARN] " + $Msg) -ForegroundColor Yellow
}

function Write-FailLine([string]$Msg) {
    Write-Host ("  [FAIL] " + $Msg) -ForegroundColor Red
}

function Format-BashSingleQuote([string]$Val) {
    return "'" + ($Val -replace "'", "'""'""'") + "'"
}

function Invoke-WslBash([string]$ScriptBody, [hashtable]$EnvVars, [string]$TargetDistro) {
    $lines = New-Object System.Collections.Generic.List[string]
    if ($EnvVars) {
        foreach ($key in $EnvVars.Keys) {
            $lines.Add("export " + $key + "=" + (Format-BashSingleQuote ([string]$EnvVars[$key])))
        }
    }
    $lines.Add($ScriptBody)
    $fullScript = ($lines -join "`n") + "`n"
    $encoded = [Convert]::ToBase64String([System.Text.Encoding]::UTF8.GetBytes($fullScript))

    $wslArgs = @()
    if ($TargetDistro -ne "") {
        $wslArgs += @("-d", $TargetDistro)
    }
    $wslArgs += @("--", "bash", "-lc", ("printf '%s' '" + $encoded + "' | base64 -d | bash"))

    $prevErr = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    $output = & wsl.exe @wslArgs 2>&1
    $code = $LASTEXITCODE
    $ErrorActionPreference = $prevErr
    return [PSCustomObject]@{
        ExitCode = $code
        Output   = ($output | Out-String).Trim()
    }
}

# Validate initial cluster policy invariants
if ($Workers -lt 1 -or $Workers -gt 4) {
    Write-FailLine ("Invalid -Workers value: " + $Workers + " (allowed: 1..4)")
    exit 2
}
if ($LocalWorkers -lt 0 -or $LocalWorkers -gt $Workers) {
    Write-FailLine ("Invalid -LocalWorkers value: " + $LocalWorkers + " (must be 0.." + $Workers + ")")
    exit 2
}
if ($Listen -notmatch "^([^:]+):(\d+)$") {
    Write-FailLine ("Invalid -Listen format (expected host:port): " + $Listen)
    exit 2
}
$ListenHost = $Matches[1]
$ListenPort = [int]$Matches[2]
$ApiBase = "https://" + $ListenHost + ":" + $ListenPort

Write-Section "1. WSL2 Environment & Distro Verification"
if (-not (Get-Command wsl.exe -ErrorAction SilentlyContinue)) {
    Write-FailLine "wsl.exe not found. HAISE Control Plane requires WSL2 Linux on Windows hosts."
    exit 1
}

$prevEnc = [Console]::OutputEncoding
[Console]::OutputEncoding = [System.Text.Encoding]::Unicode
$rawWslList = & wsl.exe -l -v 2>$null
[Console]::OutputEncoding = $prevEnc
if ($LASTEXITCODE -ne 0 -or -not $rawWslList) {
    Write-FailLine "Unable to query WSL distributions via 'wsl.exe -l -v'."
    exit 1
}

$distros = @()
foreach ($line in $rawWslList) {
    $clean = ($line -replace "`0", "").Trim()
    if ($clean -eq "" -or $clean -match "^NAME\s+") { continue }
    $isDef = $false
    if ($clean.StartsWith("*")) {
        $isDef = $true
        $clean = $clean.Substring(1).Trim()
    }
    $parts = $clean -split "\s+"
    if ($parts.Length -ge 3) {
        $distros += [PSCustomObject]@{
            Name      = $parts[0]
            State     = $parts[1]
            Version   = $parts[2]
            IsDefault = $isDef
        }
    }
}

$selectedDistro = $null
if ($Distro -ne "") {
    $selectedDistro = $distros | Where-Object { $_.Name -eq $Distro } | Select-Object -First 1
    if (-not $selectedDistro) {
        Write-FailLine ("Requested WSL distro not found: " + $Distro)
        exit 1
    }
} else {
    $selectedDistro = $distros | Where-Object { $_.Version -eq "2" -and $_.Name -like "Ubuntu*" } | Select-Object -First 1
    if (-not $selectedDistro) {
        $selectedDistro = $distros | Where-Object { $_.Version -eq "2" -and $_.IsDefault } | Select-Object -First 1
    }
    if (-not $selectedDistro) {
        $selectedDistro = $distros | Where-Object { $_.Version -eq "2" } | Select-Object -First 1
    }
}

if (-not $selectedDistro) {
    Write-FailLine "No WSL2 Linux distribution found. Install Ubuntu 24.04 on WSL2 before running HAISE Control Plane."
    exit 1
}
if ($selectedDistro.Version -ne "2") {
    Write-FailLine ("Selected WSL distro '" + $selectedDistro.Name + "' is WSL" + $selectedDistro.Version + "; WSL2 is required.")
    exit 1
}
$TargetDistro = $selectedDistro.Name
Write-Ok ("Using WSL2 distro: " + $TargetDistro + " (state=" + $selectedDistro.State + ", policy: workers=" + $Workers + ", local_workers=" + $LocalWorkers + ", provider=" + $ProviderPolicy + ", listen=" + $Listen + ")")

if ($Stop) {
    Write-Section "Stopping Running WSL2 HAISE Control Plane"
    $stopScript = @'
set -euo pipefail
PIDS="$(pgrep -f 'haise serve' || true)"
if [ -z "$PIDS" ]; then
  echo "NO_RUNNING_SERVER"
  exit 0
fi
for p in $PIDS; do
  kill -TERM "$p" 2>/dev/null || true
done
sleep 1
REMAIN="$(pgrep -f 'haise serve' || true)"
if [ -n "$REMAIN" ]; then
  echo "STILL_RUNNING=$REMAIN"
  exit 1
fi
echo "STOPPED_CLEANLY"
'@
    $resStop = Invoke-WslBash -ScriptBody $stopScript -EnvVars @{} -TargetDistro $TargetDistro
    Write-Host ("  " + $resStop.Output)
    exit $resStop.ExitCode
}

Write-Section "2. Binary Integrity, Existing State & PKI Checks (Non-Destructive)"
$prepScript = @'
set -euo pipefail
BIN="$HAISE_BIN_REQ"
if [ ! -x "$BIN" ]; then
  if [ -x "$HOME/.local/bin/haise" ]; then
    BIN="$HOME/.local/bin/haise"
  elif command -v haise >/dev/null 2>&1; then
    BIN="$(command -v haise)"
  else
    echo "ERR_NO_BINARY=$BIN"
    exit 10
  fi
fi

DATA_DIR="${HAISE_DATA_DIR_REQ//\$HOME/$HOME}"
PKI_DIR="${HAISE_PKI_DIR_REQ//\$HOME/$HOME}"
mkdir -p "$DATA_DIR" "$PKI_DIR"
chmod 700 "$DATA_DIR" "$PKI_DIR"

VER="$("$BIN" version 2>/dev/null || echo unknown)"
SHA="$(sha256sum "$BIN" | awk '{print $1}')"
DB_EXISTS="false"
DB_BYTES="0"
if [ -f "$DATA_DIR/haise.db" ]; then
  DB_EXISTS="true"
  DB_BYTES="$(stat -c '%s' "$DATA_DIR/haise.db")"
fi
TOK_EXISTS="false"
TOK_MODE="none"
TOK_LEN="0"
if [ -f "$DATA_DIR/auth.token" ]; then
  TOK_EXISTS="true"
  TOK_MODE="$(stat -c '%a' "$DATA_DIR/auth.token")"
  TOK_LEN="$(tr -d '\r\n' < "$DATA_DIR/auth.token" | wc -c | tr -d ' ')"
fi

PKI_CREATED="false"
if [ ! -f "$PKI_DIR/ca.crt" ] && [ ! -f "$PKI_DIR/server.crt" ] && [ ! -f "$PKI_DIR/server.key" ]; then
  "$BIN" pki generate --dir "$PKI_DIR" --hosts "${HAISE_LISTEN_HOST},127.0.0.1,localhost" >/dev/null
  PKI_CREATED="true"
elif [ ! -f "$PKI_DIR/ca.crt" ] || [ ! -f "$PKI_DIR/server.crt" ] || [ ! -f "$PKI_DIR/server.key" ]; then
  echo "ERR_PARTIAL_PKI=$PKI_DIR (refusing to overwrite partial PKI files silently)"
  exit 11
fi

CERT_NOT_AFTER="unknown"
CERT_EXPIRED="unknown"
CERT_SANS="unknown"
if command -v openssl >/dev/null 2>&1; then
  CERT_NOT_AFTER="$(openssl x509 -in "$PKI_DIR/server.crt" -noout -enddate 2>/dev/null | sed 's/^notAfter=//')"
  if openssl x509 -in "$PKI_DIR/server.crt" -noout -checkend 0 >/dev/null 2>&1; then
    CERT_EXPIRED="false"
  else
    CERT_EXPIRED="true"
  fi
  CERT_SANS="$(openssl x509 -in "$PKI_DIR/server.crt" -noout -ext subjectAltName 2>/dev/null | tr '\n' ' ' | sed 's/  */ /g')"
fi

CA_B64="$(base64 -w0 "$PKI_DIR/ca.crt" 2>/dev/null || base64 "$PKI_DIR/ca.crt" | tr -d '\n')"

echo "RESOLVED_BIN=$BIN"
echo "BIN_VERSION=$VER"
echo "BIN_SHA256=$SHA"
echo "RESOLVED_DATA_DIR=$DATA_DIR"
echo "RESOLVED_PKI_DIR=$PKI_DIR"
echo "DB_EXISTS=$DB_EXISTS"
echo "DB_BYTES=$DB_BYTES"
echo "TOK_EXISTS=$TOK_EXISTS"
echo "TOK_MODE=$TOK_MODE"
echo "TOK_LEN=$TOK_LEN"
echo "PKI_CREATED=$PKI_CREATED"
echo "CERT_NOT_AFTER=$CERT_NOT_AFTER"
echo "CERT_EXPIRED=$CERT_EXPIRED"
echo "CERT_SANS=$CERT_SANS"
echo "CA_B64=$CA_B64"
'@

$prepRes = Invoke-WslBash -ScriptBody $prepScript -EnvVars @{
    HAISE_BIN_REQ      = $BinaryPath
    HAISE_DATA_DIR_REQ = $DataDir
    HAISE_PKI_DIR_REQ  = $PkiDir
    HAISE_LISTEN_HOST  = $ListenHost
} -TargetDistro $TargetDistro

if ($prepRes.ExitCode -ne 0) {
    Write-FailLine ("Pre-flight binary/PKI check failed (exit " + $prepRes.ExitCode + "): " + $prepRes.Output)
    exit 1
}

$meta = @{}
foreach ($ln in ($prepRes.Output -split "`r?`n")) {
    $idx = $ln.IndexOf("=")
    if ($idx -gt 0) {
        $k = $ln.Substring(0, $idx).Trim()
        $v = $ln.Substring($idx + 1).Trim()
        $meta[$k] = $v
    }
}

$ResolvedBin = $meta["RESOLVED_BIN"]
$BinSha = $meta["BIN_SHA256"]
Write-Ok ("Binary: " + $ResolvedBin + " (" + $meta["BIN_VERSION"] + ")")
Write-Ok ("Binary SHA-256: " + $BinSha)
if ($ExpectedSha256 -ne "") {
    if ($BinSha.ToLowerInvariant() -ne $ExpectedSha256.ToLowerInvariant()) {
        Write-FailLine ("Binary SHA-256 mismatch! Expected=" + $ExpectedSha256 + " Actual=" + $BinSha)
        exit 1
    }
    Write-Ok "Binary SHA-256 matches expected release reference."
}

if ($meta["DB_EXISTS"] -eq "true") {
    Write-Ok ("Preserved existing SQLite DB (" + $meta["DB_BYTES"] + " bytes) at " + $meta["RESOLVED_DATA_DIR"] + "/haise.db")
} else {
    Write-WarnLine ("SQLite DB does not exist yet; will be initialized on first start at " + $meta["RESOLVED_DATA_DIR"] + "/haise.db")
}

if ($meta["TOK_EXISTS"] -eq "true") {
    Write-Ok ("Preserved existing auth.token (length=" + $meta["TOK_LEN"] + ", mode=" + $meta["TOK_MODE"] + "; value redacted)")
    if ($meta["TOK_MODE"] -ne "600") {
        Write-WarnLine ("auth.token permissions are " + $meta["TOK_MODE"] + "; expected 600.")
    }
} else {
    Write-WarnLine "auth.token not present yet; haise serve will generate a 0600 64-char token on startup."
}

if ($meta["PKI_CREATED"] -eq "true") {
    Write-Ok ("Generated fresh local PKI in " + $meta["RESOLVED_PKI_DIR"])
} else {
    Write-Ok ("Preserved existing PKI in " + $meta["RESOLVED_PKI_DIR"] + " (never silently overwritten)")
}
Write-Ok ("Server cert NotAfter: " + $meta["CERT_NOT_AFTER"] + " | Expired=" + $meta["CERT_EXPIRED"])
Write-Ok ("Server cert SANs: " + $meta["CERT_SANS"])
if ($meta["CERT_EXPIRED"] -eq "true") {
    Write-FailLine ("Server TLS certificate has EXPIRED (" + $meta["CERT_NOT_AFTER"] + "). Explicitly rotate via WSL2: haise pki generate --dir " + $meta["RESOLVED_PKI_DIR"] + " --hosts '" + $ListenHost + ",127.0.0.1,localhost' --valid-days 30 --force")
    exit 1
}

Write-Section "3. Windows Certificate Trust Check (Public ca.crt Only)"
$caBytes = [Convert]::FromBase64String($meta["CA_B64"])
$caCert = New-Object System.Security.Cryptography.X509Certificates.X509Certificate2 (,$caBytes)
$caThumb = $caCert.Thumbprint

$trustedUser = $false
$trustedMachine = $false
$userStore = New-Object System.Security.Cryptography.X509Certificates.X509Store("Root", "CurrentUser")
try {
    $userStore.Open([System.Security.Cryptography.X509Certificates.OpenFlags]::ReadOnly)
    $found = $userStore.Certificates.Find([System.Security.Cryptography.X509Certificates.X509FindType]::FindByThumbprint, $caThumb, $false)
    if ($found.Count -gt 0) { $trustedUser = $true }
} finally {
    $userStore.Close()
}
$machStore = New-Object System.Security.Cryptography.X509Certificates.X509Store("Root", "LocalMachine")
try {
    $machStore.Open([System.Security.Cryptography.X509Certificates.OpenFlags]::ReadOnly)
    $foundM = $machStore.Certificates.Find([System.Security.Cryptography.X509Certificates.X509FindType]::FindByThumbprint, $caThumb, $false)
    if ($foundM.Count -gt 0) { $trustedMachine = $true }
} finally {
    $machStore.Close()
}

if (-not $trustedUser -and -not $trustedMachine -and $InstallUserRootCA) {
    Write-WarnLine ("Installing public ca.crt (Thumbprint=" + $caThumb + ") into CurrentUser\Root store...")
    $userStoreWrite = New-Object System.Security.Cryptography.X509Certificates.X509Store("Root", "CurrentUser")
    try {
        $userStoreWrite.Open([System.Security.Cryptography.X509Certificates.OpenFlags]::ReadWrite)
        $userStoreWrite.Add($caCert)
        $trustedUser = $true
        Write-Ok "Imported public ca.crt into CurrentUser\Root."
    } finally {
        $userStoreWrite.Close()
    }
}

if ($trustedUser -or $trustedMachine) {
    Write-Ok ("Public CA trusted in Windows Root store (CurrentUser=" + $trustedUser + ", LocalMachine=" + $trustedMachine + ", Thumbprint=" + $caThumb + ")")
    Write-WarnLine "Note: Windows curl.exe (Schannel) still returns CRYPT_E_NO_REVOCATION_CHECK (0x80092012) for local CAs without CDP/OCSP. Use WSL2 OpenSSL curl/haise CLI (verified below) or Tailscale HTTPS certs for Schannel clients."
} else {
    Write-WarnLine ("Public CA (Thumbprint=" + $caThumb + ") is NOT yet in Windows Root store. Chrome will warn until trusted. Re-run with -InstallUserRootCA to import public ca.crt into CurrentUser\Root (or use 'tailscale cert' for Tailscale MagicDNS).")
}

Write-Section "4. Control Plane Process Lifecycle (No Duplicate Servers)"
$startFlag = "1"
if ($StatusOnly) { $startFlag = "0" }

$launchScript = @'
set -euo pipefail
EXISTING_PIDS="$(pgrep -f 'haise serve' || true)"
if [ -n "$EXISTING_PIDS" ]; then
  MATCH_PID=""
  for p in $EXISTING_PIDS; do
    CMD="$(tr '\0' ' ' < "/proc/$p/cmdline" 2>/dev/null || true)"
    if [[ "$CMD" == *"--listen $HAISE_LISTEN"* ]] || [[ "$CMD" == *"--listen=$HAISE_LISTEN"* ]]; then
      MATCH_PID="$p"
      break
    fi
  done
  if [ -n "$MATCH_PID" ]; then
    echo "SERVER_STATE=ALREADY_RUNNING"
    echo "SERVER_PID=$MATCH_PID"
    exit 0
  else
    echo "ERR_CONFLICTING_HAISE_SERVE=$EXISTING_PIDS"
    exit 20
  fi
fi

if ss -ltn 2>/dev/null | awk '{print $4}' | grep -q ":${HAISE_PORT}$"; then
  echo "ERR_PORT_IN_USE=$HAISE_PORT"
  exit 21
fi

if [ "$HAISE_START_IF_DOWN" = "0" ]; then
  echo "SERVER_STATE=STOPPED"
  exit 22
fi

nohup "$HAISE_BIN" serve \
  --listen "$HAISE_LISTEN" \
  --data-dir "$HAISE_DATA_DIR" \
  --workers "$HAISE_WORKERS" \
  --local-workers "$HAISE_LOCAL_WORKERS" \
  --node-role control_plane \
  --node-name "$HAISE_NODE_NAME" \
  --heartbeat-timeout 20s \
  --lease-ttl 30s \
  --tls-cert "$HAISE_PKI_DIR/server.crt" \
  --tls-key "$HAISE_PKI_DIR/server.key" \
  </dev/null >>"$HAISE_DATA_DIR/cp.log" 2>&1 &
NEW_PID=$!

for _ in $(seq 1 100); do
  if ! kill -0 "$NEW_PID" 2>/dev/null; then
    echo "ERR_SERVER_EXITED_EARLY"
    tail -n 20 "$HAISE_DATA_DIR/cp.log" 2>/dev/null | sed -E 's/Bearer [A-Za-z0-9._~+\/=-]+/Bearer [REDACTED]/g; s/[0-9a-f]{48,}/[REDACTED]/g' || true
    exit 23
  fi
  if [ -s "$HAISE_DATA_DIR/auth.token" ] && ss -ltn 2>/dev/null | awk '{print $4}' | grep -q ":${HAISE_PORT}$"; then
    break
  fi
  sleep 0.15
done

if ! kill -0 "$NEW_PID" 2>/dev/null; then
  echo "ERR_SERVER_EXITED_EARLY"
  exit 23
fi
echo "SERVER_STATE=STARTED"
echo "SERVER_PID=$NEW_PID"
'@

$launchRes = Invoke-WslBash -ScriptBody $launchScript -EnvVars @{
    HAISE_BIN           = $ResolvedBin
    HAISE_DATA_DIR      = $meta["RESOLVED_DATA_DIR"]
    HAISE_PKI_DIR       = $meta["RESOLVED_PKI_DIR"]
    HAISE_LISTEN        = $Listen
    HAISE_PORT          = [string]$ListenPort
    HAISE_WORKERS       = [string]$Workers
    HAISE_LOCAL_WORKERS = [string]$LocalWorkers
    HAISE_NODE_NAME     = $NodeName
    HAISE_START_IF_DOWN = $startFlag
} -TargetDistro $TargetDistro

if ($launchRes.ExitCode -ne 0) {
    Write-FailLine ("Control Plane startup/attachment failed (exit " + $launchRes.ExitCode + "):")
    Write-Host $launchRes.Output
    exit 1
}

$srvMeta = @{}
foreach ($ln in ($launchRes.Output -split "`r?`n")) {
    $idx = $ln.IndexOf("=")
    if ($idx -gt 0) {
        $srvMeta[$ln.Substring(0, $idx).Trim()] = $ln.Substring($idx + 1).Trim()
    }
}
Write-Ok ("Control Plane state: " + $srvMeta["SERVER_STATE"] + " (WSL2 PID=" + $srvMeta["SERVER_PID"] + ", listen=" + $Listen + ")")

Write-Section "5. Sanitized TLS 1.3 API & Dashboard Route Verification (WSL2 OpenSSL)"
$diagScript = @'
set -euo pipefail
TOK_FILE="$HAISE_DATA_DIR/auth.token"
CA_CERT="$HAISE_PKI_DIR/ca.crt"

if [ ! -r "$TOK_FILE" ]; then
  echo "ERR_NO_TOKEN_FILE"
  exit 30
fi
TOK_LEN="$(tr -d '\r\n' < "$TOK_FILE" | wc -c | tr -d ' ')"
TOK_MODE="$(stat -c '%a' "$TOK_FILE")"

CURL_CFG="$(mktemp)"
trap 'rm -f "$CURL_CFG"' EXIT
chmod 600 "$CURL_CFG"
printf 'header = "Authorization: Bearer %s"\n' "$(tr -d '\r\n' < "$TOK_FILE")" > "$CURL_CFG"

UI_CODE="$(curl -s --tlsv1.3 --cacert "$CA_CERT" -o /dev/null -w '%{http_code}' "$HAISE_API/")"
UNAUTH_HEALTH="$(curl -s --tlsv1.3 --cacert "$CA_CERT" -o /dev/null -w '%{http_code}' "$HAISE_API/api/v1/health")"
UNAUTH_EVENTS="$(curl -s --tlsv1.3 --cacert "$CA_CERT" -o /dev/null -w '%{http_code}' "$HAISE_API/api/v1/events")"
QS_EVENTS="$(curl -s --tlsv1.3 --cacert "$CA_CERT" -o /dev/null -w '%{http_code}' "$HAISE_API/api/v1/events?token=invalid_query_probe")"

AUTH_HEALTH_JSON="$(curl -sf --tlsv1.3 --cacert "$CA_CERT" -K "$CURL_CFG" "$HAISE_API/api/v1/health")"
AUTH_POOL_CODE="$(curl -s --tlsv1.3 --cacert "$CA_CERT" -K "$CURL_CFG" -o /dev/null -w '%{http_code}' "$HAISE_API/api/v1/pool")"
AUTH_PROJ_CODE="$(curl -s --tlsv1.3 --cacert "$CA_CERT" -K "$CURL_CFG" -o /dev/null -w '%{http_code}' "$HAISE_API/api/v1/projects")"
AUTH_TASK_CODE="$(curl -s --tlsv1.3 --cacert "$CA_CERT" -K "$CURL_CFG" -o /dev/null -w '%{http_code}' "$HAISE_API/api/v1/tasks")"
AUTH_CLUST_CODE="$(curl -s --tlsv1.3 --cacert "$CA_CERT" -K "$CURL_CFG" -o /dev/null -w '%{http_code}' "$HAISE_API/api/v1/cluster")"

export HAISE_CA_CERT="$CA_CERT"
CLI_STATUS="$("$HAISE_BIN" status --api "$HAISE_API" --data-dir "$HAISE_DATA_DIR" 2>&1 || true)"

HEALTH_STATUS="unknown"
RSS_MB="unknown"
ACT_WORKERS="unknown"
REQ_WORKERS="unknown"
if command -v jq >/dev/null 2>&1; then
  HEALTH_STATUS="$(jq -r '.status // "unknown"' <<<"$AUTH_HEALTH_JSON")"
  RSS_MB="$(jq -r '((.resources.process_rss_mb // 0) * 10 | floor) / 10' <<<"$AUTH_HEALTH_JSON")"
  ACT_WORKERS="$(jq -r '.pool.active_workers // 0' <<<"$AUTH_HEALTH_JSON")"
  REQ_WORKERS="$(jq -r '.pool.requested_concurrency // 0' <<<"$AUTH_HEALTH_JSON")"
fi

echo "TOK_LEN=$TOK_LEN"
echo "TOK_MODE=$TOK_MODE"
echo "UI_CODE=$UI_CODE"
echo "UNAUTH_HEALTH=$UNAUTH_HEALTH"
echo "UNAUTH_EVENTS=$UNAUTH_EVENTS"
echo "QS_EVENTS=$QS_EVENTS"
echo "AUTH_POOL_CODE=$AUTH_POOL_CODE"
echo "AUTH_PROJ_CODE=$AUTH_PROJ_CODE"
echo "AUTH_TASK_CODE=$AUTH_TASK_CODE"
echo "AUTH_CLUST_CODE=$AUTH_CLUST_CODE"
echo "HEALTH_STATUS=$HEALTH_STATUS"
echo "RSS_MB=$RSS_MB"
echo "ACT_WORKERS=$ACT_WORKERS"
echo "REQ_WORKERS=$REQ_WORKERS"
if grep -q '"status": "ok"' <<<"$CLI_STATUS" || grep -q '"status":"ok"' <<<"$CLI_STATUS"; then
  echo "CLI_STATUS_OK=true"
else
  echo "CLI_STATUS_OK=false"
fi
'@

$diagRes = Invoke-WslBash -ScriptBody $diagScript -EnvVars @{
    HAISE_BIN      = $ResolvedBin
    HAISE_DATA_DIR = $meta["RESOLVED_DATA_DIR"]
    HAISE_PKI_DIR  = $meta["RESOLVED_PKI_DIR"]
    HAISE_API      = $ApiBase
} -TargetDistro $TargetDistro

if ($diagRes.ExitCode -ne 0) {
    Write-FailLine ("API diagnostic check failed (exit " + $diagRes.ExitCode + "): " + $diagRes.Output)
    exit 1
}

$d = @{}
foreach ($ln in ($diagRes.Output -split "`r?`n")) {
    $idx = $ln.IndexOf("=")
    if ($idx -gt 0) {
        $d[$ln.Substring(0, $idx).Trim()] = $ln.Substring($idx + 1).Trim()
    }
}

$allOk = $true
if ($d["UI_CODE"] -eq "200") { Write-Ok "GET / (Dashboard HTML): HTTP 200" } else { Write-FailLine ("GET /: HTTP " + $d["UI_CODE"]); $allOk = $false }
if ($d["UNAUTH_HEALTH"] -eq "401") { Write-Ok "Unauthenticated GET /api/v1/health: HTTP 401 (fail-closed)" } else { Write-FailLine ("Unauthenticated /api/v1/health: HTTP " + $d["UNAUTH_HEALTH"]); $allOk = $false }
if ($d["UNAUTH_EVENTS"] -eq "401") { Write-Ok "Unauthenticated GET /api/v1/events: HTTP 401 (fail-closed)" } else { Write-FailLine ("Unauthenticated /api/v1/events: HTTP " + $d["UNAUTH_EVENTS"]); $allOk = $false }
if ($d["QS_EVENTS"] -eq "401") { Write-Ok "Query-string GET /api/v1/events?token=...: HTTP 401 (URL token rejected)" } else { Write-FailLine ("Query-string /api/v1/events: HTTP " + $d["QS_EVENTS"]); $allOk = $false }
if ($d["HEALTH_STATUS"] -eq "ok") { Write-Ok ("Authenticated GET /api/v1/health: status=ok | RSS=" + $d["RSS_MB"] + " MiB | local_workers=" + $d["ACT_WORKERS"] + "/" + $d["REQ_WORKERS"]) } else { Write-FailLine ("Authenticated /api/v1/health status=" + $d["HEALTH_STATUS"]); $allOk = $false }
if ($d["AUTH_POOL_CODE"] -eq "200" -and $d["AUTH_PROJ_CODE"] -eq "200" -and $d["AUTH_TASK_CODE"] -eq "200" -and $d["AUTH_CLUST_CODE"] -eq "200") {
    Write-Ok "Dashboard routes (/pool, /projects, /tasks, /cluster): all HTTP 200"
} else {
    Write-FailLine ("Dashboard routes status: pool=" + $d["AUTH_POOL_CODE"] + " projects=" + $d["AUTH_PROJ_CODE"] + " tasks=" + $d["AUTH_TASK_CODE"] + " cluster=" + $d["AUTH_CLUST_CODE"])
    $allOk = $false
}
if ($d["CLI_STATUS_OK"] -eq "true") { Write-Ok "CLI 'haise status': status=ok (exit 0)" } else { Write-FailLine "CLI 'haise status' did not report status=ok"; $allOk = $false }

Write-Section "6. Operator Next Step (No Secrets Printed)"
Write-Host ("  Dashboard URL:   " + $ApiBase + "/")
Write-Host ("  Operator Token:  " + $meta["RESOLVED_DATA_DIR"] + "/auth.token (length=" + $d["TOK_LEN"] + ", mode=" + $d["TOK_MODE"] + "; copy directly to clipboard without printing)")
Write-Host ("  Copy to Clip:    wsl -d " + $TargetDistro + " -- bash -lc 'tr -d ""\r\n"" < """ + $meta["RESOLVED_DATA_DIR"] + "/auth.token"" | clip.exe'")

if (-not $allOk) {
    Write-FailLine "One or more diagnostic gates failed."
    exit 1
}

if ($OpenBrowser) {
    Start-Process ($ApiBase + "/")
}

Write-Ok "HAISE P4B.1 Legion Control Plane launcher checks PASSED."
exit 0
