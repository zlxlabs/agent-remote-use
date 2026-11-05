# 多 Agent 跨平台终端控制中间件与开源项目深度研究报告

## 执行摘要

本报告研究的问题可以概括为：**如何让多个 AI Agent 从统一控制端安全地调度、观察和操作 Windows、macOS、Linux、Android、iOS 等异构终端，同时具备设备池、并发会话、身份认证、权限隔离、审计与故障恢复能力。**

结论是：目前没有一个成熟开源项目能够同时把“全平台设备控制、GUI 自动化、移动真机、设备池调度、多 Agent RBAC/租户隔离、强审计”全部做好。现有生态天然分成三层：**设备控制层**（Appium、ADB、libimobiledevice、SSH、RDP/VNC、scrcpy、Frida）、**调度/自动化层**（Selenium Grid、DeviceFarmer/STF、Ansible、Salt、Robot Framework、Pabot）以及**访问控制和远程会话层**（Apache Guacamole、MeshCentral、OIDC/PKI、审计系统）。Selenium Grid 能很好地做浏览器实例调度，但默认安全模型并不适合作为直接暴露给 Agent 的多租户控制平面；官方明确说明 Grid 默认没有认证，应部署在受保护网络之后。citeturn182110search7turn182110search35

对于新建系统，最稳妥的设计不是让 Agent 直接调用 ADB、SSH、Appium 或 RDP，而是构建一个**独立 Device Control Plane**：所有 Agent 先通过 OIDC/OAuth2 身份认证，再由策略引擎执行 RBAC/ABAC，设备调度器发放短期 Lease；控制平面再通过 mTLS/gRPC 调用部署在设备附近的 Device Gateway。每台“有状态、可写设备”默认只允许一个写 Lease，多个 Agent 可以同时获得只读观察权限。这样可以从根本上避免两个 Agent 同时点击同一台手机或桌面造成的非确定性。

如果优先追求低研发成本，本报告推荐的开源组合是：

**Appium + Selenium Grid + DeviceFarmer/STF + MeshCentral/Guacamole + OpenSSH/Ansible + Robot Framework/Pabot + 自建授权与 Lease 服务。**

其中 Appium 提供 W3C WebDriver 风格的跨平台 UI 自动化接口，并且支持单 Appium Server 内多个并行 Driver Session；截至 2026 年仍持续发布版本。citeturn586227search22turn934712search11 DeviceFarmer/STF 更适合 Android 真机池，内置 OAuth2、LDAP 和设备分组/预约机制。citeturn182110search4turn182110search5 MeshCentral 则适合 Windows/Linux/macOS 机器的远程桌面、终端和文件操作，并支持多用户、设备组和细粒度权限。citeturn586227search47turn182110search31

如果希望最终形成面向 AI Agent 的基础设施平台，建议采用“**轻量自建控制平面 + 现有项目做设备适配器**”的方式，而不是深度修改某一个现成项目。协议上推荐：控制 API 使用 REST 或 gRPC，控制平面与 Device Gateway 使用 mTLS/gRPC；设备事件使用 MQTT 或 NATS 类消息总线；高帧率桌面/视频使用 WebRTC；审计日志进入不可变对象存储。MQTT 5 本身定义了认证、授权以及增强认证机制，并允许服务端按照 Topic 限制发布与订阅，非常适合作为设备状态事件总线，而不是直接作为 GUI 控制协议。citeturn465303search10

在实施层面，以约 **20–50 台物理设备、2–5 个并行 Agent** 为参考规模，一个较现实的计划是：PoC 约 2–4 周，MVP 约 6–10 周，生产化再需 12–20 周。开源软件许可费用可以接近零，但 iOS Mac 节点、物理手机、存储和 TURN/中继带宽通常成为主要基础设施成本；如果改用 HeadSpin、AWS Device Farm 等商业服务，则硬件运维压力下降，但形成持续的订阅或按使用量成本。AWS Device Farm 提供 Android/iOS 物理设备以及远程 Appium Endpoint，但它属于云服务而非开源软件。citeturn251628search2turn251628search3

**本报告假设：预算——未指定；具体设备型号与数量——未指定；安全合规标准——未指定。**

## 问题背景与评估框架

多 Agent 控制终端与传统测试自动化最大的区别，在于“操作者”不再是一个确定的 CI Job，而可能是一组独立决策、并行执行并且具备不同权限的 Agent。因此核心问题并不是“能不能点击屏幕”，而是**谁能控制哪台设备、什么时候能控制、能做什么、发生冲突时谁获得控制权，以及所有动作能否追溯**。

典型场景主要包括以下几类：

