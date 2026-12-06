package httpclient

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mountaya/helix.go/service/servicetest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// hedgeDelay is the Config.HedgeAfter of the hedging tests. It is short, since
// every test holds the requests it wants slow at the server until it lets them
// go, rather than racing a clock.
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

// closeAtEnd closes stop when the test ends. A request a test holds at a server
// waits on stop too, so that it is let go whatever the test got to, and the
// server can close. Make stop before the servers, so that their handlers see it,
// and call closeAtEnd after them: cleanups run last first, so it is closed
// before they are.
func closeAtEnd(t *testing.T, stop chan struct{}) {
	t.Helper()

	t.Cleanup(func() { close(stop) })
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

// connectRecorded connects a client to endpoints through cfg, with its telemetry
// recorded.
func connectRecorded(t *testing.T, endpoints []string, cfg Config) (*connection, *servicetest.Recorder) {
	t.Helper()

	svc, rec := servicetest.New(t)

	cfg.Endpoints = endpoints
	client, err := Connect(t.Context(), svc, cfg)
	require.NoError(t, err)

	return client.(*connection), rec
}

// readBody reads resp's body whole, closes it, and returns it.
func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()

	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	return string(body)
}

// spanAttribute returns the value of key on the operation span of the one
// request rec holds, and whether it is set.
func spanAttribute(t *testing.T, rec *servicetest.Recorder, key attribute.Key) (attribute.Value, bool) {
	t.Helper()

	return attributeOf(operationOf(t, rec.Spans()), key)
}

// assertHedge asserts what the operation span of the one request rec holds says
// of its hedge: whether one was sent and, when one was, whether its response is
// the one returned.
func assertHedge(t *testing.T, rec *servicetest.Recorder, sent, answered bool) {
	t.Helper()

	got, ok := spanAttribute(t, rec, attrKeyHedgeSent)
	require.True(t, ok, "the span says nothing of a hedge")
	assert.Equal(t, sent, got.AsBool(), "httpclient.hedge.sent")

	got, ok = spanAttribute(t, rec, attrKeyHedgeAnswered)
	if !sent {
		assert.False(t, ok, "httpclient.hedge.answered is set although no hedge was sent")
		return
	}

	require.True(t, ok, "httpclient.hedge.answered is not set although a hedge was sent")
	assert.Equal(t, answered, got.AsBool(), "httpclient.hedge.answered")
}

// assertAttempts asserts how many attempts the operation span of the one request
// rec holds counts, and which endpoint it says answered.
func assertAttempts(t *testing.T, rec *servicetest.Recorder, attempts int64, endpoint string) {
	t.Helper()

	got, ok := spanAttribute(t, rec, attrKeyAttempts)
	require.True(t, ok)
	assert.Equal(t, attempts, got.AsInt64(), "httpclient.attempts")

	got, ok = spanAttribute(t, rec, attrKeyEndpoint)
	require.True(t, ok)
	assert.Equal(t, endpoint, got.AsString(), "httpclient.endpoint")
}

// TestHedge_TheHedgeAnswersForASlowEndpoint pins the point of hedging: an
// attempt without response headers after HedgeAfter is duplicated to the next
// endpoint, which answers, and the first is cancelled rather than left running.
func TestHedge_TheHedgeAnswersForASlowEndpoint(t *testing.T) {
	slowCancelled := make(chan struct{})
	stop := make(chan struct{})

	slow, slowHits := newServer(t, func(_ http.ResponseWriter, req *http.Request) {
		hold(req.Context().Done(), stop)
		close(slowCancelled)
	})
	fast, fastHits := newServer(t, func(rw http.ResponseWriter, _ *http.Request) {
		_, _ = rw.Write([]byte("fast"))
	})
	closeAtEnd(t, stop)

	conn, rec := connectRecorded(t, []string{slow, fast}, Config{HedgeAfter: hedgeDelay})

	resp, err := conn.Get(t.Context(), "/")
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "fast", readBody(t, resp))

	waitFor(t, slowCancelled, "the slow attempt to be cancelled")
	assert.Equal(t, int64(1), slowHits.Load())
	assert.Equal(t, int64(1), fastHits.Load())

	assertHedge(t, rec, true, true)
	assertAttempts(t, rec, 2, fast)
	assert.Equal(t, []string{"ok"}, outcomes(t, rec))
}

