#Requires -Version 5.1
<#
.SYNOPSIS
  #303 PR1 真机探针编排：P-ALIAS2 / P-END / P-EXIT / C 矩阵 / 迟到启动。
.DESCRIPTION
  只在 duola 随机环境由主脑按 devices/README.md 执行。脚本不持有凭据、不回显真实
  地址或令牌、不宣称真机结果。所有等待都是「绝对 deadline + 50ms 轮询」，超时写
  结构化 not_obtained，不把超时当成功。

  退出码：0 全部判据成立 / 1 判据不成立 / 2 存在 not_obtained 未取证项 /
          3 参数或环境错误（fail loud，未做任何断言）。

  清理只针对本次随机 GUID 前缀（aru-probe-*）创建的任务、目录与 subst 映射；
  进程只按「本次安装的精确 config 全路径」定位、只按精确 PID + 映像路径停止，
  任何情况下都不按进程名杀、不动既有生产任务与配置。
#>
[CmdletBinding()]
param(
  [Parameter(Mandatory)][ValidateSet('identity', 'end', 'exit', 'c-join', 'c-leave', 'late-start', 'cleanup')][string]$Stage,
  [Parameter(Mandatory)][string]$InputJson,
  [string]$OutDir = (Join-Path $env:LOCALAPPDATA 'aru-303-probe'),
  [int]$Rounds = 3
)

class ProbeStop : System.Exception {
  [string]$Outcome
  [string]$Reason
  ProbeStop([string]$outcome, [string]$reason) : base($reason) {
    $this.Outcome = $outcome
    $this.Reason = $reason
  }
}

$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest
$script:ProbePrefix = 'aru-probe-'

function Now-Stamp { (Get-Date).ToUniversalTime().ToString('o') }

function Get-CfgValue([object]$Config, [string]$Name) {
  $prop = $Config.PSObject.Properties[$Name]
  if ($null -eq $prop) { return '' }
  return $prop.Value
}

function Get-InputConfig {
  if (-not (Test-Path -LiteralPath $InputJson)) { throw "input json 不存在：$InputJson" }
  return (Get-Content -LiteralPath $InputJson -Raw | ConvertFrom-Json)
}

function New-ProbeRoot {
  $root = Join-Path $env:LOCALAPPDATA ($script:ProbePrefix + [guid]::NewGuid().ToString('N'))
  New-Item -ItemType Directory -Force -Path $root | Out-Null
  return $root
}

function New-RandomTaskName { $script:ProbePrefix + [guid]::NewGuid().ToString('N').Substring(0, 16) }

function Save-StageResult([System.Collections.IDictionary]$Result) {
  New-Item -ItemType Directory -Force -Path $OutDir | Out-Null
  $Result['finished_at'] = Now-Stamp
  $json = $Result | ConvertTo-Json -Depth 8
  Set-Content -LiteralPath (Join-Path $OutDir ("$($Result['stage']).json")) -Value $json -Encoding utf8
  Write-Output $json
}

# Wait-Until 是唯一等待原语：硬截止，不无限循环；脚本返回 $null 表示截止前未满足。
function Wait-Until([int]$TimeoutMS, [scriptblock]$Probe) {
  $sw = [Diagnostics.Stopwatch]::StartNew()
  while ($sw.ElapsedMilliseconds -lt $TimeoutMS) {
    $value = & $Probe
    if ($null -ne $value -and $value -ne $false) { return $value }
    Start-Sleep -Milliseconds 50
  }
  return $null
}

function Invoke-Schtasks([string[]]$ArgList) {
  $exe = Join-Path $env:SystemRoot 'System32\schtasks.exe'
  $text = (& $exe @ArgList 2>&1 | Out-String).Trim()
  return [ordered]@{ argv = ((@('schtasks.exe') + $ArgList) -join ' '); rc = $LASTEXITCODE; output = $text }
}

function Remove-ProbeTask([string]$TaskName, [System.Collections.IDictionary]$Cleanup) {
  if ($TaskName -notlike 'aru-node-*' -and $TaskName -notlike ($script:ProbePrefix + '*')) { throw "拒绝清理非派生/非本次前缀任务：$TaskName" }
  $Cleanup['delete_rc'] = (Invoke-Schtasks @('/Delete', '/TN', $TaskName, '/F')).rc
  $Cleanup['task_absent'] = (Test-TaskAbsent $TaskName).absent
  if (-not $Cleanup['task_absent']) { $Cleanup['errors'] = @($Cleanup['errors']) + "任务仍在册：$TaskName" }
}

# Test-TaskAbsent 只把 HRESULT 02/03（含 32 位有符号形态）当缺席；其余查询结果都不是「不存在」。
function Test-TaskAbsent([string]$TaskName) {
  $query = Invoke-Schtasks @('/Query', '/TN', $TaskName, '/XML', '/HRESULT')
  $absentCodes = @(2, 3, 2147942402, 2147942403, -2147024894, -2147024893)
  return [ordered]@{ absent = ($query.rc -in $absentCodes); rc = $query.rc; output = $query.output }
}

function Remove-ProbeRoot([string]$Root, [System.Collections.IDictionary]$Cleanup) {
  if (-not (Test-Path -LiteralPath $Root)) { $Cleanup['root_removed'] = $true; return }
  if ((Split-Path -Leaf $Root) -notlike ($script:ProbePrefix + '*')) { throw "拒绝清理非本次前缀目录：$Root" }
  Remove-Item -LiteralPath $Root -Recurse -Force
  $Cleanup['root_removed'] = -not (Test-Path -LiteralPath $Root)
  if (-not $Cleanup['root_removed']) { $Cleanup['errors'] = @($Cleanup['errors']) + "目录未删除：$Root" }
}

