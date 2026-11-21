[CmdletBinding()]
param(
  [string]$Origin = 'https://mibook.tail8a7068.ts.net',
  [int]$HubPort = 7434,
  [int]$ProxyPort = 7899,
  # Skip the checks that need the same-host proxy split.
  [switch]$SkipProxyPath
)

# Read-only health check for the tailnet-only Serve origin. It answers three
# different questions separately, because they fail for different reasons:
#   1. Is the Hub itself healthy on loopback?
#   2. Is Serve forwarding correctly? (-NoProxy bypasses any local proxy)
#   3. Does the same browser work with the system proxy on? (no -NoProxy)
# A failure in 3 with 2 passing means the local Clash split is missing, not Serve.

$failed = 0
function Report([string]$Name, [bool]$Ok, [string]$Detail = '') {
  if ($Ok) {
    Write-Host ("PASS  {0}  {1}" -f $Name, $Detail)
  } else {
    Write-Host ("FAIL  {0}  {1}" -f $Name, $Detail)
    $script:failed++
  }
}
function Note([string]$Message) { Write-Host ("INFO  " + $Message) }

$tailscale = Get-Command tailscale.exe -ErrorAction SilentlyContinue
if (-not $tailscale -and (Test-Path 'D:\Tailscale\tailscale.exe')) {
  $tailscale = Get-Item 'D:\Tailscale\tailscale.exe'
}
Report 'tailscale.exe' ($null -ne $tailscale) $(if ($tailscale) { $tailscale.Source } else { 'not in PATH' })
if ($tailscale) {
  $status = & $tailscale.Source status 2>&1
  Report 'tailscale status' ($LASTEXITCODE -eq 0) (($status | Select-Object -First 1) -join '')
  $serve = & $tailscale.Source serve status 2>&1
  Report 'serve status' ($LASTEXITCODE -eq 0 -and ($serve -join "`n") -match [regex]::Escape($Origin)) (($serve | Select-Object -First 3) -join ' / ')
  $ip = (& $tailscale.Source ip -4 2>&1 | Select-Object -First 1).Trim()
  $prefs = ''
  try { $prefs = (& $tailscale.Source debug prefs 2>$null | Out-String) } catch { }
  Report 'not logged out' ($prefs -match '"LoggedOut":\s*false') ''
} else {
  $ip = ''
}

$uri = [uri]$Origin
$dns = @()
try { $dns = Resolve-DnsName -Name $uri.Host -Type A -ErrorAction Stop | ForEach-Object { $_.IPAddress } } catch {}
Report 'MagicDNS' ($ip -ne '' -and ($dns -contains $ip)) ("{0} -> {1}" -f $uri.Host, ($dns -join ', '))

$proxy = Test-NetConnection -ComputerName 127.0.0.1 -Port $ProxyPort -WarningAction SilentlyContinue
Report 'control proxy' $proxy.TcpTestSucceeded ("127.0.0.1:{0}" -f $ProxyPort)

$hostsPath = Join-Path $env:SystemRoot 'System32\drivers\etc\hosts'
$pinned = @()
if (Test-Path -LiteralPath $hostsPath) {
  $pinned = @([IO.File]::ReadAllLines($hostsPath) | Where-Object { $_ -match 'controlplane\.tailscale\.com' -and $_ -notmatch '^\s*#' })
}
Report 'hosts has no pinned control plane' ($pinned.Count -eq 0) ($pinned -join ' | ')

# A SYSTEM task registered from an elevated session is not always enumerable from
# a normal user session, so the running proxy is the authoritative signal: the
# task starts it from svchost.exe, the old Startup shortcut started it from
# explorer.exe under the interactive user.
$task = Get-ScheduledTask -TaskName 'AgentRepo-TsProxy' -ErrorAction SilentlyContinue
if ($null -ne $task) {
  Report 'tsproxy AtStartup task' $true ([string]$task.State)
} else {
  $underSvchost = $false
  foreach ($process in @(Get-CimInstance Win32_Process -Filter "Name='tsproxy.exe'" -ErrorAction SilentlyContinue)) {
    $parent = Get-CimInstance Win32_Process -Filter ("ProcessId=" + $process.ParentProcessId) -ErrorAction SilentlyContinue
    if ($null -ne $parent -and $parent.Name -eq 'svchost.exe') { $underSvchost = $true }
  }
  Report 'tsproxy AtStartup task' $underSvchost $(if ($underSvchost) { 'running as SYSTEM under svchost (task not enumerable without admin)' } else { 'not registered' })
}

