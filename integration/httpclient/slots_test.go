package httpclient

import (
	"context"
	"io"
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

// gatedServer starts a server holding each request until the gate of its number,
// the first being 1, opens, and reports each arrival. Every gate opens when the
// test ends.
type gatedServer struct {
	url     string
	arrived chan int

	mu    sync.Mutex
	n     int
	gates map[int]chan struct{}
}

// newGatedServer starts a gatedServer answering "ok".
func newGatedServer(t *testing.T) *gatedServer {
	t.Helper()

	stop := make(chan struct{})
	srv := &gatedServer{arrived: make(chan int, 100), gates: map[int]chan struct{}{}}

	srv.url, _ = newServer(t, func(rw http.ResponseWriter, req *http.Request) {
		srv.mu.Lock()
		srv.n++
		n := srv.n
		srv.mu.Unlock()

		srv.arrived <- n
		hold(srv.gate(n), req.Context().Done(), stop)
		_, _ = rw.Write([]byte("ok"))
	})
	closeAtEnd(t, stop)

	return srv
}

// gate returns the gate of request n.
func (srv *gatedServer) gate(n int) chan struct{} {
	srv.mu.Lock()
	defer srv.mu.Unlock()

	if srv.gates[n] == nil {
		srv.gates[n] = make(chan struct{})
	}

	return srv.gates[n]
}

// open lets request n go.
func (srv *gatedServer) open(n int) {
	close(srv.gate(n))
}

// received returns how many requests arrived.
func (srv *gatedServer) received() int {
	srv.mu.Lock()
	defer srv.mu.Unlock()

	return srv.n
}

// TestMaxConcurrentRequests_BoundsTheRequestsInFlight pins the cap: with it
// reached, no further request leaves, and each request done with lets exactly
// one waiting request go.
func TestMaxConcurrentRequests_BoundsTheRequestsInFlight(t *testing.T) {
	const requests = 5

	srv := newGatedServer(t)
	conn := newConn(t, []string{srv.url}, func(cfg *Config) { cfg.MaxConcurrentRequests = 2 })

	var wg sync.WaitGroup
	for range requests {
		wg.Go(func() {
			resp, err := conn.Get(t.Context(), "/")
			if assert.NoError(t, err) {
				assert.Equal(t, "ok", readBody(t, resp))
			}
		})
	}

	first := <-srv.arrived
	<-srv.arrived
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, 2, srv.received(), "a request left past the cap")

	srv.open(first)
	<-srv.arrived
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, 3, srv.received(), "a request done with let other than one waiting request go")

	for n := 1; n <= requests; n++ {
		if n != first {
			srv.open(n)
		}
	}

	wg.Wait()
	assert.Equal(t, requests, srv.received())
}

// TestMaxConcurrentRequests_WaitingHonoursTheContext pins that a request waiting
// for a slot gives up when its context ends, without being sent, and records the
// failure.
func TestMaxConcurrentRequests_WaitingHonoursTheContext(t *testing.T) {
	srv := newGatedServer(t)
	conn, rec := connectRecorded(t, []string{srv.url}, Config{MaxConcurrentRequests: 1})

	done := make(chan struct{})
	go func() {
		defer close(done)

		resp, err := conn.Get(t.Context(), "/")
		if assert.NoError(t, err) {
			drainClose(resp)
		}
	}()

	<-srv.arrived

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	started := time.Now()
	resp, err := conn.Get(ctx, "/")
	defer drainClose(resp)
	assert.Nil(t, resp)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(started), 2*time.Second)
	assert.Equal(t, 1, srv.received(), "the request that gave up was sent")

	// The request that gave up is the one operation ended so far.
	op := operationOf(t, rec.Spans())
	assert.Equal(t, codes.Error, op.Status().Code)
	attempts, _ := attributeOf(op, attrKeyAttempts)
	assert.Equal(t, int64(0), attempts.AsInt64())

	srv.open(1)
	waitFor(t, done, "the first request to return")
}

// TestMaxConcurrentRequests_TheBodyHoldsTheSlot pins how long a request holds its
// slot: until its body is read to its end or closed, whichever comes first, and
// once only.
func TestMaxConcurrentRequests_TheBodyHoldsTheSlot(t *testing.T) {
	url, _ := newServer(t, func(rw http.ResponseWriter, _ *http.Request) {
		_, _ = rw.Write([]byte("body"))
	})
	conn := newConn(t, []string{url}, func(cfg *Config) { cfg.MaxConcurrentRequests = 1 })

	// refused asserts that a request cannot get a slot now.
	refused := func(t *testing.T) {
		t.Helper()

		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
		defer cancel()

		resp, err := conn.Get(ctx, "/")
		defer drainClose(resp)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	}

	held, err := conn.Get(t.Context(), "/")
	require.NoError(t, err)
	refused(t)

	// Read to its end, without a Close: the slot is free.
	body, err := io.ReadAll(held.Body)
	require.NoError(t, err)
	assert.Equal(t, "body", string(body))

	next, err := conn.Get(t.Context(), "/")
	require.NoError(t, err)
	refused(t)

	// The first body's Close, after its end, frees nothing a second time.
	require.NoError(t, held.Body.Close())
	refused(t)

	require.NoError(t, next.Body.Close())

	last, err := conn.Get(t.Context(), "/")
	require.NoError(t, err)
	drainClose(last)
}