- **跨平台验证**：同一个 Agent 工作流需要在 Chrome/Firefox、Windows/macOS/Linux 桌面应用以及 Android/iOS App 上执行相同业务场景。Selenium Grid 可以将 WebDriver 请求路由到远程浏览器节点，而 Appium 通过 Driver 模型覆盖 Android、iOS、Windows、macOS 等平台。citeturn182110search17turn182110search13
- **远程自动化测试**：CI 或 AI Agent 不在设备所在网络，通过 Grid、Appium Server、ADB Gateway、SSH 或远程桌面访问物理设备。Android ADB Server 默认监听本机 TCP 5037，Android 11 以上支持经过配对的无线调试；ADB Wi-Fi 使用 TLS。citeturn586227search8turn586227search26
- **多 Agent 协同**：一个 Agent 负责安装应用，一个负责操作 UI，一个负责抓日志或性能数据。这种场景允许多个“观察型 Agent”共存，但通常不能让多个 Agent 同时写入同一 GUI。
- **设备池管理**：设备需要被发现、打标签、预约、锁定、释放、恢复出厂状态或重新初始化。DeviceFarmer/STF 已经提供 REST API 和设备 reservation/release，并在其 group engine 中实现用户、设备和时间窗口之间的预约关系。citeturn182110search4turn182110search5
- **人工接管**：Agent 失败后需要人工直接进入 RDP/VNC/SSH/手机远程画面。Guacamole 和 MeshCentral 都非常适合这一层；Guacamole 支持浏览器访问 RDP、VNC 和 SSH，并且可以记录会话。citeturn586227search13turn251628search10

一个实际系统应该把“**设备适配能力**”和“**Agent 权限管理**”分开。设备适配层可以变化很快，而授权、审计和租户隔离应该保持稳定。

## 开源项目与中间件全景比较

下表中，“多 Agent”主要指是否能够支持多个客户端/任务并行使用整个设备池；它并不等价于允许多个 Agent 同时写同一台设备。

