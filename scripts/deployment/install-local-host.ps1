#requires -Version 5.1
<#
Makes this PC a durable Hub host for the "local Hub + same-host Runner + external
browser" topology.

Non-elevated work (default):
  - AC power: never sleep, never hibernate, lid close does nothing
  - Tailscale: unattended mode, accept DNS, no subnet routes/exit node
  - Hub admin password: DPAPI ciphertext bound to this Windows account
  - start-hub.ps1: the one supervised Hub entry point. It decrypts the password
    into the child's own environment, holds a single-instance lock, refuses an
    occupied port and restarts the Hub with bounded backoff when it dies.
  - AgentRepo-Hub logon task: the same entry point at logon, no elevation

Manual Hub start is `D:\Tools\AgentRepo\start-hub.ps1`; -Action restart-hub uses
the same path, so a reboot, a crash and an upgrade all take one route.

Elevated work (only with -AllowElevation, one UAC prompt for the whole bundle):
  - install D:\Tools\AgentRepo\tsproxy\tsproxy.exe as the SYSTEM AtStartup task
    AgentRepo-TsProxy, replacing the old Startup-folder shortcut
  - remove the pinned controlplane.tailscale.com line from the hosts file
    (the tsproxy now resolves the control plane itself)
  - point the Tailscale service HTTP(S)_PROXY at 127.0.0.1:7899

