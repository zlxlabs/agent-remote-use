package proto

import "time"

// MaxCallTimeout is the maximum server-side invocation time accepted by the gateway.
const MaxCallTimeout = 30 * time.Minute

// ExecCallTimeout 是 exec 类调用的默认超时（设计「调用语义」：exec 默认 10 分钟、
// 上限 30 分钟）。网关用它做服务端等待超时，节点用它做默认进程超时。
const ExecCallTimeout = 10 * time.Minute

// MaxCallWait bounds the wait_ms query on both call endpoints.
const MaxCallWait = 45 * time.Second

// CallCompletionGrace gives the node time to report the result after exec exits.
const CallCompletionGrace = 15 * time.Second
