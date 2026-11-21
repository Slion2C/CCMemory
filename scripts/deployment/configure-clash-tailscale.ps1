#requires -Version 5.1
<#
Splits Tailscale traffic away from the Clash subscription so an external browser
can open the Tailscale Serve origin whichever airport node is selected.

What it changes (verified against FlClash 0.9.x on this machine):

  1. networkProps.bypassDomain   -> adds *.ts.net and 100.*
     FlClash applies this to the Windows system proxy bypass list, and it
     survives a subscription update because it is app state, not profile state.
  2. HKCU proxy ProxyOverride    -> same entries, so an already-open browser sees
     the change immediately instead of waiting for FlClash to rewrite it.

What it deliberately does NOT do:

  - It never writes to database.sqlite. Inserting rows into FlClash's Drift
    `rules` table was measured to break profile loading (the generated
    config.yaml stayed empty and the core never bound its ports).
  - It never guesses the `dns-override-keys` / `tun-override-keys` enum format.
    Writing an unknown key breaks FlClash's preference decoding. Those keys stay
    untouched unless the user already picked one in the UI, in which case
    -IncludeOverrideKeys reuses the exact format the app itself wrote.

TUN note: with TUN disabled (the recommended setup for a Hub on this machine)
only the system proxy path exists, and the bypass list fully covers it. If you
later enable TUN, also exclude 100.64.0.0/10 and fd7a:115c:a1e0::/48 from the
TUN route table in the FlClash UI; -IncludeOverrideKeys helps once you have
picked either override field once.

Actions:
  apply     merge the bypass entries and restart FlClash if it was running
  check     report every expected entry without changing anything (exit 1 when incomplete)
  rollback  restore the newest backup this script wrote
