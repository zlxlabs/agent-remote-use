# 取证报告：候选版 `0.1.0-rc.27-pre.1` 真机只读盘点（2026-11-19）

关联：#266、#261、#284。设备在本目录一律用代号；代号与真实设备名的对应只在派发报告里给，不入库。

## 一句话结论

- **无 UPGRADE-BLOCKER**：唯一配置 WebBridge 的节点（macOS arm64 节点 1）`node-webbridge-loopback` 为 ok，profile 显式绑 `127.0.0.1`。
- #266（doctor 从服务定义找 node.json）：macOS 两台自定义 data-dir 节点上候选版已修好；**Windows 上候选版 doctor 在读计划任务 XML 时 fail fast（`encoding "UTF-16"` 无 CharsetReader），不能关 #266 的 Windows 部分**，需新开修复卡。
- #261/#284 相关的 WebBridge/ego 版本、实际监听与 WebBridge 动作参数形状已取得，见 `webbridge.md`、`ego.md`、`webbridge-recording.json`。
- 另发现：macOS 节点 2 的 `node-permissions` fail（只记录，未修）。

## 设备表

| 代号 | node.json 来源 | 各检查项 | node-webbridge-loopback | WebBridge 版本与监听 | ego 版本与监听 |
|---|---|---|---|---|---|
| macOS arm64 节点 1 | 服务定义（自定义 data-dir） | node-service ok、node-gateway ok、node-webbridge-loopback ok、node-permissions ok、node-sleep ok | ok（1 个 profile 只绑回环） | 守护进程 v2.0.32、扩展 2.0.22；回环 10088 | 0.6.3 build 17；无 TCP 监听 |
| macOS arm64 节点 2 | 服务定义（自定义 data-dir） | node-service ok、node-gateway ok、node-permissions **fail**、node-sleep ok | 无此项（无 WebBridge） | 无 WebBridge | 0.6.3 build 14；未取证监听（用户笔记本，不拉起 ego） |
| macOS arm64 节点 3 | 服务定义 = 默认目录（重合） | node-service ok、node-gateway ok、node-permissions ok、node-sleep ok | 无此项（无 WebBridge） | 无 WebBridge | 无 ego |
| Windows amd64 节点 1 | doctor 未能解析服务定义（UTF-16 XML）；显式 `--config` 才能跑 | 不带 `--config`：整体报错；带 `--config`：node-service ok、node-gateway ok | 无此项（无 WebBridge profile） | 无 WebBridge profile | 0.6.3 build 14；未取证监听（公司机器，取证时无 ego 进程） |
| Windows amd64 节点 2 | 同上 | 不带 `--config`：整体报错 | 未执行 | 无 WebBridge（未配置） | 无 ego |

详表与逐项原文见 `node-doctor.md`。

## 现场还原

- 每台设备一次租约内完成：上传候选二进制、运行、删除，然后归还。租约 TTL 15 分钟，最后一台归还后 `aru status` 全部资源均为 `available`，没有 `draining`/占用。
- 节点上传文件落在租约目录 `leases/<租约>/files/<文件>/`，归还租约后节点回收该目录；macOS 节点 3、节点 2 与两台 Windows 在归还前已手工删除该目录；macOS 节点 1 的首次手工删除因目标是目录而失败，归还后用新租约复查，目录已被节点回收。
- 取证时在 macOS 节点 1 的 `/tmp` 里创建过一个临时 strings 文件，已删除并复查不存在。
- 未改任何生产配置、未重启服务、未截图、未碰用户已打开的标签页（`find_tab` 只用缺参探测，没有传会匹配用户标签页的 URL）。

## 与卡面的偏差

1. 设备表里没有写真实设备名（卡面既要求设备名只写报告又要求入库脱敏，取前者：真实名只放派发报告）。
2. 加测了第 5 台在线节点（Windows amd64 节点 2，自用虚拟机），不在卡面预期的四台里。
3. ego 监听只在 macOS 节点 1 实测；节点 2 与 Windows 节点 1 为避免在用户机器上拉起浏览器窗口而未取证。
4. WebBridge `screenshot`、`save_as_pdf`、`upload`、`close_session` 未探测（会写文件或改页面状态，卡面禁止截图）。
5. WebBridge 动作形状是通过一次对公共示例页的 `navigate`（开一个本租约专属的新标签页，归还时关闭）加缺参探测取得的，卡面写的"一次只读调用"边界略超出：打开了一个新标签页。
