# #303 PR1 真机探针（devices/）

本目录只有探针与编排，没有产品代码，也不含任何真实地址、令牌或设备名。
**这些脚本在本仓从未在真机上跑过**（PR1 只准备脚本）；能否算通过由主脑在 duola
随机环境执行后判定，本目录不宣称任何真机结果。

| 文件 | 作用 |
|---|---|
| `identity_probe.go` | Windows 身份探针：直接调生产 `node.ResolveWindowsInstallIdentity` / `ResolveWindowsNodeConfigIdentity` / `WindowsNodeTaskName`，逐例报告 accepted / rejected / not_obtained（P-ALIAS2） |
| `process_probe.go` | Windows 进程探针：`resident`（P-END 旧动作替身）、`await`（按精确 PID 的有界 signaled 等待 + `node.lock` 字节 0 观察 + TCP 连接计数）、`stop`（只按精确 PID + 映像路径停止） |
| `matrix.ps1` | 有界编排：`identity` / `end` / `exit` / `c-join` / `c-leave` / `late-start` / `cleanup` 七个阶段 |

两个 Go 文件都带 `//go:build ignore`：同目录有两个 `main`，不能进 `go build ./...`
的包图。构建与上传（在仓根执行，宿主无 go 工具链）：

```sh
docker run --rm -v "$PWD":/src -w /src -e HOME=/tmp -e CGO_ENABLED=0 \
  -e GOOS=windows -e GOARCH=amd64 golang:1.25 sh -ec '
  OUT=/tmp/probe; mkdir -p $OUT
  go build -o $OUT/identity.exe docs/sessions/261121-windows-leave-303/devices/identity_probe.go
  go build -o $OUT/process.exe docs/sessions/261121-windows-leave-303/devices/process_probe.go'
# 产物拷到 duola 的随机工作目录，例如 C:\Users\<user>\AppData\Local\aru-probe\bin\
```

## 退出码与输出约定

- 每个阶段写 `<OutDir>\<STAGE>.json`（默认 `%LOCALAPPDATA%\aru-303-probe`），
  同时在 stdout 打印同一份 JSON；`OutDir` 里还有各探针的 stdout/日志文件。
- 退出码：`0` 判据全部成立，`1` 判据不成立，`2` 存在 not_obtained 未取证项，
  `3` 参数/环境错误（fail loud，未做任何断言）。
- 只有 `status`、计数、SHA-256、随机 GUID 路径进 JSON；邀请串、令牌、网关地址、
  响应体一律不进。邀请串经 stdin 管道喂给 `aru join`，`aru` 输出只落日志文件。
- 所有等待都是「绝对 deadline + 50ms 轮询」。超时写 `not_obtained`，不当成功。
- 清理只动本次 `aru-probe-*` 前缀与「由本次 config 路径派生」的任务，以及本次
  subst 盘符；进程只按精确 PID + 映像路径停止，不按名字杀。

## 输入 JSON

所有阶段都读同一个 `-InputJson`，按阶段取用，缺项按退出码 3 处理：

```json
{
  "identity_probe": "C:\\Users\\u\\AppData\\Local\\aru-probe\\bin\\identity.exe",
  "process_probe":  "C:\\Users\\u\\AppData\\Local\\aru-probe\\bin\\process.exe",
  "aru_exe":        "C:\\Users\\u\\AppData\\Local\\aru-probe\\bin\\aru.exe",
  "install_a_data_dir":      "C:\\Users\\u\\AppData\\Local\\aru-probe\\inst-a",
  "install_b_data_dir":      "C:\\Users\\u\\AppData\\Local\\aru-probe\\inst-b",
  "manual_data_dir":         "C:\\Users\\u\\AppData\\Local\\aru-probe\\manual",
  "invite_file_join_a":      "C:\\Users\\u\\AppData\\Local\\aru-probe\\invite-a.txt",
  "invite_file_rejoin_a":    "C:\\Users\\u\\AppData\\Local\\aru-probe\\invite-rejoin.txt",
  "aru_node_args": ["node", "run", "--config", "C:\\...\\manual\\node.json", "--data-dir", "C:\\...\\manual"],
  "unc_base": "\\\\<host>\\<share>\\aru-probe",
  "mapped_drive_root": "M:\\aru-probe",
  "mount_root": "\\\\?\\Volume{...}\\aru-probe",
  "cleanup_data_dirs": ["C:\\Users\\u\\AppData\\Local\\aru-probe\\inst-a"],
  "cleanup_device_names": ["aru-probe-dev-xxxxxxxxxxxx"]
}
```

邀请文件由主脑从网关生成，脚本只读不写、不打印；`install_*`/`manual` 必须是
本次随机工作目录下的新目录。`aru_exe` 必须是解析后的真实全路径（不要 junction /
8.3 / 相对路径拼写），否则 `process_probe -mode stop` 的映像校验会 fail loud。

## 阶段与判据

1. **identity（P-ALIAS2）**
   `matrix.ps1 -Stage identity -InputJson <json>`
   现场：随机根下准备 `node.json`、大小写拼写、目录 junction、目录 symlink、
   文件 symlink、文件硬链接、8.3 短名、subst 盘符；UNC / 映射盘 / 无盘符挂载只在
   输入 JSON 给了基础路径时才测，否则该例记 `not_obtained` 并在 `skipped` 列名。
   判据：`failures == 0`。基准、大小写、junction、symlink、8.3、subst 的规范路径
   必须与基准逐字节相同（`canonical_same_as`）；`custom.json`/`Node.json` 在
   config resolver 下必须 rejected，硬链接必须 rejected。`not_obtained` 单列，
   不折算成 pass。
