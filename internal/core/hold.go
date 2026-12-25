package core

import "context"

// Hold takes a channel used as a lock. Unlike a mutex, waiting for it ends with
// the context and counts as blocked in a synctest bubble.
func Hold(ctx context.Context, lock chan struct{}) (release func(), err error) {
	select {
	case lock <- struct{}{}:
		return func() { <-lock }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
