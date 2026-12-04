package rest

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveRouteOptions(t *testing.T) {
	testcases := []struct {
		name     string
		config   time.Duration
		opts     []RouteOption
		expected time.Duration
	}{
		{
			name:     "no options falls back to the config default",
			config:   30 * time.Second,
			opts:     nil,
			expected: 30 * time.Second,
		},
		{
			name:     "no options and no default leaves the route unbounded",
			config:   0,
			opts:     nil,
			expected: 0,
		},
		{
			name:     "WithTimeout overrides the config default upwards",
			config:   30 * time.Second,
			opts:     []RouteOption{WithTimeout(55 * time.Second)},
			expected: 55 * time.Second,
		},
		{
			name:     "WithTimeout overrides the config default downwards",
			config:   30 * time.Second,
			opts:     []RouteOption{WithTimeout(2 * time.Second)},
			expected: 2 * time.Second,
		},
		{
			name:     "WithoutTimeout waives the config default",
			config:   30 * time.Second,
			opts:     []RouteOption{WithoutTimeout()},
			expected: 0,
		},
		{
			name:     "the last option wins",
			config:   30 * time.Second,
			opts:     []RouteOption{WithoutTimeout(), WithTimeout(5 * time.Second)},
			expected: 5 * time.Second,
		},
		{
			name:     "a nil option is skipped",
			config:   30 * time.Second,
			opts:     []RouteOption{nil, WithTimeout(5 * time.Second), nil},
			expected: 5 * time.Second,
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			r := &rest{config: &Config{RequestTimeout: tc.config}}

			assert.Equal(t, tc.expected, r.resolveRouteOptions(tc.opts).timeout)
		})
	}
}

// deadlineFor registers handler at path under opts, serves one request against
// it, and reports the deadline the handler observed on its request context.
func deadlineFor(t *testing.T, config time.Duration, opts ...RouteOption) (time.Time, bool) {
	t.Helper()

	api, _ := newTestREST(t, Config{RequestTimeout: config})

	var deadline time.Time
	var ok bool
	api.GET("/budgeted", func(_ http.ResponseWriter, req *http.Request) {
		deadline, ok = req.Context().Deadline()
	}, opts...)

	serve(api.Handler(), http.MethodGet, "/budgeted", nil)

	return deadline, ok
}

func TestRoute_ConfigRequestTimeout_AppliesToPlainRoute(t *testing.T) {
	deadline, ok := deadlineFor(t, 30*time.Second)

	require.True(t, ok, "handler should observe a deadline")
	assert.WithinDuration(t, time.Now().Add(30*time.Second), deadline, time.Second)
}

func TestRoute_WithTimeout_OverridesConfigRequestTimeout(t *testing.T) {
	deadline, ok := deadlineFor(t, 30*time.Second, WithTimeout(55*time.Second))

	require.True(t, ok, "handler should observe a deadline")
	assert.WithinDuration(t, time.Now().Add(55*time.Second), deadline, time.Second)
}

func TestRoute_WithoutTimeout_LeavesNoDeadline(t *testing.T) {
	_, ok := deadlineFor(t, 30*time.Second, WithoutTimeout())

	assert.False(t, ok, "a waived budget must leave the context deadline-free")
}

// A zero RequestTimeout with no route options is the shape every API had before
// budgets existed, so it must still reach the handler untouched.
func TestRoute_NoBudget_LeavesNoDeadline(t *testing.T) {
	_, ok := deadlineFor(t, 0)

	assert.False(t, ok, "an unconfigured API must not deadline its routes")
}