// TestHedge_ASingleEndpointIsHedgedToItself pins the hedge of a client with one
// endpoint: it goes to that same endpoint.
func TestHedge_ASingleEndpointIsHedgedToItself(t *testing.T) {
	firstCancelled := make(chan struct{})
	stop := make(chan struct{})
	var n atomic.Int64

	url, hits := newServer(t, func(rw http.ResponseWriter, req *http.Request) {
		if n.Add(1) == 1 {
			hold(req.Context().Done(), stop)
			close(firstCancelled)

			return
		}

		_, _ = rw.Write([]byte("second"))
	})
	closeAtEnd(t, stop)

	conn, rec := connectRecorded(t, []string{url}, Config{HedgeAfter: hedgeDelay})

	resp, err := conn.Get(t.Context(), "/")
	require.NoError(t, err)
	assert.Equal(t, "second", readBody(t, resp))

	waitFor(t, firstCancelled, "the first attempt to be cancelled")
	assert.Equal(t, int64(2), hits.Load())
	assertHedge(t, rec, true, true)
	assertAttempts(t, rec, 2, url)
}

// TestHedge_NoHedgeForAnAnswerInTime pins that an attempt answering before
// HedgeAfter is sent once, and that its body is the caller's to read in full.
func TestHedge_NoHedgeForAnAnswerInTime(t *testing.T) {
	first, firstHits := newServer(t, func(rw http.ResponseWriter, _ *http.Request) {
		_, _ = rw.Write([]byte(strings.Repeat("a", 64<<10)))
	})
	second, secondHits := newStatusServer(t, http.StatusOK)

	conn, rec := connectRecorded(t, []string{first, second}, Config{HedgeAfter: time.Minute})

	resp, err := conn.Get(t.Context(), "/")
	require.NoError(t, err)
	assert.Len(t, readBody(t, resp), 64<<10)

	assert.Equal(t, int64(1), firstHits.Load())
	assert.Equal(t, int64(0), secondHits.Load())
	assertHedge(t, rec, false, false)
	assertAttempts(t, rec, 1, first)
}

