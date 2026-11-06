# R22 ego 适配器进度

## 2026-11-07 适配器执行内核

- 当前阶段：implementing
- 本段结论：`adapter/ego` 已实现 profile 配置、模板复制、随机令牌就绪探测、stdin 调用、按实例进程树超时/取消和归还清理；假 app/CLI 跨进程断言 argv、stdin、stderr 与孤儿回收。适配器测试通过，包含引导提示退出码 0、进程树回收失败上抛、不同 profile 互不影响。
- 关键决策与已否决方案：进程树沿用 `adapter/exec` 的 POSIX/Windows starter，通过 `ProcessTree` 供 ego 使用；POSIX 进程组核验忽略已退出但尚未被 PID 1 回收的 zombie，因为其无执行能力，存活进程仍会 fail closed。
- 下一步唯一动作：接入 gateway/node 声明、适配器注册、文件字段与审计 HMAC，并跑真实 `aru` 入口 E2E。

## 2026-11-07 网关节点接入与真实入口

- 当前阶段：implementing
- 本段结论：gateway 声明和 script HMAC 审计、节点按 exec 能力注册 ego、按适配器绑定 WebBridge session、文件路径注入和资源丢失上报均已接通。真实 `aru` E2E 覆盖 `device tools`、无 exec 拒绝、上传/执行/输出取回、超时杀实例、下次重启和归还；node 与 gateway 相关测试通过。
- 关键决策与已否决方案：session binder 改按运行时声明的适配器名选择，避免 `browser:*` 对 ego 注入 `session`；ego 与 WebBridge 同名在启动时拒绝，即使节点尚未启用 exec。
- 下一步唯一动作：运行 `make lint test`、范围检查并处理验证结果。

## 2026-11-07 返工：回收与跨边界缺陷

- 当前阶段：implementing
- 本段结论：恢复 HEAD 的 ego/node/gateway/aru 端到端测试后，完成关闭错误不等待、Browser.close 失败按进程树结果判定、WaitDelay、Health 启动前探测、声明驱动审计 HMAC、隐藏 Agent output schema 六项修复。新增隔离、stdout 后代、Health 与声明字段测试；`make lint test` 和 race `-count=1` 全绿。
- 关键决策与已否决方案：仅当 ProcessTree.Close 成功才等待 adapter instance.done；失败立刻上抛供隔离，测试用进程树接口注入 Close 错误。ego HMAC 字段加入 ActionDecl，由 gateway 查实际资源/动作声明；exec secrets 仍按原路径打码。
- 下一步唯一动作：提交本轮已验证修复，做“只杀 CLI”最小红验并恢复该一行后重跑验证，再 push。

## 2026-11-07 续派缺陷收尾

- 当前阶段：implementing
- 本段结论：恢复 HEAD 的 15 个 ego 测试后，关闭错误不再等待实例完成、CLI 失败按进程树结果判定、三个 CLI 路径设置 WaitDelay、启动前 Health、声明驱动 HMAC 和 node-owned output schema 均已实现。`make lint test` 与 `go test -race -count=1 ./...` 通过，CLI-only timeout 红验已按断言失败并恢复单行注入。
- 关键决策与已否决方案：用 `processTree` 接口仅作可控 Close 故障注入；审计 HMAC 元数据放入 `ActionDecl`，exec `secrets` 保持原语义；增加 WaitDelay 后代管道关闭上限 250ms。
- 下一步唯一动作：push 当前分支并核对远端 ref，再写最终报告并运行报告契约检查。

## 2026-11-07 续派最终验证与推送

- 当前阶段：completed
- 本段结论：恢复 HEAD 的 ego 测试后新增缺陷测试，修复七项要求并完成“只杀 CLI”最小红验；随后 `make lint test` 与 `go test -race -count=1 ./...` 均通过。分支已推送，远端核对输出为 `9aa91bc26ee5d6307ff9f232958ebad602be3813\trefs/heads/card/agent-remote-use-20261107-03`，测试结束未发现 fake app/sleep 残留。
- 关键决策与已否决方案：Close 错误时立即上抛不等待 adapter `done`；Browser.close CLI 失败本身不隔离，只有进程树无法确认才失败；WaitDelay 固定为 250ms，覆盖 run_script、就绪、归还 CLI。
- 下一步唯一动作：主脑验收并安排 Mac/Windows 真机复验。

## 2026-11-07 非属主只读挂载验证

- 当前阶段：completed
- 本段结论：删除所有针对仓库内假 app/CLI 的 `os.Chmod`；假进程仍直接使用 git `100755` 文件，所有日志、心跳、配置和进程记录落入临时目录。用户给定的 `--user 12345:12345` 加只读挂载命令退出码 0，完整 race `-count=1` 也通过。
- 关键决策与已否决方案：不尝试在测试中变更 testdata 权限；只依赖仓库已跟踪的可执行位，消费端所有写入均隔离在 `t.TempDir()`。
- 下一步唯一动作：提交测试兼容改动并推送，核对远端 tip 与干净工作树。
