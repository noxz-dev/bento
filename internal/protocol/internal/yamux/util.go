package yamux

import (
	"time"
)

// Logger is a abstract of *log.Logger
type Logger interface {
	Print(v ...interface{})
	Printf(format string, v ...interface{})
	Println(v ...interface{})
}

// timerPool is the one change against github.com/hashicorp/yamux v0.1.2, where
// it is a sync.Pool. A pooled timer that was made in one testing/synctest bubble
// and is used in another, or outside, is a fatal error, and the simulation runs
// thousands of bubbles in one process.
var timerPool freshTimers

type freshTimers struct{}

func (freshTimers) Get() interface{} {
	timer := time.NewTimer(time.Hour * 1e6)
	timer.Stop()
	return timer
}

func (freshTimers) Put(interface{}) {}

// asyncSendErr is used to try an async send of an error
func asyncSendErr(ch chan error, err error) {
	if ch == nil {
		return
	}
	select {
	case ch <- err:
	default:
	}
}

// asyncNotify is used to signal a waiting goroutine
func asyncNotify(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// min computes the minimum of two values
func min(a, b uint32) uint32 {
	if a < b {
		return a
	}
	return b
}
