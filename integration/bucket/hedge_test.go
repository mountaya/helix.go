package bucket

import (
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/mountaya/helix.go/service/servicetest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/codes"
)

// hedgeDelay is the Config.HedgeAfter of the hedging tests. It is short, since
// every test holds the reads it wants slow at the store until it lets them go,
// rather than racing a clock.
const hedgeDelay = 20 * time.Millisecond

// waitFor fails the test unless ch is closed within a few seconds, what saying
// what was waited for.
func waitFor(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()

	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// stopped returns a channel closed when the test ends. A read a test holds at a
// store waits on it too, so that it is let go whatever the test got to, and the
// store can close. Call it once the store is started: cleanups run last first,
// so it is closed before the store is.
func stopped(t *testing.T) <-chan struct{} {
	t.Helper()

	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })

	return stop
}

// hold blocks until one of chans is closed. The goroutine watching each one ends
// with it.
func hold(chans ...<-chan struct{}) {
	var once sync.Once
	done := make(chan struct{})

	for _, ch := range chans {
		go func() {
			select {
			case <-ch:
				once.Do(func() { close(done) })
			case <-done:
			}
		}()
	}

	<-done
}

// assertHedge asserts what the span of the one range read rec holds says of its
// hedge: whether one was sent and, when one was, whether its answer was the one
// returned.
func assertHedge(t *testing.T, rec *servicetest.Recorder, sent, answered bool) {
	t.Helper()

	span := spanNamed(t, rec, "Bucket: ReadRange")

	got, ok := attributeOf(span, attrKeyHedgeSent)
	require.True(t, ok, "the span says nothing of a hedge")
	assert.Equal(t, sent, got.AsBool(), "bucket.hedge.sent")

	got, ok = attributeOf(span, attrKeyHedgeAnswered)
	if !sent {
		assert.False(t, ok, "bucket.hedge.answered is set although no hedge was sent")
		return
	}

	require.True(t, ok, "bucket.hedge.answered is not set although a hedge was sent")
	assert.Equal(t, answered, got.AsBool(), "bucket.hedge.answered")
}

// TestHedge_TheHedgeAnswersForASlowRead pins the point of hedging: a read that
// has not completed after HedgeAfter is sent a second time, the second answers,
// and the first is cancelled rather than left running.
func TestHedge_TheHedgeAnswersForASlowRead(t *testing.T) {
	store := newFakeS3(t)
	store.put("blob", rangeBlob)
	stop := stopped(t)

	firstCancelled := make(chan struct{})
	store.onRead(func(n int, _ http.ResponseWriter, req *http.Request) bool {
		if n == 1 {
			hold(req.Context().Done(), stop)
			close(firstCancelled)

			return true
		}

		return false
	})

	b, rec := connectS3(t, store, Config{HedgeAfter: hedgeDelay})

	data, err := b.ReadRange(t.Context(), "blob", 2, 3)
	require.NoError(t, err)
	assert.Equal(t, "234", string(data))

	waitFor(t, firstCancelled, "the first read to be cancelled")

	reads, _ := store.readCounts()
	assert.Equal(t, 2, reads)
	assertHedge(t, rec, true, true)
	assert.Equal(t, []string{"ReadRange=ok"}, outcomes(t, rec))
}

// TestHedge_NoHedgeForAReadInTime pins that a read completing before HedgeAfter
// is sent once.
func TestHedge_NoHedgeForAReadInTime(t *testing.T) {
	store := newFakeS3(t)
	store.put("blob", rangeBlob)

	b, rec := connectS3(t, store, Config{HedgeAfter: time.Minute})

	data, err := b.ReadRange(t.Context(), "blob", 0, 4)
	require.NoError(t, err)
	assert.Equal(t, "0123", string(data))

	reads, _ := store.readCounts()
	assert.Equal(t, 1, reads)
	assertHedge(t, rec, false, false)
}