func TestRoute_Budget_CancelsHandlerContextWhenSpent(t *testing.T) {
	api, _ := newTestREST(t, Config{})

	var err error
	api.GET("/slow", func(_ http.ResponseWriter, req *http.Request) {
		<-req.Context().Done()
		err = req.Context().Err()
	}, WithTimeout(10*time.Millisecond))

	serve(api.Handler(), http.MethodGet, "/slow", nil)

	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

// The budget must be released as soon as the handler returns, so a fast handler
// on a generous budget does not hold a timer for the whole duration.
func TestRoute_Budget_CancelsOnceHandlerReturns(t *testing.T) {
	api, _ := newTestREST(t, Config{})

	var ctx context.Context
	api.GET("/fast", func(_ http.ResponseWriter, req *http.Request) {
		ctx = req.Context()
	}, WithTimeout(time.Hour))

	serve(api.Handler(), http.MethodGet, "/fast", nil)

	require.NotNil(t, ctx)
	assert.ErrorIs(t, ctx.Err(), context.Canceled)
}

// The three options that set a route's time are alternatives: the last one given
// decides both the route's budget and whether it is a stream.
func TestResolveRouteOptions_Stream(t *testing.T) {
	testcases := []struct {
		name    string
		opts    []RouteOption
		timeout time.Duration
		open    time.Duration
	}{
		{
			name:    "WithStream bounds the open and waives the config default",
			opts:    []RouteOption{WithStream(5 * time.Second)},
			timeout: 0,
			open:    5 * time.Second,
		},
		{
			name:    "WithTimeout after WithStream makes the route no stream",
			opts:    []RouteOption{WithStream(5 * time.Second), WithTimeout(2 * time.Second)},
			timeout: 2 * time.Second,
			open:    0,
		},
		{
			name:    "WithoutTimeout after WithStream bounds nothing",
			opts:    []RouteOption{WithStream(5 * time.Second), WithoutTimeout()},
			timeout: 0,
			open:    0,
		},
		{
			name:    "WithStream after WithTimeout makes the route a stream",
			opts:    []RouteOption{WithTimeout(2 * time.Second), WithStream(5 * time.Second)},
			timeout: 0,
			open:    5 * time.Second,
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			r := &rest{config: &Config{RequestTimeout: 30 * time.Second}}

			resolved := r.resolveRouteOptions(tc.opts)
			assert.Equal(t, tc.timeout, resolved.timeout, "timeout")
			assert.Equal(t, tc.open, resolved.openTimeout, "openTimeout")
		})
	}
}

// streamGiveUp is how long a test of WithStream waits on a context before it
// gives up, far past any open these tests set, so a bound that never applies
// fails the test rather than hangs it.
const streamGiveUp = 5 * time.Second

// waitFor waits for ctx to end, or gives up after streamGiveUp.
func waitFor(ctx context.Context) {
	select {
	case <-ctx.Done():
	case <-time.After(streamGiveUp):
	}
}

// A store that does not answer holds a stream's middleware for the open's bound
// and no longer: the read is cancelled once it is spent, the middleware answers,
// and the handler is never reached.
func TestRoute_WithStream_BoundsWhatRunsAheadOfTheHandler(t *testing.T) {
	api, _ := newTestREST(t, Config{})

	var cause error
	authenticate := func(http.Handler) http.Handler {
		return http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
			waitFor(req.Context())
			cause = context.Cause(req.Context())
			rw.WriteHeader(http.StatusServiceUnavailable)
		})
	}

	reached := false
	api.GET("/events", func(http.ResponseWriter, *http.Request) {
		reached = true
	}, WithStream(20*time.Millisecond), WithPreValidation(authenticate))

	started := time.Now()
	rw := serve(api.Handler(), http.MethodGet, "/events", nil)

	assert.ErrorIs(t, cause, context.DeadlineExceeded)
	assert.Less(t, time.Since(started), streamGiveUp, "the open was never bounded")
	assert.Equal(t, http.StatusServiceUnavailable, rw.Code)
	assert.False(t, reached, "the handler ran behind a middleware that refused the request")
}

// streamValueKey is a value a middleware of these tests sets ahead of the handler.
type streamValueKey struct{}