function Read-ProbeJson([string]$Path) {
  if (-not (Test-Path -LiteralPath $Path)) { return $null }
  try { $obj = Get-Content -LiteralPath $Path -Raw | ConvertFrom-Json } catch { return $null }
  if ($null -eq $obj) { return $null }
  # 探针的 omitempty 字段会缺失；补齐空值，避免 Set-StrictMode 把缺字段当错误。
  foreach ($name in @('status', 'pid', 'image_path', 'signal_status', 'signal_reason', 'process_signaled_at',
      'lock_status', 'lock_reason', 'lock_acquired_at', 'ready_status', 'ready_reason', 'ready_at',
      'signaled_before_lock_acquired', 'tcp_status', 'tcp_reason', 'tcp_total', 'tcp_established',
      'tcp_samples', 'elapsed_ms', 'error', 'accepted', 'rejected', 'not_obtained', 'failures', 'failed',
      'skipped', 'config', 'data_dir', 'task_name')) {
    if ($null -eq $obj.PSObject.Properties[$name]) { $obj | Add-Member -NotePropertyName $name -NotePropertyValue '' }
  }
  return $obj
}

function Start-Probe([string]$Exe, [string[]]$ArgList, [string]$LogPath) {
  if (-not (Test-Path -LiteralPath $Exe)) { throw "探针不存在：$Exe" }
  New-Item -ItemType Directory -Force -Path $OutDir | Out-Null
  return Start-Process -FilePath $Exe -ArgumentList $ArgList -PassThru -NoNewWindow `
    -RedirectStandardOutput $LogPath -RedirectStandardError ($LogPath + '.err')
}

function Get-DerivedIdentity([string]$ProbeExe, [string]$DataDir) {
  $out = Join-Path $OutDir ('derive-' + [guid]::NewGuid().ToString('N') + '.json')
  $proc = Start-Probe $ProbeExe @('-derive-task', (Join-Path $DataDir 'node.json'), '-out', $out) ($out + '.stdout')
  if (-not $proc.WaitForExit(20000)) { throw "derive-task 超时：$DataDir" }
  $derived = Read-ProbeJson $out
  if ($null -eq $derived) { throw "derive-task 无输出：$DataDir" }
  if ($derived.error) { throw "derive-task 失败：$($derived.error)" }
  return $derived
}

# Get-NodeProcess 只按本次安装的精确 config 全路径在命令行里匹配，不按进程名。
function Get-NodeProcess([string]$ConfigPath) {
  if (-not $ConfigPath) { return $null }
  $needle = $ConfigPath.ToLowerInvariant()
  $found = @(Get-CimInstance Win32_Process | Where-Object {
      $_.CommandLine -and $_.CommandLine.ToLowerInvariant().Contains($needle)
    })
  if ($found.Count -eq 0) { return $null }
  return [ordered]@{ pid = [int]$found[0].ProcessId; image = $found[0].ExecutablePath; matches = $found.Count }
}

function Get-FileSha([string]$Path) {
  if (-not (Test-Path -LiteralPath $Path)) { return '' }
  return (Get-FileHash -LiteralPath $Path -Algorithm SHA256).Hash
}

# Invoke-Aru 把邀请串经 stdin 喂给 aru，只回白色单字段；完整输出落 OutDir 日志，
# 不打印到控制台（邀请、地址、令牌都不回显）。
function Invoke-Aru([string]$Exe, [string[]]$ArgList, [string]$StdinFile, [string]$LogName) {
  if (-not (Test-Path -LiteralPath $StdinFile)) { throw "邀请文件不存在：$StdinFile" }
  New-Item -ItemType Directory -Force -Path $OutDir | Out-Null
  $text = (Get-Content -LiteralPath $StdinFile -Raw | & $Exe @ArgList 2>&1 | Out-String)
  $rc = $LASTEXITCODE
  $log = Join-Path $OutDir $LogName
  Set-Content -LiteralPath $log -Value $text -Encoding utf8
  return [ordered]@{ argv = ((@('aru') + $ArgList) -join ' '); rc = $rc; log = $log }
}

function Get-ExitCode([string]$Status, [object[]]$NotObtained) {
  switch ($Status) {
    'pass' { if (@($NotObtained).Count -eq 0) { return 0 } else { return 2 } }
    'fail' { return 1 }
    'error' { return 3 }
    default { return 2 }
  }
}

function Invoke-IdentityStage([object]$Cfg) {
  $probe = Get-CfgValue $Cfg 'identity_probe'
  if (-not $probe -or -not (Test-Path -LiteralPath $probe)) { throw [ProbeStop]::new('error', '缺少 identity_probe（或文件不存在）') }
  $root = New-ProbeRoot
  $result = [ordered]@{
    stage = 'P-ALIAS2'; status = 'not_obtained'; exit_code = 2; reason = ''
    probe_exit = -1; accepted = 0; rejected = 0; not_obtained = 0; failures = -1
    failed = @(); skipped = @(); subst_drive = ''
    cleanup = [ordered]@{ subst_removed = $false; root_removed = $false; errors = @() }
  }
  $substDrive = ''
  try {
    $real = Join-Path $root 'real'
    New-Item -ItemType Directory -Force -Path $real | Out-Null
    $cfgFile = Join-Path $real 'node.json'
    Set-Content -LiteralPath $cfgFile -Value '{}' -Encoding ascii
    Set-Content -LiteralPath (Join-Path $real 'custom.json') -Value '{}' -Encoding ascii
    Set-Content -LiteralPath (Join-Path $real 'Node.json') -Value '{}' -Encoding ascii

    $cases = @(
      @{ id = 'baseline-install'; resolver = 'install'; path = $cfgFile; expect = 'accepted' }
      @{ id = 'baseline-config'; resolver = 'config'; path = $cfgFile; expect = 'accepted' }
      @{ id = 'casefold-install'; resolver = 'install'; path = ($real.ToUpperInvariant() + '\NODE.JSON'); expect = 'accepted'; canonical_same_as = 'baseline-install' }
      @{ id = 'custom-json-config'; resolver = 'config'; path = (Join-Path $real 'custom.json'); expect = 'rejected' }
      @{ id = 'custom-json-install'; resolver = 'install'; path = (Join-Path $real 'custom.json'); expect = 'accepted' }
      @{ id = 'titlecase-json-config'; resolver = 'config'; path = (Join-Path $real 'Node.json'); expect = 'rejected' }
    )
    foreach ($kind in @('Junction', 'SymbolicLink')) {
      $link = Join-Path $root ("dir-" + $kind.ToLowerInvariant())
      try {
        New-Item -ItemType $kind -Path $link -Target $real -ErrorAction Stop | Out-Null
        $cases += @{ id = "dir-$($kind.ToLowerInvariant())"; resolver = 'install'; path = (Join-Path $link 'node.json'); expect = 'accepted'; canonical_same_as = 'baseline-install' }
      } catch {
        $cases += @{ id = "dir-$($kind.ToLowerInvariant())"; resolver = 'install'; path = $link; expect = 'accepted'; not_obtained_reason = "$kind 创建失败：$($_.Exception.Message)" }
      }
    }
    foreach ($linkCase in @(
        @{ id = 'file-symlink'; kind = 'SymbolicLink'; target = $cfgFile; expect = 'accepted'; same = 'baseline-install' }
        @{ id = 'file-hardlink'; kind = 'HardLink'; target = $cfgFile; expect = 'rejected'; same = '' }
      )) {
      $dir = Join-Path $root ("link-" + $linkCase.id)
      New-Item -ItemType Directory -Force -Path $dir | Out-Null
      try {
        New-Item -ItemType $linkCase.kind -Path (Join-Path $dir 'node.json') -Target $linkCase.target -ErrorAction Stop | Out-Null
        $cases += @{ id = $linkCase.id; resolver = 'config'; path = (Join-Path $dir 'node.json'); expect = $linkCase.expect; canonical_same_as = $linkCase.same }
      } catch {
        $cases += @{ id = $linkCase.id; resolver = 'config'; path = (Join-Path $dir 'node.json'); expect = $linkCase.expect; not_obtained_reason = "$($linkCase.kind) 创建失败：$($_.Exception.Message)" }
      }
    }
    try {
      if (-not ('ProbeKernel32.Native' -as [type])) {
        Add-Type -Namespace ProbeKernel32 -Name Native -MemberDefinition @'
[System.Runtime.InteropServices.DllImport("kernel32.dll", CharSet = System.Runtime.InteropServices.CharSet.Unicode, SetLastError = true)]
public static extern uint GetShortPathName(string longPath, System.Text.StringBuilder shortPath, uint bufferLength);
'@
      }
      $sb = New-Object System.Text.StringBuilder 1024
      if ([ProbeKernel32.Native]::GetShortPathName($cfgFile, $sb, 1024) -gt 0 -and $sb.ToString() -ne $cfgFile) {
        $cases += @{ id = 'short-name-83'; resolver = 'install'; path = $sb.ToString(); expect = 'accepted'; canonical_same_as = 'baseline-install' }
      } else {
        $cases += @{ id = 'short-name-83'; resolver = 'install'; path = $cfgFile; expect = 'accepted'; not_obtained_reason = '该卷未生成 8.3 短名（8.3 已禁用）' }
      }
    } catch {
      $cases += @{ id = 'short-name-83'; resolver = 'install'; path = $cfgFile; expect = 'accepted'; not_obtained_reason = "GetShortPathName 不可用：$($_.Exception.Message)" }
    }
    $substDrive = @('P', 'Q', 'R', 'S', 'T', 'U', 'V', 'W') | Where-Object { -not (Test-Path -LiteralPath "${_}:\") } | Select-Object -First 1
    if ($substDrive) {
      & "$env:SystemRoot\System32\subst.exe" "${substDrive}:" $real | Out-Null
      if ($LASTEXITCODE -eq 0) {
        $cases += @{ id = 'subst-drive'; resolver = 'install'; path = "${substDrive}:\node.json"; expect = 'accepted'; canonical_same_as = 'baseline-install' }
      } else {
        $cases += @{ id = 'subst-drive'; resolver = 'install'; path = $cfgFile; expect = 'accepted'; not_obtained_reason = "subst 失败 rc=$LASTEXITCODE" }
      }
    } else {
      $cases += @{ id = 'subst-drive'; resolver = 'install'; path = $cfgFile; expect = 'accepted'; not_obtained_reason = '没有空闲盘符可 subst' }
    }
    foreach ($opt in @(
        @{ key = 'unc_base'; id = 'unc-share'; hint = 'input json 提供可读 UNC 基础路径 unc_base（默认共享未启用）' }
        @{ key = 'mapped_drive_root'; id = 'mapped-drive'; hint = '需要交互凭据映射盘，由主脑手工映射后提供 mapped_drive_root' }
        @{ key = 'mount_root'; id = 'no-drive-letter-mount'; hint = '需要管理员 mountvol 无盘符挂载，提供 mount_root 后重跑' }
      )) {
      $basePath = Get-CfgValue $Cfg $opt.key
      if ($basePath) {
        $cases += @{ id = $opt.id; resolver = 'install'; path = (Join-Path $basePath 'node.json'); expect = 'accepted' }
      } else {
        $cases += @{ id = $opt.id; resolver = 'install'; path = $cfgFile; expect = 'accepted'; not_obtained_reason = $opt.hint }
      }
    }

    $specPath = Join-Path $OutDir ('identity-spec-' + [guid]::NewGuid().ToString('N') + '.json')
    New-Item -ItemType Directory -Force -Path $OutDir | Out-Null
    (@{ note = 'P-ALIAS2'; cases = $cases } | ConvertTo-Json -Depth 6) | Set-Content -LiteralPath $specPath -Encoding utf8
    $probeOut = Join-Path $OutDir 'identity-result.json'
    $proc = Start-Probe $probe @('-spec', $specPath, '-out', $probeOut) (Join-Path $OutDir 'identity.stdout')
    if (-not $proc.WaitForExit(120000)) { throw [ProbeStop]::new('not_obtained', 'identity_probe 未在 120s 内退出') }
    $report = Read-ProbeJson $probeOut
    if ($null -eq $report) { throw [ProbeStop]::new('not_obtained', 'identity_probe 无结构化输出') }
    $result['probe_exit'] = $proc.ExitCode
    $result['accepted'] = $report.accepted
    $result['rejected'] = $report.rejected
    $result['not_obtained'] = $report.not_obtained
    $result['failures'] = $report.failures
    $result['failed'] = @($report.failed)
    $result['skipped'] = @($report.skipped)
    $result['subst_drive'] = $substDrive
    if ($report.failures -gt 0 -or $report.error) {
      $result['status'] = 'fail'
      $result['reason'] = if ($report.error) { $report.error } else { 'failures>0：见 failed' }
    } elseif ($report.not_obtained -gt 0) {
      $result['status'] = 'pass'
      $result['reason'] = '有个别现场不可得（见 skipped），已单列 not_obtained'
    } else {
      $result['status'] = 'pass'
    }
  } catch [ProbeStop] {
    $result['status'] = $_.Exception.Outcome
    $result['reason'] = $_.Exception.Reason
  } catch {
    $result['status'] = 'fail'
    $result['reason'] = "unexpected: $($_.Exception.Message)"
  } finally {
    if ($substDrive) {
      & "$env:SystemRoot\System32\subst.exe" "${substDrive}:" /d | Out-Null
      $result['cleanup']['subst_removed'] = ($LASTEXITCODE -eq 0)
      if (-not $result['cleanup']['subst_removed']) { $result['cleanup']['errors'] = @($result['cleanup']['errors']) + "subst ${substDrive}: 未删除" }
    }
    Remove-ProbeRoot $root $result['cleanup']
  }
  $result['exit_code'] = Get-ExitCode $result['status'] @($result['skipped'])
  return $result
}

function Invoke-EndStage([object]$Cfg) {
  $probe = Get-CfgValue $Cfg 'process_probe'
  if (-not $probe -or -not (Test-Path -LiteralPath $probe)) { throw [ProbeStop]::new('error', '缺少 process_probe（或文件不存在）') }
  $root = New-ProbeRoot
  $task = New-RandomTaskName
  $result = [ordered]@{
    stage = 'P-END'; task = $task; status = 'not_obtained'; exit_code = 2; reason = ''
    old_pid = 0; old_image = ''; signal_status = ''; process_signaled_at = ''; elapsed_ms = 0
    tcp_samples = 0; task_query_rc = -1; steps = @(); not_obtained = @()
    cleanup = [ordered]@{ task_absent = $false; root_removed = $false; errors = @() }
  }
  $awaitProc = $null
  try {
    $oldReady = Join-Path $root 'old.ready'
    $oldAction = '"{0}" -mode resident -ready-file "{1}" -hold-ms 600000 -marker old' -f $probe, $oldReady
    $create = Invoke-Schtasks @('/Create', '/F', '/TN', $task, '/SC', 'ONCE', '/ST', '23:59', '/TR', $oldAction)
    $result['steps'] = @($result['steps']) + @([ordered]@{ argv = $create.argv; rc = $create.rc })
    if ($create.rc -ne 0) { throw [ProbeStop]::new('fail', 'create-old-action 失败：见 steps') }
    $run = Invoke-Schtasks @('/Run', '/TN', $task)
    $result['steps'] = @($result['steps']) + @([ordered]@{ argv = $run.argv; rc = $run.rc })
    $ready = Wait-Until 30000 { Read-ProbeJson $oldReady }
    if ($null -eq $ready) { throw [ProbeStop]::new('not_obtained', 'old-action 未在 30s 内写就绪文件（任务未启动或映像被拦）') }
    $result['old_pid'] = [int]$ready.pid
    $result['old_image'] = [string]$ready.image_path
    $opened = Join-Path $root 'old.opened'
    $awaitOut = Join-Path $OutDir 'end-await.json'
    $awaitProc = Start-Probe $probe @('-mode', 'await', '-pid', [string]$ready.pid, '-ready-file', $oldReady,
      '-opened-file', $opened, '-deadline-ms', '60000', '-poll-ms', '50', '-out', $awaitOut) (Join-Path $OutDir 'end-await.stdout')
    if ($null -eq (Wait-Until 15000 { if (Test-Path -LiteralPath $opened) { $true } })) {
      throw [ProbeStop]::new('not_obtained', '旧实例句柄未在 15s 内打开（无法证明退出）')
    }
    $newAction = '"{0}" -mode resident -ready-file "{1}" -hold-ms 60000 -marker new' -f $probe, (Join-Path $root 'new.ready')
    $overwrite = Invoke-Schtasks @('/Create', '/F', '/TN', $task, '/SC', 'ONCE', '/ST', '23:59', '/TR', $newAction)
    $result['steps'] = @($result['steps']) + @([ordered]@{ argv = $overwrite.argv; rc = $overwrite.rc })
    foreach ($round in @(1, 2)) {
      $end = Invoke-Schtasks @('/End', '/TN', $task)
      $result['steps'] = @($result['steps']) + @([ordered]@{ argv = $end.argv; rc = $end.rc; round = $round })
    }
    if (-not $awaitProc.WaitForExit(90000)) { throw [ProbeStop]::new('not_obtained', 'await 探针未在 90s 内退出') }
    $await = Read-ProbeJson $awaitOut
    if ($null -eq $await) { throw [ProbeStop]::new('not_obtained', 'await 探针无结构化输出') }
    $result['signal_status'] = [string]$await.signal_status
    $result['process_signaled_at'] = [string]$await.process_signaled_at
    $result['elapsed_ms'] = [int]$await.elapsed_ms
    $result['tcp_samples'] = [int]$await.tcp_samples
    $result['task_query_rc'] = (Invoke-Schtasks @('/Query', '/TN', $task)).rc
    if ($await.signal_status -eq 'signaled') {
      $result['status'] = 'pass'
    } else {
      $result['status'] = 'not_obtained'
      $result['not_obtained'] = @('old-action-not-signaled: 二次 /End 后旧实例仍在运行，或采样未取得')
      $result['reason'] = [string]$await.signal_reason
    }
  } catch [ProbeStop] {
    $result['status'] = $_.Exception.Outcome
    $result['reason'] = $_.Exception.Reason
  } catch {
    $result['status'] = 'fail'
    $result['reason'] = "unexpected: $($_.Exception.Message)"
  } finally {
    if ($null -ne $awaitProc -and -not $awaitProc.HasExited) {
      $result['cleanup']['errors'] = @($result['cleanup']['errors']) + 'await 探针仍在运行，需要主脑手工确认'
    }
    Remove-ProbeTask $task $result['cleanup']
    Remove-ProbeRoot $root $result['cleanup']
  }
  $result['exit_code'] = Get-ExitCode $result['status'] @($result['not_obtained'])
  return $result
}

function Invoke-ExitStage([object]$Cfg) {
  $aru = Get-CfgValue $Cfg 'aru_exe'
  $probe = Get-CfgValue $Cfg 'process_probe'
  $aruArgs = @(Get-CfgValue $Cfg 'aru_node_args')
  if (-not $aru -or -not (Test-Path -LiteralPath $aru)) { throw [ProbeStop]::new('error', '缺少 aru_exe（或文件不存在）') }
  if (-not $probe -or -not (Test-Path -LiteralPath $probe)) { throw [ProbeStop]::new('error', '缺少 process_probe（或文件不存在）') }
  if (-not $aruArgs -or @($aruArgs).Count -eq 0) { throw [ProbeStop]::new('error', '缺少 aru_node_args（如 node run --config <cfg> --data-dir <dir>）') }
  $root = New-ProbeRoot
  $result = [ordered]@{
    stage = 'P-EXIT'; status = 'not_obtained'; exit_code = 2; reason = ''; pid = 0; argv = ''
    lock_status = ''; lock_acquired_at = ''; signal_status = ''; process_signaled_at = ''
    signaled_before_lock_acquired = $null; elapsed_ms = 0; not_obtained = @()
    cleanup = [ordered]@{ task_absent = $true; root_removed = $false; errors = @() }
  }
  $nodeProc = $null
  $awaitProc = $null
  try {
    $log = Join-Path $OutDir 'exit-node.log'
    New-Item -ItemType Directory -Force -Path $OutDir | Out-Null
    $nodeProc = Start-Process -FilePath $aru -ArgumentList $aruArgs -PassThru -NoNewWindow `
      -RedirectStandardOutput $log -RedirectStandardError ($log + '.err')
    $result['pid'] = [int]$nodeProc.Id
    $result['argv'] = ((@('aru') + @($aruArgs)) -join ' ')
    $configArg = ''
    for ($i = 0; $i -lt @($aruArgs).Count - 1; $i++) {
      if (@($aruArgs)[$i] -eq '--config') { $configArg = @($aruArgs)[$i + 1] }
    }
    $lockPath = if ($configArg) { Join-Path (Split-Path -Parent $configArg) 'node.lock' } else { '' }
    if (-not $lockPath) { throw [ProbeStop]::new('not_obtained', 'aru_node_args 里没有 --config，无法定位 node.lock') }
    if ($null -eq (Wait-Until 30000 { if (Test-Path -LiteralPath $lockPath) { $true } })) {
      throw [ProbeStop]::new('not_obtained', 'node.lock 未在 30s 内出现（节点可能未走到准入锁）')
    }
    $opened = Join-Path $root 'exit.opened'
    $awaitOut = Join-Path $OutDir 'exit-await.json'
    $awaitProc = Start-Probe $probe @('-mode', 'await', '-pid', [string]$nodeProc.Id, '-opened-file', $opened,
      '-lock-path', $lockPath, '-deadline-ms', '60000', '-poll-ms', '50', '-out', $awaitOut) (Join-Path $OutDir 'exit-await.stdout')
    if ($null -eq (Wait-Until 15000 { if (Test-Path -LiteralPath $opened) { $true } })) {
      throw [ProbeStop]::new('not_obtained', '节点句柄未在 15s 内打开')
    }
    $stopOut = Join-Path $OutDir 'exit-stop.json'
    $stopProc = Start-Probe $probe @('-mode', 'stop', '-pid', [string]$nodeProc.Id, '-exe', $aru, '-out', $stopOut) (Join-Path $OutDir 'exit-stop.stdout')
    if (-not $stopProc.WaitForExit(20000)) { throw [ProbeStop]::new('not_obtained', 'stop 探针未在 20s 内退出') }
    if (-not $awaitProc.WaitForExit(90000)) { throw [ProbeStop]::new('not_obtained', 'await 探针未在 90s 内退出') }
    $await = Read-ProbeJson $awaitOut
    if ($null -eq $await) { throw [ProbeStop]::new('not_obtained', 'await 探针无结构化输出') }
    $result['lock_status'] = [string]$await.lock_status
    $result['lock_acquired_at'] = [string]$await.lock_acquired_at
    $result['signal_status'] = [string]$await.signal_status
    $result['process_signaled_at'] = [string]$await.process_signaled_at
    $result['signaled_before_lock_acquired'] = $await.signaled_before_lock_acquired
    $result['elapsed_ms'] = [int]$await.elapsed_ms
    if ($await.signal_status -eq 'signaled' -and $await.lock_status -eq 'free') {
      $result['status'] = 'pass'
    } else {
      $result['not_obtained'] = @('lock-or-signal-not-observed: 见 lock_status / signal_status')
      $result['reason'] = [string]$await.lock_reason + [string]$await.signal_reason
    }
  } catch [ProbeStop] {
    $result['status'] = $_.Exception.Outcome
    $result['reason'] = $_.Exception.Reason
  } catch {
    $result['status'] = 'fail'
    $result['reason'] = "unexpected: $($_.Exception.Message)"
  } finally {
    if ($null -ne $awaitProc -and -not $awaitProc.HasExited) {
      $result['cleanup']['errors'] = @($result['cleanup']['errors']) + 'await 探针仍在运行'
    }
    if ($null -ne $nodeProc -and -not $nodeProc.HasExited) {
      $stopOut = Join-Path $OutDir 'exit-stop-final.json'
      $final = Start-Probe $probe @('-mode', 'stop', '-pid', [string]$nodeProc.Id, '-exe', $aru, '-out', $stopOut) (Join-Path $OutDir 'exit-stop-final.stdout')
      if (-not $final.WaitForExit(20000)) { $result['cleanup']['errors'] = @($result['cleanup']['errors']) + '节点进程未能按精确 PID 停止' }
    }
    Remove-ProbeRoot $root $result['cleanup']
  }
  $result['exit_code'] = Get-ExitCode $result['status'] @($result['not_obtained'])
  return $result
}

