# R33 cua 适配器进度

## 2026-11-07 开工

- 当前阶段：implementing
- 本段结论：worktree 干净、基线 `01d2a88`（与卡面 Base commit 一致）。已整读调研报告（接口事实按其 1.2/1.3/1.5/5.1 节）、设计文档 Constraints/适配器表/Success Criteria、骨架六处接缝。开始按声明→适配器→节点→e2e 顺序落码，每单元独立提交。
- 关键决策与已否决方案：卡面「非目标」禁止改 `docs/designs/`，但目标第 10 条与 Scope-Globs 都明确要求改该文件两处——按 Scope-Globs（唯一修改授权）与目标段执行，矛盾记入报告。click 不放行 `from_zoom`/`capture_id`/`x,y`（依赖未开放的 zoom 与坐标点击），是对卡面白名单的收窄而非放宽。`timeout_ms` 不放行（报告 2.2「首期不要照搬暴露整个上限」），上游默认 1000ms。
- 下一步唯一动作：提交声明包，写 adapter/cua 配置与核心实现。
