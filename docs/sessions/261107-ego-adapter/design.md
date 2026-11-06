# DESIGN-note：把 ego lite 接成 aru 的第二种浏览器适配器

## 目标

设备上的 `browser:<profile>` 可以由 WebBridge 或 ego lite 承载。Agent 用 `device_tools` 看到对应工具，用一次调用跑完多步浏览器脚本；超时、取消、归还后脚本一定停止。

## 非目标

- 不把 ego 的脚本翻译成统一动作。
- 不支持同一 profile 多个 Agent 并行；需要并行就配多个 profile。
- 不做跨设备排队（#45）。
- 不做 Linux。ego lite 不支持。
- 不把 ego 的二进制或模板放进仓库。

## 为什么不是分区 / 删除 / 约定

- **分区**：采用。每个 profile 一个 ego 实例，一个数据目录，一个 `--ego-server-name`。Node 进程不共享，回收只影响该租约。
- **删除**：不做同实例多 Space 的租约级隔离。Cookie 在同实例 Space 间共享，脚本共用一个 Node 进程，这层隔离证明不了。
- **约定**：不能只靠约定。脚本有本机执行能力，aru 管不住脚本内部，只能管实例进程。

## 方案要点与已否决方案

- **要点**：
  - 节点在 hello 上报每个资源对应的适配器名，网关按“设备 + 资源”找声明（#46）。
  - `browser:*` 可有多个声明，同一设备的同一资源只有一个适配器。
  - ego 只声明一个动作 `run_script`，能力等级 `exec`。令牌和节点都要允许。
  - 调用走 `ego-browser --ego-server-name=<name> nodejs`，脚本走标准输入，不进 argv。
  - 实例按租约启动：第一次调用时启动，归还时先发 `Browser.close`，再确认退出。超时、取消或优雅退出失败时杀进程树。
  - 超时和取消必须杀实例。只杀 CLI 不会停止脚本。
  - 模板目录由部署者放到节点数据目录，节点在 profile 目录缺失时复制。
- **已否决**：
  - 固定动作模式：退回一步一个动作，丢掉批量脚本的优势，也违背不自创统一动作。
  - 共用默认实例：杀 Node 会杀掉全部脚本，且 Space 不隔离 Cookie。
  - 用 `exec` 直接调用：`exec` 要求桌面租约，会锁住整台设备，也没有实例回收。
  - 只写 `welcome_page_shown`、`First Run` 或几个配置文件预置引导：实测仍被拦截。
  - 用 computer use 点引导：Windows 断开会话下快照超时，无人值守不可靠。

## 关键不变式

1. [实测] 只杀 `ego-browser` CLI 不会停止脚本（Mac、Windows）。卡 R22 用测试锁死超时和取消走实例终止。
2. [实测] 同一实例的脚本共用一个 Node 进程；不同实例的 Node 进程不同（Mac、Windows）。
3. [实测] 杀掉实例 a 后，a 的心跳停止，b 继续（Mac、Windows）。
4. [实测] 同实例不同 Space 共享 Cookie，所以账号隔离单位是实例。
5. [实测] 实例重启后不保留上一次的 Space（Mac）。
6. [实测] 杀进程可能丢失约 30 秒内写入的 Cookie；`Browser.close` 退出码为 0，刚写入的 Cookie 重启后仍在（Mac）。
7. [实测] 完整模板目录复制后可用，Mac 模板可直接用于 Windows；过小的种子被引导拦截。
8. [实测] 走标准输入时 `console.log` 输出在 stderr，适配器要同时返回 stdout 和 stderr（Mac）。
9. [实测] 脚本能调用 `child_process`，权限必须是 `exec`。
10. [实测] Windows 安装需要管理员权限，断开会话时 UAC 框不可见；从有管理员令牌的 SSH 启动安装可完成。

## 待验证前提

1. [推断] Windows 上 `Browser.close` 同样保留刚写入的 Cookie。入口：R22 合并后真机验收。
2. [推断] Windows 上标准输入传脚本可用，中文不乱码。入口：同上。
3. [推断] Windows Job Object 能覆盖 ego 的全部子进程。入口：同上，检查实例归还后进程数为 0。
4. [推断] 自动更新可能改变 Windows 的 `ego-browser.exe` 版本目录。入口：配置写明路径，探活报 `TOOL_UNAVAILABLE`。

## 验收路径

1. 入口：真实 `aru` CLI，经网关和节点，Mac 与 Windows 各一台。
2. 步骤：申请 `browser:<profile>`，`device_tools`，`run_script` 开页面和快照，上传文件，取回截图，超时一次，并行两个 profile，杀一个租约，归还。
3. 预期：调用成功；超时后心跳停止；另一租约不受影响；归还后无实例进程；令牌无 `exec` 时被拒。