function Invoke-CJoinStage([object]$Cfg) {
  $aru = Get-CfgValue $Cfg 'aru_exe'
  $probe = Get-CfgValue $Cfg 'process_probe'
  $ident = Get-CfgValue $Cfg 'identity_probe'
  $dirA = Get-CfgValue $Cfg 'install_a_data_dir'
  $dirB = Get-CfgValue $Cfg 'install_b_data_dir'
  $dirM = Get-CfgValue $Cfg 'manual_data_dir'
  $inviteA = Get-CfgValue $Cfg 'invite_file_join_a'
  $inviteRejoin = Get-CfgValue $Cfg 'invite_file_rejoin_a'
  if (-not $aru -or -not (Test-Path -LiteralPath $aru)) { throw [ProbeStop]::new('error', '缺少 aru_exe（或文件不存在）') }
  if (-not $probe -or -not $ident) { throw [ProbeStop]::new('error', '缺少 process_probe / identity_probe') }
  if (-not $dirA -or -not $inviteA -or -not $inviteRejoin) { throw [ProbeStop]::new('error', '缺少 install_a_data_dir / invite_file_join_a / invite_file_rejoin_a') }
  $root = New-ProbeRoot
  $device = $script:ProbePrefix + 'dev-' + [guid]::NewGuid().ToString('N').Substring(0, 12)
  $result = [ordered]@{
    stage = 'C-JOIN'; status = 'not_obtained'; exit_code = 2; reason = ''; device = $device
    steps = @(); identity_a = @{}; old = @{}; generation = @{}; publication = @{}; peers = @{}
    not_obtained = @('publication-order: 产品无结构化阶段标记，顺序需主脑读 logs\node.out.log 与 xml 前后摘要')
    cleanup = [ordered]@{ task_absent = $false; root_removed = $false; errors = @() }
  }
  $awaitProc = $null
  try {
    New-Item -ItemType Directory -Force -Path $dirA | Out-Null
    $joinArgs = @('join', '--data-dir', $dirA, '--device-name', $device, '--allow-exec')
    $joinA = Invoke-Aru $aru $joinArgs $inviteA 'c-join-a.log'
    $result['steps'] = @($result['steps']) + @($joinA)
    if ($joinA.rc -ne 0) { throw [ProbeStop]::new('not_obtained', 'join-a 未成功（可能仍待控制端批准或配对已消费）：见 c-join-a.log') }
    $idA = Get-DerivedIdentity $ident $dirA
    $result['identity_a'] = [ordered]@{ config = $idA.config; data_dir = $idA.data_dir; task = $idA.task_name }
    $nodePid = Wait-Until 60000 { Get-NodeProcess $idA.config }
    if ($null -eq $nodePid) { throw [ProbeStop]::new('not_obtained', 'join 后未观察到该 config 的节点进程') }
    $opened = Join-Path $root 'a.opened'
    $awaitOut = Join-Path $OutDir 'c-join-await.json'
    $awaitProc = Start-Probe $probe @('-mode', 'await', '-pid', [string]$nodePid.pid, '-opened-file', $opened,
      '-deadline-ms', '90000', '-poll-ms', '50', '-out', $awaitOut) (Join-Path $OutDir 'c-join-await.stdout')
    if ($null -eq (Wait-Until 15000 { if (Test-Path -LiteralPath $opened) { $true } })) {
      throw [ProbeStop]::new('not_obtained', '原始节点句柄未在 15s 内打开')
    }
    $tokenA = Get-FileSha (Join-Path $idA.data_dir 'node.token')
    $xmlBefore = (Invoke-Schtasks @('/Query', '/TN', $idA.task_name, '/XML')).output
    $result['old'] = [ordered]@{ pid = $nodePid.pid; image = $nodePid.image; token_sha_a = $tokenA }
    $rejoin = Invoke-Aru $aru $joinArgs $inviteRejoin 'c-join-rejoin.log'
    $result['steps'] = @($result['steps']) + @($rejoin)
    if (-not $awaitProc.WaitForExit(120000)) { throw [ProbeStop]::new('not_obtained', '换代 await 探针未在 120s 内退出') }
    $awaitA = Read-ProbeJson $awaitOut
    if ($null -eq $awaitA) { throw [ProbeStop]::new('not_obtained', '换代 await 探针无结构化输出') }
    $tokenB = Get-FileSha (Join-Path $idA.data_dir 'node.token')
    $xmlAfter = (Invoke-Schtasks @('/Query', '/TN', $idA.task_name, '/XML')).output
    Set-Content -LiteralPath (Join-Path $OutDir 'c-join-task.xml') -Value $xmlAfter -Encoding utf8
    $result['generation'] = [ordered]@{
      rejoin_rc = $rejoin.rc; token_sha_b = $tokenB; token_changed = ($tokenB -ne $tokenA)
      old_signal_status = [string]$awaitA.signal_status; old_process_signaled_at = [string]$awaitA.process_signaled_at
    }
    $result['publication'] = [ordered]@{
      task = $idA.task_name; definition_changed = ($xmlAfter -ne $xmlBefore)
      definition_sha_after = (Get-FileSha (Join-Path $OutDir 'c-join-task.xml'))
    }
    if ($dirB) { $result['peers']['b'] = Get-NodeProcess (Join-Path $dirB 'node.json') }
    if ($dirM) { $result['peers']['m'] = Get-NodeProcess (Join-Path $dirM 'node.json') }
    $failures = @()
    if ($rejoin.rc -ne 0) { $failures += 'rejoin-rc-nonzero' }
    if ($awaitA.signal_status -ne 'signaled') { $failures += 'old-handle-not-signaled' }
    if ($tokenB -eq $tokenA) { $failures += 'token-generation-unchanged' }
    if ($xmlAfter -eq $xmlBefore) { $failures += 'task-definition-unchanged' }
    if ($failures.Count -gt 0) {
      $result['status'] = 'fail'
      $result['reason'] = ($failures -join ';')
    } else {
      $result['status'] = 'pass'
    }
  } catch [ProbeStop] {
    $result['status'] = $_.Exception.Outcome
    $result['reason'] = $_.Exception.Reason
  } catch {
    $result['status'] = 'fail'
    $result['reason'] = "unexpected: $($_.Exception.Message)"
  } finally {
    if ($null -ne $awaitProc -and -not $awaitProc.HasExited) {
      $result['cleanup']['errors'] = @($result['cleanup']['errors']) + 'await 探针仍在运行'
    }
    Remove-ProbeRoot $root $result['cleanup']
  }
  $result['exit_code'] = Get-ExitCode $result['status'] @($result['not_obtained'])
  return $result
}

