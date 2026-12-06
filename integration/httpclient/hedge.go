package httpclient

import (
	"context"
	"net/http"
	"sync"
	"time"
)

// attemptResult is what one attempt came back with: a response, its body still
// to be read or closed, or a transport error.
type attemptResult struct {

	// endpoint is where the attempt was sent.
	endpoint *endpoint

	resp *http.Response
	err  error

	// hedge is true for the duplicate a hedge sent, and false for the attempt it
	// duplicated.
	hedge bool
}

// hedgeOutcome is what came of hedging a request (Config.HedgeAfter).
type hedgeOutcome struct {

	// sent is true once a hedge was sent, which a request does once at most.
	sent bool

	// answered is true when the response returned is the hedge's.
	answered bool

	// to is the endpoint the hedge was sent to, which the request does not fail
	// over to again: it has been tried. Nil when no hedge was sent.
	to *endpoint
}

// hedgeTarget returns the endpoint a hedge of the attempt sent to the endpoint
// at index at goes to: the next one in the rotation that has not asked to be left
// alone, or that same endpoint when there is no other.
func (conn *connection) hedgeTarget(at int, now time.Time) *endpoint {
	count := len(conn.endpoints)
	for i := 1; i < count; i++ {
		if e := conn.endpoints[(at+i)%count]; !e.paused(now) {
			return e
		}
	}

	return conn.endpoints[at]
}

// hedgedResult is an attemptResult along with the cancel function of the context
// the attempt ran under.
type hedgedResult struct {
	attemptResult
	cancel context.CancelFunc
}

// hedgedAttempt sends req to e and, when no response headers have come back
// after Config.HedgeAfter and a slot is free under Config.MaxConcurrentRequests,
// sends a duplicate of it to alt. A hedge never waits for a slot: when none is
// free, none is sent. first is as for attempt, and applies to the attempt to e:
// the hedge always sends a copy of the body from req.GetBody.
//
// The first attempt to come back with a status below 500 answers the request. It
// returns the attempts that ended, in the order they did: the failures first — a
// 5xx response, or a transport error — then the one that answered, when one did.
// An attempt still under way by then is cancelled, waited for, and its body
// closed: it is not returned.
//
// Every attempt runs under a context of its own, which a response returned keeps
// until its body is closed or read to its end: cancelling it any sooner would
// cut the body short. Both attempts have ended when it returns, and the hedge's
// slot is free again.
func (conn *connection) hedgedAttempt(ctx context.Context, e, alt *endpoint, req *http.Request, first bool) ([]attemptResult, hedgeOutcome) {
	var (
		wg      sync.WaitGroup
		results = make(chan hedgedResult, 2)
		running = make(map[bool]context.CancelFunc, 2)
		hedge   hedgeOutcome
		ended   []attemptResult
	)

	send := func(target *endpoint, first, isHedge bool) {
		ctx, cancel := context.WithCancel(ctx)
		running[isHedge] = cancel

		wg.Go(func() {
			//nolint:bodyclose // Handed over on results: hedgedAttempt returns it, or closes it.
			resp, err := conn.attempt(ctx, target, req, first)
			results <- hedgedResult{endpoint: target, resp: resp, err: err, hedge: isHedge, cancel: cancel}
		})
	}

	send(e, first, false)

	timer := time.NewTimer(conn.hedgeAfter)
	defer timer.Stop()

	delay := timer.C
	for len(running) > 0 {
		var r hedgedResult
		select {
		case r = <-results:
		case <-delay:
			delay = nil

			// An attempt that answered as the delay ran out is taken rather than
			// hedged.
			select {
			case r = <-results:
			default:
				if conn.slots.tryAcquire() {
					hedge = hedgeOutcome{sent: true, to: alt}
					send(alt, false, true)
				}

				continue
			}
		}

		delete(running, r.hedge)

		if r.err != nil {
			r.cancel()
			ended = append(ended, r.attemptResult)

			continue
		}

		// From here the attempt's context is its response's, and ends with its
		// body.
		r.resp = withRelease(r.resp, r.cancel) //nolint:bodyclose // Returned in ended, whose caller closes it.
		ended = append(ended, r.attemptResult)

		if r.resp.StatusCode < http.StatusInternalServerError {
			hedge.answered = r.hedge
			break
		}
	}

	// What is still under way lost: it is cancelled, waited for, and whatever it
	// got back closed.
	for _, cancel := range running {
		cancel()
	}

	wg.Wait()
	close(results)

	for r := range results {
		r.cancel()
		drainClose(r.resp)
	}

	if hedge.sent {
		conn.slots.release()
	}

	return ended, hedge
}