Nothing here prints the admin password: it is only ever read into memory and
handed to the Hub child process through its environment. Actions: install,
install-hub, status, restart-hub, uninstall.
#>
[CmdletBinding()]
param(
    [ValidateSet('install', 'install-hub', 'status', 'restart-hub', 'uninstall')]
    [string]$Action = 'status',
    [string]$InstallRoot = 'D:\Tools\AgentRepo',
    [int]$HubPort = 7434,
    [string]$HubDataDir = 'D:\hub-CCmemory',
    [string]$PublicOrigin = 'https://mibook.tail8a7068.ts.net',
    [string]$AgentRepoExe = 'D:\dsh-work\CCMemory\bin\agentrepo.exe',
    [string]$SourceRoot = 'D:\dsh-work\CCMemory',
    [string]$TailscaleExe = 'D:\Tailscale\tailscale.exe',
    # Allows a second, isolated Hub (or a validation run) without touching the
    # real logon task.
    [string]$HubTaskName = 'AgentRepo-Hub',
    # Replaces the stored ciphertext after an interactive hidden prompt. Without
    # it the existing ciphertext (or the legacy one) is reused as-is.
    [switch]$RotateAdminPassword,
    # One elevation for the whole system-level bundle. Off by default.
    [switch]$AllowElevation
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

$HubDir = Join-Path $InstallRoot 'hub'
$ProxyDir = Join-Path $InstallRoot 'tsproxy'
# The password ciphertext and the supervision entry point live at the install
# root, so one path works for a reboot, a crash and an upgrade.
$HubCredential = Join-Path $InstallRoot 'hub-admin.dpapi'
$HubEntry = Join-Path $InstallRoot 'start-hub.ps1'
# Earlier layout, kept for migration and rollback.
$LegacyCredential = Join-Path $HubDir 'admin-password.dpapi'
$LegacyEntry = Join-Path $HubDir 'run-hub.ps1'
$TsProxyExe = Join-Path $ProxyDir 'tsproxy.exe'
$TsProxyStaged = Join-Path $ProxyDir 'tsproxy.new.exe'
$TsProxyTask = 'AgentRepo-TsProxy'
$HubTask = $HubTaskName
$LegacyShortcut = Join-Path ([Environment]::GetFolderPath('Startup')) 'AgentRepo Tailscale Proxy.lnk'

$script:Failures = 0

function Write-Step([string]$Message) { Write-Host ("==> " + $Message) }
function Write-Result([string]$Name, [bool]$Ok, [string]$Detail = '') {
    if ($Ok) {
        Write-Host ("PASS  {0}  {1}" -f $Name, $Detail)
    } else {
        Write-Host ("FAIL  {0}  {1}" -f $Name, $Detail)
        $script:Failures++
    }
}
function Fail([string]$Message) {
    $errorObject = New-Object InvalidOperationException($Message)
    $errorObject.Data['local_host_safe'] = $true
    throw $errorObject
}

function Test-Admin {
    return ([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
}

# A SYSTEM task registered from an elevated session is not always enumerable from
# a normal user session, so the running proxy itself is the authoritative signal:
# Task Scheduler launches it from svchost.exe, while the old Startup shortcut ran
# it as the interactive user under explorer.exe.
function Get-TsProxyTaskState {
    $task = Get-ScheduledTask -TaskName $TsProxyTask -ErrorAction SilentlyContinue
    if ($null -ne $task) { return @{ Registered = $true; Detail = [string]$task.State } }
    foreach ($process in @(Get-CimInstance Win32_Process -Filter "Name='tsproxy.exe'" -ErrorAction SilentlyContinue)) {
        $parent = Get-CimInstance Win32_Process -Filter ("ProcessId=" + $process.ParentProcessId) -ErrorAction SilentlyContinue
        if ($null -ne $parent -and $parent.Name -eq 'svchost.exe') {
            return @{ Registered = $true; Detail = "running as SYSTEM under svchost (pid " + $process.ProcessId + ", task not enumerable without admin)" }
        }
    }
    return @{ Registered = $false; Detail = 'not registered' }
}

function Invoke-Powercfg {
    param([string[]]$Arguments)
    $output = & powercfg @Arguments 2>&1
    if ($LASTEXITCODE -ne 0) { Write-Host ("WARN  powercfg " + ($Arguments -join ' ') + ": " + (($output | Out-String).Trim())) }
}

function Set-PowerProfile {
    Write-Step 'AC power: disable sleep, hibernate and lid action'
    Invoke-Powercfg @('/change', 'standby-timeout-ac', '0')
    Invoke-Powercfg @('/change', 'hibernate-timeout-ac', '0')
    Invoke-Powercfg @('/setacvalueindex', 'SCHEME_CURRENT', 'SUB_BUTTONS', 'LIDACTION', '0')
    Invoke-Powercfg @('/setactive', 'SCHEME_CURRENT')
}

function Set-TailscaleUnattended {
    if (-not (Test-Path -LiteralPath $TailscaleExe)) {
        Write-Host ("WARN  tailscale.exe not found at " + $TailscaleExe)
        return
    }
    Write-Step 'Tailscale: unattended, accept DNS, no routes'
    $output = & $TailscaleExe set --unattended --accept-dns=true --accept-routes=false 2>&1
    if ($LASTEXITCODE -ne 0) {
        Write-Host ("WARN  tailscale set: " + (($output | Out-String).Trim()))
    }
}

function Read-AdminCredential([string]$Path) {
    # ConvertFrom-SecureString stores DPAPI as hex whose plaintext is UTF-16LE.
    # ProtectedData is used directly because this script may run under a host
    # whose PSModulePath belongs to another PowerShell, where the Security module
    # does not always autoload.
    $hex = ([IO.File]::ReadAllText($Path)).Trim()
    if ($hex -notmatch '^[0-9a-fA-F]+$' -or ($hex.Length % 2) -ne 0) {
        throw 'the file is not a DPAPI hex ciphertext produced by ConvertFrom-SecureString'
    }
    $blob = New-Object byte[] ($hex.Length / 2)
    for ($index = 0; $index -lt $blob.Length; $index++) {
        $blob[$index] = [Convert]::ToByte($hex.Substring($index * 2, 2), 16)
    }
    try { Add-Type -AssemblyName System.Security -ErrorAction Stop } catch { Add-Type -AssemblyName System.Security.Cryptography.ProtectedData -ErrorAction Stop }
    try {
        $plain = [Security.Cryptography.ProtectedData]::Unprotect($blob, $null, [Security.Cryptography.DataProtectionScope]::CurrentUser)
    } finally {
        [Array]::Clear($blob, 0, $blob.Length)
    }
    $text = [Text.Encoding]::Unicode.GetString($plain)
    [Array]::Clear($plain, 0, $plain.Length)
    return $text
}

function Test-AdminCredential([string]$Path) {
    if (-not (Test-Path -LiteralPath $Path)) { return $false }
    try { $text = Read-AdminCredential $Path } catch { return $false }
    # A short value would be rejected by the Hub, so it is not a usable credential.
    return (-not [string]::IsNullOrEmpty($text) -and $text.Length -ge 8)
}

function Write-CredentialFile([string]$Path, [string]$Cipher) {
    $directory = Split-Path -Parent $Path
    New-Item -ItemType Directory -Force -Path $directory | Out-Null
    # Write beside the target, lock it down, then publish: a half-written or
    # world-readable ciphertext never appears at the final path.
    $temp = $Path + '.tmp-' + [Guid]::NewGuid().ToString('N')
    [IO.File]::WriteAllText($temp, $Cipher, [Text.UTF8Encoding]::new($false))
    $null = & icacls $temp /inheritance:r /grant:r ((Whoami-Name) + ':(M)') '*S-1-5-18:(R)' 2>&1
    if ($LASTEXITCODE -ne 0) {
        Remove-Item -LiteralPath $temp -Force -ErrorAction SilentlyContinue
        Fail ("could not restrict the ACL on " + $temp)
    }
    Move-Item -LiteralPath $temp -Destination $Path -Force
}

function Save-HubCredential {
    if (-not $RotateAdminPassword -and (Test-Path -LiteralPath $HubCredential)) {
        if (-not (Test-AdminCredential $HubCredential)) {
            Fail ('the stored ciphertext at ' + $HubCredential + ' cannot be decrypted by this Windows account; rerun with -RotateAdminPassword')
        }
        Write-Step ("admin credential: existing DPAPI file kept at " + $HubCredential)
        return
    }
    if (-not $RotateAdminPassword -and (Test-AdminCredential $LegacyCredential)) {
        Write-CredentialFile $HubCredential ([IO.File]::ReadAllText($LegacyCredential))
        Write-Step ("admin credential: migrated the existing DPAPI ciphertext to " + $HubCredential)
        return
    }
    $secure = Read-Host -AsSecureString 'Hub admin password (at least 8 characters, input is hidden)'
    $pointer = [Runtime.InteropServices.Marshal]::SecureStringToBSTR($secure)
    try {
        $plain = [Runtime.InteropServices.Marshal]::PtrToStringBSTR($pointer)
        if ($plain.Length -lt 8) { Fail 'Admin password must be at least 8 characters.' }
        $cipher = ConvertFrom-SecureString -SecureString $secure
        Write-CredentialFile $HubCredential $cipher
        Write-Step ("admin credential: DPAPI ciphertext written to " + $HubCredential + " (plaintext never printed)")
    } finally {
        $plain = $null
        [Runtime.InteropServices.Marshal]::ZeroFreeBSTR($pointer)
        $secure = $null
    }
}

function Whoami-Name {
    if ($env:USERDOMAIN -and $env:USERNAME) { return ($env:USERDOMAIN + '\' + $env:USERNAME) }
    return $env:USERNAME
}

function Write-HubEntryPoint {
    New-Item -ItemType Directory -Force -Path $InstallRoot, $HubDir | Out-Null
    $hub = @'
#requires -Version 5.1
# The one supervised entry point for the AgentRepo Hub.
#
#   powershell -File start-hub.ps1          supervise: start and restart
#   powershell -File start-hub.ps1 -Once    one attempt, then exit with its code
#
# The admin password is read from DPAPI ciphertext and placed only in the Hub
# child's own environment. It never reaches a command line, argument, file or log,
# and the guardian clears its copy as soon as the child has started.
param([switch]$Once)

$ErrorActionPreference = 'Stop'
$Exe = '@@EXE@@'
$Port = @@PORT@@
$DataDir = '@@DATA@@'
$Origin = '@@ORIGIN@@'
$CredentialFile = '@@CREDENTIAL@@'
$StateDir = '@@STATE@@'
$LogFile = Join-Path $StateDir 'hub-run.log'
$StopFlag = Join-Path $StateDir 'hub.stop'
$LockFile = Join-Path $StateDir 'hub-guardian.lock'

function Write-HubLog([string]$Message) {
    try { Add-Content -LiteralPath $LogFile -Value ((Get-Date -Format 'yyyy-MM-dd HH:mm:ss') + ' ' + $Message) } catch { }
}

function Test-PortFree {
    $connection = $null
    try { $connection = Get-NetTCPConnection -LocalPort $Port -State Listen -ErrorAction Stop } catch { }
    return ($null -eq $connection)
}

function Read-Credential {
    if (-not (Test-Path -LiteralPath $CredentialFile)) { throw ('credential file is missing: ' + $CredentialFile) }
    $hex = ([IO.File]::ReadAllText($CredentialFile)).Trim()
    if ($hex -notmatch '^[0-9a-fA-F]+$' -or ($hex.Length % 2) -ne 0) { throw 'credential file is not a DPAPI hex ciphertext' }
    $blob = New-Object byte[] ($hex.Length / 2)
    for ($index = 0; $index -lt $blob.Length; $index++) { $blob[$index] = [Convert]::ToByte($hex.Substring($index * 2, 2), 16) }
    try { Add-Type -AssemblyName System.Security -ErrorAction Stop } catch { Add-Type -AssemblyName System.Security.Cryptography.ProtectedData -ErrorAction Stop }
    try { $plain = [Security.Cryptography.ProtectedData]::Unprotect($blob, $null, [Security.Cryptography.DataProtectionScope]::CurrentUser) }
    finally { [Array]::Clear($blob, 0, $blob.Length) }
    $text = [Text.Encoding]::Unicode.GetString($plain)
    [Array]::Clear($plain, 0, $plain.Length)
    return $text
}

function Start-HubChild([string]$Secret) {
    # The Hub advertises the native attachment closure so a Runner may archive a
    # session that references a local image or audio file. Hub mode forces the
    # policy read-only with no allowed roots, so this grants the Hub no access to
    # this machine's files; it only lets the Hub accept and verify a v2 package.
    $arguments = @('hub', '--port', "$Port", '--data-dir', $DataDir, '--public-origin', $Origin, '--trust-same-host-proxy', '--native-attachments-enabled')
    $info = New-Object Diagnostics.ProcessStartInfo
    $info.FileName = $Exe
    $info.Arguments = ($arguments | ForEach-Object { if ($_ -match '\s') { '"' + $_ + '"' } else { $_ } }) -join ' '
    $info.WorkingDirectory = Split-Path -Parent $Exe
    $info.UseShellExecute = $false
    $info.CreateNoWindow = $true
    # Only this child inherits the password; the guardian keeps no copy.
    $info.EnvironmentVariables['AGENTREPO_ADMIN_PASSWORD'] = $Secret
    return [Diagnostics.Process]::Start($info)
}

if (-not (Test-Path -LiteralPath $Exe)) { throw ('agentrepo.exe not found: ' + $Exe) }
New-Item -ItemType Directory -Force -Path $StateDir | Out-Null

$lock = $null
try {
    $lock = [IO.File]::Open($LockFile, [IO.FileMode]::OpenOrCreate, [IO.FileAccess]::ReadWrite, [IO.FileShare]::None)
} catch {
    Write-HubLog 'another guardian already holds the lock; this process exits'
    exit 3
}

try {
    Remove-Item -LiteralPath $StopFlag -Force -ErrorAction SilentlyContinue
    $delay = 1
    while ($true) {
        if (Test-Path -LiteralPath $StopFlag) { Write-HubLog 'stop requested; guardian exits'; exit 0 }
        if (-not (Test-PortFree)) {
            Write-HubLog ("port " + $Port + ' is already in use by another process; not starting a second Hub')
            exit 4
        }
        $secret = $null
        try { $secret = Read-Credential } catch { Write-HubLog ('credential unavailable: ' + $_.Exception.Message); exit 5 }
        $process = $null
        $started = Get-Date
        try { $process = Start-HubChild $secret } catch { Write-HubLog ('failed to start the Hub: ' + $_.Exception.Message) }
        finally { $secret = $null }
        if ($null -eq $process) {
            if ($Once) { exit 6 }
            Start-Sleep -Seconds $delay
            $delay = [Math]::Min(30, $delay * 2)
            continue
        }
        if ($Once) { $process.WaitForExit(); exit $process.ExitCode }
        $process.WaitForExit()
        $minutes = [Math]::Round(((Get-Date) - $started).TotalMinutes, 1)
        Write-HubLog ('hub exited with code ' + $process.ExitCode + ' after ' + $minutes + ' min')
        if (Test-Path -LiteralPath $StopFlag) { Write-HubLog 'stop requested; guardian exits'; exit 0 }
        # A long healthy run resets the backoff so a single crash retries quickly.
        if ($minutes -ge 1) { $delay = 1 } else { $delay = [Math]::Min(30, $delay * 2) }
        Start-Sleep -Seconds $delay
    }
} finally {
    if ($null -ne $lock) { $lock.Dispose() }
}
'@
    $hub = $hub.Replace('@@EXE@@', $AgentRepoExe.Replace("'", "''"))
    $hub = $hub.Replace('@@PORT@@', [string]$HubPort)
    $hub = $hub.Replace('@@DATA@@', $HubDataDir.Replace("'", "''"))
    $hub = $hub.Replace('@@ORIGIN@@', $PublicOrigin.Replace("'", "''"))
    $hub = $hub.Replace('@@CREDENTIAL@@', $HubCredential.Replace("'", "''"))
    $hub = $hub.Replace('@@STATE@@', $HubDir.Replace("'", "''"))
    [IO.File]::WriteAllText($HubEntry, $hub, [Text.UTF8Encoding]::new($false))
    Write-Step ("Hub entry point written to " + $HubEntry)
}


function Get-LauncherHost {
    # Prefer PowerShell 7 when present: it has -NoProxy and no module-autoload
    # surprises when started from another PowerShell's environment.
    $pwsh = Get-Command pwsh.exe -ErrorAction SilentlyContinue
    if ($null -ne $pwsh) { return $pwsh.Source }
    return (Join-Path $env:SystemRoot 'System32\WindowsPowerShell\v1.0\powershell.exe')
}

function Register-HubTask {
    $pwsh = Get-LauncherHost
    $identity = [Security.Principal.WindowsIdentity]::GetCurrent()
    # Windows PowerShell 5.1 defaults to Restricted here, so the task must bypass
    # the policy for this one script; no machine-wide policy is changed.
    $action = New-ScheduledTaskAction -Execute $pwsh -Argument ('-NoProfile -ExecutionPolicy Bypass -WindowStyle Hidden -File "' + $HubEntry + '"')
    # Interactive logon as this user: DPAPI CurrentUser ciphertext only opens for
    # the account that wrote it, and the Hub needs no elevation.
    $principal = New-ScheduledTaskPrincipal -UserId $identity.Name -LogonType Interactive -RunLevel Limited
    $trigger = New-ScheduledTaskTrigger -AtLogOn -User $env:USERNAME
    # A supervised service outlives the 72h default, and a second registration must
    # not launch a parallel guardian.
    $settings = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -StartWhenAvailable -MultipleInstances IgnoreNew -ExecutionTimeLimit ([TimeSpan]::Zero)
    Register-ScheduledTask -TaskName $HubTask -Action $action -Principal $principal -Trigger $trigger -Settings $settings -Description 'Start the AgentRepo Hub guardian at logon' -Force | Out-Null
    $registered = Get-ScheduledTask -TaskName $HubTask -ErrorAction Stop
    if ($registered.Settings.ExecutionTimeLimit -notin @('PT0S', '')) {
        Fail ("logon task still has an execution time limit of " + $registered.Settings.ExecutionTimeLimit)
    }
    # Windows reports the principal's UserId as a bare account name for the current
    # user, so compare resolved SIDs instead of the spelling.
    $taskSid = ''
    try { $taskSid = (New-Object Security.Principal.NTAccount($registered.Principal.UserId)).Translate([Security.Principal.SecurityIdentifier]).Value } catch { }
    if ($taskSid -ne $identity.User.Value) {
        Fail ("the logon task runs as " + $registered.Principal.UserId + ", not as the account that owns the DPAPI ciphertext")
    }
    Write-Step ("logon task registered: " + $HubTask + " (interactive user, unlimited runtime)")
}

function Build-TsProxy {
    $source = Join-Path $SourceRoot 'scripts\deployment\tsproxy'
    if (-not (Test-Path -LiteralPath $source)) {
        Write-Host ("WARN  tsproxy source not found at " + $source + "; keeping the existing binary")
        return
    }
    New-Item -ItemType Directory -Force -Path $ProxyDir | Out-Null
    $go = Get-Command go -ErrorAction SilentlyContinue
    if ($null -eq $go) {
        Write-Host 'WARN  go not in PATH; keeping the existing binary'
        return
    }
    Write-Step 'building tsproxy.exe from source'
    # Stage next to the live binary: a running tsproxy.exe cannot be overwritten,
    # so the swap happens in Stop-LegacyProxy, right before the task takes over.
    Push-Location $SourceRoot
    try {
        $output = & $go.Source build -trimpath -o $TsProxyStaged './scripts/deployment/tsproxy' 2>&1
        if ($LASTEXITCODE -ne 0) { Fail ("go build failed: " + (($output | Out-String).Trim())) }
    } finally {
        Pop-Location
    }
}

function Stop-LegacyProxy {
    foreach ($process in @(Get-Process -Name 'tsproxy' -ErrorAction SilentlyContinue)) {
        try { $process.Kill(); Write-Step ("stopped tsproxy pid " + $process.Id) } catch { }
    }
    foreach ($process in @(Get-Process -Name 'wscript' -ErrorAction SilentlyContinue)) {
        $command = ''
        try { $command = (Get-CimInstance Win32_Process -Filter ("ProcessId=" + $process.Id)).CommandLine } catch { }
        if ($command -and $command -match 'start-tsproxy') {
            try { $process.Kill(); Write-Step ("stopped legacy vbs watcher pid " + $process.Id) } catch { }
        }
    }
    $deadline = (Get-Date).AddSeconds(5)
    while ((Get-Date) -lt $deadline -and $null -ne (Get-NetTCPConnection -LocalPort 7899 -State Listen -ErrorAction SilentlyContinue)) {
        Start-Sleep -Milliseconds 300
    }
    if (Test-Path -LiteralPath $TsProxyStaged) {
        Move-Item -LiteralPath $TsProxyStaged -Destination $TsProxyExe -Force
        Write-Step 'installed the freshly built tsproxy.exe'
    }
    if (Test-Path -LiteralPath $LegacyShortcut) {
        Remove-Item -LiteralPath $LegacyShortcut -Force
        Write-Step 'removed the Startup-folder shortcut in favour of the SYSTEM task'
    }
}

# Everything that needs administrator rights, run in one elevated child process.
function Invoke-ElevatedBundle {
    $script = @'
param([string]$ProxyExe, [string]$TaskName, [string]$HostsPath)
$ErrorActionPreference = 'Stop'

# 1. hosts: drop the pinned control plane address, keep the Tailscale section.
$lines = @()
if (Test-Path -LiteralPath $HostsPath) { $lines = [IO.File]::ReadAllLines($HostsPath) }
$kept = @()
$removed = 0
foreach ($line in $lines) {
    $trimmed = $line.Trim()
    if ($trimmed -notmatch '^\s*#' -and $trimmed -match 'controlplane\.tailscale\.com') { $removed++; continue }
    $kept += $line
}
if ($removed -gt 0) {
    [IO.File]::WriteAllLines($HostsPath, $kept)
    & ipconfig /flushdns | Out-Null
}
Write-Host ("hosts lines removed: " + $removed)

# 2. point the Tailscale service at the local control proxy.
$serviceKey = 'HKLM:\SYSTEM\CurrentControlSet\Services\Tailscale'
$environment = @('HTTP_PROXY=http://127.0.0.1:7899', 'HTTPS_PROXY=http://127.0.0.1:7899', 'NO_PROXY=100.64.0.0/10,fd7a:115c:a1e0::/48,localhost,127.0.0.1,::1')
Set-ItemProperty -Path $serviceKey -Name Environment -Value $environment -Type MultiString
Write-Host 'Tailscale service proxy environment set'

# 3. SYSTEM AtStartup task for tsproxy.
$existing = Get-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue
if ($existing) { Unregister-ScheduledTask -TaskName $TaskName -Confirm:$false }
$action = New-ScheduledTaskAction -Execute $ProxyExe -Argument '-listen 127.0.0.1:7899'
$trigger = New-ScheduledTaskTrigger -AtStartup
$principal = New-ScheduledTaskPrincipal -UserId 'SYSTEM' -LogonType ServiceAccount -RunLevel Highest
$settings = New-ScheduledTaskSettingsSet -MultipleInstances IgnoreNew -ExecutionTimeLimit ([TimeSpan]::Zero) -RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1) -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -StartWhenAvailable
Register-ScheduledTask -TaskName $TaskName -Action $action -Trigger $trigger -Principal $principal -Settings $settings -Description 'Tailscale control plane proxy on 127.0.0.1:7899' -Force | Out-Null
Start-ScheduledTask -TaskName $TaskName
Write-Host ("task registered and started: " + $TaskName)
'@
    $temp = Join-Path ([IO.Path]::GetTempPath()) ('agentrepo-elevate-' + [guid]::NewGuid().ToString('N') + '.ps1')
    [IO.File]::WriteAllText($temp, $script, [Text.UTF8Encoding]::new($false))
    $hosts = Join-Path $env:SystemRoot 'System32\drivers\etc\hosts'
    try {
        $elevatedArgs = @('-NoProfile', '-ExecutionPolicy', 'Bypass', '-File', $temp, '-ProxyExe', $TsProxyExe, '-TaskName', $TsProxyTask, '-HostsPath', $hosts)
        $process = Start-Process -FilePath 'powershell.exe' -ArgumentList $elevatedArgs -Verb RunAs -PassThru -Wait
        if ($process.ExitCode -ne 0) { Fail ("elevated bundle exited with " + $process.ExitCode) }
    } finally {
        Remove-Item -LiteralPath $temp -Force -ErrorAction SilentlyContinue
    }
}

function Invoke-InstallHub {
    Save-HubCredential
    Write-HubEntryPoint
    Register-HubTask
    Write-Host ''
    Write-Host 'Hub is configured. Start or restart it with:'
    Write-Host '  pwsh -File scripts/deployment/install-local-host.ps1 -Action restart-hub'
}

function Invoke-Install {
    Set-PowerProfile
    Set-TailscaleUnattended
    Save-HubCredential
    Write-HubEntryPoint
    Register-HubTask
    Build-TsProxy

    # The old Startup-folder proxy and the SYSTEM task must not both run: two
    # listeners on 7899 break Tailscale's control plane. So the legacy instance
    # is only retired once the replacement task can actually be registered.
    $needsElevation = (Test-Path -LiteralPath $LegacyShortcut) -or
        ($null -eq (Get-ScheduledTask -TaskName $TsProxyTask -ErrorAction SilentlyContinue))
    $willRegisterTask = (Test-Admin) -or $AllowElevation
    if ($willRegisterTask) {
        Stop-LegacyProxy
    } elseif ($needsElevation) {
        Write-Step 'keeping the current tsproxy running until the SYSTEM task is registered'
    }

    if (-not (Test-Admin) -and $needsElevation) {
        if ($AllowElevation) {
            Write-Step 'running the elevated bundle (one UAC prompt)'
            Invoke-ElevatedBundle
        } else {
            Write-Host ''
            Write-Host 'PENDING  These parts need one administrator run; rerun with -AllowElevation:'
            Write-Host '         - SYSTEM AtStartup task for tsproxy'
            Write-Host '         - hosts cleanup of the pinned control plane address'
            Write-Host '         - Tailscale service HTTP(S)_PROXY environment'
        }
    } elseif (Test-Admin) {
        Invoke-ElevatedBundle
    }

    Write-Host ''
    Write-Host 'Verify with: pwsh -File scripts/deployment/install-local-host.ps1 -Action status'
}

function Invoke-Status {
    $admin = Test-Admin
    # Not elevated is a normal way to run this script (install stages the
    # system-level parts behind -AllowElevation), so report it without failing.
    Write-Host ("INFO  administrator: " + $(if ($admin) { 'elevated' } else { 'normal user' }))
    Write-Result 'DPAPI credential' (Test-AdminCredential $HubCredential) $HubCredential
    Write-Result 'Hub entry point' (Test-Path -LiteralPath $HubEntry) $HubEntry
    Write-Result 'agentrepo.exe' (Test-Path -LiteralPath $AgentRepoExe) $AgentRepoExe
    Write-Result 'tsproxy.exe' (Test-Path -LiteralPath $TsProxyExe) $TsProxyExe
    Write-Result 'Hub loopback' ($null -ne (Get-NetTCPConnection -LocalPort $HubPort -State Listen -ErrorAction SilentlyContinue)) ("127.0.0.1:" + $HubPort)
    Write-Result 'tsproxy loopback' ($null -ne (Get-NetTCPConnection -LocalPort 7899 -State Listen -ErrorAction SilentlyContinue)) '127.0.0.1:7899'
    $tsProxyState = Get-TsProxyTaskState
    Write-Result 'tsproxy AtStartup task' $tsProxyState.Registered $tsProxyState.Detail
    $hubTask = Get-ScheduledTask -TaskName $HubTask -ErrorAction SilentlyContinue
    Write-Result 'Hub logon task' ($null -ne $hubTask) $(if ($null -ne $hubTask) { $hubTask.Settings.ExecutionTimeLimit + ' / ' + $hubTask.Settings.MultipleInstances } else { $HubTask })
    $guardians = @(Get-GuardianProcesses $HubEntry)
    Write-Result 'Hub guardian' ($guardians.Count -eq 1) ($(if ($guardians.Count -eq 1) { 'pid ' + $guardians[0].ProcessId } else { $guardians.Count.ToString() + ' running' }))
    $listener = Get-HubListener
    $owned = ($null -ne $listener) -and (Test-HubOwnership $listener)
    Write-Result 'Hub process belongs to this guardian' $owned $(if ($null -ne $listener) { 'pid ' + $listener.ProcessId } else { 'not listening' })
    Write-Result 'legacy Startup shortcut removed' (-not (Test-Path -LiteralPath $LegacyShortcut)) $LegacyShortcut

    $hosts = Join-Path $env:SystemRoot 'System32\drivers\etc\hosts'
    $pinned = @()
    if (Test-Path -LiteralPath $hosts) {
        $pinned = @([IO.File]::ReadAllLines($hosts) | Where-Object { $_ -match 'controlplane\.tailscale\.com' -and $_ -notmatch '^\s*#' })
    }
    Write-Result 'hosts has no pinned control plane' ($pinned.Count -eq 0) (($pinned -join ' | '))

    if (Test-Path -LiteralPath $TailscaleExe) {
        $prefs = ''
        try { $prefs = (& $TailscaleExe debug prefs 2>$null | Out-String) } catch { }
        Write-Result 'Tailscale not logged out' ($prefs -match '"LoggedOut":\s*false') ''
    }

    $standby = ''
    try { $standby = (& powercfg /query SCHEME_CURRENT SUB_SLEEP STANDBYIDLE 2>&1 | Out-String) } catch { }
    # The query also prints the allowed range; only the AC index line is the setting.
    $acLine = @($standby -split "`r?`n" | Where-Object { $_ -match '交流' } | Select-Object -First 1)
    Write-Result 'AC standby disabled' ($acLine.Count -eq 1 -and $acLine[0] -match '0x00000000') ($acLine -join '')

    if ($script:Failures -gt 0) {
        Write-Host ''
        Write-Host ("{0} check(s) failed." -f $script:Failures)
        exit 1
    }
    Write-Host ''
    Write-Host 'Local host is ready.'
}

function Same-Path([string]$Left, [string]$Right) {
    if ([string]::IsNullOrEmpty($Left) -or [string]::IsNullOrEmpty($Right)) { return $false }
    return [string]::Equals($Left, $Right, [StringComparison]::OrdinalIgnoreCase)
}

function Get-GuardianProcesses([string]$EntryPath) {
    # Match the exact "-File <entry>" invocation. A shell that merely mentions the
    # path (an editor, a grep, this very status run) is not a supervisor.
    $pattern = '-File\s+"?' + [regex]::Escape($EntryPath)
    return @(Get-CimInstance Win32_Process | Where-Object {
            $_.Name -match '^(pwsh|powershell)\.exe$' -and $null -ne $_.CommandLine -and $_.CommandLine -match $pattern
        })
}

function Get-LegacyGuardianProcesses {
    if (-not (Test-Path -LiteralPath $LegacyEntry)) { return @() }
    $pattern = '-File\s+"?' + [regex]::Escape($LegacyEntry)
    return @(Get-CimInstance Win32_Process | Where-Object {
            $_.Name -match '^(pwsh|powershell)\.exe$' -and $null -ne $_.CommandLine -and $_.CommandLine -match $pattern
        })
}

function Get-HubListener {
    $connection = Get-NetTCPConnection -LocalPort $HubPort -State Listen -ErrorAction SilentlyContinue | Select-Object -First 1
    if ($null -eq $connection) { return $null }
    return Get-CimInstance Win32_Process -Filter ('ProcessId=' + $connection.OwningProcess) -ErrorAction SilentlyContinue
}

function Test-HubOwnership([object]$Process) {
    if ($null -eq $Process) { return $false }
    # The Hub image must be this install's binary and its parent must be a
    # guardian running this install's entry point.
    if (-not (Same-Path ([string]$Process.ExecutablePath) $AgentRepoExe)) { return $false }
    $parent = Get-CimInstance Win32_Process -Filter ('ProcessId=' + $Process.ParentProcessId) -ErrorAction SilentlyContinue
    if ($null -eq $parent) { return $false }
    return ($null -ne $parent.CommandLine) -and ($parent.CommandLine -match [regex]::Escape($HubEntry))
}

function Stop-HubInstance {
    # Both flag names are written: the current guardian watches hub.stop and the
    # earlier entry point watched stop.flag, and either may still be running.
    New-Item -ItemType Directory -Force -Path $HubDir | Out-Null
    foreach ($flag in @('hub.stop', 'stop.flag')) {
        [IO.File]::WriteAllText((Join-Path $HubDir $flag), (Get-Date -Format 'o'), [Text.UTF8Encoding]::new($false))
    }

    $listener = Get-HubListener
    if ($null -ne $listener) {
        if (-not (Test-HubOwnership $listener) -and -not (Same-Path ([string]$listener.ExecutablePath) $AgentRepoExe)) {
            Fail ("port " + $HubPort + " is held by pid " + $listener.ProcessId + ", which is not this install's binary; refusing to stop it")
        }
        Stop-Process -Id $listener.ProcessId -Force -ErrorAction SilentlyContinue
        Write-Step ("stopped Hub pid " + $listener.ProcessId)
    }

    # Supervisors are stopped before waiting for the port: a surviving guardian
    # would restart the Hub that was just stopped.
    foreach ($guardian in @(@(Get-LegacyGuardianProcesses) + @(Get-GuardianProcesses $HubEntry))) {
        Stop-Process -Id $guardian.ProcessId -Force -ErrorAction SilentlyContinue
        Write-Step ("stopped guardian pid " + $guardian.ProcessId)
    }

    # A Hub started before the guardian existed has no supervisor; it is
    # identified by this install's image path plus the Hub port.
    $free = (Get-Date).AddSeconds(20)
    while ((Get-Date) -lt $free) {
        $remaining = @(Get-CimInstance Win32_Process -Filter "Name='agentrepo.exe'" | Where-Object {
                $null -ne $_.CommandLine -and $_.CommandLine -match ('--port\s+' + $HubPort + '(\s|$)') -and
                (Same-Path ([string]$_.ExecutablePath) $AgentRepoExe)
            })
        foreach ($process in $remaining) {
            Stop-Process -Id $process.ProcessId -Force -ErrorAction SilentlyContinue
            Write-Step ("stopped Hub pid " + $process.ProcessId)
        }
        if (($remaining.Count -eq 0) -and ($null -eq (Get-NetTCPConnection -LocalPort $HubPort -State Listen -ErrorAction SilentlyContinue))) { break }
        Start-Sleep -Milliseconds 300
    }
    if ($null -ne (Get-NetTCPConnection -LocalPort $HubPort -State Listen -ErrorAction SilentlyContinue)) {
        Fail ("port " + $HubPort + " is still in use; not starting a second Hub")
    }
    foreach ($flag in @('hub.stop', 'stop.flag')) {
        Remove-Item -LiteralPath (Join-Path $HubDir $flag) -Force -ErrorAction SilentlyContinue
    }
}

function Invoke-RestartHub {
    Stop-HubInstance
    if ($null -eq (Get-ScheduledTask -TaskName $HubTask -ErrorAction SilentlyContinue)) {
        Fail ("the logon task " + $HubTask + " is missing; run -Action install-hub first")
    }
    try {
        Start-ScheduledTask -TaskName $HubTask -ErrorAction Stop
        Write-Step ("started " + $HubTask)
    } catch {
        Write-Step ("could not start the task (" + $_.Exception.Message + "); starting the entry point directly")
        $pwsh = Get-LauncherHost
        Start-Process -FilePath $pwsh -ArgumentList @('-NoProfile', '-ExecutionPolicy', 'Bypass', '-WindowStyle', 'Hidden', '-File', $HubEntry) -WindowStyle Hidden | Out-Null
    }
    $deadline = (Get-Date).AddSeconds(45)
    while ((Get-Date) -lt $deadline) {
        try {
            $response = Invoke-WebRequest -Uri ("http://127.0.0.1:{0}/api/auth/status" -f $HubPort) -UseBasicParsing -NoProxy -TimeoutSec 4
            if ($response.StatusCode -eq 200) {
                $listener = Get-HubListener
                if (-not (Test-HubOwnership $listener)) {
                    Fail 'the Hub answered but the listening process is not the supervised child of this entry point'
                }
                Write-Step ("Hub replied on /api/auth/status (pid " + $listener.ProcessId + ", supervised)")
                return
            }
        } catch { }
        Start-Sleep -Milliseconds 700
    }
    Fail ("Hub did not answer within 45s; see " + (Join-Path $HubDir 'hub-run.log'))
}


function Invoke-Uninstall {
    # Ask the guardian to stop before unregistering so it does not restart the Hub
    # in the middle of the removal.
    New-Item -ItemType Directory -Force -Path $HubDir | Out-Null
    [IO.File]::WriteAllText((Join-Path $HubDir 'hub.stop'), (Get-Date -Format 'o'), [Text.UTF8Encoding]::new($false))
    Unregister-ScheduledTask -TaskName $HubTask -Confirm:$false -ErrorAction SilentlyContinue
    Write-Step ("unregistered " + $HubTask)
    if (Test-Admin) {
        Unregister-ScheduledTask -TaskName $TsProxyTask -Confirm:$false -ErrorAction SilentlyContinue
        Write-Step ("unregistered " + $TsProxyTask)
    } else {
        Write-Host ("PENDING  unregister " + $TsProxyTask + " from an elevated shell")
    }
    Write-Host ("Kept: " + $HubEntry + ", " + $HubCredential + ", tsproxy.exe and backups. Delete them manually if you want a clean removal.")
}

switch ($Action) {
    'install' { Invoke-Install }
    'install-hub' { Invoke-InstallHub }
    'status' { Invoke-Status }
    'restart-hub' { Invoke-RestartHub }
    'uninstall' { Invoke-Uninstall }
}
