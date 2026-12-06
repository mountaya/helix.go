package bucket

import (
	"context"
	"errors"
	"io"
	"math"
	"sync"
	"time"

	"github.com/mountaya/helix.go/errorstack"
	"github.com/mountaya/helix.go/telemetry/trace"

	"gocloud.dev/gcerrors"
)

// rangeRead is what one read of a range came back with.
type rangeRead struct {
	data []byte
	err  error

	// hedge is true for the second read of a hedged range, and false for the
	// first.
	hedge bool
}

// ReadRange reads length bytes of the blob at key from offset, waiting for a slot
// under Config.MaxConcurrentRangeReads and hedging under Config.HedgeAfter.
//
// It automatically handles tracing and error recording. The operation covers the
// wait for a slot, and a hedged read records on its span whether a hedge was
// sent and whether its answer is the one returned.
func (conn *connection) ReadRange(ctx context.Context, key string, offset, length int64) ([]byte, error) {
	ctx, op := conn.inst.StartOperation(ctx, trace.SpanKindClient, "ReadRange", conn.keyAttrs(key)...)
	defer op.End(ctx)

	// The error is this package's own, and names nothing a redacted connection
	// keeps out of its telemetry.
	if err := validateRange(offset, length); err != nil {
		op.RecordError("invalid blob range", err)
		return nil, err
	}

	if err := conn.slots.acquire(ctx); err != nil {
		conn.recordError(op, "failed to read blob range", err)
		return nil, err
	}

	defer conn.slots.release()

	var read rangeRead
	if conn.hedgeAfter > 0 {
		var sent bool
		read, sent = conn.readRangeHedged(ctx, key, offset, length)
		op.SetAttributes(hedgeAttributes(sent, read.hedge)...)
	} else {
		read.data, read.err = conn.readRange(ctx, key, offset, length)
	}

	if missing := asNotFound(read.err); missing != nil {
		return nil, missing
	}

	if read.err != nil {
		conn.recordError(op, "failed to read blob range", read.err)
		return nil, read.err
	}

	return read.data, nil
}

// validateRange returns a validation error, one entry per argument, when offset
// and length do not describe a range of a blob: offset negative, length not
// positive, or an end past the largest offset an int64 holds.
func validateRange(offset, length int64) error {
	var entries []errorstack.Entry
	if offset < 0 {
		entries = append(entries, errorstack.Entry{
			Message: "Must not be negative",
			Path:    []any{"offset"},
		})
	}

	if length <= 0 {
		entries = append(entries, errorstack.Entry{
			Message: "Must be positive",
			Path:    []any{"length"},
		})
	}

	if len(entries) == 0 && offset > math.MaxInt64-length {
		entries = append(entries, errorstack.Entry{
			Message: "Must be small enough that offset + length fits in an int64",
			Path:    []any{"length"},
		})
	}

	if len(entries) > 0 {
		return errorstack.NewValidation(entries...)
	}

	return nil
}

// readRange reads the range once, and returns exactly length bytes, a rangeError
// — ErrOutOfRange when the blob is shorter than the range, ErrShortRead when
// fewer bytes arrived than it holds — or the driver's error.
func (conn *connection) readRange(ctx context.Context, key string, offset, length int64) ([]byte, error) {
	r, err := conn.client.NewRangeReader(ctx, key, offset, length, nil)
	if err != nil {
		if conn.driver.rangeNotSatisfiable(err) {
			return nil, &rangeError{offset: offset, length: length, size: -1, cause: err}
		}

		return nil, err
	}

	defer r.Close()

	if conn.driver.rangeIgnored(r, offset) {
		return nil, errRangeIgnored
	}

	// A provider reads what it holds of a range that ends past the blob's last
	// byte, and says how long the blob is: a range that does not fit is told from
	// that, before anything is allocated for it. size - offset cannot overflow,
	// neither being negative.
	size := r.Size()
	if length > size-offset {
		return nil, &rangeError{offset: offset, length: length, size: size}
	}

	data := make([]byte, length)

	n, err := io.ReadFull(r, data)
	switch {
	case err == nil:
		return data, nil
	case errors.Is(err, io.EOF):

		// Not a byte arrived. io.EOF is left out of the chain: it would read as the
		// end of a stream, which a range read has none of.
		return nil, &rangeError{short: true, offset: offset, length: length, size: size, read: n}
	case errors.Is(err, io.ErrUnexpectedEOF):
		return nil, &rangeError{short: true, offset: offset, length: length, size: size, read: n, cause: err}
	default:
		return nil, err
	}
}

// readRangeHedged reads the range as readRange does and, when that read has not
// completed after Config.HedgeAfter and a slot is free, sends a second, identical
// read beside it. A hedge never waits for a slot: when none is free, none is
// sent. It reports whether one was.
//
// The first of the reads to answer (see answered) is returned, and the other
// cancelled. When neither answers, the first read's failure is returned.
//
// Both reads have ended when it returns: the one still running is cancelled and
// waited for, so that no read outlives the call that made it, nor holds a slot
// past it.
func (conn *connection) readRangeHedged(ctx context.Context, key string, offset, length int64) (rangeRead, bool) {
	var wg sync.WaitGroup
	defer wg.Wait()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Room for both results, so that a read never blocks on handing over one that
	// nothing waits for any more.
	reads := make(chan rangeRead, 2)

	start := func(hedge bool) {
		wg.Go(func() {
			if hedge {
				defer conn.slots.release()
			}

			data, err := conn.readRange(ctx, key, offset, length)
			reads <- rangeRead{data: data, err: err, hedge: hedge}
		})
	}

	start(false)

	var (
		pending = 1
		sent    bool
		first   rangeRead
	)

	timer := time.NewTimer(conn.hedgeAfter)
	defer timer.Stop()

	delay := timer.C
	for {
		var read rangeRead
		select {
		case read = <-reads:
		case <-delay:
			delay = nil

			// A read that completed as the delay ran out is taken rather than
			// hedged.
			select {
			case read = <-reads:
			default:
				if conn.slots.tryAcquire() {
					start(true)
					pending++
					sent = true
				}

				continue
			}
		}

		pending--
		if answered(read.err) {
			return read, sent
		}

		if !read.hedge {
			first = read
		}

		if pending == 0 {
			return first, sent
		}
	}
}

// answered reports whether err, what one read of a range came back with, is the
// storage service's answer — the range itself, no blob at the key, a blob shorter
// than the range — which a second read would only repeat, rather than a failure
// the other read may not meet.
func answered(err error) bool {
	return err == nil || gcerrors.Code(err) == gcerrors.NotFound || errors.Is(err, ErrOutOfRange)
}