// TestHedge_OnlyWhatFailoverAllows pins that a hedge is sent for exactly the
// requests Failover lets the client send again after an endpoint answered, and
// whose body can be produced again: the logic is mayFailover's, not a second one.
func TestHedge_OnlyWhatFailoverAllows(t *testing.T) {
	testcases := []struct {
		name    string
		policy  FailoverPolicy
		request func(t *testing.T) *http.Request
		hedged  bool
	}{
		{
			name:   "idempotent policy hedges a GET",
			policy: FailoverIdempotent,
			request: func(t *testing.T) *http.Request {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
				require.NoError(t, err)

				return req
			},
			hedged: true,
		},
		{
			name:   "idempotent policy keeps a POST",
			policy: FailoverIdempotent,
			request: func(t *testing.T) *http.Request {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader("charge"))
				require.NoError(t, err)

				return req
			},
		},
		{
			name:   "idempotent policy hedges a POST carrying an idempotency key",
			policy: FailoverIdempotent,
			request: func(t *testing.T) *http.Request {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader("charge"))
				require.NoError(t, err)
				req.Header.Set("Idempotency-Key", "k-1")

				return req
			},
			hedged: true,
		},
		{
			name:   "unsent policy keeps a GET",
			policy: FailoverUnsent,
			request: func(t *testing.T) *http.Request {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
				require.NoError(t, err)

				return req
			},
		},
		{
			name:   "always policy hedges a POST",
			policy: FailoverAlways,
			request: func(t *testing.T) *http.Request {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader("charge"))
				require.NoError(t, err)

				return req
			},
			hedged: true,
		},
		{
			name:   "always policy keeps a body that cannot be replayed",
			policy: FailoverAlways,
			request: func(t *testing.T) *http.Request {
				pr, pw := io.Pipe()
				go func() {
					_, _ = pw.Write([]byte("once"))
					_ = pw.Close()
				}()

				req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, "/", pr)
				require.NoError(t, err)

				return req
			},
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})
			stop := make(chan struct{})

			slow, slowHits := newServer(t, func(rw http.ResponseWriter, req *http.Request) {
				_, _ = io.Copy(io.Discard, req.Body)
				hold(release, req.Context().Done(), stop)
				_, _ = rw.Write([]byte("slow"))
			})
			fast, fastHits := newServer(t, func(rw http.ResponseWriter, req *http.Request) {
				body, _ := io.ReadAll(req.Body)
				rw.Header().Set("X-Echo-Body", string(body))
				_, _ = rw.Write([]byte("fast"))
			})
			closeAtEnd(t, stop)

			conn, rec := connectRecorded(t, []string{slow, fast}, Config{HedgeAfter: hedgeDelay, Failover: tc.policy})

			// What the request came back with, its body read and closed where it
			// was sent from.
			type result struct {
				body string
				echo string
				err  error
			}

			req := tc.request(t)

			done := make(chan result, 1)
			go func() {
				resp, err := conn.DoRequest(req)
				if err != nil {
					done <- result{err: err}
					return
				}

				defer resp.Body.Close()

				body, err := io.ReadAll(resp.Body)
				done <- result{body: string(body), echo: resp.Header.Get("X-Echo-Body"), err: err}
			}()

			if !tc.hedged {
				time.Sleep(10 * hedgeDelay)
				assert.Equal(t, int64(0), fastHits.Load(), "a request was hedged that Failover keeps")
				close(release)
			}

			var r result
			select {
			case r = <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for the request")
			}

			require.NoError(t, r.err)

			assert.Equal(t, int64(1), slowHits.Load())
			if tc.hedged {
				assert.Equal(t, "fast", r.body)
				assert.Equal(t, int64(1), fastHits.Load())

				// The hedge carries the request's body, produced again.
				if req.Method != http.MethodGet {
					assert.Equal(t, "charge", r.echo)
				}
			} else {
				assert.Equal(t, "slow", r.body)
				assert.Equal(t, int64(0), fastHits.Load())
			}

			assertHedge(t, rec, tc.hedged, tc.hedged)
		})
	}
}

// TestHedge_OneHedgeAtMost pins that a request sends one hedge, however long its
// attempts take, and however many endpoints there are.
func TestHedge_OneHedgeAtMost(t *testing.T) {
	release := make(chan struct{})
	arrived := make(chan struct{}, 10)
	stop := make(chan struct{})

	handler := func(rw http.ResponseWriter, req *http.Request) {
		arrived <- struct{}{}
		hold(release, req.Context().Done(), stop)
		_, _ = rw.Write([]byte("ok"))
	}

	e0, hits0 := newServer(t, handler)
	e1, hits1 := newServer(t, handler)
	e2, hits2 := newServer(t, handler)
	closeAtEnd(t, stop)

	conn, rec := connectRecorded(t, []string{e0, e1, e2}, Config{HedgeAfter: hedgeDelay})

	done := make(chan struct{})
	go func() {
		defer close(done)

		resp, err := conn.Get(t.Context(), "/")
		if assert.NoError(t, err) {
			assert.Equal(t, "ok", readBody(t, resp))
		}
	}()

	<-arrived
	<-arrived
	time.Sleep(10 * hedgeDelay)

	assert.Equal(t, int64(2), hits0.Load()+hits1.Load()+hits2.Load(), "a request sent more than one hedge")
	assert.Equal(t, int64(0), hits2.Load(), "the hedge went past the next endpoint")

	close(release)
	waitFor(t, done, "the request to return")

	got, _ := spanAttribute(t, rec, attrKeyAttempts)
	assert.Equal(t, int64(2), got.AsInt64())
}

