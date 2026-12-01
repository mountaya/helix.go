package rest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/mountaya/helix.go/integration"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestProbes_Bodies holds the probes to the bodies every server integration answers
// them with (integration/testdata), through the whole handler chain, behind a
// middleware that refuses everything else.
func TestProbes_Bodies(t *testing.T) {
	refuse := func(http.Handler) http.Handler {
		return http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
			rw.WriteHeader(http.StatusUnauthorized)
		})
	}

	r, _ := newTestREST(t, Config{Middleware: refuse, EdgeMiddleware: refuse, Status: integration.ConfigStatus{Enabled: true}})
	handler := r.Handler()

	for path, golden := range map[string]string{
		integration.PathLiveness:  "probe_success",
		integration.PathReadiness: "probe_success",
		integration.PathStatus:    "probe_status",
	} {
		t.Run(path, func(t *testing.T) {
			want, err := os.ReadFile("../testdata/" + golden + ".golden")
			require.NoError(t, err)

			rw := httptest.NewRecorder()
			handler.ServeHTTP(rw, httptest.NewRequest(http.MethodGet, path, nil))

			assert.Equal(t, http.StatusOK, rw.Code)
			assert.Equal(t, "application/json", rw.Header().Get("Content-Type"))
			assert.Equal(t, string(want), rw.Body.String())

			head := httptest.NewRecorder()
			handler.ServeHTTP(head, httptest.NewRequest(http.MethodHead, path, nil))
			assert.Equal(t, http.StatusOK, head.Code)
		})
	}
}

func TestProbes_Status(t *testing.T) {
	t.Run("the path is the application's until the probe is enabled", func(t *testing.T) {
		r, _ := newTestREST(t, Config{})
		handler := r.Handler()

		rw := httptest.NewRecorder()
		handler.ServeHTTP(rw, httptest.NewRequest(http.MethodGet, integration.PathStatus, nil))

		assert.Equal(t, http.StatusNotFound, rw.Code)
	})

	t.Run("the components are the configuration's", func(t *testing.T) {
		r, _ := newTestREST(t, Config{Status: integration.ConfigStatus{
			Enabled: true,
			Components: func(context.Context) map[string]integration.Status {
				return map[string]integration.Status{"orders": integration.StatusDegraded}
			},
		}})
		handler := r.Handler()

		rw := httptest.NewRecorder()
		handler.ServeHTTP(rw, httptest.NewRequest(http.MethodGet, integration.PathStatus, nil))

		assert.Equal(t, http.StatusOK, rw.Code)
		assert.Equal(t, "no-store", rw.Header().Get("Cache-Control"))
		assert.Equal(t, `{"data":null,"extensions":{"metadata":{"status":"degraded","components":{"orders":{"status":"degraded"}}}}}`, rw.Body.String())
	})
}