2. **end（P-END）**
   `matrix.ps1 -Stage end -InputJson <json>`
   现场：随机任务名 `aru-probe-<16hex>`，旧动作 = `process.exe -mode resident`；
   `/Run` 后就绪文件给出旧 PID，`process.exe -mode await` 立刻打开句柄（写
   `old.opened` 握手），脚本确认握手后才 `/Create /F` 覆盖定义并连发两次 `/End`。
   判据：`signal_status == "signaled"`（旧实例在 90s 内退出）且 steps 里 argv
   与 rc 齐全。任务未启动 / 无就绪文件 / 握手没出现一律 `not_obtained`；`/End`
   的 rc 不当作退出证据。
3. **exit（P-EXIT）**
   `matrix.ps1 -Stage exit -InputJson <json>`
   现场：按 `aru_node_args` 启动本次精确 PID 的手工节点（带 `--data-dir`），等
   `node.lock` 出现后 `await` 同时观察锁字节 0 与 signaled，再用 `stop` 精确终止。
   判据：`signal_status == "signaled"` 且 `lock_status == "free"`；JSON 里同时给
   `lock_acquired_at` / `process_signaled_at` / `signaled_before_lock_acquired`，
   这就是「锁先于 signaled」这类时序样本。重复 `/End` 分支在 `end` 阶段。
4. **c-join（C join，A/B/M）**
   `matrix.ps1 -Stage c-join -InputJson <json>`
   A：`aru join --data-dir <A> --device-name <随机 GUID> --allow-exec`（邀请走
   stdin），然后由 `identity_probe -derive-task` 取规范 config 与派生任务名，
   按该 config 全路径定位节点进程、开句柄、算 `node.token` SHA-256 与任务 XML
   摘要；再用 replace 邀请重跑同一 join。判据：rejoin rc=0、旧句柄 signaled、
   token 代次变化、任务定义变化。B/M 只记录进程是否在（`peers`）。
   **顺序**（发布 → 二次 `/End` → 写凭据 → release → `/Run`）产品没有结构化阶段
   标记，脚本固定输出 `not_obtained: publication-order`，需主脑读
   `<A>\logs\node.out.log` + `c-join-task.xml` 与 `c-join-a.log` 人工判定。
5. **c-leave（C leave）**
   `matrix.ps1 -Stage c-leave -InputJson <json>`
   先对当前节点开句柄，再执行 `aru leave --config <A>\node.json`。判据：leave rc=0、
   原句柄在有界时间内 signaled、`node.token` / `node.token.leaving` / config 已清理、
   `node.lock` 仍存在、派生任务 absent（只接受 02/03）、B/M 进程仍在。
   `gateway-revoke` 固定 `not_obtained`：脚本不持网关凭据，由主脑回读。
   中断重跑与 `UNAUTHORIZED` 分支按「处理 not_obtained」小节分手工阶段执行，
   本脚本不把它们塞进一次运行。
6. **late-start（迟到启动）**
   `matrix.ps1 -Stage late-start -InputJson <json> -Rounds 3`
   对仍在册的安装任务连续 `/Run` `Rounds` 轮（每轮应在封存期 / leave 后的 PT1M
   边界内触发，主脑按需把任务触发间隔设成 PT1M）；每轮按精确 config 定位新进程、
   `await` 记录 signal/lock/TCP。判据：每轮该进程有界退出、`tcp_established == 0`、
   `lock_status == "free"`（即被准入拒绝且没有联网）。`gateway-generation` 固定
   `not_obtained`（网关代次由主脑回读）。
7. **cleanup**
   `matrix.ps1 -Stage cleanup -InputJson <json>`
   对 `cleanup_data_dirs` 逐个派生身份：按精确 PID + 映像停止遗留节点、`/End` 后
   `/Delete` 派生任务、校验任务 absent；`devices_for_host_revoke` 列出需要主脑在
   宿主 admin 侧 revoke/remove 的设备名。租约归还、网关 revoke 由主脑完成。

## 处理 not_obtained

- `not_obtained` 是「证据没取到」，不是失败也不是通过。每条都在 JSON 的
  `not_obtained` / `skipped` 里带原因，验收时逐条决定：补测（换权限、补输入
  路径、改到交互会话）、或按未验证项记录。
- 权限类（映射盘、无盘符挂载、默认共享 UNC）：用管理员/交互会话准备现场后，
  把 `unc_base` / `mapped_drive_root` / `mount_root` 填进输入 JSON 重跑该阶段。
- 调度器类（P-END 无就绪文件、旧实例不退出）：先看 `steps` 里 schtasks argv 与 rc、
  再看 `%LOCALAPPDATA%\aru-303-probe\end-await.stdout`；不要用 `/Query` 的 State
  当退出证据。
- 节点类（join 后无进程）：可能仍在等控制端批准，批准后重跑该阶段；配对已消费时
  必须换新邀请，脚本不自动重试。

## 未验证项（本目录未在真机执行）

- 两个 Go 探针只做过 `GOOS=windows` 交叉编译与单文件 `go vet`/`gofmt`；运行时
  `GetShortPathName`、`GetExtendedTcpTable`、`LockFileEx` 的实际权限行为未测。
- `matrix.ps1` 未做 PowerShell 解析（本仓宿主无 pwsh，静态检查未跑）；`schtasks
  /TR` 的引号传递、`Get-CimInstance Win32_Process` 的命令行匹配粒度都需真机确认。
- P-ALIAS2 / P-END / P-EXIT / C 矩阵的通过结论只能来自主脑的真机执行。
