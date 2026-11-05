package proto

import "time"

// MaxCallTimeout is the maximum server-side invocation time accepted by the gateway.
const MaxCallTimeout = 30 * time.Minute
