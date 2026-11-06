# R1 真机首轮缺陷进度

## 2026-11-06 上游窗口输出

- 当前阶段：implementing
- 本段结论：`parseWindowIDs` 现在按真实 `list-windows` 契约读取 `data`，假上游窗口样本同步到 `agent-desktop` 1.0.2 形状，相关错误路径与适配器测试通过。
- 关键决策与已否决方案：不兼容保留旧 `windows` 键；缺少 `data` 或字段形状错误仍 fail fast。
- 下一步唯一动作：给 agent-desktop 子进程的 macOS 启动命令增加可注入平台的断言测试。

## 2026-11-06 macOS 子进程启动层

- 当前阶段：implementing
- 本段结论：darwin 节点现在经 `/bin/zsh -c 'exec "$0" "$@"'` 启动上游；平台可注入测试覆盖 darwin、Windows、Linux，并核对含空格路径的完整 argv。
- 关键决策与已否决方案：脚本常量固定，二进制路径与参数只作为位置参数传递；非 macOS 保持直接执行。
- 下一步唯一动作：改为支持 `--token` 优先、`ARU_TOKEN` 补充的节点令牌来源。

## 2026-11-06 节点令牌来源

- 当前阶段：implementing
- 本段结论：`node run` 在显式 `--token` 缺省时读取 `ARU_TOKEN`，两者均空则在创建节点前报错；macOS 启动脚本不再把令牌放入 argv，优先级与脚本契约测试通过。
- 关键决策与已否决方案：保留 `--token` 兼容入口，但显式令牌优先；不把令牌复制到命令行或生成的配置。
- 下一步唯一动作：实现 Windows 登录任务安装脚本及 README 使用说明。

## 2026-11-06 Windows 节点安装

- 当前阶段：implementing
- 本段结论：新增 Windows 任务计划安装脚本，以当前 Windows 身份和交互式登录类型启动节点；首次读取令牌后删除原文件，并用当前用户 DPAPI 保护令牌供后续登录启动，日志追加到安装目录。README 已补安装用法，契约测试通过。
- 关键决策与已否决方案：账户取 `WindowsIdentity.GetCurrent().Name`，不拼环境变量；不把令牌留在 argv 或明文磁盘上。重复登录需要重启节点，因此使用当前用户 DPAPI 密文保存已消费的令牌。
- 下一步唯一动作：运行全量 `make lint test`，随后 scope 检查并整理交付报告。

## 2026-11-06 端到端上游夹具对齐

- 当前阶段：implementing
- 本段结论：全包测试发现 `cmd/aru` 的端到端假上游仍发旧 `windows` 字段，导致节点探活失败；夹具改成真实 1.0.2 输出后 `TestDesktopE2EArgvSession` 通过。
- 关键决策与已否决方案：不为旧夹具形状加兼容解析；生产契约和 producer fixture 一致使用 `data`。
- 下一步唯一动作：提交 Windows 安装产物并运行全量 `make lint test`。

## 2026-11-06 全量验证

- 当前阶段：completed
- 本段结论：Docker `golang:1.25` 下 `make lint test` 退出码 0，包含 gofmt、vet、三平台交叉编译和全量 race 测试；卡面 scope 检查通过，11 个变更文件均在授权范围。
- 关键决策与已否决方案：当前环境没有 Windows 交互会话，安装任务以静态契约测试验证，不声称完成 Windows 真机运行验证。
- 下一步唯一动作：完成报告合同检查并确认最终工作树干净。

## 2026-11-06 验收覆盖加固

- 当前阶段：completed
- 本段结论：将 `parseWindowIDs` 用例整理为表驱动，并补上真实 `aru` 子进程只经 `ARU_TOKEN` 连接网关、设备上线的端到端测试；两项定向测试通过。
- 关键决策与已否决方案：令牌环境变量覆盖不只验证纯函数，还通过实际节点认证链确认；窗口样本仍使用合成数据。
- 下一步唯一动作：重跑全量 `make lint test` 与 scope 检查，然后推送测试补强提交。

## 2026-11-06 最终复验与发布

- 当前阶段：completed
- 本段结论：补强提交后再次通过 `make lint test`、scope 检查，分支 `card/aru-R1-real-upstream` 已推送并核对远端 ref 与本地 HEAD 一致。
- 关键决策与已否决方案：未创建 PR；卡面授权 commit+push，本地全量验证已通过，PR 与 hosted gate 留给主脑后续验收。
- 下一步唯一动作：完成报告合同检查并确认干净工作树。

## 2026-11-06 对照实验撤回 zsh 启动层

- 当前阶段：implementing
- 本段结论：按新真机对照，移除 darwin 下 `/bin/zsh -c` 包装；三平台测试现在要求直接以真实路径启动二进制，macOS 断言在旧实现上按命令/参数差异转红，修复后通过。
- 关键决策与已否决方案：以本轮 `launchd` 对照结果覆盖上一轮推断；zsh wrapper 不仅无效，带 session 时未通过，不保留兼容分支。
- 下一步唯一动作：让 `ResolveBin` 对显式和自动发现的可执行路径返回 `EvalSymlinks` 解析后的真实路径。

## 2026-11-06 agent-desktop 真实路径

