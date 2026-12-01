package integration

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/mountaya/helix.go/errorstack"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteSuccess(t *testing.T) {
	// Every 2xx HTTP-layer success uses the same envelope ({"data":null}) so the
	// wire shape stays identical across transports. The status code carries the
	// OK/Created/etc. distinction.
	for _, status := range []int{http.StatusOK, http.StatusCreated} {
		rw := httptest.NewRecorder()

		WriteSuccess(rw, status)

		assert.Equal(t, status, rw.Code)
		assert.Equal(t, "application/json", rw.Header().Get("Content-Type"))
		assert.JSONEq(t, `{"data":null}`, rw.Body.String())
	}
}

func TestWriteError(t *testing.T) {
	testcases := map[string]struct {
		status int
		code   string
	}{
		"404": {status: http.StatusNotFound, code: errorstack.CodeNotFound},
		"405": {status: http.StatusMethodNotAllowed, code: errorstack.CodeMethodNotAllowed},
		"503": {status: http.StatusServiceUnavailable, code: errorstack.CodeServiceUnavailable},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			rw := httptest.NewRecorder()

			WriteError(rw, httptest.NewRequest(http.MethodGet, "/", nil), tc.status)

			assert.Equal(t, tc.status, rw.Code)
			assert.Equal(t, "application/json", rw.Header().Get("Content-Type"))

			var body struct {
				Errors []errorstack.Entry `json:"errors"`
			}
			require.NoError(t, json.Unmarshal(rw.Body.Bytes(), &body))
			require.Len(t, body.Errors, 1)
			assert.NotEmpty(t, body.Errors[0].Message)
			assert.Equal(t, tc.code, body.Errors[0].Extensions["code"])
		})
	}
}

func TestHTTPProbes_Liveness(t *testing.T) {
	rw := httptest.NewRecorder()

	// Liveness never consults health: restarting the container does not fix a
	// database that is down.
	HTTPProbes{CheckHealth: func(context.Context) error { return errors.New("down") }}.
		HandleLiveness(rw, httptest.NewRequest(http.MethodGet, PathLiveness, nil))

	assert.Equal(t, http.StatusOK, rw.Code)
	assert.JSONEq(t, `{"data":null}`, rw.Body.String())
}

func TestHTTPProbes_Readiness(t *testing.T) {
	unhealthy := errorstack.New("Integration is not in a healthy state",
		errorstack.WithCode(errorstack.CodeServiceUnavailable),
		errorstack.WithPath("dependency", "primary"),
		errorstack.WithExtension("reason", "Dial tcp 10.0.0.12:5432: connection refused"),
	)

	testcases := map[string]struct {
		probes HTTPProbes
		status int
		body   string
	}{
		"no health check reports ready": {
			probes: HTTPProbes{},
			status: http.StatusOK,
		},
		"healthy": {
			probes: HTTPProbes{CheckHealth: func(context.Context) error { return nil }},
			status: http.StatusOK,
		},
		"unhealthy says nothing about why": {
			probes: HTTPProbes{CheckHealth: func(context.Context) error { return unhealthy }},
			status: http.StatusServiceUnavailable,
			body:   `{"errors":[{"message":"Service is temporarily unavailable","extensions":{"code":"SERVICE_UNAVAILABLE"}}]}`,
		},
		"custom readiness wins": {
			probes: HTTPProbes{
				CheckHealth: func(context.Context) error { return unhealthy },
				Readiness:   func(*http.Request) int { return http.StatusOK },
			},
			status: http.StatusOK,
		},
		"custom readiness may refuse": {
			probes: HTTPProbes{Readiness: func(*http.Request) int { return http.StatusServiceUnavailable }},
			status: http.StatusServiceUnavailable,
		},
		"custom readiness returning no status does not panic": {
			probes: HTTPProbes{Readiness: func(*http.Request) int { return 0 }},
			status: http.StatusInternalServerError,
		},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			rw := httptest.NewRecorder()

			tc.probes.HandleReadiness(rw, httptest.NewRequest(http.MethodGet, PathReadiness, nil))

			assert.Equal(t, tc.status, rw.Code)
			assert.Equal(t, "application/json", rw.Header().Get("Content-Type"))
			if tc.body != "" {
				assert.JSONEq(t, tc.body, rw.Body.String())
			}
		})
	}
}

// golden returns the body every server integration answers a probe with, byte for byte.
// The integrations' own tests read the same files.
func golden(t *testing.T, name string) string {
	t.Helper()

	b, err := os.ReadFile("testdata/" + name + ".golden")
	require.NoError(t, err)

	return string(b)
}

func TestHTTPProbes_Serves(t *testing.T) {
	var off HTTPProbes
	on := HTTPProbes{Status: ConfigStatus{Enabled: true}}

	for _, path := range []string{PathLiveness, PathReadiness} {
		assert.True(t, off.Serves(path), path)
		assert.True(t, on.Serves(path), path)
	}

	// The status path is the application's own until the probe is enabled.
	assert.False(t, off.Serves(PathStatus))
	assert.True(t, on.Serves(PathStatus))

	for _, path := range []string{"/", "/status/", "/Status", "/orders"} {
		assert.False(t, on.Serves(path), path)
	}
}

