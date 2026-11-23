#requires -Version 5.1
<#
User-scoped Runner lifecycle adapter. Does not install Tailscale or change execution policy.
Run from a non-elevated Windows PowerShell console. The scheduled task uses an installed
private copy of this file, not the source checkout. No task/process killing fallback.
#>
[CmdletBinding()]
param(
    [Parameter(Mandatory = $true)]
    [ValidateSet('pair', 'install', 'start', 'stop', 'status', 'uninstall', 'run')]
    [string]$Action,
    [string]$Config = (Join-Path $env:LOCALAPPDATA 'AgentRepo\Runner\runner.json')
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
# A session started by Task Scheduler can run without this shell's module path.
# Cmdlets such as Get-ScheduledTask must autoload, so the engine's own module
# directory is guaranteed present before anything else runs.
$engineModules = Join-Path $PSHOME 'Modules'
if (-not (($env:PSModulePath -split ';') -contains $engineModules)) {
    $env:PSModulePath = if ([string]::IsNullOrEmpty($env:PSModulePath)) { $engineModules } else { $engineModules + ';' + $env:PSModulePath }
}
$script:Identity = [Security.Principal.WindowsIdentity]::GetCurrent()
$script:Sid = $script:Identity.User.Value
$script:ManagedRoot = Join-Path $env:LOCALAPPDATA 'AgentRepo\Runner'
$script:AnchorPath = Join-Path $script:ManagedRoot 'ownership.json'
$script:ToolsDir = Join-Path $script:ManagedRoot 'tools'
$script:InstalledScript = Join-Path $script:ToolsDir 'runnerctl.ps1'
$script:LogsDir = Join-Path $script:ManagedRoot 'logs'
$script:TaskName = 'AgentRepo Runner-' + $script:Sid
$script:PowerShellExe = Join-Path $env:SystemRoot 'System32\WindowsPowerShell\v1.0\powershell.exe'
$script:Utf8 = New-Object Text.UTF8Encoding($false, $true)
$script:ControlGuard = $null

function Fail([string]$Message) {
    $errorObject = New-Object InvalidOperationException($Message)
    $errorObject.Data['runnerctl_safe'] = $true
    throw $errorObject
}
function Same-Path([string]$Left, [string]$Right) {
    return [string]::Equals($Left, $Right, [StringComparison]::OrdinalIgnoreCase)
}
function Path-IsWithin([string]$Child, [string]$Parent) {
    return (Same-Path $Child $Parent) -or $Child.StartsWith(($Parent.TrimEnd('\') + '\'), [StringComparison]::OrdinalIgnoreCase)
}
function Get-FullLocalPath([object]$Value, [string]$Label) {
    if ($Value -isnot [string] -or [string]::IsNullOrWhiteSpace($Value) -or $Value -match '[\x00-\x1f]') {
        Fail ($Label + ' must be an absolute local path.')
    }
    # No UNC/device paths, drive-relative paths, alternate data streams or wildcard syntax.
    if ($Value -notmatch '^[A-Za-z]:[\\/]' -or $Value.Substring(2) -match '[:*?"<>|]') {
        Fail ($Label + ' must be a local drive path, not UNC/device/relative syntax.')
    }
    $full = [IO.Path]::GetFullPath($Value).TrimEnd('\')
    if ($full.Length -le 2) { Fail ($Label + ' cannot be a drive root.') }
    Assert-NoReparse $full
    return $full
}
function Assert-NoReparse([string]$Path) {
    $cursor = $Path
    while ($cursor.Length -gt 3) {
        if (Test-Path -LiteralPath $cursor) {
            $item = Get-Item -LiteralPath $cursor -Force
            if (($item.Attributes -band [IO.FileAttributes]::ReparsePoint) -ne 0) {
                Fail 'Symlinks, junctions and reparse-point path components are not supported.'
            }
        }
        $parent = [IO.Path]::GetDirectoryName($cursor)
        if ([string]::IsNullOrEmpty($parent) -or (Same-Path $parent $cursor)) { break }
        $cursor = $parent
    }
}
# Assert-AttachmentConfig validates the opt-in native attachment closure. Every
# root must be an existing local directory that is narrower than the user
# profile and disjoint from Runner state and Agent native homes; the Go engine
# applies the same rules again before it reads anything.
function Assert-AttachmentConfig([object]$Raw, [object]$Normal, [string]$Data, [string[]]$NativeRoots) {
    $names = @('attachment_roots', 'attachment_max_count', 'attachment_total_bytes', 'attachment_file_bytes', 'attachment_depth')
    $enabledProperty = $Raw.PSObject.Properties['native_attachments_enabled']
    $enabled = $false
    if ($null -ne $enabledProperty) {
        if ($enabledProperty.Value -isnot [bool]) { Fail 'native_attachments_enabled must be a boolean.' }
        $enabled = [bool]$enabledProperty.Value
    }
    if (-not $enabled) {
        foreach ($name in $names) {
            if ($null -ne $Raw.PSObject.Properties[$name]) { Fail ($name + ' requires native_attachments_enabled: true.') }
        }
        return
    }
    $Normal['native_attachments_enabled'] = $true
    $rootsProperty = $Raw.PSObject.Properties['attachment_roots']
    if ($null -eq $rootsProperty) { Fail 'attachment_roots is required when native_attachments_enabled is true.' }
    $entries = $rootsProperty.Value
    if ($entries -isnot [Array] -or $entries.Count -eq 0) { Fail 'attachment_roots must be a nonempty array of absolute directories.' }
    $roots = @()
    foreach ($entry in $entries) {
        $root = Get-FullLocalPath $entry 'attachment_roots entry'
        if (-not [IO.Directory]::Exists($root)) { Fail 'Each attachment root must be an existing directory.' }
        if (-not [string]::IsNullOrEmpty($env:USERPROFILE) -and (Same-Path $root $env:USERPROFILE)) { Fail 'An attachment root must be narrower than the user profile.' }
        if ((Path-IsWithin $Data $root) -or (Path-IsWithin $root $Data)) { Fail 'Attachment roots must not overlap Runner data.' }
        if ((Path-IsWithin $root $script:ToolsDir) -or (Path-IsWithin $root $script:LogsDir) -or (Path-IsWithin $root $script:ManagedRoot) -or (Path-IsWithin $root $script:ConfigPath)) { Fail 'Attachment roots must not contain managed Runner tools, logs, configuration or state.' }
        foreach ($native in $NativeRoots) {
            if ((Path-IsWithin $root $native) -or (Path-IsWithin $native $root)) { Fail 'Attachment roots must not overlap an Agent native home.' }
        }
        $roots += $root
    }
    $Normal['attachment_roots'] = $roots
    foreach ($entry in @(@('attachment_max_count', [int64]64), @('attachment_total_bytes', [int64]67108864), @('attachment_file_bytes', [int64]16777216), @('attachment_depth', [int64]16))) {
        $property = $Raw.PSObject.Properties[$entry[0]]
        $value = $entry[1]
        if ($null -ne $property) {
            $raw = $property.Value
            if (($raw -isnot [int] -and $raw -isnot [long]) -or [int64]$raw -le 0) { Fail ($entry[0] + ' must be a positive integer.') }
            $value = [int64]$raw
        }
        $Normal[$entry[0]] = $value
    }
    if ($Normal['attachment_file_bytes'] -gt $Normal['attachment_total_bytes']) { Fail 'attachment_file_bytes cannot exceed attachment_total_bytes.' }
}
function Get-Hash([byte[]]$Bytes) {
    $sha = [Security.Cryptography.SHA256]::Create()
    try { return ([BitConverter]::ToString($sha.ComputeHash($Bytes))).Replace('-', '').ToLowerInvariant() }
    finally { $sha.Dispose() }
}
function Get-FileHashValue([string]$Path) { return Get-Hash ([IO.File]::ReadAllBytes($Path)) }
function Get-TextHash([string]$Text) { return Get-Hash ($script:Utf8.GetBytes($Text)) }
function Read-Json([string]$Path) {
    Assert-NoReparse $Path
    try { $value = [IO.File]::ReadAllText($Path, $script:Utf8) | ConvertFrom-Json }
    catch { Fail 'A required JSON file is unavailable or invalid; no contents were printed.' }
    if ($value -isnot [pscustomobject]) { Fail 'JSON must contain one object.' }
    return $value
}
function Field([object]$Object, [string]$Name) {
    $property = $Object.PSObject.Properties[$Name]
    if ($null -eq $property) { return $null }
    return $property.Value
}
function Assert-String([object]$Value, [string]$Name) {
    if ($Value -isnot [string] -or [string]::IsNullOrWhiteSpace($Value) -or $Value -match '[\x00-\x1f]') {
        Fail ($Name + ' must be a nonempty single-line string.')
    }
}
function Validate-Config([object]$Raw) {
    $allowed = @('schema_version', 'binary', 'data_dir', 'hub_url', 'device_name', 'codex_home', 'claude_home', 'codex_bin', 'claude_bin', 'path', 'session_policy', 'tailnet', 'tailnet_hostname', 'agent_proxy', 'agent_no_proxy', 'native_attachments_enabled', 'attachment_roots', 'attachment_max_count', 'attachment_total_bytes', 'attachment_file_bytes', 'attachment_depth')
    foreach ($property in $Raw.PSObject.Properties) {
        if ($allowed -cnotcontains $property.Name) { Fail 'Configuration contains an unknown or forbidden field.' }
    }
    $version = Field $Raw 'schema_version'
    if (($version -isnot [int] -and $version -isnot [long]) -or $version -ne 1) { Fail 'schema_version must be integer 1.' }
    $binary = Get-FullLocalPath (Field $Raw 'binary') 'binary'
    if (-not [IO.File]::Exists($binary) -or [IO.Path]::GetExtension($binary) -ine '.exe') {
        Fail 'binary must name an existing agentrepo .exe, not a shell wrapper.'
    }
    $data = Get-FullLocalPath (Field $Raw 'data_dir') 'data_dir'
    $hub = Field $Raw 'hub_url'
    Assert-String $hub 'hub_url'
    $uri = $null
    if (-not [Uri]::TryCreate($hub, [UriKind]::Absolute, [ref]$uri)) { Fail 'hub_url must be an absolute URL.' }
    if ($uri.Port -lt 1 -or $uri.Port -gt 65535) { Fail 'hub_url must use a valid nonzero TCP port.' }
    if ($uri.UserInfo -or $hub -match '[?#%\s]' -or $hub -notmatch '^https?://(\[[^\]]+\]|[^/?#]+?)/?$' -or ($uri.AbsolutePath -ne '/' -and $uri.AbsolutePath -ne '')) {
        Fail 'hub_url cannot contain credentials, subpaths, query strings, fragments, encoded hosts or whitespace.'
    }
    # Inspect ORIGINAL authority spelling: Uri normalizes 127.1, hex and decimal
    # IP aliases into loopback, which must not expand the HTTP exception.
    if ($uri.Scheme -ne 'https' -and -not ($uri.Scheme -eq 'http' -and $hub -match '^http://(?:127\.0\.0\.1|\[::1\])(?::[0-9]+)?/?$')) {
        Fail 'Use HTTPS, or HTTP only with literal 127.0.0.1 or [::1].'
    }
    $deviceName = Field $Raw 'device_name'
    Assert-String $deviceName 'device_name'
    $normal = [ordered]@{ schema_version = 1; binary = $binary; data_dir = $data; hub_url = $hub; device_name = $deviceName }
    foreach ($name in @('codex_home', 'claude_home', 'codex_bin', 'claude_bin')) {
        $value = Field $Raw $name
        if ($null -ne $value) {
            $optionalPath = Get-FullLocalPath $value $name
            if ($name.EndsWith('_home') -and -not [IO.Directory]::Exists($optionalPath)) { Fail 'An optional native home must be an existing directory.' }
            if ($name.EndsWith('_bin') -and -not [IO.File]::Exists($optionalPath)) { Fail 'An optional Agent entry must be an existing file.' }
            $normal[$name] = $optionalPath
        }
    }
    $proxyProperty = $Raw.PSObject.Properties['agent_proxy']
    if ($null -ne $proxyProperty) {
        $proxy = $proxyProperty.Value
        if ($proxy -isnot [string] -or [string]::IsNullOrWhiteSpace($proxy) -or $proxy -match '[\s?#]' -or $proxy -notmatch '^(https?|socks5h?)://[^/@]+$') {
            Fail 'agent_proxy must be a credential-free http(s) or socks5 proxy URL without path, query or whitespace.'
        }
        $normal['agent_proxy'] = $proxy
    }
    $noProxyProperty = $Raw.PSObject.Properties['agent_no_proxy']
    if ($null -ne $noProxyProperty) {
        if ($null -eq $proxyProperty) { Fail 'agent_no_proxy requires agent_proxy.' }
        $noProxy = $noProxyProperty.Value
        if ($noProxy -isnot [string] -or [string]::IsNullOrWhiteSpace($noProxy) -or $noProxy -match '\s') {
            Fail 'agent_no_proxy must be a comma-separated list without whitespace.'
        }
        $normal['agent_no_proxy'] = $noProxy
    }
    if ($null -ne $Raw.PSObject.Properties['tailnet']) {
        $tailnet = Field $Raw 'tailnet'
        if ($tailnet -isnot [bool]) { Fail 'tailnet must be a boolean.' }
        if ($tailnet) { $normal['tailnet'] = $true }
    }
    if ($null -ne $Raw.PSObject.Properties['tailnet_hostname']) {
        if (-not ($normal.Contains('tailnet'))) { Fail 'tailnet_hostname requires tailnet: true.' }
        $hostname = Field $Raw 'tailnet_hostname'
        if ($hostname -isnot [string] -or [string]::IsNullOrWhiteSpace($hostname) -or $hostname -notmatch '^[a-z0-9][a-z0-9-]{0,62}$') {
            Fail 'tailnet_hostname must be a lowercase DNS label.'
        }
        $normal['tailnet_hostname'] = $hostname
    }
    $policyProperty = $Raw.PSObject.Properties['session_policy']
    if ($null -ne $policyProperty) {
        $policy = $policyProperty.Value
        if ($policy -isnot [string] -or @('sync', 'connect-only') -cnotcontains $policy) {
            Fail 'session_policy must be sync or connect-only.'
        }
        $normal['session_policy'] = $policy
    }
    $pathEntries = Field $Raw 'path'
    if ($null -ne $pathEntries) {
        if ($pathEntries -isnot [Array] -or $pathEntries.Count -eq 0) { Fail 'path must be a nonempty array of absolute directories.' }
        $normal['path'] = @($pathEntries | ForEach-Object {
            $entry = Get-FullLocalPath $_ 'path entry'
            if (-not [IO.Directory]::Exists($entry) -or $entry.Contains(';')) { Fail 'Each PATH entry must be an existing directory without a semicolon.' }
            $entry
        })
    }
    foreach ($critical in @($env:USERPROFILE, $env:LOCALAPPDATA, $env:APPDATA, $env:SystemRoot, $env:ProgramFiles, ${env:ProgramFiles(x86)})) {
        if (-not [string]::IsNullOrEmpty($critical) -and (Same-Path $data $critical)) { Fail 'data_dir cannot be a user/system application root.' }
    }
    $nativeRoots = @((Join-Path $env:USERPROFILE '.codex'), (Join-Path $env:USERPROFILE '.claude'))
    foreach ($name in @('codex_home', 'claude_home')) { if ($normal.Contains($name)) { $nativeRoots += $normal[$name] } }
    foreach ($native in $nativeRoots) {
        if ((Path-IsWithin $data $native) -or (Path-IsWithin $native $data)) { Fail 'Runner data must not overlap an Agent native home.' }
    }
    Assert-AttachmentConfig $Raw $normal $data $nativeRoots
    if ((Path-IsWithin $script:ManagedRoot $data) -or (Path-IsWithin $data $script:ToolsDir) -or (Path-IsWithin $data $script:LogsDir) -or (Path-IsWithin $script:ConfigPath $data)) { Fail 'Runner data must be separate from managed tools, manager logs and the config file.' }
    if (Test-Path -LiteralPath (Join-Path $data 'hub\agentrepo.db')) { Fail 'Runner data_dir belongs to Hub/local mode; use a different directory.' }
    if ((Test-Path -LiteralPath (Join-Path $data '.git')) -or (Test-Path -LiteralPath (Join-Path $data 'AGENTS.md'))) { Fail 'Do not use a source checkout as data_dir.' }
    if ([IO.Directory]::Exists($data)) {
        $entries = @([IO.Directory]::EnumerateFileSystemEntries($data))
        if ($entries.Count -gt 0 -and -not [IO.Directory]::Exists((Join-Path $data 'runner'))) { Fail 'Nonempty data_dir is not a recognizable Runner directory.' }
    }
    return [pscustomobject]$normal
}
function Read-Config([string]$Path) {
    if (-not [IO.File]::Exists($Path)) { Fail 'Config file is missing. Copy and edit runner-config.example.json first.' }
    Assert-NoReparse $Path
    try {
        $bytes = [IO.File]::ReadAllBytes($Path)
        $text = $script:Utf8.GetString($bytes)
        if ($text.Length -gt 0 -and $text[0] -eq [char]0xFEFF) { $text = $text.Substring(1) }
        $raw = $text | ConvertFrom-Json
    } catch { Fail 'Config is not a valid UTF-8 JSON object.' }
    if ($raw -isnot [pscustomobject]) { Fail 'Config must contain one JSON object.' }
    $normal = Validate-Config $raw
    $script:LastLoadedConfigHash = Get-Hash $bytes
    return $normal
}
function Protect-PrivatePath([string]$Path, [bool]$Directory) {
    Assert-NoReparse $Path
    $security = if ($Directory) { New-Object Security.AccessControl.DirectorySecurity } else { New-Object Security.AccessControl.FileSecurity }
    $security.SetOwner($script:Identity.User)
    $security.SetAccessRuleProtection($true, $false)
    $inheritance = if ($Directory) { [Security.AccessControl.InheritanceFlags]'ContainerInherit,ObjectInherit' } else { [Security.AccessControl.InheritanceFlags]::None }
    foreach ($sidText in @($script:Sid, 'S-1-5-18', 'S-1-5-32-544')) {
        $sidObject = New-Object Security.Principal.SecurityIdentifier($sidText)
        $rule = New-Object Security.AccessControl.FileSystemAccessRule($sidObject, [Security.AccessControl.FileSystemRights]::FullControl, $inheritance, [Security.AccessControl.PropagationFlags]::None, [Security.AccessControl.AccessControlType]::Allow)
        $security.AddAccessRule($rule)
    }
    if ($Directory) { [IO.Directory]::SetAccessControl($Path, $security) } else { [IO.File]::SetAccessControl($Path, $security) }
}
function New-PrivateDirectory([string]$Path) {
    Assert-NoReparse $Path
    [void][IO.Directory]::CreateDirectory($Path)
    Protect-PrivatePath $Path $true
}
function Protect-DataTree([string]$Directory) {
    # Called only on a validated isolated Runner directory, NEVER on native homes.
    Protect-PrivatePath $Directory $true
    foreach ($entry in (Get-ChildItem -LiteralPath $Directory -Force)) {
        if (($entry.Attributes -band [IO.FileAttributes]::ReparsePoint) -ne 0) { Fail 'Data tree contains a reparse point; no traversal is allowed.' }
        if ($entry.PSIsContainer) { Protect-DataTree $entry.FullName } else { Protect-PrivatePath $entry.FullName $false }
    }
}
function Assert-PrivateAcl([string]$Path) {
    Assert-NoReparse $Path
    # Read the security descriptor through .NET rather than the Get-Acl cmdlet:
    # a failed Microsoft.PowerShell.Security autoload inside a non-interactive
    # task must not block the managed Runner.
    $acl = if ([IO.Directory]::Exists($Path)) {
        (New-Object IO.DirectoryInfo($Path)).GetAccessControl()
    } else {
        (New-Object IO.FileInfo($Path)).GetAccessControl()
    }
    $ownerSid = $acl.GetOwner([Security.Principal.SecurityIdentifier]).Value
    if (@($script:Sid, 'S-1-5-18', 'S-1-5-32-544') -notcontains $ownerSid) { Fail 'Managed state is owned by an unexpected principal.' }
    foreach ($rule in $acl.GetAccessRules($true, $true, [Security.Principal.SecurityIdentifier])) {
        if ($rule.AccessControlType -eq [Security.AccessControl.AccessControlType]::Allow -and @($script:Sid, 'S-1-5-18', 'S-1-5-32-544') -notcontains $rule.IdentityReference.Value) {
            Fail 'Managed configuration/data has a non-private ACL; run install from the owning non-elevated account.'
        }
    }
}
function Prepare-PrivatePaths([object]$Cfg) {
    $configParent = [IO.Path]::GetDirectoryName($script:ConfigPath)
    foreach ($critical in @($env:USERPROFILE, $env:LOCALAPPDATA, $env:APPDATA, $env:SystemRoot, $env:ProgramFiles, ${env:ProgramFiles(x86)})) {
        if (-not [string]::IsNullOrEmpty($critical) -and (Same-Path $configParent $critical)) { Fail 'Put the config in its own private subdirectory.' }
    }
    if ($configParent.Length -le 3) { Fail 'Config cannot be placed directly in a drive root.' }
    $ancestor = $configParent
    while ($ancestor.Length -gt 3) {
        if ((Test-Path -LiteralPath (Join-Path $ancestor '.git')) -or (Test-Path -LiteralPath (Join-Path $ancestor 'AGENTS.md'))) { Fail 'Keep private configuration outside source checkouts; their ACLs will not be changed.' }
        $ancestor = [IO.Path]::GetDirectoryName($ancestor)
    }
    foreach ($native in @((Join-Path $env:USERPROFILE '.codex'), (Join-Path $env:USERPROFILE '.claude'), (Field $Cfg 'codex_home'), (Field $Cfg 'claude_home'))) {
        if ($null -ne $native -and ((Path-IsWithin $configParent $native) -or (Path-IsWithin $native $configParent))) { Fail 'Config directory must not overlap a native Agent home.' }
    }
    foreach ($directory in @($script:ManagedRoot, $script:ToolsDir, $script:LogsDir, $configParent, $Cfg.data_dir)) { New-PrivateDirectory $directory }
    Protect-PrivatePath $script:ConfigPath $false
    Protect-DataTree $script:LogsDir
    Protect-DataTree $Cfg.data_dir
}
function Write-PrivateJson([string]$Path, [object]$Value) {
    Assert-NoReparse $Path
    $temp = Join-Path ([IO.Path]::GetDirectoryName($Path)) ([Guid]::NewGuid().ToString('N') + '.tmp')
    $json = ConvertTo-Json -InputObject $Value -Depth 8
    [IO.File]::WriteAllText($temp, $json, $script:Utf8)
    Protect-PrivatePath $temp $false
    if ([IO.File]::Exists($Path)) {
        # Windows PowerShell's File.Replace rejects a null backup path with
        # "The path is not of a legal form", so a transient backup is used and
        # removed immediately; the receipt never keeps a second copy.
        $backup = $temp + '.bak'
        [IO.File]::Replace($temp, $Path, $backup)
        Remove-Item -LiteralPath $backup -Force -ErrorAction SilentlyContinue
    } else { [IO.File]::Move($temp, $Path) }
}
function Read-Anchor {
    if (-not [IO.File]::Exists($script:AnchorPath)) { return $null }
    Assert-PrivateAcl $script:ManagedRoot
    Assert-PrivateAcl $script:AnchorPath
    $receipt = Read-Json $script:AnchorPath
    if ((Field $receipt 'format_version') -ne 1 -or (Field $receipt 'owner_sid') -cne $script:Sid -or (Field $receipt 'task_name') -cne $script:TaskName) { Fail 'Singleton ownership record is invalid or belongs to another user.' }
    $savedConfig = Get-FullLocalPath (Field $receipt 'config_path') 'receipt config path'
    if (-not (Same-Path $savedConfig $script:ConfigPath)) { Fail 'Another config owns this user Runner. Use its original config to stop/uninstall first.' }
    if ((Field $receipt 'owner_marker') -cne ('AgentRepo.Runner.v1.' + $script:Sid + '.' + (Get-TextHash $savedConfig.ToLowerInvariant()))) { Fail 'Ownership marker mismatch.' }
    $mirrorPath = Join-Path ([IO.Path]::GetDirectoryName($savedConfig)) 'install-receipt.json'
    Assert-PrivateAcl $mirrorPath
    if ((Get-FileHashValue $mirrorPath) -cne (Get-FileHashValue $script:AnchorPath)) { Fail 'Ownership records differ; previous lifecycle update may be incomplete. Preserve records for recovery.' }
    return $receipt
}
function Save-Receipt([object]$Receipt, [string]$State) {
    $Receipt.state = $State
    $Receipt.updated_utc = [DateTime]::UtcNow.ToString('o')
    $mirrorPath = Join-Path ([IO.Path]::GetDirectoryName($Receipt.config_path)) 'install-receipt.json'
    Write-PrivateJson $mirrorPath $Receipt
    Write-PrivateJson $script:AnchorPath $Receipt
}
function New-Receipt([object]$Cfg) {
    if ($script:LastLoadedConfigHash -cne (Get-FileHashValue $script:ConfigPath)) { Fail 'Config changed during the operation; no stale snapshot will be installed.' }
    return [pscustomobject][ordered]@{
        format_version = 1; owner_sid = $script:Sid; task_name = $script:TaskName;
        owner_marker = ('AgentRepo.Runner.v1.' + $script:Sid + '.' + (Get-TextHash $script:ConfigPath.ToLowerInvariant()));
        config_path = $script:ConfigPath; config_sha256 = $script:LastLoadedConfigHash;
        config_snapshot = $Cfg; script_sha256 = (Get-FileHashValue $PSCommandPath);
        state = 'prepared'; updated_utc = [DateTime]::UtcNow.ToString('o')
    }
}
function Acquire-Guard([string]$Name, [int]$WaitMilliseconds = 0) {
    $security = New-Object Security.AccessControl.MutexSecurity
    foreach ($sidText in @($script:Sid, 'S-1-5-18', 'S-1-5-32-544')) {
        $sidObject = New-Object Security.Principal.SecurityIdentifier($sidText)
        $rule = New-Object Security.AccessControl.MutexAccessRule($sidObject, [Security.AccessControl.MutexRights]::FullControl, [Security.AccessControl.AccessControlType]::Allow)
        $security.AddAccessRule($rule)
    }
    $created = $false
    $mutex = [Threading.Mutex]::new($false, $Name, [ref]$created, $security)
    try {
        if (-not $mutex.WaitOne($WaitMilliseconds)) { $mutex.Dispose(); Fail 'Another Runner operation or managed process is active; no forced takeover.' }
    } catch [Threading.AbandonedMutexException] {
        $mutex.ReleaseMutex(); $mutex.Dispose()
        Fail 'A previous manager process ended abnormally. Inspect durable Runner state before retrying; no automatic takeover.'
    }
    return $mutex
}
function Release-Guard([object]$Guard) { if ($null -ne $Guard) { $Guard.ReleaseMutex(); $Guard.Dispose() } }
function Guard-Name([string]$Role, [string]$Data = '') {
    $suffix = if ($Data) { '.' + (Get-TextHash $Data.ToLowerInvariant()) } else { '' }
    return ('Global\AgentRepo.Runner.' + $Role + '.' + $script:Sid + $suffix)
}
function Quote-NativeArgument([string]$Value) {
    # Microsoft CRT/CommandLineToArgvW quoting: double runs of backslashes before
    # a quote and before the final quote. ProcessStartInfo receives one exact string.
    $builder = New-Object Text.StringBuilder
    [void]$builder.Append('"')
    $slashes = 0
    foreach ($character in $Value.ToCharArray()) {
        if ($character -eq '\') { $slashes++; continue }
        if ($character -eq '"') {
            [void]$builder.Append(('\' * (2 * $slashes + 1)))
            [void]$builder.Append('"')
        } else {
            if ($slashes) { [void]$builder.Append(('\' * $slashes)) }
            [void]$builder.Append($character)
        }
        $slashes = 0
    }
    if ($slashes) { [void]$builder.Append(('\' * (2 * $slashes))) }
    [void]$builder.Append('"')
    return $builder.ToString()
}
function Join-NativeArguments([string[]]$Arguments) { return (($Arguments | ForEach-Object { Quote-NativeArgument $_ }) -join ' ') }
function Task-Arguments { return Join-NativeArguments @('-NoProfile', '-NonInteractive', '-ExecutionPolicy', 'Bypass', '-File', $script:InstalledScript, '-Action', 'run', '-Config', $script:ConfigPath) }
function Find-Task {
    $tasks = @(Get-ScheduledTask -TaskPath '\' -ErrorAction Stop | Where-Object { $_.TaskName -ceq $script:TaskName })
    if ($tasks.Count -gt 1) { Fail 'Unexpected duplicate task ownership.' }
    if ($tasks.Count -eq 1) { return $tasks[0] }
    return $null
}
function Assert-OwnedTask([object]$Task, [object]$Receipt) {
    if ($null -eq $Task) { return }
    if ($null -eq $Receipt -or $Task.Description -cne $Receipt.owner_marker -or @($Task.Actions).Count -ne 1) { Fail 'An existing task is not owned by this installation; it will not be changed.' }
    $taskAction = @($Task.Actions)[0]
    if (-not (Same-Path $taskAction.Execute $script:PowerShellExe) -or $taskAction.Arguments -cne (Task-Arguments) -or -not (Same-Path $taskAction.WorkingDirectory $script:ManagedRoot)) { Fail 'Scheduled task action differs from the expected private launcher.' }
    $principalSid = $Task.Principal.UserId
    if ($principalSid -notmatch '^S-1-') { $principalSid = ([Security.Principal.NTAccount]$principalSid).Translate([Security.Principal.SecurityIdentifier]).Value }
    if ($principalSid -cne $script:Sid -or [int]$Task.Principal.RunLevel -ne 0 -or [int]$Task.Principal.LogonType -ne 3) { Fail 'Scheduled task must use current-user interactive, limited privileges.' }
    if ($Task.Settings.AllowHardTerminate -ne $false -or [int]$Task.Settings.MultipleInstances -ne 2 -or [int]$Task.Settings.RestartCount -ne 0 -or $Task.Settings.ExecutionTimeLimit -ne 'PT0S') { Fail 'Scheduled task safety settings were changed.' }
}
function Assert-Paired([object]$Cfg) {
    $identityPath = Join-Path $Cfg.data_dir 'runner\device.json'
    Assert-PrivateAcl $identityPath
    $identity = Read-Json $identityPath
    $deviceId = Field $identity 'device_id'
    $token = Field $identity 'token'
    if ($deviceId -isnot [string] -or $deviceId -notmatch '^[A-Za-z0-9_-]{8,128}$' -or $token -isnot [string] -or [string]::IsNullOrWhiteSpace($token)) { Fail 'Pair the Runner first; its saved device identity/token is missing or invalid.' }
    $token = $null; $identity = $null
}
function Runner-Arguments([object]$Cfg) {
    $arguments = @('runner', '--hub-url', $Cfg.hub_url, '--data-dir', $Cfg.data_dir, '--device-name', $Cfg.device_name)
    foreach ($entry in @(@('codex_home', '--codex-home'), @('claude_home', '--claude-home'), @('codex_bin', '--codex-bin'), @('claude_bin', '--claude-bin'))) {
        $value = Field $Cfg $entry[0]
        if ($null -ne $value) { $arguments += @($entry[1], [string]$value) }
    }
    $policy = Field $Cfg 'session_policy'
    if ($null -ne $policy) { $arguments += @('--session-policy', $policy) }
    $agentProxy = Field $Cfg 'agent_proxy'
    if ($null -ne $agentProxy) { $arguments += @('--agent-proxy', $agentProxy) }
    $agentNoProxy = Field $Cfg 'agent_no_proxy'
    if ($null -ne $agentNoProxy) { $arguments += @('--agent-no-proxy', $agentNoProxy) }
    if ((Field $Cfg 'tailnet') -eq $true) { $arguments += '--tailnet' }
    $tailnetHostname = Field $Cfg 'tailnet_hostname'
    if ($null -ne $tailnetHostname) { $arguments += @('--tailnet-hostname', $tailnetHostname) }
    if ((Field $Cfg 'native_attachments_enabled') -eq $true) {
        $arguments += '--native-attachments-enabled'
        foreach ($root in @(Field $Cfg 'attachment_roots')) { $arguments += @('--attachment-root', [string]$root) }
        foreach ($entry in @(@('attachment_max_count', '--attachment-max-count'), @('attachment_total_bytes', '--attachment-total-bytes'), @('attachment_file_bytes', '--attachment-file-bytes'), @('attachment_depth', '--attachment-depth'))) {
            $value = Field $Cfg $entry[0]
            if ($null -ne $value) { $arguments += @($entry[1], [string]$value) }
        }
    }
    return $arguments
}
function New-NativeStartInfo([object]$Cfg, [string[]]$Arguments) {
    $info = New-Object Diagnostics.ProcessStartInfo
    $info.FileName = $Cfg.binary
    $info.Arguments = Join-NativeArguments $Arguments
    $info.WorkingDirectory = $Cfg.data_dir
    $info.UseShellExecute = $false
    # Preserve the user's credential environment, with an explicit optional PATH.
    $entries = Field $Cfg 'path'
    if ($null -ne $entries) { $info.EnvironmentVariables['PATH'] = ($entries -join ';') }
    return $info
}
function Invoke-StopProof([object]$Cfg) {
    $info = New-NativeStartInfo $Cfg @('runner-stop', '--data-dir', $Cfg.data_dir)
    $info.CreateNoWindow = $true
    $info.RedirectStandardOutput = $true; $info.RedirectStandardError = $true
    $process = New-Object Diagnostics.Process
    $process.StartInfo = $info
    try {
        [void]$process.Start()
        $stdout = $process.StandardOutput.ReadToEndAsync(); $stderr = $process.StandardError.ReadToEndAsync()
        $process.WaitForExit()
        $proof = $stdout.GetAwaiter().GetResult().Trim()
        [void]$stderr.GetAwaiter().GetResult()
        if ($process.ExitCode -ne 0 -or @('stopped', 'already-stopped') -cnotcontains $proof) { Fail 'Runner stop is unconfirmed. Keep task disabled and inspect private Runner exit evidence; no process was killed.' }
    } finally { $process.Dispose() }
}
function Assert-NoExistingRun([object]$Cfg) {
    if (Test-Path -LiteralPath (Join-Path $Cfg.data_dir 'runner\control.json')) { Fail 'An existing control endpoint is present. Use explicit stop and inspect its proof before pairing/installing; no implicit takeover.' }
    if (Test-Path -LiteralPath (Join-Path $Cfg.data_dir 'server.lock')) { Assert-DataRelinquished $Cfg }
}
function Assert-DataRelinquished([object]$Cfg) {
    # The core can report stopped after a successor wins the lock. A manager must
    # not treat that as permission to unregister/upgrade a live successor.
    $lockPath = Join-Path $Cfg.data_dir 'server.lock'
    Assert-NoReparse $lockPath
    $handle = $null
    try { $handle = [IO.File]::Open($lockPath, [IO.FileMode]::Open, [IO.FileAccess]::ReadWrite, [IO.FileShare]::None) }
    catch { Fail 'Data directory is not exclusively available after stop; preserve registration and evidence.' }
    finally { if ($null -ne $handle) { $handle.Dispose() } }
}
function Capture-StopInstance([object]$Cfg) {
    $controlPath = Join-Path $Cfg.data_dir 'runner\control.json'
    $exitPath = Join-Path $Cfg.data_dir 'runner\exit.json'
    $recordPath = if (Test-Path -LiteralPath $controlPath) { $controlPath } else { $exitPath }
    Assert-PrivateAcl $recordPath
    $record = Read-Json $recordPath
    $instance = Field $record 'instance'
    $record = $null
    if ($instance -isnot [string] -or $instance -cnotmatch '^[0-9a-f]{32}$') { Fail 'No exact local lifecycle instance is available for stop confirmation.' }
    return $instance
}
function Assert-MatchingStoppedInstance([object]$Cfg, [string]$Expected) {
    $exitPath = Join-Path $Cfg.data_dir 'runner\exit.json'
    Assert-PrivateAcl $exitPath
    $record = Read-Json $exitPath
    if ((Field $record 'instance') -cne $Expected -or (Field $record 'status') -cne 'stopped') { Fail 'Exit evidence does not confirm the original Runner instance; registration is retained.' }
    $controlPath = Join-Path $Cfg.data_dir 'runner\control.json'
    if (Test-Path -LiteralPath $controlPath) {
        Assert-PrivateAcl $controlPath
        $control = Read-Json $controlPath
        if ((Field $control 'instance') -cne $Expected) { Fail 'A successor Runner appeared during stop; it will not be killed or unregistered.' }
        # A matching stale control record is allowed only with matching stopped
        # evidence AND the exclusive server.lock check performed by the caller.
        $control = $null
    }
}
function Stop-Owned([object]$Receipt, [object]$Task) {
    $cfg = Validate-Config $Receipt.config_snapshot
    $gate = Acquire-Guard (Guard-Name 'Spawn') 10000
    try {
        if ($null -ne $Task) { [void](Disable-ScheduledTask -InputObject $Task) }
        Save-Receipt $Receipt 'stop_pending'
        $expectedInstance = Capture-StopInstance $cfg
    } finally { Release-Guard $gate }
    Invoke-StopProof $cfg
    # One kernel wait, not a task-state polling loop. No managed successor can
    # spawn while receipt is pending and triggers are disabled.
    $lifetime = Acquire-Guard (Guard-Name 'Lifetime' $cfg.data_dir) 10000
    try {
        Assert-MatchingStoppedInstance $cfg $expectedInstance
        Assert-DataRelinquished $cfg
    } finally { Release-Guard $lifetime }
    Save-Receipt $Receipt 'stopped'
    Write-Output 'Runner stopped with local confirmation; autostart remains disabled.'
}
function Invoke-Pair([object]$Cfg, [object]$Receipt, [object]$Task) {
    if ($null -ne $Receipt) {
        if (@('stopped', 'uninstalled', 'paired', 'pair_pending') -cnotcontains $Receipt.state) { Fail 'Stop/uninstall the existing or pending instance before pairing.' }
        if ($null -ne $Task -and $Task.State -ne 'Disabled') { Fail 'Disable and normally stop the installed task before pairing.' }
        Assert-NoExistingRun (Validate-Config $Receipt.config_snapshot)
        Invoke-StopProof (Validate-Config $Receipt.config_snapshot)
        Assert-DataRelinquished (Validate-Config $Receipt.config_snapshot)
    }
    Assert-NoExistingRun $Cfg
    Prepare-PrivatePaths $Cfg
    $receipt = New-Receipt $Cfg
    $lifetime = Acquire-Guard (Guard-Name 'Lifetime' $Cfg.data_dir)
    $secure = $null; $plain = $null; $pointer = [IntPtr]::Zero; $process = $null
    try {
        Write-Output 'Pairing runs in the foreground. Press Ctrl+C for normal Runner shutdown, then install. The short-lived code is visible in native process arguments only.'
        $secure = Read-Host 'One-time arp_ pairing code' -AsSecureString
        $pointer = [Runtime.InteropServices.Marshal]::SecureStringToBSTR($secure)
        $plain = [Runtime.InteropServices.Marshal]::PtrToStringBSTR($pointer)
        if ($plain -notmatch '^arp_[A-Za-z0-9_-]+$') { Fail 'Invalid one-time pairing code.' }
        Save-Receipt $receipt 'pair_pending'
        $arguments = @(Runner-Arguments $Cfg) + @('--pair-token', $plain)
        $info = New-NativeStartInfo $Cfg $arguments
        $process = New-Object Diagnostics.Process; $process.StartInfo = $info
        [void]$process.Start()
        $plain = $null; $arguments = $null; $info.Arguments = ''
        $process.WaitForExit()
        if ($process.ExitCode -ne 0) { Fail 'Foreground pairing did not exit cleanly; preserve Runner evidence.' }
        Invoke-StopProof $Cfg
        Assert-DataRelinquished $Cfg
        Assert-Paired $Cfg
        Save-Receipt $receipt 'paired'
        Write-Output 'Pairing identity saved privately; install may now enable autostart.'
    } finally {
        $plain = $null
        if ($pointer -ne [IntPtr]::Zero) { [Runtime.InteropServices.Marshal]::ZeroFreeBSTR($pointer) }
        if ($null -ne $secure) { $secure.Dispose() }
        if ($null -ne $process) { $process.Dispose() }
        Release-Guard $lifetime
    }
}
function Invoke-Run {
    $receipt = Read-Anchor
    if ($null -eq $receipt -or $receipt.state -cne 'enabled') { Fail 'No enabled owned installation is present.' }
    $cfg = Read-Config $script:ConfigPath
    $loadedConfigHash = $script:LastLoadedConfigHash
    $lifetime = Acquire-Guard (Guard-Name 'Lifetime' $cfg.data_dir)
    $process = $null; $stdoutFile = $null; $stderrFile = $null; $outCopy = $null; $errCopy = $null
    try {
        $gate = Acquire-Guard (Guard-Name 'Spawn') 10000
        try {
            $receipt = Read-Anchor
            if ($receipt.state -cne 'enabled' -or $receipt.config_sha256 -cne $loadedConfigHash -or $loadedConfigHash -cne (Get-FileHashValue $script:ConfigPath) -or $receipt.script_sha256 -cne (Get-FileHashValue $PSCommandPath) -or -not (Same-Path $PSCommandPath $script:InstalledScript)) { Fail 'Launcher/config differs from its immutable enabled receipt. Stop and reinstall intentionally.' }
            Assert-PrivateAcl $script:ConfigPath; Assert-PrivateAcl $cfg.data_dir; Assert-PrivateAcl $script:LogsDir
            $ownedTask = Find-Task
            if ($null -eq $ownedTask) { Fail 'The owned task registration is missing; no managed Runner will be spawned.' }
            Assert-OwnedTask $ownedTask $receipt
            Assert-Paired $cfg
            $info = New-NativeStartInfo $cfg @(Runner-Arguments $cfg)
            $info.CreateNoWindow = $true; $info.RedirectStandardOutput = $true; $info.RedirectStandardError = $true
            $stdoutPath = Join-Path $script:LogsDir 'runner.stdout.log'
            $stderrPath = Join-Path $script:LogsDir 'runner.stderr.log'
            Assert-NoReparse $stdoutPath; Assert-NoReparse $stderrPath
            if ([IO.File]::Exists($stdoutPath)) { Assert-PrivateAcl $stdoutPath }
            if ([IO.File]::Exists($stderrPath)) { Assert-PrivateAcl $stderrPath }
            # Buffer size 1 keeps the managed log readable while the Runner is
            # alive; a default-sized buffer would hide the startup lines for the
            # whole session.
            $stdoutFile = New-Object IO.FileStream($stdoutPath, [IO.FileMode]::Append, [IO.FileAccess]::Write, [IO.FileShare]::Read, 1)
            $stderrFile = New-Object IO.FileStream($stderrPath, [IO.FileMode]::Append, [IO.FileAccess]::Write, [IO.FileShare]::Read, 1)
            $process = New-Object Diagnostics.Process; $process.StartInfo = $info
            [void]$process.Start()
            $outCopy = $process.StandardOutput.BaseStream.CopyToAsync($stdoutFile)
            $errCopy = $process.StandardError.BaseStream.CopyToAsync($stderrFile)
        } finally { Release-Guard $gate }
        $process.WaitForExit()
        $outCopy.GetAwaiter().GetResult(); $errCopy.GetAwaiter().GetResult()
        if ($process.ExitCode -ne 0) { Fail 'Runner exited with an error; no automatic restart or runtime takeover was attempted.' }
    } finally {
        # Dispose only handles; never kill a process when shutdown is uncertain.
        if ($null -ne $process) { $process.Dispose() }
        if ($null -ne $stdoutFile) { $stdoutFile.Dispose() }
        if ($null -ne $stderrFile) { $stderrFile.Dispose() }
        Release-Guard $lifetime
    }
}

try {
    if ([Environment]::OSVersion.Platform -ne [PlatformID]::Win32NT) { Fail 'This adapter requires Windows PowerShell on Windows.' }
    $script:ManagedRoot = Get-FullLocalPath $script:ManagedRoot 'managed root'
    $script:ConfigPath = Get-FullLocalPath $Config 'Config'
    if (@('install-receipt.json', 'ownership.json') -contains [IO.Path]::GetFileName($script:ConfigPath) -or (Path-IsWithin $script:ConfigPath $script:ToolsDir) -or (Path-IsWithin $script:ConfigPath $script:LogsDir)) { Fail 'Config cannot use reserved manager receipt/tools/log paths.' }
    if ($Action -ne 'status') {
        $principal = New-Object Security.Principal.WindowsPrincipal($script:Identity)
        if ($principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) { Fail 'Run as the owning non-elevated user; this tool will not elevate.' }
    }
    if ($Action -eq 'run') { Invoke-Run; exit 0 }
    $script:ControlGuard = Acquire-Guard (Guard-Name 'Lifecycle')
    $receipt = Read-Anchor
    $task = Find-Task
    Assert-OwnedTask $task $receipt
    if ($Action -eq 'status') {
        $state = if ($null -eq $receipt) { 'unregistered' } else { [string]$receipt.state }
        $manager = if ($null -eq $task) { 'absent' } else { [string]$task.State }
        Write-Output ('Installation state: ' + $state)
        Write-Output ('Task state: ' + $manager)
        Write-Output 'Task state is not proof of Hub connectivity or Agent recoverability.'
        if ($null -ne $receipt) {
            $exitPath = Join-Path $receipt.config_snapshot.data_dir 'runner\exit.json'
            $proof = 'unknown'
            if ([IO.File]::Exists($exitPath)) {
                Assert-PrivateAcl $exitPath
                $exitRecord = Read-Json $exitPath
                if (@('running', 'stopped', 'unconfirmed') -ccontains (Field $exitRecord 'status')) { $proof = [string]$exitRecord.status }
            }
            Write-Output ('Last durable local exit status: ' + $proof + ' (not a fresh stop confirmation)')
        }
    } elseif ($Action -eq 'pair') {
        Invoke-Pair (Read-Config $script:ConfigPath) $receipt $task
    } elseif ($Action -eq 'stop' -or $Action -eq 'uninstall') {
        if ($null -eq $receipt) { Fail 'No owned receipt; will not stop or remove an unknown instance.' }
        Stop-Owned $receipt $task
        if ($Action -eq 'uninstall') {
            if ($null -ne $task) { Unregister-ScheduledTask -InputObject $task -Confirm:$false }
            Save-Receipt $receipt 'uninstalled'
            Write-Output 'Autostart registration removed. Configuration, tools, logs, identity and native data were retained.'
        }
    } elseif ($Action -eq 'install') {
        $cfg = Read-Config $script:ConfigPath
        $configHash = Get-FileHashValue $script:ConfigPath
        $sourceHash = Get-FileHashValue $PSCommandPath
        if ($null -ne $receipt -and $receipt.state -ceq 'enabled') {
            if ($receipt.config_sha256 -cne $configHash -or $receipt.script_sha256 -cne $sourceHash -or $null -eq $task) { Fail 'Stop the existing installation before changing its config/scripts or repairing registration.' }
            Write-Output 'Already installed with identical configuration; no restart performed.'
        } else {
            if ($null -ne $receipt) {
                if (@('stopped', 'uninstalled', 'paired', 'pair_pending') -cnotcontains $receipt.state) { Fail 'Pending/unknown installation must be stopped and investigated before replacement.' }
                Assert-NoExistingRun (Validate-Config $receipt.config_snapshot)
                Invoke-StopProof (Validate-Config $receipt.config_snapshot)
                Assert-DataRelinquished (Validate-Config $receipt.config_snapshot)
            }
            Assert-NoExistingRun $cfg
            Prepare-PrivatePaths $cfg
            Assert-Paired $cfg
            Invoke-StopProof $cfg
            Assert-DataRelinquished $cfg
            $receipt = New-Receipt $cfg
            Save-Receipt $receipt 'install_pending'
            if (-not (Same-Path $PSCommandPath $script:InstalledScript)) {
                Assert-NoReparse $script:InstalledScript
                [IO.File]::WriteAllBytes($script:InstalledScript, [IO.File]::ReadAllBytes($PSCommandPath))
            }
            Protect-PrivatePath $script:InstalledScript $false
            $receipt.script_sha256 = Get-FileHashValue $script:InstalledScript
            if ($null -ne $task) { Unregister-ScheduledTask -InputObject $task -Confirm:$false }
            $taskAction = New-ScheduledTaskAction -Execute $script:PowerShellExe -Argument (Task-Arguments) -WorkingDirectory $script:ManagedRoot
            $trigger = New-ScheduledTaskTrigger -AtLogOn -User $script:Sid
            $taskPrincipal = New-ScheduledTaskPrincipal -UserId $script:Sid -LogonType Interactive -RunLevel Limited
            $settings = New-ScheduledTaskSettingsSet -MultipleInstances IgnoreNew -ExecutionTimeLimit ([TimeSpan]::Zero) -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries
            $settings.AllowHardTerminate = $false; $settings.RestartCount = 0; $settings.Enabled = $false
            $task = Register-ScheduledTask -TaskName $script:TaskName -TaskPath '\' -Action $taskAction -Trigger $trigger -Principal $taskPrincipal -Settings $settings -Description $receipt.owner_marker
            Assert-OwnedTask $task $receipt
            Save-Receipt $receipt 'enabled'
            [void](Enable-ScheduledTask -InputObject $task)
            Start-ScheduledTask -InputObject $task
            Write-Output 'Owned user task installed and start requested. Verify local state and Hub separately.'
        }
    } elseif ($Action -eq 'start') {
        if ($null -eq $receipt -or $null -eq $task) { Fail 'Install an owned task before starting.' }
        if (@('enabled', 'stopped', 'paired') -cnotcontains $receipt.state) { Fail 'Pending/unknown state requires explicit stop confirmation before start.' }
        $cfg = Read-Config $script:ConfigPath
        if ($receipt.config_sha256 -cne $script:LastLoadedConfigHash -or $script:LastLoadedConfigHash -cne (Get-FileHashValue $script:ConfigPath) -or $receipt.script_sha256 -cne (Get-FileHashValue $script:InstalledScript)) { Fail 'Configuration/scripts changed; stop then install deliberately.' }
        Assert-Paired $cfg
        if ($receipt.state -ceq 'stopped') { Invoke-StopProof $cfg; Assert-DataRelinquished $cfg }
        Save-Receipt $receipt 'enabled'
        [void](Enable-ScheduledTask -InputObject $task)
        Start-ScheduledTask -InputObject $task
        Write-Output 'Start requested; duplicate task instances are ignored. Hub connectivity is not asserted.'
    }
} catch {
    # Never print exceptions/ProcessStartInfo/native args: pairing codes can occur there.
    if ($_.Exception.Data.Contains('runnerctl_safe')) { [Console]::Error.WriteLine('runnerctl: ' + $_.Exception.Message) }
    else { [Console]::Error.WriteLine('runnerctl: operation failed; private state was retained. No forced process termination or privilege escalation was attempted.') }
    exit 1
} finally {
    Release-Guard $script:ControlGuard
}