// TestHedge_TheFirstReadAnswersAfterTheHedge pins that the first read to answer
// wins whichever it is: here the first one, once the hedge is under way, which is
// then cancelled.
func TestHedge_TheFirstReadAnswersAfterTheHedge(t *testing.T) {
	store := newFakeS3(t)
	store.put("blob", rangeBlob)
	stop := stopped(t)

	hedgeArrived := make(chan struct{})
	hedgeCancelled := make(chan struct{})
	store.onRead(func(n int, _ http.ResponseWriter, req *http.Request) bool {
		if n == 1 {
			hold(hedgeArrived, stop)
			return false
		}

		close(hedgeArrived)
		hold(req.Context().Done(), stop)
		close(hedgeCancelled)

		return true
	})

	b, rec := connectS3(t, store, Config{HedgeAfter: hedgeDelay})

	data, err := b.ReadRange(t.Context(), "blob", 5, 5)
	require.NoError(t, err)
	assert.Equal(t, "56789", string(data))

	waitFor(t, hedgeCancelled, "the hedge to be cancelled")
	assertHedge(t, rec, true, false)
}

// TestHedge_OneHedgeAtMost pins that a read sends one hedge, however long both
// reads take.
func TestHedge_OneHedgeAtMost(t *testing.T) {
	store := newFakeS3(t)
	store.put("blob", rangeBlob)
	stop := stopped(t)

	release := make(chan struct{})
	arrived := make(chan struct{}, 10)
	store.onRead(func(_ int, _ http.ResponseWriter, req *http.Request) bool {
		arrived <- struct{}{}
		hold(release, req.Context().Done(), stop)

		return false
	})

	b, rec := connectS3(t, store, Config{HedgeAfter: hedgeDelay})

	done := make(chan struct{})
	go func() {
		defer close(done)

		data, err := b.ReadRange(t.Context(), "blob", 0, 2)
		assert.NoError(t, err)
		assert.Equal(t, "01", string(data))
	}()

	<-arrived
	<-arrived
	time.Sleep(10 * hedgeDelay)

	reads, _ := store.readCounts()
	assert.Equal(t, 2, reads, "a read sent more than one hedge")

	close(release)
	waitFor(t, done, "the read to return")

	// Either read may answer first once both are let go: the span says which.
	span := spanNamed(t, rec, "Bucket: ReadRange")
	sent, _ := attributeOf(span, attrKeyHedgeSent)
	assert.True(t, sent.AsBool())
	_, ok := attributeOf(span, attrKeyHedgeAnswered)
	assert.True(t, ok)
}

// TestHedge_TheHedgeAnswersWhenTheFirstReadFails pins that a failure does not end
// the race: the read still under way may yet answer, and does.
func TestHedge_TheHedgeAnswersWhenTheFirstReadFails(t *testing.T) {
	store := newFakeS3(t)
	store.put("blob", rangeBlob)
	stop := stopped(t)

	hedgeArrived := make(chan struct{})
	firstFailed := make(chan struct{})
	store.onRead(func(n int, rw http.ResponseWriter, _ *http.Request) bool {
		if n == 1 {
			hold(hedgeArrived, stop)
			writeS3Error(rw, http.StatusForbidden)
			close(firstFailed)

			return true
		}

		close(hedgeArrived)
		hold(firstFailed, stop)

		return false
	})

	b, rec := connectS3(t, store, Config{HedgeAfter: hedgeDelay})

	data, err := b.ReadRange(t.Context(), "blob", 1, 2)
	require.NoError(t, err)
	assert.Equal(t, "12", string(data))

	assertHedge(t, rec, true, true)
	assert.Equal(t, codes.Unset, spanNamed(t, rec, "Bucket: ReadRange").Status().Code)
}

// TestHedge_NeitherAnswers pins that when both reads fail, the first read's
// failure is the one returned and recorded.
func TestHedge_NeitherAnswers(t *testing.T) {
	store := newFakeS3(t)
	store.put("blob", rangeBlob)
	stop := stopped(t)

	hedgeArrived := make(chan struct{})
	store.onRead(func(n int, rw http.ResponseWriter, _ *http.Request) bool {
		if n == 1 {
			hold(hedgeArrived, stop)
			writeS3Error(rw, http.StatusForbidden)

			return true
		}

		close(hedgeArrived)

		rw.Header().Set("Content-Type", "application/xml")
		rw.WriteHeader(http.StatusBadRequest)
		_, _ = rw.Write([]byte(`<Error><Code>InvalidRequest</Code><Message>Invalid request</Message></Error>`))

		return true
	})

	b, rec := connectS3(t, store, Config{HedgeAfter: hedgeDelay})

	_, err := b.ReadRange(t.Context(), "blob", 1, 2)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "AccessDenied")
	assert.NotContains(t, err.Error(), "InvalidRequest")

	assertHedge(t, rec, true, false)
	assert.Equal(t, codes.Error, spanNamed(t, rec, "Bucket: ReadRange").Status().Code)
}