| 项目/技术 | 平台与协议 | 多 Agent / 并发 | 授权与隔离 | 活跃度与典型架构 | 优势 / 局限 / 适用场景 |
|---|---|---|---|---|---|
| **Selenium Grid** | Windows/macOS/Linux 浏览器；W3C WebDriver/HTTP | 强：可跨 Node 分配大量浏览器 Session | Grid 支持 Basic Auth 和 Node registration secret，但官方指出默认 Grid 无认证，应放在安全网络之后 | 高；Router → Session Queue → Distributor → Node 的分布式架构，Docker Selenium 持续发布。citeturn586227search10turn182110search1turn934712search10 | 浏览器并行调度成熟；不适合直接承担终端 RBAC 和移动设备管理。 |
| **Appium** | Android、iOS、Windows、macOS、浏览器、TV 等；W3C WebDriver/HTTP | 强：支持多个 Server 进程及单 Server 多 Driver Session。citeturn586227search22 | 有 insecure-feature 安全开关，但不是完整多租户 IAM；建议前置 API Gateway | 很高；Server + 独立 Driver/Plugin，2026 年仍频繁发布。citeturn934712search11turn182110search15 | 最适合作为统一 UI 自动化适配层；设备池和租户授权需要外置。 |
| **ADB / ADB over TCP** | Android；USB、TCP、TLS wireless debugging | 一台 host 可挂多 Android；同设备并发写不安全 | USB debugging pairing、设备端授权；不是用户级 RBAC | Android 官方基础设施 | 最低层能力强，支持安装、Shell、日志、端口转发；不应该直接暴露给 Agent。citeturn586227search8turn586227search26 |
| **DeviceFarmer / OpenSTF** | Android 真机；ADB、WebSocket/浏览器控制、REST | 强：设备池、预约、分组 | OAuth2、LDAP、Token；groups-engine 支持用户/设备/时间分组。citeturn182110search4turn182110search5 | 中等；项目生态仍有更新，但属于较老架构。citeturn934712search73 | 自建设备农场非常实用；主要聚焦 Android，生产多租户安全要额外加固。 |
| **scrcpy** | Android；ADB USB/TCP + 视频流 | 可一机多设备，但无设备池调度 | 继承 ADB 授权 | 很高；官方仓库持续维护。citeturn586227search0 | 延迟低、无需 root、无需设备端常驻 App；适合人工接管/视频镜像，不是控制平面。 |
| **libimobiledevice** | iPhone/iPad；USBMux、lockdown 等 Apple 私有协议实现 | 可管理多设备，需上层调度 | 基于设备 Pairing Records；无用户 RBAC | 活跃；2026 年仍有 PR/更新。citeturn934712search14turn934712search58 | iOS 设备信息、安装、日志等底层能力强；UI 自动化仍通常交给 XCTest/Appium。 |
| **Appium XCUITest / WebDriverAgent** | iOS/iPadOS/tvOS；WebDriver → WDA/XCTest | 支持多个设备，但每设备需要独立 WDA/端口资源 | Apple device trust、Developer Mode、Provisioning Profile、代码签名 | 活跃 | iOS UI 自动化事实上的主流开源路径；真实设备准备复杂。citeturn395210search0turn395210search2 |
| **WinAppDriver** | Windows UI Automation；WebDriver | 可多 Session，但生命周期较老 | 主要依赖 Windows 主机安全 | **不再积极开发**；微软当前推荐 Appium Windows Driver Plugin。citeturn465303search7 | 遗留项目仍可用；新系统不应把 WinAppDriver 本体作为核心依赖。 |
| **Appium Windows Driver** | Windows 桌面；WebDriver + Windows UI Automation | 可与 Appium Session 调度结合 | 继承 Appium + Windows ACL | 活跃，2026 年仍有发布。citeturn934712search59 | Windows UI 自动化的新优选。 |
| **OpenSSH** | Linux/macOS/Windows；SSH/SFTP/SCP | 强：天然多客户端 | Public key、SSH CA Certificate、PAM、系统审计；SSH Certificate 可记录 key-id。citeturn251628search47turn251628search48 | 极成熟 | CLI/文件/远程命令控制首选；GUI 需其他协议。 |
| **Ansible** | Linux/macOS/Unix/Windows；SSH、WinRM、PSRP | 强：批量并发 | SSH Key、Kerberos、WinRM Credential、Become | 很高 | 非交互配置管理非常成熟；不是实时 GUI 控制工具。Windows 官方支持 PSRP/WinRM 和 SSH。citeturn465303search0 |
| **SaltStack / Salt SSH** | Linux/Unix/Windows；Salt Master/Minion、SSH | 强 | eAuth 可把用户限制到特定 Minion 和特定函数，可接 PAM/LDAP。citeturn465303search5 | 成熟 | 大规模命令编排与权限粒度优于裸 SSH；Salt SSH 比 Master/Minion 模式慢。citeturn465303search4 |
| **Apache Guacamole** | Windows/Linux/macOS 主机；RDP/VNC/SSH，经浏览器 HTML5 | 强：多用户多连接 | 数据库权限、LDAP、OIDC、SAML、TOTP；可按用户/组授权 Connection。citeturn182110search49turn182110search56 | 很成熟 | 非常适合人类/Agent 的“远程会话网关”；支持录屏和连接历史。citeturn251628search10 |
| **MeshCentral** | Windows/Linux/macOS 及部分 Android；MeshAgent、WebSocket、RDP/VNC/SSH 等 | 强 | 多用户、多租户、设备组权限、MFA、SSO；插件支持 Global/Mesh/Node 三级权限。citeturn586227search96turn182110search31 | 高，2026 年仍持续提交。citeturn934712search24 | 本报告中最接近“通用设备控制+多用户授权”的现成开源项目；移动 UI 自动化仍需 Appium/STF。 |
| **VNC / RDP** | Windows/macOS/Linux GUI；RFB/RDP | 一个桌面可多客户端，但交互并发通常有冲突 | 依赖协议、系统账号或网关 | 极成熟 | 通用 GUI 远控；API 语义低，Agent 必须依赖视觉/鼠标坐标。建议经 Guacamole/MeshCentral 暴露。 |
| **Robot Framework** | 通过库覆盖 Web、Appium、SSH、API 等 | Robot 本体串行，Pabot 支持 suite 级并行。citeturn251628search1 | 权限依赖底层库/控制平面 | 很高 | 非常适合把不同终端能力抽象成统一 Keyword；并非设备管理器。citeturn586227search19 |
| **SikuliX** | Windows/macOS/Linux GUI；图像匹配、鼠标键盘 | 可自行启动多个 Runner，但资源隔离弱 | 无原生 RBAC | 原上游在 2026 年归档，代码迁移至新社区维护。citeturn934712search72 | 对无法通过 Accessibility/UI Automation 定位的老应用很有价值；分辨率、主题变化容易导致脆弱。 |
| **Frida** | Android/iOS/Linux/Windows/macOS；进程注入，frida-server TCP | 多目标/多客户端能力强 | frida-server 本身不应公网暴露，应由网关隔离 | 很活跃，2026-11 仍有发布。citeturn934712search0 | 动态 instrumentation、故障诊断、安全测试非常强；权限极高，不适合作为普通 Agent 的默认能力。 |
| **OpenRPA / OpenFlow** | 主要是 Windows/Desktop RPA + 工作流 | 支持多个 robot、remote robot 调用 | OpenFlow 有 role、多租户配置，可限制不同角色可见范围。citeturn465303search9turn251628search24 | 中等 | 企业 RPA 工作流价值高；跨移动设备能力弱于 Appium。 |
| **MQTT** | 任意平台；TCP/TLS Pub/Sub | 非常强 | Broker 可做 TLS、用户名、OAuth、Topic ACL；MQTT 5 明确支持增强认证。citeturn465303search10 | 标准成熟 | 最适合作为设备事件和命令队列，而不是高频鼠标/视频数据平面。 |
| **gRPC** | 任意平台；HTTP/2 + Protobuf | 强，多路复用 | TLS/mTLS、Call Credentials、OAuth Token Metadata。citeturn465303search11 | 很高 | 自建中间件的内部 RPC 首选之一；浏览器直接接入不如 REST/WebSocket 方便。 |
| **WebRTC** | 浏览器/桌面/移动端；ICE/STUN/TURN + DTLS/SRTP/SCTP | 强 | DTLS 加密；认证通常由独立信令层提供 | 标准成熟 | 低延迟视频/屏幕和数据通道优秀，尤其适合 NAT 环境；控制面仍需自己实现。WebRTC Data Channel 基于 SCTP over DTLS over ICE。citeturn251628search29turn251628search45 |
| **AWS Device Farm** | Android/iOS/Fire OS 真机；Appium/Web UI/API | 强 | AWS IAM | 商业托管服务 | 可免去物理设备基础设施；支持远程 Appium endpoint。citeturn251628search3 |
| **Firebase Test Lab / Developer Device Platform** | Android/iOS 物理与虚拟设备 | 强 | Google Cloud IAM | 商业云服务；2026 文档显示部分 Firebase Test 命令正在向 Developer Device Platform 迁移。citeturn251628search17turn251628search36 | CI 测试非常方便，但不适合作为完全自主可控的长期终端控制平台。 |
| **HeadSpin** | Android/iOS、OTT 等真机；Appium/Selenium | 强 | 企业级账户/项目权限 | 商业产品，不是开源项目 | 全球物理设备和性能数据能力强，支持 Appium/Selenium 等大量框架。citeturn251628search20turn251628search43 |

