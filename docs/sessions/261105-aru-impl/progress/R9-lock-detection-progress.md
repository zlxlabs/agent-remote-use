# R9 锁屏检测修复进度

## 2026-11-06 WTSINFOEX 解析自证

- 当前阶段：implementing
- 本段结论：增加平台无关的 WTSINFOEX 字节解析，校验 Level 与目标 SessionId 后才读取 state/flags；Windows 调用使用 `unsafe.Slice` 交由该解析器校验。`make lint test` 与 `-count=1` 全量 race 测试通过。
- 关键决策与已否决方案：保留 Level1 union 数据偏移 8；依据 `LARGE_INTEGER` 8 字节对齐和 Windows 10 真机读数，在运行时通过 Level、SessionId 与 232 字节表驱动样本自证，不再直接解引用字段偏移。
- 下一步唯一动作：提交并仅推送一次，随后回执主审 finding。
