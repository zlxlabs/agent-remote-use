[CmdletBinding()]
param(
    [Parameter(Mandatory = $true)][string]$Gateway,
    [Parameter(Mandatory = $true)][string]$Device,
    [Parameter(Mandatory = $true)][string]$TokenFile,
    [Parameter(Mandatory = $true)][string]$AruExe,
    [Parameter(Mandatory = $true)][string]$AgentDesktopExe,
    [switch]$AllowExec
)

$ErrorActionPreference = 'Stop'
$installDir = Join-Path $env:USERPROFILE 'aru'
New-Item -ItemType Directory -Path $installDir -Force | Out-Null
Copy-Item -LiteralPath $AruExe -Destination (Join-Path $installDir 'aru.exe') -Force
$binDir = Join-Path $installDir 'bin'
New-Item -ItemType Directory -Path $binDir -Force | Out-Null
Copy-Item -LiteralPath $AgentDesktopExe -Destination (Join-Path $binDir 'agent-desktop-win32-x64.exe') -Force

$configPath = Join-Path $installDir 'node-config.json'
$config = [ordered]@{
    Gateway = $Gateway
    Device = $Device
    TokenFile = (Resolve-Path -LiteralPath $TokenFile).Path
    DataDir = Join-Path $installDir 'data'
    AllowExec = [bool]$AllowExec
} | ConvertTo-Json
Set-Content -LiteralPath $configPath -Value $config -Encoding UTF8

$runScript = Join-Path $installDir 'run-node.ps1'
$startScript = @'
$ErrorActionPreference = 'Stop'
$config = Get-Content -LiteralPath (Join-Path $PSScriptRoot 'node-config.json') -Raw | ConvertFrom-Json
$protectedTokenFile = Join-Path $PSScriptRoot 'node-token.dpapi'
if (Test-Path -LiteralPath $config.TokenFile) {
    $token = [System.IO.File]::ReadAllText($config.TokenFile).Trim()
    Remove-Item -LiteralPath $config.TokenFile -Force
    $secureToken = ConvertTo-SecureString $token -AsPlainText -Force
    ConvertFrom-SecureString $secureToken | Set-Content -LiteralPath $protectedTokenFile -NoNewline
} else {
    $protectedToken = Get-Content -LiteralPath $protectedTokenFile -Raw
    $secureToken = ConvertTo-SecureString $protectedToken
}
$token = [System.Net.NetworkCredential]::new('', $secureToken).Password
$env:ARU_TOKEN = $token
$aru = Join-Path $PSScriptRoot 'aru.exe'
$log = Join-Path $PSScriptRoot 'node.log'
$allowExecArgs = ''
if ($config.AllowExec) {
    $allowExecArgs = ' --allow-exec'
}
$command = '"{0}" node run --gateway "{1}" --device "{2}" --data-dir "{3}"{4} >> "{5}" 2>&1' -f $aru, $config.Gateway, $config.Device, $config.DataDir, $allowExecArgs, $log
while ($true) {
    & $env:ComSpec /d /s /c $command
    Add-Content -LiteralPath $log -Value ('aru-node-supervisor: exited code={0}, restarting in 5s at {1}' -f $LASTEXITCODE, (Get-Date -Format o))
    Start-Sleep -Seconds 5
}
'@
Set-Content -LiteralPath $runScript -Value $startScript -Encoding UTF8

$identity = [Security.Principal.WindowsIdentity]::GetCurrent().Name
$taskName = 'aru-node'
$taskAction = New-ScheduledTaskAction -Execute (Join-Path $PSHOME 'powershell.exe') -Argument "-NoProfile -ExecutionPolicy Bypass -WindowStyle Hidden -File `"$runScript`""
$taskTrigger = New-ScheduledTaskTrigger -AtLogOn -User $identity
$taskPrincipal = New-ScheduledTaskPrincipal -UserId $identity -LogonType Interactive -RunLevel Limited
$s = New-ScheduledTaskSettingsSet
$s.ExecutionTimeLimit = 'PT0S'
Register-ScheduledTask -TaskName $taskName -Action $taskAction -Trigger $taskTrigger -Principal $taskPrincipal -Settings $s -Force | Out-Null
Start-ScheduledTask -TaskName $taskName