从这张表可以看到，没有单独一项可以承担“AI Agent Device OS”的全部职责。最有价值的做法是把这些项目视为不同类型的 **Device Driver**。

一个特别值得纳入候选的项目是 **MeshCentral**。它不是传统测试框架，但在“多用户 + 多设备 + 细粒度权限 + GUI/Terminal/File”这个问题上，比 Selenium/Appium 更接近控制平面的产品形态。MeshCentral 支持用户与 Device Group 建立授权关系，其插件权限模型还能细化到 Global、Mesh 和 Node 三个层次。citeturn182110search23turn182110search31

另一个值得作为入口层使用的是 **Apache Guacamole**。Guacamole 能把 RDP/VNC/SSH 统一转化为浏览器访问，而且认证扩展可以接 LDAP、OpenID Connect、SAML 等身份源，并提供连接权限模型。citeturn586227search32turn182110search50 Guacamole 的录屏功能也特别适合作为 Agent 操作审计和故障回放。citeturn251628search10

## 多 Agent 授权、隔离与并发控制

### 集中式授权优于让各设备自行授权

对于 AI Agent 场景，建议把授权集中在 Control Plane：

```mermaid
flowchart LR
    A1[Agent A]
    A2[Agent B]
    A3[Human Operator]

    IAM[OIDC / OAuth2 IdP]
    GW[API Gateway]
    PDP[Policy Engine<br/>RBAC + ABAC]
    SCH[Device Scheduler<br/>Lease Manager]
    AUDIT[Audit / Replay]
    BUS[Event Bus<br/>MQTT]

    DG1[Device Gateway A]
    DG2[Device Gateway B]

    WIN[Windows]
    MAC[macOS]
    LIN[Linux]
    AND[Android]
    IOS[iOS]

    A1 --> IAM
    A2 --> IAM
    A3 --> IAM
    IAM --> GW
    GW --> PDP
    PDP --> SCH
    SCH -->|mTLS gRPC| DG1
    SCH -->|mTLS gRPC| DG2

    DG1 --> WIN
    DG1 --> LIN
    DG1 --> AND
    DG2 --> MAC
    DG2 --> IOS

    DG1 --> BUS
    DG2 --> BUS
    BUS --> AUDIT
    GW --> AUDIT
```

集中式模型的主要优势是 Agent 永远拿不到真实设备凭证。Agent 得到的只是类似：

`device:android-023 / lease:8b7... / scope:ui.write / ttl:900s`

这比直接把 SSH 私钥、ADB endpoint 或 Appium 地址给 Agent 安全得多。

分布式授权仍可作为第二层防线。例如 SSH 主机验证 SSH Certificate，Appium Gateway 验证 Control Plane 的 mTLS 证书，ADB 设备仍执行其自身 pairing。这样即使 Control Plane 的某一个 Token 泄露，也不能直接绕开边缘节点的身份认证。

### 推荐身份组合

用户/Agent 身份建议采用 **OIDC/OAuth2**，设备和 Gateway 身份建议采用 **PKI/mTLS**，对 Linux/macOS/Windows Shell 则推荐 **短期 SSH Certificate** 而不是永久 SSH Key。OpenSSH Certificate 可以由 CA 签发，服务器只需要信任 CA Public Key，并且 certificate 的 key-id 会记录在服务端日志中，天然适合审计。citeturn251628search47

gRPC 内部连接适合 mTLS；gRPC 官方同时支持 Channel Credentials 和 Call Credentials，因此可以做到“mTLS 认证设备 Gateway + OAuth Token 标识 Agent Session”。citeturn465303search11

一种合理的权限模型是：

```text
Tenant
 └─ Project
     └─ DevicePool
         └─ Device
             ├─ observe.screen
             ├─ ui.read
             ├─ ui.write
             ├─ shell.read
             ├─ shell.exec
             ├─ app.install
             ├─ file.read
             ├─ file.write
             ├─ instrumentation.frida
             └─ admin.reset
```

特别建议把 `frida`、shell root、应用安装和文件导出定义为高风险权限。Frida 可以 attach 到进程、读取和修改内存，并能够通过 frida-server 远程操作设备进程，因此其权限远高于普通 UI 自动化。citeturn465303search8

### 租户和设备隔离

推荐至少存在四层隔离：

`Tenant → Project → DevicePool → Device`

Agent Token 必须带有 tenant/project；Device Scheduler 查询设备时自动应用这些条件，而不是让 Agent 自己传 `tenantId`。