function Invoke-CLeaveStage([object]$Cfg) {
  $aru = Get-CfgValue $Cfg 'aru_exe'
  $probe = Get-CfgValue $Cfg 'process_probe'
  $ident = Get-CfgValue $Cfg 'identity_probe'
  $dirA = Get-CfgValue $Cfg 'install_a_data_dir'
  $dirB = Get-CfgValue $Cfg 'install_b_data_dir'
  $dirM = Get-CfgValue $Cfg 'manual_data_dir'
  if (-not $aru -or -not $probe -or -not $ident) { throw [ProbeStop]::new('error', '缺少 aru_exe / process_probe / identity_probe') }
  if (-not $dirA) { throw [ProbeStop]::new('error', '缺少 install_a_data_dir') }
  $root = New-ProbeRoot
  $result = [ordered]@{
    stage = 'C-LEAVE'; status = 'not_obtained'; exit_code = 2; reason = ''; task = ''; leave_rc = -1
    old = @{}; await = @{}; files = @{}; peers = @{}
    not_obtained = @('gateway-revoke: 脚本不持网关凭据，revoke 状态由主脑回读')
    cleanup = [ordered]@{ task_absent = $false; root_removed = $false; errors = @() }
  }
  $awaitProc = $null
  try {
    $idA = Get-DerivedIdentity $ident $dirA
    $result['task'] = $idA.task_name
    $nodePid = Get-NodeProcess $idA.config
    if ($null -eq $nodePid) { throw [ProbeStop]::new('not_obtained', '该安装当前没有节点进程，无法证明 leave 前的句柄退出') }
    $opened = Join-Path $root 'leave.opened'
    $awaitOut = Join-Path $OutDir 'c-leave-await.json'
    $awaitProc = Start-Probe $probe @('-mode', 'await', '-pid', [string]$nodePid.pid, '-opened-file', $opened,
      '-deadline-ms', '120000', '-poll-ms', '50', '-out', $awaitOut) (Join-Path $OutDir 'c-leave-await.stdout')
    if ($null -eq (Wait-Until 15000 { if (Test-Path -LiteralPath $opened) { $true } })) {
      throw [ProbeStop]::new('not_obtained', 'leave 前句柄未在 15s 内打开')
    }
    $result['old'] = [ordered]@{ pid = $nodePid.pid; image = $nodePid.image }
    $leaveLog = Join-Path $OutDir 'c-leave.log'
    $leaveText = (& $aru leave --config $idA.config 2>&1 | Out-String)
    $result['leave_rc'] = $LASTEXITCODE
    Set-Content -LiteralPath $leaveLog -Value $leaveText -Encoding utf8
    if (-not $awaitProc.WaitForExit(150000)) { throw [ProbeStop]::new('not_obtained', 'await 探针未在 150s 内退出') }
    $await = Read-ProbeJson $awaitOut
    if ($null -eq $await) { throw [ProbeStop]::new('not_obtained', 'await 探针无结构化输出') }
    $result['await'] = [ordered]@{ signal_status = [string]$await.signal_status; process_signaled_at = [string]$await.process_signaled_at; elapsed_ms = [int]$await.elapsed_ms }
    $taskAbsent = Test-TaskAbsent $idA.task_name
    $leaving = Join-Path $idA.data_dir 'node.token.leaving'
    $lockPath = Join-Path $idA.data_dir 'node.lock'
    $result['files'] = [ordered]@{
      config_exists = (Test-Path -LiteralPath $idA.config)
      token_exists = (Test-Path -LiteralPath (Join-Path $idA.data_dir 'node.token'))
      leaving_exists = (Test-Path -LiteralPath $leaving)
      node_lock_exists = (Test-Path -LiteralPath $lockPath)
      task_absent = $taskAbsent.absent
      task_query_rc = $taskAbsent.rc
    }
    if ($dirB) { $result['peers']['b'] = Get-NodeProcess (Join-Path $dirB 'node.json') }
    if ($dirM) { $result['peers']['m'] = Get-NodeProcess (Join-Path $dirM 'node.json') }
    $failures = @()
    if ($result['leave_rc'] -ne 0) { $failures += 'leave-rc-nonzero' }
    if ($await.signal_status -ne 'signaled') { $failures += 'old-handle-not-signaled' }
    if ($result['files']['config_exists'] -or $result['files']['leaving_exists']) { $failures += 'materials-not-cleaned' }
    if (-not $result['files']['task_absent']) { $failures += 'task-still-present' }
    if (-not $result['files']['node_lock_exists']) { $failures += 'node-lock-missing: leave 不得删 node.lock' }
    if ($failures.Count -gt 0) {
      $result['status'] = 'fail'
      $result['reason'] = ($failures -join ';')
    } else {
      $result['status'] = 'pass'
    }
  } catch [ProbeStop] {
    $result['status'] = $_.Exception.Outcome
    $result['reason'] = $_.Exception.Reason
  } catch {
    $result['status'] = 'fail'
    $result['reason'] = "unexpected: $($_.Exception.Message)"
  } finally {
    if ($null -ne $awaitProc -and -not $awaitProc.HasExited) {
      $result['cleanup']['errors'] = @($result['cleanup']['errors']) + 'await 探针仍在运行'
    }
    Remove-ProbeRoot $root $result['cleanup']
  }
  $result['exit_code'] = Get-ExitCode $result['status'] @($result['not_obtained'])
  return $result
}