func TestHTTPProbes_Bodies(t *testing.T) {
	probes := HTTPProbes{Status: ConfigStatus{Enabled: true}}
	unready := HTTPProbes{CheckHealth: func(context.Context) error { return errors.New("down") }}

	testcases := map[string]struct {
		handle http.HandlerFunc
		status int
		golden string
	}{
		"liveness":  {handle: probes.HandleLiveness, status: http.StatusOK, golden: "probe_success"},
		"readiness": {handle: probes.HandleReadiness, status: http.StatusOK, golden: "probe_success"},
		"unready":   {handle: unready.HandleReadiness, status: http.StatusServiceUnavailable, golden: "probe_unready"},
		"status":    {handle: probes.HandleStatus, status: http.StatusOK, golden: "probe_status"},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			rw := httptest.NewRecorder()

			tc.handle(rw, httptest.NewRequest(http.MethodGet, "/", nil))

			assert.Equal(t, tc.status, rw.Code)
			assert.Equal(t, "application/json", rw.Header().Get("Content-Type"))
			assert.Equal(t, golden(t, tc.golden), rw.Body.String())
		})
	}
}

func TestHTTPProbes_Status(t *testing.T) {
	down := func(context.Context) error { return errors.New("dial tcp 10.0.0.12:5432: connection refused") }
	components := func(m map[string]Status) func(context.Context) map[string]Status {
		return func(context.Context) map[string]Status { return m }
	}

	testcases := map[string]struct {
		probes HTTPProbes
		body   string
	}{
		"no health check and no component": {
			body: `{"status":"operational","components":{}}`,
		},
		"a service that is not ready is an outage, and says nothing of why": {
			probes: HTTPProbes{CheckHealth: down},
			body:   `{"status":"outage","components":{}}`,
		},
		"a custom readiness that refuses is an outage": {
			probes: HTTPProbes{Readiness: func(*http.Request) int { return http.StatusServiceUnavailable }},
			body:   `{"status":"outage","components":{}}`,
		},
		"a custom readiness wins over the health check": {
			probes: HTTPProbes{CheckHealth: down, Readiness: func(*http.Request) int { return http.StatusNoContent }},
			body:   `{"status":"operational","components":{}}`,
		},
		"a custom readiness returning no status is an outage": {
			probes: HTTPProbes{Readiness: func(*http.Request) int { return 0 }},
			body:   `{"status":"outage","components":{}}`,
		},
		"components are written in the order of their names": {
			probes: HTTPProbes{Status: ConfigStatus{Components: components(map[string]Status{
				"search": StatusOperational, "billing": StatusOperational, "orders": StatusOperational,
			})}},
			body: `{"status":"operational","components":{"billing":{"status":"operational"},"orders":{"status":"operational"},"search":{"status":"operational"}}}`,
		},
		"the worst component is the status": {
			probes: HTTPProbes{Status: ConfigStatus{Components: components(map[string]Status{
				"orders": StatusDegraded, "search": StatusOperational,
			})}},
			body: `{"status":"degraded","components":{"orders":{"status":"degraded"},"search":{"status":"operational"}}}`,
		},
		"an outage is worse than a degraded component": {
			probes: HTTPProbes{Status: ConfigStatus{Components: components(map[string]Status{
				"orders": StatusOutage, "search": StatusDegraded,
			})}},
			body: `{"status":"outage","components":{"orders":{"status":"outage"},"search":{"status":"degraded"}}}`,
		},
		"readiness is worse than its components": {
			probes: HTTPProbes{CheckHealth: down, Status: ConfigStatus{Components: components(map[string]Status{"orders": StatusOperational})}},
			body:   `{"status":"outage","components":{"orders":{"status":"operational"}}}`,
		},
		"a status nobody declared is degraded, and never written": {
			probes: HTTPProbes{Status: ConfigStatus{Components: components(map[string]Status{"orders": "on fire", "search": ""})}},
			body:   `{"status":"degraded","components":{"orders":{"status":"degraded"},"search":{"status":"degraded"}}}`,
		},
		"a function returning nothing is no component": {
			probes: HTTPProbes{Status: ConfigStatus{Components: components(nil)}},
			body:   `{"status":"operational","components":{}}`,
		},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			rw := httptest.NewRecorder()

			tc.probes.HandleStatus(rw, httptest.NewRequest(http.MethodGet, PathStatus, nil))

			// The body is the signal: the code is the same whatever it says.
			assert.Equal(t, http.StatusOK, rw.Code)
			assert.Equal(t, "application/json", rw.Header().Get("Content-Type"))
			assert.Equal(t, "no-store", rw.Header().Get("Cache-Control"))
			assert.Equal(t, `{"data":null,"extensions":{"metadata":`+tc.body+`}}`, rw.Body.String())
		})
	}
}