DeviceFarmer/STF 已经证明“用户—设备—时间窗口”的 group/booking 思路在真实设备池里是可行的。citeturn182110search4 MeshCentral 同样可以把用户绑定到特定 Device Group，并授予不同权限。citeturn182110search23

### 会话和并发冲突

多 Agent 系统最容易出问题的地方，是把“平台支持并发”误解成“同一设备应该并发操作”。

推荐将 Session 分为：

```text
READ_ONLY
CONTROL_SHARED
CONTROL_EXCLUSIVE
ADMIN_EXCLUSIVE
```

其中：

- `READ_ONLY`：允许多个 Agent 看屏幕、日志、metrics。
- `CONTROL_SHARED`：只用于天然无冲突的操作，例如读取页面 DOM。
- `CONTROL_EXCLUSIVE`：GUI 点击、键盘输入、Appium Session、ADB input 默认采用这一模式。
- `ADMIN_EXCLUSIVE`：安装应用、重启、刷机、重置等操作。

Lease 应包含 TTL 和 heartbeat。如果 Agent 断连，TTL 到期后自动释放。

建议不要用普通数据库悲观锁直接表示设备占用状态；更稳妥的是单独的 Lease Service，使用 PostgreSQL advisory lock、Redis lease 或 etcd lease。

### 审计与回放

每条操作至少记录：

```text
timestamp
tenant
agent_id
session_id
device_id
lease_id
action
parameters_hash
result
latency_ms
screen_frame_ref
trace_id
```

对于远程桌面，Guacamole 可直接记录图形会话并在浏览器中回放。citeturn251628search10 对 Appium/ADB 等结构化操作，则应记录完整命令序列并定期截图。

高安全环境下建议启用不可篡改存储，例如对象锁/WORM，并将 Screen Recording 和 API Audit Log 用同一个 trace-id 对齐。

## 参考架构与两种实现方案

### 推荐总体架构

```mermaid
flowchart TB
    subgraph Clients["Agent / CI / 人工"]
        AG1[Agent SDK]
        AG2[Robot Framework]
        CI[CI/CD]
        WEB[Operator UI]
    end

    subgraph Control["Device Control Plane"]
        API[REST / gRPC API]
        AUTH[OIDC + RBAC/ABAC]
        LEASE[Lease Manager]
        REG[Device Registry]
        ROUTER[Protocol Router]
        EVENT[MQTT/Event Bus]
        AUDIT[Audit & Replay]
    end

    subgraph EdgeA["Windows/Linux Gateway"]
        SSH[OpenSSH/Ansible]
        MC[MeshCentral]
        GUAC[Guacamole]
        SEL[Selenium Node]
        WINAPP[Appium Windows]
    end

    subgraph EdgeB["Android Gateway"]
        APPA[Appium UiAutomator2]
        ADB[ADB]
        STF[DeviceFarmer STF]
        SCR[scrcpy]
    end

    subgraph EdgeC["Apple Gateway"]
        APPX[Appium XCUITest]
        WDA[WebDriverAgent]
        LIBI[libimobiledevice]
    end

    AG1 --> API
    AG2 --> API
    CI --> API
    WEB --> API

    API --> AUTH
    AUTH --> LEASE
    LEASE --> REG
    LEASE --> ROUTER
    ROUTER --> EdgeA
    ROUTER --> EdgeB
    ROUTER --> EdgeC

    EdgeA --> EVENT
    EdgeB --> EVENT
    EdgeC --> EVENT
    EVENT --> AUDIT
```

关键设计原则是：**Agent SDK 只能看到统一 API，不直接看到底层协议。**

### 方案 A：轻量自建 Device Control Middleware

这个方案适合未来希望将“设备控制”变成 AI Agent 基础设施能力的团队。

组件建议为：

| 组件 | 建议 |
|---|---|
| API Gateway | Envoy / Kong / 自建 Go Gateway |
| IAM | Keycloak / 企业现有 OIDC |
| Policy | OPA 或 Casbin |
| Device Registry | PostgreSQL |
| Lease | PostgreSQL + Redis，或 etcd |
| RPC | gRPC + mTLS |
| Event Bus | MQTT 5 |
| Screen Stream | WebRTC |
| Audit | PostgreSQL + S3/MinIO |
| Windows/Linux Adapter | SSH、MeshCentral、Guacamole、Appium Windows |
| Android Adapter | ADB、Appium UiAutomator2、scrcpy |
| iOS Adapter | Appium XCUITest + WDA + libimobiledevice |

MQTT 5 支持认证、授权、TLS，并推荐服务端限制客户端可以 publish/subscribe 的 Topic，因此可以把 Topic 设计成租户隔离结构。citeturn465303search10

例如：

```text
tenant/acme/device/android-023/status
tenant/acme/device/android-023/logs
tenant/acme/session/785/events
```

Agent API 可以设计为：

```http
POST /v1/device-leases
Authorization: Bearer <OIDC access token>

{
  "selector": {
    "platform": "android",
    "version": ">=14",
    "tags": ["pixel", "5g"]
  },
  "mode": "CONTROL_EXCLUSIVE",
  "ttl_seconds": 900
}
```

返回：