function Invoke-LateStartStage([object]$Cfg) {
  $aru = Get-CfgValue $Cfg 'aru_exe'
  $probe = Get-CfgValue $Cfg 'process_probe'
  $ident = Get-CfgValue $Cfg 'identity_probe'
  $dirA = Get-CfgValue $Cfg 'install_a_data_dir'
  if (-not $aru -or -not $probe -or -not $ident) { throw [ProbeStop]::new('error', '缺少 aru_exe / process_probe / identity_probe') }
  if (-not $dirA) { throw [ProbeStop]::new('error', '缺少 install_a_data_dir') }
  $root = New-ProbeRoot
  $result = [ordered]@{
    stage = 'LATE-START'; status = 'not_obtained'; exit_code = 2; reason = ''; rounds = @()
    not_obtained = @('gateway-generation: 网关代次需主脑回读，脚本只看进程与锁')
    cleanup = [ordered]@{ task_absent = $true; root_removed = $false; errors = @() }
  }
  try {
    $idA = Get-DerivedIdentity $ident $dirA
    $lockPath = Join-Path $idA.data_dir 'node.lock'
    $taskPresent = -not (Test-TaskAbsent $idA.task_name).absent
    if (-not $taskPresent) { throw [ProbeStop]::new('not_obtained', '该安装的任务不在册（leave 已删任务），迟到启动需用封存期的旧任务克隆') }
    $failures = @()
    foreach ($round in 1..$Rounds) {
      $run = Invoke-Schtasks @('/Run', '/TN', $idA.task_name)
      $started = Wait-Until 30000 { Get-NodeProcess $idA.config }
      if ($null -eq $started) {
        $result['rounds'] = @($result['rounds']) + @([ordered]@{ round = $round; run_rc = $run.rc; admitted = $false; reason = 'no-process-observed' })
        continue
      }
      $awaitOut = Join-Path $OutDir ("late-await-$round.json")
      $awaitProc = Start-Probe $probe @('-mode', 'await', '-pid', [string]$started.pid, '-lock-path', $lockPath,
        '-deadline-ms', '60000', '-poll-ms', '50', '-out', $awaitOut) (Join-Path $OutDir ("late-await-$round.stdout"))
      if (-not $awaitProc.WaitForExit(90000)) {
        $result['cleanup']['errors'] = @($result['cleanup']['errors']) + "第 $round 轮 await 探针未退出"
        continue
      }
      $await = Read-ProbeJson $awaitOut
      if ($null -eq $await) {
        $result['cleanup']['errors'] = @($result['cleanup']['errors']) + "第 $round 轮 await 无输出"
        continue
      }
      $blocked = ($await.signal_status -eq 'signaled' -and [int]$await.tcp_established -eq 0 -and $await.lock_status -eq 'free')
      if (-not $blocked) { $failures += "round-$round-admitted" }
      $result['rounds'] = @($result['rounds']) + @([ordered]@{
          round = $round; run_rc = $run.rc; pid = $started.pid; admitted = (-not $blocked)
          signal_status = [string]$await.signal_status; signal_reason = [string]$await.signal_reason
          lock_status = [string]$await.lock_status; process_signaled_at = [string]$await.process_signaled_at
          tcp_total = [int]$await.tcp_total; tcp_established = [int]$await.tcp_established; elapsed_ms = [int]$await.elapsed_ms
        })
    }
    if ($result['rounds'].Count -eq 0) {
      $result['status'] = 'not_obtained'
      $result['reason'] = '没有取到任何一轮 /Run 后的进程证据'
    } elseif ($failures.Count -gt 0) {
      $result['status'] = 'fail'
      $result['reason'] = ($failures -join ';')
    } else {
      $result['status'] = 'pass'
    }
  } catch [ProbeStop] {
    $result['status'] = $_.Exception.Outcome
    $result['reason'] = $_.Exception.Reason
  } catch {
    $result['status'] = 'fail'
    $result['reason'] = "unexpected: $($_.Exception.Message)"
  } finally {
    Remove-ProbeRoot $root $result['cleanup']
  }
  $result['exit_code'] = Get-ExitCode $result['status'] @($result['not_obtained'])
  return $result
}