// TestHedge_AMissingBlobEndsTheRace pins that a missing blob is an answer, as it
// is everywhere else in the package: the read that finds it out first ends the
// race, rather than the other being waited for.
func TestHedge_AMissingBlobEndsTheRace(t *testing.T) {
	store := newFakeS3(t)
	stop := stopped(t)

	firstCancelled := make(chan struct{})
	store.onRead(func(n int, _ http.ResponseWriter, req *http.Request) bool {
		if n == 1 {
			hold(req.Context().Done(), stop)
			close(firstCancelled)

			return true
		}

		return false
	})

	b, rec := connectS3(t, store, Config{HedgeAfter: hedgeDelay})

	_, err := b.ReadRange(t.Context(), "missing", 0, 1)
	assert.True(t, IsNotFound(err), "ReadRange(missing) err=%v", err)

	waitFor(t, firstCancelled, "the first read to be cancelled")
	assertHedge(t, rec, true, true)
	assert.Equal(t, codes.Unset, spanNamed(t, rec, "Bucket: ReadRange").Status().Code)
}

// TestHedge_SkippedWithoutAFreeSlot pins that a hedge never waits for a slot:
// with the cap reached, the slow read goes on alone.
func TestHedge_SkippedWithoutAFreeSlot(t *testing.T) {
	store := newFakeS3(t)
	store.put("blob", rangeBlob)
	stop := stopped(t)

	release := make(chan struct{})
	arrived := make(chan struct{}, 10)
	store.onRead(func(_ int, _ http.ResponseWriter, _ *http.Request) bool {
		arrived <- struct{}{}
		hold(release, stop)

		return false
	})

	b, rec := connectS3(t, store, Config{HedgeAfter: hedgeDelay, MaxConcurrentRangeReads: 1})

	done := make(chan struct{})
	go func() {
		defer close(done)

		data, err := b.ReadRange(t.Context(), "blob", 0, 3)
		assert.NoError(t, err)
		assert.Equal(t, "012", string(data))
	}()

	<-arrived
	time.Sleep(10 * hedgeDelay)

	reads, _ := store.readCounts()
	assert.Equal(t, 1, reads, "a hedge was sent without a free slot")

	close(release)
	waitFor(t, done, "the read to return")
	assertHedge(t, rec, false, false)
}

// TestHedge_TheHedgeHoldsASlot pins that a hedge counts against the cap: with a
// read and its hedge holding both slots, a second read waits until they are done.
func TestHedge_TheHedgeHoldsASlot(t *testing.T) {
	store := newFakeS3(t)
	store.put("blob", rangeBlob)
	stop := stopped(t)

	release := make(chan struct{})
	arrived := make(chan struct{}, 10)
	store.onRead(func(n int, _ http.ResponseWriter, req *http.Request) bool {
		arrived <- struct{}{}
		if n <= 2 {
			hold(release, req.Context().Done(), stop)
		}

		return false
	})

	b, _ := connectS3(t, store, Config{HedgeAfter: hedgeDelay, MaxConcurrentRangeReads: 2})

	first := make(chan struct{})
	go func() {
		defer close(first)

		data, err := b.ReadRange(t.Context(), "blob", 0, 3)
		assert.NoError(t, err)
		assert.Equal(t, "012", string(data))
	}()

	<-arrived
	<-arrived

	second := make(chan struct{})
	go func() {
		defer close(second)

		data, err := b.ReadRange(t.Context(), "blob", 3, 3)
		assert.NoError(t, err)
		assert.Equal(t, "345", string(data))
	}()

	time.Sleep(10 * hedgeDelay)

	reads, _ := store.readCounts()
	assert.Equal(t, 2, reads, "a read was sent while a read and its hedge held every slot")

	close(release)
	waitFor(t, first, "the first read to return")
	waitFor(t, second, "the second read to return")

	reads, _ = store.readCounts()
	assert.Equal(t, 3, reads)
}
