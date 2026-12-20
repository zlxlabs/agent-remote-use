param(
    [ValidateSet('node', 'control', 'client')]
    [string]$Role = 'node'
)
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'

if ($args.Count -ne 0) {
    throw 'This installer takes no arguments.'
}

$releaseUrl = $env:ARU_RELEASE_URL
if ([string]::IsNullOrWhiteSpace($releaseUrl)) {
    $releaseUrl = 'https://github.com/zlxlabs/agent-remote-use/releases/latest/download'
}
$releaseUrl = $releaseUrl.TrimEnd('/')
$architecture = [System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString().ToLowerInvariant()
if ($architecture -eq 'x64') {
    $architecture = 'amd64'
}
if ($architecture -notin @('amd64', 'arm64')) {
    throw "Unsupported Windows architecture: $architecture"
}

$downloadDir = Join-Path ([System.IO.Path]::GetTempPath()) ('aru-install-' + [Guid]::NewGuid().ToString('N'))
[System.IO.Directory]::CreateDirectory($downloadDir) | Out-Null
$lockPath = Join-Path $downloadDir 'upstream.lock.json'
$sumsPath = Join-Path $downloadDir 'SHA256SUMS'
if ($Role -ne 'client') {
    Invoke-WebRequest -Uri "$releaseUrl/upstream.lock.json" -OutFile $lockPath -UseBasicParsing
    $lock = Get-Content -LiteralPath $lockPath -Raw | ConvertFrom-Json
    $version = [string]$lock.version
    if ($version -notmatch '^\d+\.\d+\.\d+([+-][0-9A-Za-z.-]+)?$') {
        throw 'Invalid upstream version in upstream.lock.json.'
    }
    $platformKey = "windows-$architecture"
    $platformProperty = $lock.platforms.PSObject.Properties[$platformKey]
    if ($null -eq $platformProperty) {
        throw "No locked agent-desktop package for $platformKey."
    }
    $upstream = $platformProperty.Value
    if ($upstream.archive -ne 'tar.gz') {
        throw 'Unsupported agent-desktop archive format.'
    }
}
Invoke-WebRequest -Uri "$releaseUrl/SHA256SUMS" -OutFile $sumsPath -UseBasicParsing

function Get-ReleaseHash([string]$Name) {
    $pattern = '^([0-9a-fA-F]{64})\s+\*?' + [regex]::Escape($Name) + '$'
    $matches = @(Get-Content -LiteralPath $sumsPath | Where-Object { $_ -match $pattern })
    if ($matches.Count -ne 1) {
        throw "install-checksum-mismatch: $Name missing or duplicated in SHA256SUMS"
    }
    return $matches[0] -replace '^([0-9a-fA-F]{64}).*$', '$1'
}

function Assert-Checksum([string]$Path, [string]$Expected, [string]$Name) {
    $actual = (Get-FileHash -LiteralPath $Path -Algorithm SHA256).Hash
    if ($actual -ine $Expected) {
        throw "install-checksum-mismatch: $Name"
    }
}

$aruAssets = @(Get-Content -LiteralPath $sumsPath | ForEach-Object {
    if ($_ -match '^[0-9a-fA-F]{64}\s+\*?(aru_[^\s]+)$') {
        $Matches[1]
    }
} | Where-Object { $_ -match "^aru_.+_windows_${architecture}\.exe$" })
if ($aruAssets.Count -ne 1) {
    throw "SHA256SUMS must contain exactly one aru Windows $architecture binary."
}
$aruAsset = $aruAssets[0]
$aruPath = Join-Path $downloadDir $aruAsset
$desktopArchive = Join-Path $downloadDir 'agent-desktop.tar.gz'
Invoke-WebRequest -Uri "$releaseUrl/$aruAsset" -OutFile $aruPath -UseBasicParsing
Assert-Checksum -Path $aruPath -Expected (Get-ReleaseHash $aruAsset) -Name $aruAsset
if ($Role -ne 'client') {
    $desktopArchive = Join-Path $downloadDir 'agent-desktop.tar.gz'
    Invoke-WebRequest -Uri ([string]$upstream.url) -OutFile $desktopArchive -UseBasicParsing
    Assert-Checksum -Path $desktopArchive -Expected ([string]$upstream.sha256) -Name 'agent-desktop archive'

    $extractDir = Join-Path $downloadDir 'desktop'
    [System.IO.Directory]::CreateDirectory($extractDir) | Out-Null
    & tar.exe -xzf $desktopArchive -C $extractDir | Out-Null
    if ($LASTEXITCODE -ne 0) {
        throw 'Could not extract the locked agent-desktop archive.'
    }
    $desktopFiles = @(Get-ChildItem -LiteralPath $extractDir -Filter ([string]$upstream.binary) -File -Recurse)
    if ($desktopFiles.Count -ne 1) {
        throw "Locked agent-desktop archive must contain exactly one $($upstream.binary)."
    }
}

$binDir = Join-Path (Join-Path $env:LOCALAPPDATA 'aru') 'bin'
[System.IO.Directory]::CreateDirectory($binDir) | Out-Null
$nonce = [Guid]::NewGuid().ToString('N')
$aruStage = Join-Path $binDir ".aru.exe.$nonce"
Copy-Item -LiteralPath $aruPath -Destination $aruStage
if ($Role -ne 'client') {
    $desktopStage = Join-Path $binDir ".agent-desktop.exe.$nonce"
    Copy-Item -LiteralPath $desktopFiles[0].FullName -Destination $desktopStage
}

function Install-AtomicFile([string]$Stage, [string]$Destination) {
    if ([System.IO.File]::Exists($Destination)) {
        [System.IO.File]::Replace($Stage, $Destination, [System.Management.Automation.Language.NullString]::Value)
    } else {
        [System.IO.File]::Move($Stage, $Destination)
    }
}

Install-AtomicFile -Stage $aruStage -Destination (Join-Path $binDir 'aru.exe')
if ($Role -ne 'client') {
    Install-AtomicFile -Stage $desktopStage -Destination (Join-Path $binDir 'agent-desktop.exe')
}
$userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
$pathEntries = @($userPath -split ';' | Where-Object { $_ -ne '' })
if (-not ($pathEntries | Where-Object { $_.TrimEnd('\') -ieq $binDir.TrimEnd('\') })) {
    $pathEntries += $binDir
    [Environment]::SetEnvironmentVariable('Path', ($pathEntries -join ';'), 'User')
}
$env:Path = "$binDir;$env:Path"
Write-Output 'Next step: aru join'