// TestHedge_TheFirstAttemptAnswersAfterTheHedge pins that whichever attempt
// answers first wins: here the first one, once the hedge is under way, which is
// then cancelled.
func TestHedge_TheFirstAttemptAnswersAfterTheHedge(t *testing.T) {
	hedgeArrived := make(chan struct{})
	hedgeCancelled := make(chan struct{})
	stop := make(chan struct{})

	first, _ := newServer(t, func(rw http.ResponseWriter, _ *http.Request) {
		hold(hedgeArrived, stop)
		_, _ = rw.Write([]byte("first"))
	})
	second, _ := newServer(t, func(_ http.ResponseWriter, req *http.Request) {
		close(hedgeArrived)
		hold(req.Context().Done(), stop)
		close(hedgeCancelled)
	})
	closeAtEnd(t, stop)

	conn, rec := connectRecorded(t, []string{first, second}, Config{HedgeAfter: hedgeDelay})

	resp, err := conn.Get(t.Context(), "/")
	require.NoError(t, err)
	assert.Equal(t, "first", readBody(t, resp))

	waitFor(t, hedgeCancelled, "the hedge to be cancelled")
	assertHedge(t, rec, true, false)
	assertAttempts(t, rec, 2, first)
}

// bodyCloses is an http.RoundTripper that sends through http.DefaultTransport
// and counts the response bodies it hands back that are still open.
type bodyCloses struct {
	open atomic.Int64
}

// RoundTrip sends req, and counts the body of its response open until it is
// closed.
func (b *bodyCloses) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		return nil, err
	}

	b.open.Add(1)
	resp.Body = &countedBody{ReadCloser: resp.Body, open: &b.open}

	return resp, nil
}

// countedBody is a response body bodyCloses counts open until it is closed.
type countedBody struct {
	io.ReadCloser
	open   *atomic.Int64
	closed atomic.Bool
}

// Close closes the body, and counts it closed once.
func (b *countedBody) Close() error {
	if b.closed.CompareAndSwap(false, true) {
		b.open.Add(-1)
	}

	return b.ReadCloser.Close()
}

// TestHedge_A5xxDoesNotAnswer pins that a 5xx does not end the race: the other
// attempt may yet answer, and does, while the 5xx it lost to is closed.
func TestHedge_A5xxDoesNotAnswer(t *testing.T) {
	hedgeArrived := make(chan struct{})
	firstFailed := make(chan struct{})
	stop := make(chan struct{})

	first, _ := newServer(t, func(rw http.ResponseWriter, _ *http.Request) {
		hold(hedgeArrived, stop)
		rw.WriteHeader(http.StatusServiceUnavailable)
		_, _ = rw.Write([]byte("down"))
		close(firstFailed)
	})
	second, _ := newServer(t, func(rw http.ResponseWriter, _ *http.Request) {
		close(hedgeArrived)
		hold(firstFailed, stop)
		_, _ = rw.Write([]byte("up"))
	})
	closeAtEnd(t, stop)

	transport := &bodyCloses{}
	conn, rec := connectRecorded(t, []string{first, second}, Config{HedgeAfter: hedgeDelay, Transport: transport})

	resp, err := conn.Get(t.Context(), "/")
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "up", readBody(t, resp))

	assert.Equal(t, int64(0), transport.open.Load(), "a response body was left open")
	assertHedge(t, rec, true, true)
	assertAttempts(t, rec, 2, second)
	assert.Equal(t, codes.Unset, operationOf(t, rec.Spans()).Status().Code)
}