function Invoke-CleanupStage([object]$Cfg) {
  $aru = Get-CfgValue $Cfg 'aru_exe'
  $probe = Get-CfgValue $Cfg 'process_probe'
  $ident = Get-CfgValue $Cfg 'identity_probe'
  if (-not $probe -or -not $ident) { throw [ProbeStop]::new('error', '缺少 process_probe / identity_probe') }
  $dirs = @(Get-CfgValue $Cfg 'cleanup_data_dirs') | Where-Object { $_ }
  $devices = @(Get-CfgValue $Cfg 'cleanup_device_names') | Where-Object { $_ }
  $result = [ordered]@{
    stage = 'CLEANUP'; status = 'not_obtained'; exit_code = 2; reason = ''
    installs = @(); devices_for_host_revoke = $devices
    not_obtained = @('租约与设备记录的 revoke/remove 由主脑在宿主 admin 侧完成')
  }
  $failures = @()
  foreach ($dir in $dirs) {
    $entry = [ordered]@{ data_dir = $dir; task = ''; stopped = $false; task_absent = $false; errors = @() }
    try {
      $idA = Get-DerivedIdentity $ident $dir
      $entry['task'] = $idA.task_name
      $pidInfo = Get-NodeProcess $idA.config
      if ($null -ne $pidInfo) {
        $stopOut = Join-Path $OutDir ('cleanup-stop-' + [guid]::NewGuid().ToString('N') + '.json')
        $stop = Start-Probe $probe @('-mode', 'stop', '-pid', [string]$pidInfo.pid, '-exe', [string]$pidInfo.image, '-out', $stopOut) ($stopOut + '.stdout')
        $stopReport = Read-ProbeJson $stopOut
        $entry['stopped'] = ($stop.WaitForExit(20000) -and $null -ne $stopReport -and $stopReport.status -eq 'terminated')
      }
      $cleanup = [ordered]@{ task_absent = $false; root_removed = $true; errors = @() }
      Remove-ProbeTask $idA.task_name $cleanup
      $entry['task_absent'] = $cleanup['task_absent']
      $entry['errors'] = @($cleanup['errors'])
      if (-not $entry['task_absent']) { $failures += "task-still-present:$($idA.task_name)" }
    } catch {
      $entry['errors'] = @($entry['errors']) + $_.Exception.Message
      $failures += "cleanup-failed:$dir"
    }
    $result['installs'] = @($result['installs']) + @($entry)
  }
  if ($failures.Count -gt 0) {
    $result['status'] = 'fail'
    $result['reason'] = ($failures -join ';')
  } else {
    $result['status'] = 'pass'
  }
  $result['exit_code'] = Get-ExitCode $result['status'] @($result['not_obtained'])
  return $result
}

$config = Get-InputConfig
$stageResult = switch ($Stage) {
  'identity' { Invoke-IdentityStage $config }
  'end' { Invoke-EndStage $config }
  'exit' { Invoke-ExitStage $config }
  'c-join' { Invoke-CJoinStage $config }
  'c-leave' { Invoke-CLeaveStage $config }
  'late-start' { Invoke-LateStartStage $config }
  'cleanup' { Invoke-CleanupStage $config }
}
Save-StageResult $stageResult
exit ([int]$stageResult['exit_code'])
