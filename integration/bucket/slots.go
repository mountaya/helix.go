package bucket

import (
	"context"
)

// slots caps how many range reads a connection has in flight at once
// (Config.MaxConcurrentRangeReads): a read holds one from before it is sent until
// it returns. It is a buffered channel used as a semaphore, each value in it a
// slot taken. A nil slots caps nothing: every method on it succeeds at once.
type slots chan struct{}

// newSlots returns n slots, or nil, which caps nothing, when n is not positive.
func newSlots(n int) slots {
	if n <= 0 {
		return nil
	}

	return make(slots, n)
}

// acquire takes a slot, waiting for one to be free for as long as ctx allows, and
// returns ctx's error when it ends first. A ctx that has already ended takes no
// slot, even a free one.
func (s slots) acquire(ctx context.Context) error {
	if s == nil {
		return nil
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	select {
	case s <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// tryAcquire takes a slot when one is free, and reports whether it did. It never
// waits: it is how a hedge asks for one.
func (s slots) tryAcquire() bool {
	if s == nil {
		return true
	}

	select {
	case s <- struct{}{}:
		return true
	default:
		return false
	}
}

// release frees a slot that acquire or tryAcquire took.
func (s slots) release() {
	if s == nil {
		return
	}

	<-s
}
