# DESIGN-note：Mac 首次签名与权限引导修复（#144 增量 A/B）

> 输入：#144 评论 7030568340 / 7030649458 的脱敏现场事实 + 仓内 `packaging/macos/aru-signing.zsh`、
> `node/permission_guide.go` 现状。只定义设计边界，不实现。两个增量可独立交付：
> A（签名脚本 + 回归，本设计文件随 A 进 git）；B（权限引导、消费者与回归）。

## 目标

Mac 首次安装（空 `~/.aru-signing` 起）经 `setup` → `install` → LaunchAgent 启动后：签名身份可用、
探针通过，成功/失败都恢复钥匙串搜索列表；权限引导对未授权项逐页推进，每页等授权证实后再开
下一页，不再两页连开互相覆盖。用户仍手动完成 OS 同意（信任弹窗、录屏/辅助功能开关、首张实际
截图的系统额外确认），真实失败可见。

## 非目标

- 不放宽 macOS 信任：`add-trusted-cert -r trustRoot` 仍限 Aqua 会话；不覆盖旧安装（install 探针
  失败保留已装二进制，既有回归锁定）。
- 不做一键全卸载、不自动授系统权限、不绕过或屏蔽任何提示、不引入通用重试。
- 不关闭 #144；机理未分型的观察缺陷另列 #144 未证事项。
- CI 假上游与正式验收分离：正式验收用一次性 Aqua 环境 + 正常安装入口，不用现有生产节点。

## 增量 A：签名钥匙串「临时只在工作期可见」（aru-signing.zsh + 回归）

现场：[实测] 空签名目录新建钥匙串后，`setup` 的 codesign 探针报 `The specified item could not be
found in the keychain`；[实测] 同一钥匙串 `find-identity -v` 显式枚举出 1 个身份但不在用户搜索列表；
[实测] 临时加入后重跑成功并恢复原列表。以上现场相关性不是因果证明，真实 Aqua 对照仍待主脑隔离复验。
代码侧：`cmd_install` 已有工作期（capture → 临时加入 → 探针/签名 → trap 恢复）；`cmd_setup` 新建分支
过去没有加入搜索列表，已有配置也未统一进入该工作期。

修法：setup 两条路径（新建、复用已有 cert/keychain/passfile）统一进入与 install 相同的工作期：
capture 原列表 → `security list-keychains -d user -s` 临时加入 → unlock → 探针（`codesign --force
--sign <hash> --keychain …` + `--verify`，保持真实 Mach-O 验证）→ 成败均恢复原列表并 lock；install
对真实二进制的签名形状不动。探针失败统一给出高信号、可行动且非破坏性提示；不按未经录制的 stderr
文案分类，也不声称已确认钥匙串搜索列表是唯一根因。保留已有身份和信任，不建议删除或替换可用身份。

已否决：把签名钥匙串永久加入用户搜索列表（污染用户环境）；[推断]「列表缺位是探针失败唯一原因」
当定论写死——两次现场初始状态不同，单因素归因未证，须独立对照实验证实后再按已证因果收窄文案。

## 增量 B：权限引导逐项推进（permission_guide + 消费者 + 回归）

现场：[实测] 引导对未授权项循环连开两个设置页，后页覆盖前页；[实测] 重签名后的新 aru 未自动
出现在录屏列表；[实测] `permissions` 非零 rc=1 曾记刷新失败，手工授权后重启进程才读到 granted，
机理未分型且两调用入口共用日志。

修法：① 握手后一次性请求去重保持现状（`RequestedFor` 按授权对象 + 节点文件指纹）；② 引导改为
只开当前第一个未 granted 项，由 2s 观察循环证实该项 granted 后才推进下一项；已授跳过；观察轮询
只读状态、不再 open，不反复抢焦点；③ `grant_target` 保持 `EvalSymlinks` 真实路径，用户按真实 aru
路径在设置页手动拨开关；④ `permissions` rc=1 保持未分类错误 fail-fast 上抛。消费者（join 等待、
doctor、desktopPermissionGate）只读 permissions.json，形状与 granted 判定语义不变。「重启后才
granted」与「新 aru 不自动出现列表」列入 #144 未证事项：先取同一 LaunchAgent、同一二进制、同一
进程的新旧状态与精简真实上游样本再分型；逐页修复不以此为前提，可先交付。B 不属于本次实现范围。