```json
{
  "lease_id": "lease_01J...",
  "device_id": "android-023",
  "expires_at": "2026-11-05T11:15:00Z",
  "capabilities": [
    "ui.read",
    "ui.write",
    "app.install",
    "log.read"
  ]
}
```

所有设备动作绑定 lease：

```http
POST /v1/devices/android-023/actions
X-Device-Lease: lease_01J...

{
  "type": "ui.tap",
  "args": {
    "x": 422,
    "y": 830
  }
}
```

对于 Appium 则提供标准兼容转发：

```http
POST /v1/webdriver/session
X-Device-Lease: lease_01J...
```

内部 Router 再映射到：

```text
Android -> Appium UiAutomator2
iOS     -> Appium XCUITest
Windows -> Appium Windows Driver
Browser -> Selenium Grid
```

Device Gateway 可以定义成一个简单 gRPC 接口：

```proto
service DeviceGateway {
  rpc Acquire(DeviceRequest) returns (DeviceLease);
  rpc Execute(ActionRequest) returns (ActionResult);
  rpc StreamScreen(ScreenRequest) returns (stream VideoFrame);
  rpc StreamEvents(EventRequest) returns (stream DeviceEvent);
  rpc Release(ReleaseRequest) returns (ReleaseResult);
}
```

内部 gRPC 使用双向 TLS。gRPC 官方支持 SSL/TLS、客户端证书和 Token Metadata，因此这一认证模型不需要自己发明传输层协议。citeturn465303search11

一个 Android Gateway 的基本启动流程可类似：

```bash
adb devices
adb -s "$SERIAL" shell getprop ro.build.version.release

appium driver install uiautomator2

appium \
  --address 127.0.0.1 \
  --port 4723
```

ADB Server 默认使用 TCP 5037 与客户端通信；Android 11+ 可以使用配对式无线调试，但生产设备池仍建议 USB 或独立受控 LAN。citeturn586227search8

iOS Gateway 的准备步骤更复杂：

```bash
appium driver install xcuitest

idevice_id -l
ideviceinfo -u "$UDID"
```

随后配置 WDA signing。Appium XCUITest 官方文档要求真机信任 Mac、开启 Developer Mode/UI Automation，并为 WebDriverAgent 准备有效 provisioning profile。citeturn395210search0turn395210search2

部署顺序建议为：

```text
OIDC/PKI
  ↓
Control Plane
  ↓
Device Registry + Lease
  ↓
一个 Gateway / 设备机架
  ↓
ADB/Appium/SSH/WDA
  ↓
真实设备
```

Gateway 主动向 Control Plane 建立 outbound mTLS 连接，可以显著降低 NAT 和防火墙问题。

### 方案 B：集成现有开源项目

如果目标是尽快落地，可以尽量保留成熟项目：

```text
Agent
  │
  ▼
统一 Agent API
  │
  ├── Browser ──> Selenium Grid
  │
  ├── Android ──> DeviceFarmer/STF ──> Appium/ADB
  │
  ├── iOS ──────> Appium XCUITest ──> WDA
  │
  ├── Windows ──> MeshCentral / Appium Windows
  │
  └── Linux/Mac ─> SSH / Ansible / Guacamole
```

Selenium Grid 的 Router、Distributor、Session Queue 和 Node 已经提供成熟的浏览器调度机制，因此无需重新设计浏览器 scheduler。citeturn586227search10

Android 设备可以先通过 STF reservation API 占用：

```bash
curl \
  -H "Authorization: Bearer $STF_TOKEN" \
  "$STF_URL/api/v1/user/devices"
```

STF API 本身支持 OAuth 2.0 Bearer Token，并提供设备 reserve/release REST API。citeturn182110search5

然后 Adapter 获取设备 serial 并启动 Appium：

```python
from appium import webdriver
from appium.options.android import UiAutomator2Options

opts = UiAutomator2Options()
opts.set_capability("platformName", "Android")
opts.set_capability("appium:udid", leased_device_serial)
opts.set_capability("appium:automationName", "UiAutomator2")

driver = webdriver.Remote(
    "http://android-gateway:4723",
    options=opts
)

driver.find_element("accessibility id", "Login").click()
driver.quit()
```

Agent 并不直接访问这段代码；Adapter Service 把标准动作翻译成 Appium 调用。

Windows/Linux/macOS 的人工干预则交给 MeshCentral 或 Guacamole。MeshCentral 可以直接控制 Agent 管理的远程设备，同时支持 Terminal 和文件管理。citeturn934712search55 Guacamole 更适合统一 RDP/VNC/SSH 接入，而且支持 OIDC/SAML/LDAP 等认证扩展。citeturn182110search49turn182110search56

测试层可以统一到 Robot Framework。例如：

```robot
*** Settings ***
Library    SeleniumLibrary
Library    AppiumLibrary
Library    SSHLibrary

*** Test Cases ***
跨平台验证
    Open Browser    https://example.test    chrome
    # Android / iOS 测试调用 AppiumLibrary
    # Linux/Windows CLI 调用 SSHLibrary
```

Robot Framework 官方生态同时提供 SeleniumLibrary、AppiumLibrary 和 SSHLibrary。citeturn586227search19 如果需要并行执行，可以通过 Pabot 按 Suite 拆分。citeturn251628search1

