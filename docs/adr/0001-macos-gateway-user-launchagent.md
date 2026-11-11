# 1. macOS 用户级网关：允许手册，前台即可跑通

- Status: Accepted
- Date: 2026-11-11
- Consulted: Codex `20261111-144226-codex-09e2bb`；Opus `20261111-150108-claude-opus-09e2bb`

## Context

设计表曾写 macOS 网关「能跑，不写部署手册」。开源读者因此以为必须先有一台常开 Linux，或把网关和桌面装在同一台 Mac 上。实际画像是：一台电脑不必装 aru；典型路径是 Mac 上的 Agent 去远控 Windows 或另一台 Mac。

网关停机顺延只在进程启动时执行（`recoverLeases`）。合盖挂起冻结进程，不走这条路径。

## Decision

- 允许把 macOS 用户级常驻（LaunchAgent）和前台短路径写成部署手册。本增量只写前台：`aru gateway init` / `aru gateway run` 即可跑通。不添加 `aru gateway install`，不自动 `launchctl`，不在本增量新增网关 LaunchAgent 模板。
- 短路径两机：网关在 Mac 上听 overlay 地址；远程节点禁止用 `127.0.0.1` 当网关地址；Windows 用现有 `install-node.ps1`；Agent 令牌留在 Mac。
- 合盖语义按现状代码写「丢租约」，不写「停机不计入 TTL」。
- 24 小时常开仍推荐 Linux systemd。
- 同机借本机桌面允许，但不作为推荐默认，必须写代价。

## Consequences

- README / 部署文档以两机短路径为典型入口；Linux systemd 仍是 24 小时推荐。
- 用户级 LaunchAgent 模板由后续卡补充；在此之前前台 `gateway run` 已足够跑通短路径。
