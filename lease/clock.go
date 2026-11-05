package lease

import "time"

type Clock interface {
	Now() time.Time
}

type SystemClock struct{}

func (SystemClock) Now() time.Time { return time.Now() }

type Frozen struct{ T time.Time }

func (f Frozen) Now() time.Time { return f.T }