$local = $null
try { $local = Invoke-WebRequest -Uri ("http://127.0.0.1:{0}/api/auth/status" -f $HubPort) -UseBasicParsing -NoProxy -TimeoutSec 10 } catch {}
Report 'Hub loopback' ($null -ne $local -and $local.StatusCode -eq 200) $(if ($local) { "HTTP $($local.StatusCode)" } else { 'unreachable' })

$https = $null
$httpsDetail = 'unreachable'
for ($attempt = 1; $attempt -le 3; $attempt++) {
  try {
    $https = Invoke-WebRequest -Uri ("{0}/api/auth/status" -f $Origin.TrimEnd('/')) -UseBasicParsing -NoProxy -TimeoutSec 20
    if ($https.StatusCode -eq 200) { $httpsDetail = "HTTP $($https.StatusCode)"; break }
  } catch {
    # A 403 is a Hub answer, not a transport failure: surface it verbatim.
    if ($_.Exception.Response) {
      $code = [int]$_.Exception.Response.StatusCode
      $httpsDetail = "HTTP $code"
      if ($code -eq 403) {
        $httpsDetail = 'HTTP 403 (Hub refused the proxied request: restart it with --trust-same-host-proxy)'
      }
    }
  }
  if ($attempt -lt 3) { Start-Sleep -Seconds 2 }
}
Report 'Hub via Serve (direct)' ($null -ne $https -and $https.StatusCode -eq 200) $httpsDetail

if (-not $SkipProxyPath) {
  $systemProxy = ''
  try { $systemProxy = [string](Get-ItemProperty -Path 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Internet Settings' -Name ProxyServer -ErrorAction Stop).ProxyServer } catch {}
  $proxyEnabled = 0
  try { $proxyEnabled = [int](Get-ItemProperty -Path 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Internet Settings' -Name ProxyEnable -ErrorAction Stop).ProxyEnable } catch {}

  if ($proxyEnabled -ne 1) {
    Note 'system proxy is off; the same browser path is already direct'
  } else {
    $viaProxy = $null
    for ($attempt = 1; $attempt -le 2; $attempt++) {
      try {
        $viaProxy = Invoke-WebRequest -Uri ("{0}/api/auth/status" -f $Origin.TrimEnd('/')) -UseBasicParsing -TimeoutSec 25
        if ($viaProxy.StatusCode -eq 200) { break }
      } catch {}
      if ($attempt -lt 2) { Start-Sleep -Seconds 2 }
    }
    # Deliberately no -NoProxy here: this is exactly what the external browser does.
    Report 'Hub via Serve (system proxy on)' ($null -ne $viaProxy -and $viaProxy.StatusCode -eq 200) ("proxy " + $systemProxy)
    if ($null -eq $viaProxy -or $viaProxy.StatusCode -ne 200) {
      Note 'Serve is fine but the local proxy hijacks it. Run:'
      Note 'pwsh -File scripts/deployment/configure-clash-tailscale.ps1 -Action apply'
    }
  }
}

$standby = ''
try { $standby = (& powercfg /query SCHEME_CURRENT SUB_SLEEP STANDBYIDLE 2>&1 | Out-String) } catch {}
$acLine = @($standby -split "`r?`n" | Where-Object { $_ -match '交流' } | Select-Object -First 1)
Report 'AC standby disabled' ($acLine.Count -eq 1 -and $acLine[0] -match '0x00000000') ''

if ($failed -gt 0) {
  Write-Host ("`n{0} check(s) failed. Do not use a raw IP URL; use the exact MagicDNS origin above." -f $failed)
  exit 1
}
Write-Host "`nAll checks passed."