这一方案的适配层应该承担三件事：

```text
统一设备 ID
统一 Lease
统一审计 Trace ID
```

不要尝试让 Selenium、STF、MeshCentral、Appium 自己共享一个完整 IAM 模型。

## 实现注意事项、网络与安全风险

**NAT 和网络穿透。** 不建议让控制平面主动连接各实验室设备。最佳模式是 Device Gateway 主动向中心建立长连接。GUI 视频或人工实时控制可以使用 WebRTC；WebRTC 的 ICE/STUN/TURN 机制就是为 NAT 场景设计的，并且数据通道使用 DTLS/SCTP。citeturn251628search29turn251628search45 当 P2P 不可达时必须准备 TURN 中继，TURN 流量通常会成为带宽成本大户。

**Android USB 授权。** ADB USB debugging 第一次需要用户在设备端确认主机 RSA key；无线调试也需要 pairing。citeturn586227search8turn586227search26 因此设备池初始化应把配对密钥和 USB Host 固定，而不是让每个 Agent 自己配对。

**iOS 签名。** iOS 真机是整个架构中运维成本最高的一类。WDA 必须安装在真机上，因此涉及设备 Trust、Developer Mode、Xcode Provisioning Profile 和 Signing Identity。citeturn395210search0turn395210search3 大规模设备池应该维护专用 Mac Mini / Mac Studio Gateway，并缓存预签名 WDA，而不是每个 Session 都重新 build。

**Windows UI 自动化。** 不建议新项目直接押注 WinAppDriver。本报告检索到的微软 2026 文档明确称 WinAppDriver 已不再积极开发，并推荐 Appium Windows Application Driver Plugin。citeturn465303search7

**Selenium Grid 暴露风险。** Grid 默认没有认证，官方曾专门发布安全提醒。citeturn182110search7 因此必须放在 Private Network 后，或者至少通过统一 API Gateway 代理；Node registration-secret 只能保护 Node 注册，并不是面向最终用户的完整授权系统。citeturn182110search1

**高权限工具隔离。** Frida、ADB shell、SSH shell 和文件导出接口都应按高权限能力处理。Frida 能够注入运行进程并访问函数和内存。citeturn465303search8 不应把这些 API 默认给普通 AI Agent。

**GUI 自动化确定性。** 优先级建议为：

```text
Accessibility / WebDriver selector
        ↓
OS UI Automation
        ↓
DOM / AX tree
        ↓
OCR / vision
        ↓
absolute pixel coordinates
```

SikuliX 这种图像匹配方案应该作为 legacy fallback，而不是主要控制接口。其原始上游在 2026 年已经归档，项目正在由新的社区继续维护。citeturn934712search72

**隐私和测试数据。** 远程屏幕、剪贴板、文件传输、系统日志都可能包含个人数据。AWS Device Farm 甚至明确提示用户避免在远程设备测试中输入账户和敏感个人信息，因为平台会捕获视频和日志。citeturn251628search16 自建设备池也应按同样原则处理，至少实现数据脱敏、录屏访问控制和 retention policy。

**性能瓶颈。** 一般不是 REST/gRPC 控制命令，而是视频。100 台设备如果每台持续上传屏幕，即使每路只有 2–4 Mbit/s，也会形成数百 Mbit/s 持续流量。因此默认状态应该只上传低频截图，只有 Agent 或人工进入实时操作时才开启 WebRTC 视频。

**设备状态污染。** 测试失败后可能留下登录账号、通知、应用数据、代理配置甚至 VPN。每个 Lease 应带 teardown：

```text
Terminate session
→ uninstall/reset test app
→ clear temporary files
→ restore network
→ close tunnel
→ health check
→ mark AVAILABLE
```

如果 teardown 失败，设备状态变为 `QUARANTINED`，不能立即重新分配。

**故障恢复。** Gateway 必须区分：

```text
Agent disconnected
Gateway disconnected
Device disconnected
Automation driver crashed
Device OS crashed
```

它们的恢复策略不同。对 USB 设备应部署可远程断电/重启的 USB Hub；生产设备农场通常不能只靠软件重启。

## 迁移路线、资源与成本估算

在预算、设备数量、设备型号和合规要求均“未指定”的情况下，下面给出一个适用于约 20–50 台真机/桌面节点的规划基线。它是工程估算，不是供应商报价。

| 阶段 | 目标 | 典型范围 | 人力 | 基础设施 |
|---|---|---:|---:|---:|
| **PoC** | Android + Windows/Linux 两类设备；统一 API；Lease；2 个 Agent 并行 | 2–4 周 | 2–3 人 | 1–2 台 Gateway、5–10 台测试设备 |
| **MVP** | 加入 iOS、Selenium、RBAC、OIDC、审计、Agent SDK | 6–10 周 | 4–6 人 | 2–4 台 Server/Gateway、20–50 台设备 |
| **生产化** | HA、租户隔离、录屏、容量调度、监控、故障恢复、SLA | 12–20 周 | 6–9 人 | HA Control Plane、对象存储、TURN、设备机架、UPS |

