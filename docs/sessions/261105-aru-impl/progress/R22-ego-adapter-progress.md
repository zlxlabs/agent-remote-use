# R22 ego 适配器进度

## 2026-11-07 适配器执行内核

- 当前阶段：implementing
- 本段结论：`adapter/ego` 已实现 profile 配置、模板复制、随机令牌就绪探测、stdin 调用、按实例进程树超时/取消和归还清理；假 app/CLI 跨进程断言 argv、stdin、stderr 与孤儿回收。适配器测试通过，包含引导提示退出码 0、进程树回收失败上抛、不同 profile 互不影响。
- 关键决策与已否决方案：进程树沿用 `adapter/exec` 的 POSIX/Windows starter，通过 `ProcessTree` 供 ego 使用；POSIX 进程组核验忽略已退出但尚未被 PID 1 回收的 zombie，因为其无执行能力，存活进程仍会 fail closed。
- 下一步唯一动作：接入 gateway/node 声明、适配器注册、文件字段与审计 HMAC，并跑真实 `aru` 入口 E2E。