开页只在握手后显式触发，并且只能在明确授权推进点打开当前待授权页；普通状态查询只读，绝不因查询
重复打开页面。未分类错误保持 fail-fast，不加通用重试。

已否决：连开全部待授权页让用户自己翻（实测互相覆盖）；引导循环内重复 open（抢焦点）；对 rc=1
做通用重试（掩盖未分型原因，违反至多一次）。

## 关键不变式

1. [实测] `find-identity -v <显式钥匙串>` 与 codesign 对同一钥匙串的判定不一致是缺陷现场形状；
   修复后探针必须在工作期（列表含签名钥匙串）内执行——A 回归以状态式 security/codesign stub
   记录生产脚本的真实子进程 argv、签名工作期列表和恢复后的列表。stub 只锁实现契约，不证明 macOS 因果。
2. [实测] install 探针失败保留已装二进制（`TestInstallProbeFailurePreservesInstalledBinaries`）；
   A 改 setup 不得破坏该形状，setup 探针失败也不得改写已装二进制。
3. [实测] 判定只认 `permissions` stdout `data.<item>.state == "granted"`，fail closed；B 不改判定
   语义，只改引导推进顺序。
4. [实测] 请求去重按授权对象 + 节点文件指纹；B 保持一次性请求语义。

## 待验证前提

- [推断] 探针失败 ← 签名钥匙串不在用户搜索列表：对照实验固定身份、信任命令（Aqua 下
  `add-trusted-cert`）与解锁命令，唯一变量为有无临时加入；两种初始状态各跑一轮，记录探针成败
  与恢复后的列表快照。stub 不作此因果结论。
- [推断] 重签名后 TCC 授权随真实路径 + 签名身份变化而失效：待 A 交付后在受控环境复测
  （同一 LaunchAgent、同一二进制、同一进程的前后状态）。
- [推断] 「手工授权后须重启进程才读 granted」属上游/系统行为，未分型：不写入验收判据，
  列为 #144 未证事项。

## 验收路径

- **A 回归（CI，真实 zsh 生产入口 + 状态式 security/codesign stub）**：setup 新建身份与复用身份两支均执行
  真实 `zsh aru-signing.zsh setup`。security stub 记录每次实际 argv 与用户域 `list-keychains` 状态；
  codesign stub 要求 `--keychain` 所指钥匙串位于当前列表，否则本次签名探针失败，并校验实际探针
  `--force --sign <hash> --keychain <signing.keychain-db> <probe>` 及 `--verify` argv。断言变更列表只
  有一次、临时列表为签名钥匙串加原列表，恢复 argv 严格区分查询与只有一个 restore 条目的 `-s`，
  且原列表内容与顺序准确恢复；探针真实失败须非零、给出非破坏性提示、恢复列表并保留已装二进制。
  另断言恢复本身失败不能报告成功。夹具是生产子进程契约，不声称模拟 macOS 因果。
- **B 回归（表驱动 + 注入点）**：注入假 `run`/`open`，状态序列 denied/denied → accessibility
  granted → 两者 granted；断言 `open` argv 序列恰为 `Privacy_Accessibility` 一次 →
  `Privacy_ScreenCapture` 一次 → 终止不再 open，`permissions --request` 恰发一次；permissions.json 的
  `items`/`requested_for`/`ready` 转移同步断言。改回循环连开或丢掉 granted 证实即红。
- **上线验收（一次性 Aqua 环境，正常安装入口）**：空签名目录起跑 `setup`/`install`，探针通过且前后
  `list-keychains -d user` 快照一致；`aru join` 走完两个授权页，每页授权证实后才见下一页；LaunchAgent
  下真实截图成功且 permissions.json ready。只输出状态与数量，不回显设备屏幕内容。
