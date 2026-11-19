# 候选版 `aru doctor`（节点角色，不带 `--config`）

候选版本 `0.1.0-rc.27-pre.1`，经 `aru exec` 在各节点内运行，命令为 `aru doctor`，另在 Windows 上补跑一次 `--config` 显式路径作诊断对照。设备用代号，对应关系见派发报告。

## 节点 node.json 的来源判定

doctor 输出不打印所找到的 node.json 路径，来源由以下事实推断：服务定义里写的 `--config` 路径（只读读取服务定义得到）与默认数据目录（macOS 为 `~/Library/Application Support/aru/node/`）是否一致；且 `node-gateway` 项 ok 表示 doctor 读到了带网关地址与 pin 的有效 node.json。

| 代号 | 服务定义里的 `--config` | 与默认目录 | doctor 找到 node.json |
|---|---|---|---|
| macOS arm64 节点 1 | `aru/data/node.json`（自定义 data-dir） | 不同 | 服务定义（node-gateway ok；默认目录无此文件） |
| macOS arm64 节点 2 | `aru/data/node.json`（自定义 data-dir） | 不同 | 服务定义（同上） |
| macOS arm64 节点 3 | `aru/node/node.json` | 相同 | 服务定义与默认目录重合，无法区分 |
| Windows amd64 节点 1 | 计划任务参数 `--config <用户目录>\aru\data\node.json` | 不同 | **未找到，doctor 整体报错退出 1**（见下） |
| Windows amd64 节点 2 | 同上（自定义 data-dir） | 不同 | **同上** |

结论：#266 在 macOS 自定义 data-dir 节点（节点 1、2）上由候选版修好，doctor 不带 `--config` 即读到服务定义里的路径。**Windows 上候选版仍然失败**。

## Windows 失败（新发现，与 #266 同一入口）

两台 Windows 节点不带 `--config` 的输出相同，退出码 1：

```
node service definition scheduled task aru-node: task xml is not valid: xml: encoding "UTF-16" declared but Decoder.CharsetReader is nil
```

原因是计划任务导出的 XML 声明 `encoding="UTF-16"`，Go 标准库 `encoding/xml` 在没有设置 `Decoder.CharsetReader` 时拒绝解码。结果是 Windows 节点的整条 doctor 在读服务定义这一步 fail fast，任何检查项都没有跑。显式 `--config` 指向 node.json 时 doctor 能正常跑（节点 1 对照：`node-service` ok、`node-gateway` ok，另无其他项）。

## 各检查项 pass/fail（`aru doctor` 文本输出）

| 代号 | node-service | node-gateway | node-webbridge-loopback | node-permissions | node-sleep | 退出码 |
|---|---|---|---|---|---|---|
| macOS arm64 节点 1 | ok | ok | ok（"1 个 profile 只绑回环"） | ok（accessibility=granted、screen_recording=granted） | ok | 0 |
| macOS arm64 节点 2 | ok | ok | 无此项（无 WebBridge profile） | **fail**（"桌面授权检测失败：permissions exited with rc=1"，建议 `aru node request-permissions`） | ok | 1 |
| macOS arm64 节点 3 | ok | ok | 无此项（无 WebBridge profile） | ok（accessibility=granted、screen_recording=granted） | ok | 0 |
| Windows amd64 节点 1 | 未执行（整体报错） | 未执行 | 未执行 | 未执行 | 未执行 | 1 |
| Windows amd64 节点 2 | 未执行（整体报错） | 未执行 | 未执行 | 未执行 | 未执行 | 1 |

Windows 节点 1 加 `--config` 显式路径的对照：`node-service` ok、`node-gateway` ok，无 permissions/sleep 项，无 webbridge 项（该节点未配置 WebBridge）。

macOS 节点 2 的 `node-permissions` fail：候选版调用该节点 agent-desktop 的权限探测返回 rc=1，原因未查明。只记录，未做任何修复，也未在该节点复现生产版 doctor 的同一项。

## 升级阻塞判定

`node-webbridge-loopback` 在唯一配置了 WebBridge 的节点（macOS arm64 节点 1）上为 ok，其 profile `--addr 127.0.0.1:{port}` 显式回环。其余节点没有 WebBridge profile，该项不出现。**无 UPGRADE-BLOCKER。**

## 版本

各节点当前运行的节点程序版本均为 `0.1.0-rc.26`（`aru-node version` / `aru version` 实测），候选版 `0.1.0-rc.27-pre.1` 只作为一次性 exec 进程运行，未替换。