// The handler of a stream runs long past its open's bound, under a context that
// has not ended and carries no deadline, with every value set ahead of it, and
// what it writes reaches the client.
func TestRoute_WithStream_ReleasesTheHandler(t *testing.T) {
	api, _ := newTestREST(t, Config{RequestTimeout: time.Hour})

	authenticate := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
			next.ServeHTTP(rw, req.WithContext(context.WithValue(req.Context(), streamValueKey{}, "caller")))
		})
	}

	const open = 20 * time.Millisecond

	var (
		err         error
		hasDeadline bool
		id          string
		caller      any
	)
	api.GET("/things/:id/events", func(rw http.ResponseWriter, req *http.Request) {
		time.Sleep(5 * open)

		err = req.Context().Err()
		_, hasDeadline = req.Context().Deadline()
		id, _ = ParamFromContext(req.Context(), "id")
		caller = req.Context().Value(streamValueKey{})

		rw.WriteHeader(http.StatusTeapot)
	}, WithStream(open), WithPreValidation(authenticate))

	rw := serve(api.Handler(), http.MethodGet, "/things/42/events", nil)

	assert.Equal(t, http.StatusTeapot, rw.Code)
	assert.NoError(t, err, "the handler's context ended with the open's bound")
	assert.False(t, hasDeadline, "a stream's handler runs under no deadline")
	assert.Equal(t, "42", id, "the route's parameters")
	assert.Equal(t, "caller", caller, "a value a middleware set ahead of the handler")
}

// A stream's handler is told when its request ends, with the request's own cause,
// as the server ends it when the client leaves or the service stops.
func TestRoute_WithStream_HandlerEndsWithItsRequest(t *testing.T) {
	api, _ := newTestREST(t, Config{})

	waiting := make(chan struct{})
	var cause error
	api.GET("/events", func(_ http.ResponseWriter, req *http.Request) {
		close(waiting)
		waitFor(req.Context())
		cause = context.Cause(req.Context())
	}, WithStream(time.Second))

	left := errors.New("the client left")
	ctx, leave := context.WithCancelCause(t.Context())
	t.Cleanup(func() { leave(nil) })

	served := make(chan struct{})
	go func() {
		defer close(served)
		api.Handler().ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, http.MethodGet, "/events", nil))
	}()

	select {
	case <-waiting:
	case <-time.After(streamGiveUp):
		t.Fatal("the handler was never reached")
	}

	leave(left)
	<-served

	assert.ErrorIs(t, cause, left)
}

// The context a stream's handler is released to ends once the handler returns, as
// a route's budget does.
func TestRoute_WithStream_EndsOnceHandlerReturns(t *testing.T) {
	api, _ := newTestREST(t, Config{})

	var ctx context.Context
	api.GET("/events", func(_ http.ResponseWriter, req *http.Request) {
		ctx = req.Context()
	}, WithStream(time.Hour))

	serve(api.Handler(), http.MethodGet, "/events", nil)

	require.NotNil(t, ctx)
	assert.ErrorIs(t, ctx.Err(), context.Canceled)
}

// Every method resolves options through the same seam, so each one must carry them.
func TestRoute_EveryMethodCarriesOptions(t *testing.T) {
	testcases := []struct {
		method   string
		register func(r Router, path string, handler http.HandlerFunc, opts ...RouteOption)
	}{
		{http.MethodGet, Router.GET},
		{http.MethodHead, Router.HEAD},
		{http.MethodPost, Router.POST},
		{http.MethodPut, Router.PUT},
		{http.MethodPatch, Router.PATCH},
		{http.MethodDelete, Router.DELETE},
		{http.MethodOptions, Router.OPTIONS},
	}

	for _, tc := range testcases {
		t.Run(tc.method, func(t *testing.T) {
			api, _ := newTestREST(t, Config{})

			var ok bool
			tc.register(api, "/verb", func(_ http.ResponseWriter, req *http.Request) {
				_, ok = req.Context().Deadline()
			}, WithTimeout(30*time.Second))

			serve(api.Handler(), tc.method, "/verb", nil)

			assert.True(t, ok, "handler should observe a deadline")
		})
	}
}
