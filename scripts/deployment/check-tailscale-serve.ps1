[CmdletBinding()]
param(
  [string]$Origin = 'https://mibook.tail8a7068.ts.net',
  [int]$HubPort = 7434,
  [int]$ProxyPort = 7899
)

$failed = 0
function Report([string]$Name, [bool]$Ok, [string]$Detail = '') {
  if ($Ok) {
    Write-Host ("PASS  {0}  {1}" -f $Name, $Detail)
  } else {
    Write-Host ("FAIL  {0}  {1}" -f $Name, $Detail)
    $script:failed++
  }
}

$tailscale = Get-Command tailscale.exe -ErrorAction SilentlyContinue
Report 'tailscale.exe' ($null -ne $tailscale) $(if ($tailscale) { $tailscale.Source } else { 'not in PATH' })
if ($tailscale) {
  $status = & $tailscale.Source status 2>&1
  Report 'tailscale status' ($LASTEXITCODE -eq 0) (($status | Select-Object -First 1) -join '')
  $serve = & $tailscale.Source serve status 2>&1
  Report 'serve status' ($LASTEXITCODE -eq 0 -and ($serve -join "`n") -match [regex]::Escape($Origin)) (($serve | Select-Object -First 3) -join ' / ')
  $ip = (& $tailscale.Source ip -4 2>&1 | Select-Object -First 1).Trim()
} else {
  $ip = ''
}

$uri = [uri]$Origin
$dns = @()
try { $dns = Resolve-DnsName -Name $uri.Host -Type A -ErrorAction Stop | ForEach-Object { $_.IPAddress } } catch {}
Report 'MagicDNS' ($ip -ne '' -and ($dns -contains $ip)) ("{0} -> {1}" -f $uri.Host, ($dns -join ', '))

$proxy = Test-NetConnection -ComputerName 127.0.0.1 -Port $ProxyPort -WarningAction SilentlyContinue
Report 'control proxy' $proxy.TcpTestSucceeded ("127.0.0.1:{0}" -f $ProxyPort)

$local = $null
try { $local = Invoke-WebRequest -Uri ("http://127.0.0.1:{0}/api/auth/status" -f $HubPort) -UseBasicParsing -NoProxy -TimeoutSec 10 } catch {}
Report 'Hub loopback' ($null -ne $local -and $local.StatusCode -eq 200) $(if ($local) { "HTTP $($local.StatusCode)" } else { 'unreachable' })

$https = $null
for ($attempt = 1; $attempt -le 3; $attempt++) {
  try {
    $https = Invoke-WebRequest -Uri ("{0}/api/auth/status" -f $Origin.TrimEnd('/')) -UseBasicParsing -NoProxy -TimeoutSec 20
    if ($https.StatusCode -eq 200) { break }
  } catch {}
  if ($attempt -lt 3) { Start-Sleep -Seconds 2 }
}
Report 'Hub via Serve' ($null -ne $https -and $https.StatusCode -eq 200) $(if ($https) { "HTTP $($https.StatusCode)" } else { 'unreachable' })

if ($failed -gt 0) {
  Write-Host ("`n{0} check(s) failed. Do not use a raw IP URL; use the exact MagicDNS origin above." -f $failed)
  exit 1
}
Write-Host "`nAll checks passed."