// TestHedge_BothFailThenFailover pins how hedging and failover compose: once the
// attempt and its hedge both failed, the request fails over to the endpoint after
// them — never to the one the hedge already tried — and sends no second hedge.
func TestHedge_BothFailThenFailover(t *testing.T) {
	hedgeArrived := make(chan struct{})
	stop := make(chan struct{})

	e0, hits0 := newServer(t, func(rw http.ResponseWriter, _ *http.Request) {
		hold(hedgeArrived, stop)
		rw.WriteHeader(http.StatusBadGateway)
	})
	e1, hits1 := newServer(t, func(rw http.ResponseWriter, _ *http.Request) {
		close(hedgeArrived)
		rw.WriteHeader(http.StatusServiceUnavailable)
	})
	e2, hits2 := newServer(t, func(rw http.ResponseWriter, _ *http.Request) {
		_, _ = rw.Write([]byte("third"))
	})
	closeAtEnd(t, stop)

	conn, rec := connectRecorded(t, []string{e0, e1, e2}, Config{HedgeAfter: hedgeDelay})

	resp, err := conn.Get(t.Context(), "/")
	require.NoError(t, err)
	assert.Equal(t, "third", readBody(t, resp))

	assert.Equal(t, []int64{1, 1, 1}, []int64{hits0.Load(), hits1.Load(), hits2.Load()})
	assertHedge(t, rec, true, false)
	assertAttempts(t, rec, 3, e2)
}

// TestHedge_EveryLosingBodyIsClosed pins that, whichever attempt answers when
// both come back at once, nothing the other got back is left open.
func TestHedge_EveryLosingBodyIsClosed(t *testing.T) {
	release := make(chan struct{})
	arrived := make(chan struct{}, 2)
	stop := make(chan struct{})

	handler := func(rw http.ResponseWriter, _ *http.Request) {
		arrived <- struct{}{}
		hold(release, stop)
		_, _ = rw.Write([]byte(strings.Repeat("b", 32<<10)))
	}

	e0, _ := newServer(t, handler)
	e1, _ := newServer(t, handler)
	closeAtEnd(t, stop)

	transport := &bodyCloses{}
	conn, _ := connectRecorded(t, []string{e0, e1}, Config{HedgeAfter: hedgeDelay, Transport: transport})

	done := make(chan struct{})
	go func() {
		defer close(done)

		resp, err := conn.Get(t.Context(), "/")
		if assert.NoError(t, err) {
			assert.Len(t, readBody(t, resp), 32<<10)
		}
	}()

	<-arrived
	<-arrived
	close(release)
	waitFor(t, done, "the request to return")

	assert.Equal(t, int64(0), transport.open.Load(), "a response body was left open")
}

// TestHedge_ProbesAreNeverHedged pins that a health check, the default one or a
// custom one, is never hedged: it is not traffic.
func TestHedge_ProbesAreNeverHedged(t *testing.T) {
	stop := make(chan struct{})

	slow, slowHits := newServer(t, func(rw http.ResponseWriter, req *http.Request) {
		select {
		case <-time.After(10 * hedgeDelay):
		case <-stop:
		}

		rw.WriteHeader(http.StatusOK)
	})
	closeAtEnd(t, stop)

	conn := newConn(t, []string{slow}, withHealthPath("/health"), func(cfg *Config) {
		cfg.HedgeAfter = hedgeDelay
	})

	require.NoError(t, dependency{conn: conn}.CheckHealth(t.Context()))
	assert.Equal(t, int64(1), slowHits.Load())
}

// TestHedge_SpanAttributesOnlyWhenHedging pins that a client that does not hedge
// says nothing of hedging: its telemetry is what it was before hedging existed.
func TestHedge_SpanAttributesOnlyWhenHedging(t *testing.T) {
	url, _ := newStatusServer(t, http.StatusOK)

	conn, rec := connectRecorded(t, []string{url}, Config{})

	resp, err := conn.Get(t.Context(), "/")
	require.NoError(t, err)
	drainClose(resp)

	for _, span := range rec.Spans() {
		assertNoHedgeAttributes(t, span)
	}
}

// assertNoHedgeAttributes fails the test when span says anything of hedging.
func assertNoHedgeAttributes(t *testing.T, span sdktrace.ReadOnlySpan) {
	t.Helper()

	for _, attr := range span.Attributes() {
		assert.NotContains(t, string(attr.Key), "hedge", "span %q", span.Name())
	}
}
