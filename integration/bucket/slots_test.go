package bucket

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/codes"
)

func TestSlots(t *testing.T) {
	t.Run("nil caps nothing", func(t *testing.T) {
		var s slots
		assert.NoError(t, s.acquire(t.Context()))
		assert.True(t, s.tryAcquire())
		s.release()
		assert.Nil(t, newSlots(0))
		assert.Nil(t, newSlots(-1))
	})

	t.Run("a full cap refuses a hedge and holds a caller", func(t *testing.T) {
		s := newSlots(1)
		require.NoError(t, s.acquire(t.Context()))
		assert.False(t, s.tryAcquire())

		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()
		assert.ErrorIs(t, s.acquire(ctx), context.DeadlineExceeded)

		s.release()
		assert.True(t, s.tryAcquire())
		s.release()
	})

	t.Run("an ended context takes no free slot", func(t *testing.T) {
		s := newSlots(1)

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		assert.ErrorIs(t, s.acquire(ctx), context.Canceled)
		assert.True(t, s.tryAcquire(), "the slot was taken by a context that had ended")
	})
}

// TestReadRange_TheCapBoundsReadsInFlight pins MaxConcurrentRangeReads: with the
// cap reached, no further read reaches the store, and each read that ends lets
// exactly one waiting read through.
func TestReadRange_TheCapBoundsReadsInFlight(t *testing.T) {
	const reads = 5

	store := newFakeS3(t)
	store.put("blob", rangeBlob)
	stop := stopped(t)

	var (
		mu    sync.Mutex
		gates = map[int]chan struct{}{}
	)
	gate := func(n int) chan struct{} {
		mu.Lock()
		defer mu.Unlock()

		if gates[n] == nil {
			gates[n] = make(chan struct{})
		}

		return gates[n]
	}

	arrived := make(chan int, reads)
	store.onRead(func(n int, _ http.ResponseWriter, _ *http.Request) bool {
		arrived <- n
		hold(gate(n), stop)

		return false
	})

	b, _ := connectS3(t, store, Config{MaxConcurrentRangeReads: 2})

	var wg sync.WaitGroup
	for range reads {
		wg.Go(func() {
			data, err := b.ReadRange(t.Context(), "blob", 0, 1)
			assert.NoError(t, err)
			assert.Equal(t, "0", string(data))
		})
	}

	first := <-arrived
	<-arrived
	time.Sleep(50 * time.Millisecond)

	total, peak := store.readCounts()
	assert.Equal(t, 2, total, "a read reached the store past the cap")
	assert.Equal(t, 2, peak)

	close(gate(first))
	<-arrived
	time.Sleep(50 * time.Millisecond)

	total, _ = store.readCounts()
	assert.Equal(t, 3, total, "a read that ended let other than one waiting read through")

	for n := 1; n <= reads; n++ {
		if n != first {
			close(gate(n))
		}
	}

	wg.Wait()

	total, _ = store.readCounts()
	assert.Equal(t, reads, total)
}

// TestReadRange_WaitingForASlotHonoursTheContext pins that a read waiting for a
// slot gives up when its context ends, without reaching the store, and records
// the failure.
func TestReadRange_WaitingForASlotHonoursTheContext(t *testing.T) {
	store := newFakeS3(t)
	store.put("blob", rangeBlob)
	stop := stopped(t)

	release := make(chan struct{})
	arrived := make(chan struct{}, 2)
	store.onRead(func(_ int, _ http.ResponseWriter, _ *http.Request) bool {
		arrived <- struct{}{}
		hold(release, stop)

		return false
	})

	b, rec := connectS3(t, store, Config{MaxConcurrentRangeReads: 1})

	done := make(chan struct{})
	go func() {
		defer close(done)

		_, err := b.ReadRange(t.Context(), "blob", 0, 1)
		assert.NoError(t, err)
	}()

	<-arrived

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	started := time.Now()
	data, err := b.ReadRange(ctx, "blob", 1, 1)
	assert.Nil(t, data)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(started), 2*time.Second)

	total, _ := store.readCounts()
	assert.Equal(t, 1, total, "the read that gave up reached the store")

	// The read that gave up is the one span ended so far.
	assert.Equal(t, codes.Error, spanNamed(t, rec, "Bucket: ReadRange").Status().Code)

	close(release)
	waitFor(t, done, "the first read to return")
}