PoC 团队最小组合可以是 1 名平台/后端工程师、1 名自动化工程师，再由 DevOps 或安全工程师兼职。MVP 阶段建议加入专职 DevOps/SRE，以及至少一名熟悉 iOS/Xcode 签名体系的工程师。生产阶段如果设备规模超过约百台，还会逐渐需要 Device Lab 运维角色。

开源方案的软件许可费用通常不是主要成本；真正需要预算的是：

```text
物理手机 / 平板
Mac Mini 或其他 Apple Gateway
Windows 测试机
USB Hub / 电源控制器
存储
公网出口 / TURN 带宽
监控与日志
工程人力
```

如果完全自建 20–50 台设备池，一个合理的内部基础设施预算通常会明显低于高端商业 Device Cloud 的长期订阅，但前提是组织愿意承担设备更换、USB 故障、系统升级和 iOS 签名等运维成本。这部分成本高度取决于设备型号和所在地区，因此在当前“设备型号与数量未指定”的前提下，不建议给出虚假的精确金额。

商业 Device Farm 的优势是把这些运维成本转变为服务费用。例如 AWS Device Farm 托管真实 Android/iOS 设备，并支持远程浏览器操作和 Appium endpoint。citeturn251628search2turn251628search3 HeadSpin 则侧重全球设备基础设施、网络与性能分析，并支持 Appium/Selenium。citeturn251628search43

迁移顺序建议为：

```text
现有脚本 / 测试
        ↓
统一 Device ID
        ↓
统一 Device Lease
        ↓
把直接 ADB/SSH/Appium 调用改到 Gateway
        ↓
接入 OIDC/RBAC
        ↓
统一 Audit
        ↓
增加设备池调度
        ↓
最后才做多租户和 HA
```

不要一开始就重写 Selenium/Appium/ADB；这些工具已经解决了大量平台细节。

## 推荐结论与官方参考入口

综合功能、维护活跃度和实施复杂度，最推荐的长期路线是：

**第一层：自建 Agent Device Control Plane。** 实现身份、Lease、Device Registry、Policy、Audit，不直接实现设备驱动。

**第二层：用成熟项目作为 Device Adapter。** Web 用 Selenium Grid；Android 用 Appium + ADB + DeviceFarmer/STF；iOS 用 Appium XCUITest + WDA + libimobiledevice；Windows 桌面用 Appium Windows Driver；Linux/macOS/Windows CLI 用 OpenSSH/Ansible；人工接管用 MeshCentral/Guacamole。

**第三层：严格区分“观察”和“控制”。** 一个物理设备默认只发放一个写 Lease，多个 Agent 可以订阅屏幕、日志和设备状态。这样既支持多 Agent，又不牺牲确定性。

如果团队希望尽快做 PoC，最小组件可以压缩成：

```text
Keycloak
+ PostgreSQL
+ 自建 Lease/API Service
+ Appium
+ Selenium Grid
+ DeviceFarmer/STF
+ MeshCentral
```

如果希望减少自研，则可以让 MeshCentral 承担桌面设备访问控制，让 STF 承担 Android 设备 reservation，再在它们上面增加一个很薄的统一 Agent API。

如果安全要求较高，则进一步加入：

```text
mTLS
+ OPA
+ SSH CA
+ Vault
+ Guacamole Recording
+ MinIO/S3 Object Lock
```

官方文档和原始资料的主要入口如下；这些引用均可直接打开原始来源：

- Selenium Grid 架构、组件和安全配置：citeturn586227search10turn182110search7turn182110search35
- Appium 官方文档、Driver/Plugin 和安全机制：citeturn182110search13turn182110search15turn182110search24
- Android ADB 官方文档及无线调试：citeturn586227search8turn586227search26
- DeviceFarmer/STF 官方仓库、OAuth2 API 与部署文档：citeturn586227search5turn182110search4turn182110search5
- scrcpy 官方仓库：citeturn586227search0
- Apache Guacamole 官方手册、OIDC/LDAP 与录屏：citeturn182110search56turn182110search49turn251628search10
- MeshCentral 官方文档、设备组与权限模型：citeturn182110search22turn182110search23turn182110search31
- Ansible Windows/SSH 官方文档：citeturn465303search0turn465303search1
- Salt Security / eAuth 官方文档：citeturn465303search5turn465303search6
- OpenSSH 官方资料：citeturn251628search47turn251628search48
- MQTT 5.0 OASIS 标准：citeturn465303search10
- gRPC Authentication 官方文档：citeturn465303search11
- WebRTC RFC 8831 / 8835：citeturn251628search29turn251628search45
- Appium XCUITest / WebDriverAgent 真机配置：citeturn395210search0turn395210search2
- Microsoft 关于 WinAppDriver 与 Appium Windows Driver 的当前建议：citeturn465303search7
- libimobiledevice 官方仓库：citeturn934712search58
- Frida 官方架构资料：citeturn465303search8
- Robot Framework / AppiumLibrary / Pabot：citeturn586227search7turn251628search1
- AWS Device Farm：citeturn251628search2turn251628search3
- Firebase Test Lab / Developer Device Platform 当前资料：citeturn251628search5turn251628search17
- HeadSpin 设备基础设施：citeturn251628search20turn251628search43