- 当前阶段：implementing
- 本段结论：`ResolveBin` 对显式配置路径和自动发现路径均返回 `filepath.EvalSymlinks` 结果；节点执行和 `aru node doctor` 共用该路径，新增两个软链断言测试通过。
- 关键决策与已否决方案：解析失败直接上抛，不继续使用软链别名；权限归属以实际二进制路径为准。
- 下一步唯一动作：让 darwin 实际 argv 不带 `--session`，并保留其他平台参数。

## 2026-11-06 macOS 不传 session

- 当前阶段：implementing
- 本段结论：darwin 的上游 argv 不再带 `--session`，Windows/Linux 原样保留；注释记录桌面设备独占及真机对照结论，三平台 argv 测试和 `BindSession` 防调用方伪造测试通过。
- 关键决策与已否决方案：只在上游参数层省略 session，节点侧 lease 绑定/调用方校验仍保留；不改协议与租约模型。
- 下一步唯一动作：仅在 `aru node doctor` 增加一次 `snapshot --window-id` 深度权限探测，保持周期 Health 不变。

## 2026-11-06 doctor 辅助功能深度探测

- 当前阶段：implementing
- 本段结论：`Doctor` 使用独立 `DoctorHealth`，在 list-windows 和 screenshot 通过后再对首个窗口运行 `snapshot --window-id`；snapshot 失败映射 `permission_missing`。周期 `Health` 仍只运行原来的两个命令。
- 关键决策与已否决方案：不把 snapshot 放入周期探活，避免每 5 秒增加设备负担；doctor 保持单次深度检查。
- 下一步唯一动作：处理真实 screenshot 响应的 `data.path` 并验证文件回传 E2E。

## 2026-11-06 Windows 安装脚本真机问题修订

- 当前阶段：implementing
- 本段结论：Windows 安装脚本改由 `cmd.exe /d /s /c` 重定向原生程序输出；新增必填上游 exe 参数并安装到 `bin/agent-desktop-win32-x64.exe`，注册后立即启动任务，`-AllowExec` 可选映射到节点参数。脚本契约测试通过。
- 关键决策与已否决方案：不再用 PowerShell 5.1 的 `*>>` 捕获原生 stderr；保留 DPAPI 当前用户密文以供任务后续登录重启。
- 下一步唯一动作：完成 `stage_finish` 对 `data.path` 的解析及端到端下载断言（等待范围 seq 1）。

## 2026-11-06 screenshot data.path 回传

- 当前阶段：implementing
- 本段结论：桌面 screenshot 声明现在提供 `path` 输出字段；节点完成阶段既处理顶层字段，也在真实 `data` 对象中查找/替换同名字段。节点测试验证实际上传字节，端到端 `aru call` 获得文件 ID 后用 `aru file get` 下载成功。
- 关键决策与已否决方案：节点只将 `data.path` 的既有 `path` 声明字段提升到文件通道，不改协议；保留现有顶层输出字段兼容。
- 下一步唯一动作：把 Windows WTS Active/Disconnected 交互判定抽成平台无关纯函数并表驱动验证。

## 2026-11-06 Windows 断开桌面会话

- 当前阶段：implementing
- 本段结论：新增平台无关 `isInteractiveWTSSession`，非 Session 0 的 WTS Active/Disconnected 都判交互，Session 0 与其他状态不判交互；Windows 实现调用该纯函数，表驱动覆盖全部状态通过。
- 关键决策与已否决方案：只改连接状态映射，不改变 WTS 查询错误的 fail-fast/不可用语义。
- 下一步唯一动作：运行 `make lint test -count=1` 等价的全量无缓存验证、scope 检查并准备单次 push。

## 2026-11-06 修复轮全量验证

- 当前阶段：completed
- 本段结论：`make lint` 退出码 0；Docker `golang:1.25` 下 `go test -race -count=1 ./...` 退出码 0。无测试缓存，全量 suite 通过。
- 关键决策与已否决方案：不跑普通带缓存的测试替代验收；保留任务卡要求的 `-count=1` 真实执行。
- 下一步唯一动作：运行最终 scope 检查并将本轮全部提交一次性推送到 delegate 分支。

## 2026-11-06 screenshot E2E 健康探测夹具修正

- 当前阶段：implementing
- 本段结论：全量测试后检查到 screenshot 假上游把周期 Health 的无输出路径截图误当成调用产物，生成了工作目录文件；夹具现在仅在存在输出路径参数时写截图，`TestDesktopE2EArgvSession` 重跑通过且不留文件。
- 关键决策与已否决方案：不在 Health 探测中伪造截图产物；区分 doctor/周期截图探测与 Agent 明确发起的 screenshot 调用。
- 下一步唯一动作：重新运行无测试缓存全量验证、scope 检查，再进行唯一一次 push。

## 2026-11-06 最终复验

- 当前阶段：completed
- 本段结论：`make lint` 与 Docker `go test -race -count=1 ./...` 均退出码 0；最终 scope 检查通过，18 个变更文件均在卡面范围或批准 seq 1 的扩展范围。
- 关键决策与已否决方案：Windows 已完成交叉编译和静态安装脚本契约验证；本次环境无 Windows 桌面会话，不声称完成 Windows 真机复测。
- 下一步唯一动作：按 Push-Budget=1 将本轮提交一次性推送到 `card/aru-R1-real-upstream`。
