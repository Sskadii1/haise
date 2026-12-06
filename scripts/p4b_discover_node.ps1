<#
.SYNOPSIS
Read-only hardware, WSL2, container, and toolchain discovery for HAISE P4B Windows hosts.
.DESCRIPTION
Collects OS, CPU, RAM, GPU/VRAM, disk space, WSL status, Go, Git, Tailscale, Docker, Podman,
and provider CLI presence without installing software or printing secrets, tokens, keys, or full env dumps.
#>
param(
    [switch]$Json
)

$ErrorActionPreference = 'SilentlyContinue'

$os = Get-CimInstance Win32_OperatingSystem
$cs = Get-CimInstance Win32_ComputerSystem
$cpu = Get-CimInstance Win32_Processor | Select-Object -First 1
$gpus = @(Get-CimInstance Win32_VideoController)

$gpuDesc = "none"
$gpuVramMB = 0
if (Get-Command nvidia-smi -ErrorAction SilentlyContinue) {
    $nv = (& nvidia-smi --query-gpu=name,memory.total --format=csv,noheader,nounits 2>$null | Select-Object -First 1)
    if ($nv) {
        $parts = $nv -split ','
        $gpuDesc = $parts[0].Trim()
        if ($parts.Length -gt 1 -and ($parts[1].Trim() -match '^\d+$')) {
            $gpuVramMB = [int64]$parts[1].Trim()
        }
    }
}
if ($gpuDesc -eq "none" -and $gpus.Count -gt 0) {
    $firstGpu = $gpus | Select-Object -First 1
    $gpuDesc = $firstGpu.Name
    if ($firstGpu.AdapterRAM) {
        $gpuVramMB = [math]::Round([int64]$firstGpu.AdapterRAM / 1MB)
    }
}

$totalRamMB = if ($os.TotalVisibleMemorySize) { [math]::Round([int64]$os.TotalVisibleMemorySize / 1KB) } else { 0 }
$availRamMB = if ($os.FreePhysicalMemory) { [math]::Round([int64]$os.FreePhysicalMemory / 1KB) } else { 0 }

$disks = @(Get-CimInstance Win32_LogicalDisk -Filter "DriveType=3" | ForEach-Object {
    [PSCustomObject]@{
        drive = $_.DeviceID
        free_gb = [math]::Round(($_.FreeSpace / 1GB), 2)
        total_gb = [math]::Round(($_.Size / 1GB), 2)
    }
})

$wslAvailable = $false
$wslDistros = @()
if (Get-Command wsl.exe -ErrorAction SilentlyContinue) {
    $wslAvailable = $true
    $prevEnc = [Console]::OutputEncoding
    [Console]::OutputEncoding = [System.Text.Encoding]::Unicode
    $rawList = & wsl.exe -l -v 2>$null
    [Console]::OutputEncoding = $prevEnc
    if ($rawList) {
        $wslDistros = @($rawList | Where-Object { $_ -and ($_ -notmatch '^\s*NAME\s+') } | ForEach-Object { $_.Trim() } | Where-Object { $_ -ne "" })
    }
}

function Probe-ToolVersion([string]$cmd, [string[]]$cmdArgs) {
    if (-not (Get-Command $cmd -ErrorAction SilentlyContinue)) {
        return "missing"
    }
    $out = (& $cmd @cmdArgs 2>$null | Select-Object -First 1)
    if ($out) { return $out.ToString().Trim() }
    return "installed"
}

$goVer = Probe-ToolVersion "go" @("version")
$gitVer = Probe-ToolVersion "git" @("--version")
$tsVer = Probe-ToolVersion "tailscale" @("version")
$dockerVer = Probe-ToolVersion "docker" @("--version")
$podmanVer = Probe-ToolVersion "podman" @("--version")
$codexPresent = if (Get-Command codex -ErrorAction SilentlyContinue) { "installed" } else { "missing" }
$agyPresent = if (Get-Command agy -ErrorAction SilentlyContinue) { "installed" } else { "missing" }
$copilotPresent = if (Get-Command copilot -ErrorAction SilentlyContinue) { "installed" } else { "missing" }

$report = [ordered]@{
    utc_time                    = (Get-Date).ToUniversalTime().ToString("yyyy-MM-ddTHH:mm:ssZ")
    hostname                    = $env:COMPUTERNAME
    os_name                     = $os.Caption
    os_version                  = $os.Version
    os_build                    = $os.BuildNumber
    architecture                = $env:PROCESSOR_ARCHITECTURE
    cpu_model                   = if ($cpu) { $cpu.Name.Trim() } else { "unknown" }
    logical_processors          = if ($cs) { [int]$cs.NumberOfLogicalProcessors } else { [Environment]::ProcessorCount }
    total_ram_mb                = $totalRamMB
    avail_ram_mb                = $availRamMB
    gpu_model                   = $gpuDesc
    gpu_vram_mb                 = $gpuVramMB
    storage_volumes             = $disks
    wsl_available               = $wslAvailable
    wsl_distros                 = $wslDistros
    go_version                  = $goVer
    git_version                 = $gitVer
    tailscale                   = $tsVer
    docker                      = $dockerVer
    podman                      = $podmanVer
    native_linux_ns_supported   = $false
    native_cgroup_v2_supported  = $false
    native_haise_binary_builds  = $false
    note                        = "Windows native builds fail on Linux-only execsec (syscall.Kill/Setpgid/unshare); run control-plane/runner inside WSL2 Linux or use host strictly as ThinkBook browser client_only."
    cli_codex                   = $codexPresent
    cli_agy                     = $agyPresent
    cli_copilot                 = $copilotPresent
}

if ($Json) {
    $report | ConvertTo-Json -Depth 4
} else {
    Write-Host "HAISE P4B Windows Read-Only Discovery ($($report.utc_time))"
    Write-Host "  Host / OS:    $($report.hostname) | $($report.os_name) (Build $($report.os_build), $($report.architecture))"
    Write-Host "  CPU:          $($report.cpu_model) ($($report.logical_processors) logical processors)"
    Write-Host "  Memory:       $($report.avail_ram_mb) MB avail / $($report.total_ram_mb) MB total"
    Write-Host "  GPU / VRAM:   $($report.gpu_model) ($($report.gpu_vram_mb) MB)"
    foreach ($d in $disks) {
        Write-Host "  Disk $($d.drive):    $($d.free_gb) GB free / $($d.total_gb) GB total"
    }
    Write-Host "  WSL:          available=$($report.wsl_available)"
    foreach ($dist in $wslDistros) {
        Write-Host "    distro: $dist"
    }
    Write-Host "  Toolchains:   go=$($report.go_version) | git=$($report.git_version)"
    Write-Host "  Networking:   tailscale=$($report.tailscale)"
    Write-Host "  Containers:   docker=$($report.docker) | podman=$($report.podman)"
    Write-Host "  Provider CLI: codex=$codexPresent | agy=$agyPresent | copilot=$copilotPresent"
    Write-Host "  Sandbox Note: Native Windows lacks Linux namespaces/cgroup v2 (use WSL2 Linux or client_only browser)."
}