// TestMaxConcurrentRequests_AResponseWithoutBodyHoldsNoSlot pins that a response
// with no body to read, a HEAD's, frees its slot as it is returned.
func TestMaxConcurrentRequests_AResponseWithoutBodyHoldsNoSlot(t *testing.T) {
	url, _ := newStatusServer(t, http.StatusOK)
	conn := newConn(t, []string{url}, func(cfg *Config) { cfg.MaxConcurrentRequests = 1 })

	// Closed only once the test is over: what is tested is that it need not be.
	head, err := conn.Do(t.Context(), http.MethodHead, "/", nil)
	require.NoError(t, err)
	defer head.Body.Close()
	assert.True(t, bodiless(head))

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	resp, err := conn.Get(ctx, "/")
	require.NoError(t, err, "a HEAD whose body was never closed kept its slot")
	drainClose(resp)
}

// TestMaxConcurrentRequests_AFailureFreesItsSlot pins that a request that fails
// frees its slot as it returns.
func TestMaxConcurrentRequests_AFailureFreesItsSlot(t *testing.T) {
	conn := newConn(t, []string{deadURL(t)}, func(cfg *Config) { cfg.MaxConcurrentRequests = 1 })

	for range 3 {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		resp, err := conn.Get(ctx, "/")
		cancel()
		drainClose(resp)

		assert.Nil(t, resp)
		require.Error(t, err)
		assert.NotErrorIs(t, err, context.DeadlineExceeded, "a failed request kept its slot")
	}
}

// TestMaxConcurrentRequests_AHedgeIsSkippedWithoutAFreeSlot pins that a hedge
// never waits for a slot: with the cap reached, the slow attempt goes on alone.
func TestMaxConcurrentRequests_AHedgeIsSkippedWithoutAFreeSlot(t *testing.T) {
	slow := newGatedServer(t)
	other, otherHits := newStatusServer(t, http.StatusOK)

	conn, rec := connectRecorded(t, []string{slow.url, other}, Config{HedgeAfter: hedgeDelay, MaxConcurrentRequests: 1})

	done := make(chan struct{})
	go func() {
		defer close(done)

		resp, err := conn.Get(t.Context(), "/")
		if assert.NoError(t, err) {
			assert.Equal(t, "ok", readBody(t, resp))
		}
	}()

	<-slow.arrived
	time.Sleep(10 * hedgeDelay)
	assert.Equal(t, int64(0), otherHits.Load(), "a hedge was sent without a free slot")

	slow.open(1)
	waitFor(t, done, "the request to return")
	assertHedge(t, rec, false, false)
}

// TestMaxConcurrentRequests_AHedgeHoldsASlot pins that a hedge counts against the
// cap: with a request and its hedge holding both slots, a second request waits
// until the race is over.
func TestMaxConcurrentRequests_AHedgeHoldsASlot(t *testing.T) {
	e0 := newGatedServer(t)
	e1 := newGatedServer(t)

	conn := newConn(t, []string{e0.url, e1.url}, func(cfg *Config) {
		cfg.HedgeAfter = hedgeDelay
		cfg.MaxConcurrentRequests = 2
	})

	first := make(chan struct{})
	go func() {
		defer close(first)

		resp, err := conn.Get(t.Context(), "/")
		if assert.NoError(t, err) {
			assert.Equal(t, "ok", readBody(t, resp))
		}
	}()

	<-e0.arrived
	<-e1.arrived

	second := make(chan struct{})
	go func() {
		defer close(second)

		resp, err := conn.Get(t.Context(), "/")
		if assert.NoError(t, err) {
			assert.Equal(t, "ok", readBody(t, resp))
		}
	}()

	time.Sleep(10 * hedgeDelay)
	assert.Equal(t, 2, e0.received()+e1.received(), "a request left while a request and its hedge held every slot")

	// The hedge answers; the attempt it duplicated is cancelled, and the second
	// request goes.
	e1.open(1)
	waitFor(t, first, "the first request to return")

	select {
	case n := <-e1.arrived:
		e1.open(n)
	case n := <-e0.arrived:
		e0.open(n)
	case <-time.After(5 * time.Second):
		t.Fatal("the second request never left")
	}

	waitFor(t, second, "the second request to return")
}

// TestMaxConcurrentRequests_ProbesTakeNoSlot pins that a health check neither
// waits for a slot nor takes one: readiness answers while traffic fills the cap.
func TestMaxConcurrentRequests_ProbesTakeNoSlot(t *testing.T) {
	url, _ := newServer(t, func(rw http.ResponseWriter, _ *http.Request) {
		_, _ = rw.Write([]byte("body"))
	})
	conn := newConn(t, []string{url}, withHealthPath("/health"), func(cfg *Config) { cfg.MaxConcurrentRequests = 1 })

	held, err := conn.Get(t.Context(), "/")
	require.NoError(t, err)
	defer held.Body.Close()

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	assert.NoError(t, dependency{conn: conn}.CheckHealth(ctx))
}