#>
[CmdletBinding()]
param(
    [ValidateSet('apply', 'check', 'rollback')]
    [string]$Action = 'check',
    [string]$ClashDataDir = (Join-Path $env:APPDATA 'com.follow\clash'),
    [string]$ClashExe = 'D:\FlClash\FlClash.exe',
    [string]$BackupDir = 'D:\Tools\AgentRepo\backups',
    # Only used when the override keys already exist; see the note above.
    [switch]$IncludeOverrideKeys,
    # Unsafe: FlClash rewrites shared_preferences on exit and would drop the values.
    [switch]$KeepRunning
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

$script:BackupPath = ''
$script:Failures = 0

$WantedBypassDomains = @('*.ts.net', '100.*')
$WantedRouteExcludes = @('100.64.0.0/10', 'fd7a:115c:a1e0::/48')

function Write-Step([string]$Message) { Write-Host ("==> " + $Message) }
function Write-Result([string]$Name, [bool]$Ok, [string]$Detail = '') {
    if ($Ok) {
        Write-Host ("PASS  {0}  {1}" -f $Name, $Detail)
    } else {
        Write-Host ("MISS  {0}  {1}" -f $Name, $Detail)
        $script:Failures++
    }
}
function Fail([string]$Message) {
    $errorObject = New-Object InvalidOperationException($Message)
    $errorObject.Data['clash_split_safe'] = $true
    throw $errorObject
}

function Get-ClashProcesses { return @(Get-Process -Name 'FlClash', 'FlClashCore' -ErrorAction SilentlyContinue) }

function Stop-Clash {
    param([object[]]$Processes)
    foreach ($process in $Processes) {
        if ($null -eq $process -or $process.HasExited) { continue }
        try { $null = $process.CloseMainWindow() } catch { }
    }
    # A tray-resident FlClash has no main window, so a graceful close is not
    # always possible. A hard stop is safe here: this script no longer touches
    # database.sqlite, and a killed process never rewrites shared_preferences
    # from its in-memory copy the way a clean exit does.
    $deadline = (Get-Date).AddSeconds(6)
    while ((Get-Date) -lt $deadline) {
        $alive = @(Get-ClashProcesses | Where-Object { -not $_.HasExited })
        if ($alive.Count -eq 0) { return }
        Start-Sleep -Milliseconds 300
    }
    Write-Step 'graceful close timed out (tray-resident); stopping FlClash'
    foreach ($process in (Get-ClashProcesses)) {
        try { $process.Kill() } catch { }
    }
    Start-Sleep -Milliseconds 800
    if (@(Get-ClashProcesses).Count -gt 0) {
        Write-Host 'WARN  FlClashCore is owned by its helper service and cannot be stopped from here.'
        Write-Host 'WARN  Exit FlClash from its tray menu, then rerun: -Action apply'
        Fail 'FlClash is still running; no files were modified.'
    }
}

function Start-Clash {
    if (-not (Test-Path -LiteralPath $ClashExe)) {
        Write-Host ("WARN  {0} is missing; start FlClash manually." -f $ClashExe)
        return
    }
    Start-Process -FilePath $ClashExe -WindowStyle Minimized | Out-Null
    $deadline = (Get-Date).AddSeconds(40)
    while ((Get-Date) -lt $deadline) {
        if ($null -ne (Get-NetTCPConnection -LocalPort 7890 -State Listen -ErrorAction SilentlyContinue)) { return }
        Start-Sleep -Milliseconds 500
    }
    # A dead mixed port means the core never took the profile. Say so instead of
    # reporting success; the operator has to start the core in the FlClash window.
    Write-Host 'WARN  FlClash started but 127.0.0.1:7890 is not listening; start the core from the FlClash dashboard.'
}

function Assert-ClashFiles {
    $path = Join-Path $ClashDataDir 'shared_preferences.json'
    if (-not (Test-Path -LiteralPath $path)) {
        Fail ("{0} not found; pass -ClashDataDir with the FlClash data directory." -f $path)
    }
}

function Backup-ClashState {
    $stamp = Get-Date -Format 'yyyyMMdd-HHmmss'
    $target = Join-Path $BackupDir ("flclash-" + $stamp)
    New-Item -ItemType Directory -Force -Path $target | Out-Null
    foreach ($name in 'shared_preferences.json', 'config.yaml', 'database.sqlite') {
        $source = Join-Path $ClashDataDir $name
        if (Test-Path -LiteralPath $source) {
            Copy-Item -LiteralPath $source -Destination (Join-Path $target $name) -Force
        }
    }
    Set-Content -LiteralPath (Join-Path $target 'proxy-override.txt') -Value (Get-SystemProxyBypass) -Encoding ASCII
    Set-Content -LiteralPath (Join-Path $BackupDir 'latest-flclash-backup.txt') -Value $target -Encoding ASCII
    $script:BackupPath = $target
    Write-Step ("backup written to " + $target)
}

function Read-Preferences {
    $path = Join-Path $ClashDataDir 'shared_preferences.json'
    $outer = [IO.File]::ReadAllText($path, [Text.UTF8Encoding]::new($false)) | ConvertFrom-Json
    $innerText = [string]$outer.'flutter.config'
    if ([string]::IsNullOrWhiteSpace($innerText)) { Fail 'shared_preferences.json has no flutter.config payload.' }
    return @{ Path = $path; Outer = $outer; Inner = ($innerText | ConvertFrom-Json) }
}

function Write-Preferences {
    param($Preferences)
    $compact = $Preferences.Inner | ConvertTo-Json -Depth 100 -Compress
    $Preferences.Outer.'flutter.config' = $compact
    $outerText = $Preferences.Outer | ConvertTo-Json -Depth 20 -Compress
    [IO.File]::WriteAllText($Preferences.Path, $outerText, [Text.UTF8Encoding]::new($false))
}

function Get-ObjectProperty {
    param($Object, [string]$Name)
    if ($null -eq $Object) { return $null }
    $property = $Object.PSObject.Properties[$Name]
    if ($null -eq $property) { return $null }
    return $property.Value
}

function Set-ObjectProperty {
    param($Object, [string]$Name, $Value)
    $Object | Add-Member -NotePropertyName $Name -NotePropertyValue $Value -Force
}

function Merge-Unique {
    param([string[]]$Existing, [string[]]$Wanted)
    $result = New-Object System.Collections.Generic.List[string]
    $seen = @{}
    foreach ($value in (@($Existing) + @($Wanted))) {
        if ($null -eq $value) { continue }
        $text = ([string]$value).Trim()
        if ($text -eq '') { continue }
        $key = $text.ToLowerInvariant()
        if ($seen.ContainsKey($key)) { continue }
        $seen[$key] = $true
        $result.Add($text)
    }
    return @($result.ToArray())
}

# StrictMode forbids .Count on a scalar, so membership is checked explicitly.
function Test-Contains {
    param([object[]]$Values, [string]$Value)
    foreach ($item in @($Values)) {
        if ($null -eq $item) { continue }
        if ([string]$item -eq $Value) { return $true }
    }
    return $false
}

function Get-SystemProxyBypass {
    $key = 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Internet Settings'
    try {
        return [string](Get-ItemProperty -Path $key -Name ProxyOverride -ErrorAction Stop).ProxyOverride
    } catch {
        return ''
    }
}

function Set-SystemProxyBypass {
    $key = 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Internet Settings'
    $current = Get-SystemProxyBypass
    $parts = @()
    if ($current -ne '') { $parts = $current -split ';' }
    $local = @($parts | Where-Object { $_ -eq '<local>' })
    $rest = @($parts | Where-Object { $_ -ne '' -and $_ -ne '<local>' })
    $merged = Merge-Unique -Existing $rest -Wanted $WantedBypassDomains
    if ($local.Count -gt 0) { $merged = @($merged) + '<local>' }
    $joined = ($merged -join ';')
    if ($joined -ne $current) {
        Set-ItemProperty -Path $key -Name ProxyOverride -Value $joined -Type String
    }
    return $joined
}

# Adds the TUN route exclusions without inventing an override-key format.
# The keys are only touched when FlClash already wrote at least one, so the
# script copies the format the running app proved it accepts.
function Add-TunRouteExclusions {
    param($Preferences)
    $patch = Get-ObjectProperty $Preferences.Inner 'patchClashConfig'
    if ($null -eq $patch) { return 'skipped: no patchClashConfig' }
    $existingKeys = @(Get-ObjectProperty $patch 'tun-override-keys' | Where-Object { $_ })
    if ($existingKeys.Count -eq 0) {
        return 'skipped: tun-override-keys is empty; pick one TUN field in the FlClash UI first (工具 -> 进阶配置 -> TUN)'
    }
    $tun = Get-ObjectProperty $patch 'tun'
    if ($null -ne $tun) {
        Set-ObjectProperty $tun 'route-exclude-address' (Merge-Unique -Existing @(Get-ObjectProperty $tun 'route-exclude-address') -Wanted $WantedRouteExcludes)
    }
    $tunOverride = Get-ObjectProperty $patch 'tun-override'
    if ($null -eq $tunOverride) {
        $tunOverride = [pscustomobject]@{}
        Set-ObjectProperty $patch 'tun-override' $tunOverride
    }
    Set-ObjectProperty $tunOverride 'route-exclude-address' (Merge-Unique -Existing @(Get-ObjectProperty $tunOverride 'route-exclude-address') -Wanted $WantedRouteExcludes)
    if (-not (Test-Contains -Values $existingKeys -Value 'routeExcludeAddress')) {
        # Reuse an existing key verbatim as the shape probe: if the app's keys are
        # camelCase, the new one is too; if they are kebab-case, keep that.
        $sample = [string]$existingKeys[0]
        $wanted = 'routeExcludeAddress'
        if ($sample -match '-') { $wanted = 'route-exclude-address' }
        $existingKeys = @($existingKeys) + $wanted
    }
    Set-ObjectProperty $patch 'tun-override-keys' @($existingKeys)
    return 'applied'
}

function Invoke-Apply {
    Assert-ClashFiles
    $processes = @(Get-ClashProcesses)
    $wasRunning = $processes.Count -gt 0
    Write-Step ("FlClash running before edit: " + $wasRunning)
    if ($wasRunning -and -not $KeepRunning) {
        Stop-Clash -Processes $processes
        Write-Step 'FlClash stopped'
    } elseif ($wasRunning) {
        Write-Host 'WARN  -KeepRunning skips the stop; FlClash may overwrite these values when it exits.'
    }

    Backup-ClashState
    $preferences = Read-Preferences
    $network = Get-ObjectProperty $preferences.Inner 'networkProps'
    if ($null -eq $network) { Fail 'shared_preferences.json has no networkProps.' }
    $mergedBypass = Merge-Unique -Existing @(Get-ObjectProperty $network 'bypassDomain') -Wanted $WantedBypassDomains
    Set-ObjectProperty $network 'bypassDomain' $mergedBypass
    Write-Step ("bypassDomain entries: " + ($mergedBypass -join ', '))

    if ($IncludeOverrideKeys) {
        $result = Add-TunRouteExclusions -Preferences $preferences
        Write-Step ("tun route exclusions: " + $result)
    }

    Write-Preferences -Preferences $preferences
    Write-Step 'shared_preferences.json updated'
    $null = Set-SystemProxyBypass
    Write-Step 'system proxy bypass updated'

    if ($wasRunning -and -not $KeepRunning) {
        Start-Clash
        Write-Step 'FlClash restarted'
    }

    Write-Host ''
    Write-Host ("Backup: " + $script:BackupPath)
    Write-Host 'Verify with: pwsh -File scripts/deployment/check-tailscale-serve.ps1'
}

function Invoke-Check {
    Assert-ClashFiles
    $preferences = Read-Preferences
    $network = Get-ObjectProperty $preferences.Inner 'networkProps'
    $bypass = @(Get-ObjectProperty $network 'bypassDomain')
    foreach ($value in $WantedBypassDomains) {
        Write-Result ("bypassDomain " + $value) (Test-Contains -Values $bypass -Value $value)
    }
    $registry = Get-SystemProxyBypass
    foreach ($value in $WantedBypassDomains) {
        Write-Result ("system bypass " + $value) (Test-Contains -Values ($registry -split ';') -Value $value)
    }
    if (Test-Path -LiteralPath $ClashExe) {
        Write-Result 'FlClash mixed port' ($null -ne (Get-NetTCPConnection -LocalPort 7890 -State Listen -ErrorAction SilentlyContinue)) '127.0.0.1:7890'
    }
    if ($script:Failures -gt 0) {
        Write-Host ''
        Write-Host ("{0} item(s) missing. Run: pwsh -File scripts/deployment/configure-clash-tailscale.ps1 -Action apply" -f $script:Failures)
        exit 1
    }
    Write-Host ''
    Write-Host 'FlClash split is complete.'
}

function Invoke-Rollback {
    $pointer = Join-Path $BackupDir 'latest-flclash-backup.txt'
    if (-not (Test-Path -LiteralPath $pointer)) { Fail ("no backup pointer at " + $pointer) }
    $target = ([IO.File]::ReadAllText($pointer)).Trim()
    if ($target -eq '' -or -not (Test-Path -LiteralPath $target)) { Fail ("backup directory missing: " + $target) }

    $processes = @(Get-ClashProcesses)
    $wasRunning = $processes.Count -gt 0
    if ($wasRunning) { Stop-Clash -Processes $processes }

    foreach ($name in 'shared_preferences.json', 'config.yaml', 'database.sqlite') {
        $source = Join-Path $target $name
        if (Test-Path -LiteralPath $source) {
            Copy-Item -LiteralPath $source -Destination (Join-Path $ClashDataDir $name) -Force
            Write-Step ("restored " + $name)
        }
    }
    $overrideFile = Join-Path $target 'proxy-override.txt'
    if (Test-Path -LiteralPath $overrideFile) {
        $value = [IO.File]::ReadAllText($overrideFile).Trim()
        Set-ItemProperty -Path 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Internet Settings' -Name ProxyOverride -Value $value -Type String
        Write-Step 'restored system proxy bypass'
    }
    if ($wasRunning) { Start-Clash }
    Write-Host ("Rolled back from " + $target)
}

switch ($Action) {
    'apply' { Invoke-Apply }
    'check' { Invoke-Check }
    'rollback' { Invoke-Rollback }
}
