# R37-grant-declared 进度存档

## 第一段
- **当前阶段**：implementing——现场核查完毕，开始写失败测试。
- **本段结论**：基线 1ef679b 干净，worktree card/r37-grant-declared。本机全量 `-race -count=1` 两次全绿；首次 make test 一次不可复现 FAIL 记入报告。已发 ws.go 在途 scope 申请（seq=1：声明发布需先于 online 写库，消除「online 可见、声明未发布」空窗）。
- **关键决策与已否决方案**：谓词实现为 `grantAllowsResource`（声明检查 + 复用 `deviceAllowsResource`），否决「把声明检查并进 deviceAllowsResource」——renew/release 不是授予路径，卡面非目标，并入会株连归还清理。队列路径未声明→DEVICE_UNAVAILABLE fail fast（对齐 desktopOnly 先例），offline→BUSY 保持可等待。
- **下一步唯一动作**：写 gateway/lease_grant_declared_test.go 四个红测试（直接申请、extend、排队+重连、cua/并存形状）。
