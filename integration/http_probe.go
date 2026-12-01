package integration

import (
	"context"
	"encoding/json/v2"
	"net/http"

	"github.com/mountaya/helix.go/errorstack"
	"github.com/mountaya/helix.go/internal/locales"
	"github.com/mountaya/helix.go/telemetry/log"
	"github.com/mountaya/helix.go/telemetry/trace"

	oteltrace "go.opentelemetry.io/otel/trace"
)

// Paths of the probes every helix server integration exposes: the liveness and the
// readiness one always, and the status one when ConfigStatus enables it. They are
// constants rather than literals because three servers answering "/health" and a
// fourth answering "/healthz" is the kind of drift nothing would catch.
const (
	PathLiveness  = "/health"
	PathReadiness = "/ready"
	PathStatus    = "/status"
)

// Status is how well a service, or one of its components, is doing, as the status
// probe answers it.
type Status string

// The statuses the status probe answers, from best to worst.
const (

	// StatusOperational is a service, or a component, doing what it is meant to.
	StatusOperational Status = "operational"

	// StatusDegraded is one that still does it, but late, in part, or in a way that
	// could not be established.
	StatusDegraded Status = "degraded"

	// StatusOutage is one that does not do it.
	StatusOutage Status = "outage"
)

// ConfigStatus configures the status probe, GET /status: what the service says of
// itself to whoever asks, a status page or an uptime monitor typically. It is off
// by default, and /status is then a path like any other.
//
// It answers with the same body from every server integration:
//
//	{"data":null,"extensions":{"metadata":{"status":"operational","components":{}}}}
type ConfigStatus struct {

	// Enabled serves the status probe.
	//
	// Default:
	//
	//   false
	Enabled bool `json:"enabled"`

	// Components returns the status of each component the service reports on, by
	// name. The names and the statuses are public. It is called on every request,
	// so one that costs anything is expected to hold its answer for a while. A
	// status that is none of the three is answered as StatusDegraded.
	//
	// Default:
	//
	//   nil, for a service reporting no component
	Components func(ctx context.Context) map[string]Status `json:"-"`
}

// probeSuccessBody is the constant 2xx envelope the probes return. It mirrors the
// REST integration's success shape ({"data":null}) so a service running several
// transports surfaces identical health-probe bodies. The HTTP status code carries
// the signal; the body stays deliberately empty.
var probeSuccessBody = []byte(`{"data":null}`)

// fallbackErrorBody is what an error response degrades to when the envelope
// itself cannot be marshaled. It is a valid envelope, so a client parsing the
// error path never has to handle a second shape.
var fallbackErrorBody = []byte(`{"errors":[{"message":"Internal server error","extensions":{"code":"INTERNAL_ERROR"}}]}`)

// WriteSuccess writes the canonical 2xx envelope to rw. The body is always
// {"data":null} and the status code carries the actual signal.
func WriteSuccess(rw http.ResponseWriter, status int) {
	rw.Header().Set("Content-Type", "application/json")
	rw.WriteHeader(status)
	rw.Write(probeSuccessBody)
}

// WriteError writes the helix error envelope to rw for an HTTP-layer error — a
// 404, a 405, an unready service — that arose before any application code ran:
//
//	{"errors":[{"message":"…","extensions":{"code":"…"}}]}
//
// The message is localized from the request's Accept-Language, and the code is
// the one the status maps to. Nothing else is written: these responses go to
// whoever asked, and say nothing about the service behind them.
func WriteError(rw http.ResponseWriter, req *http.Request, status int) {
	body := errorstack.New(
		locales.Message(req, status),
		errorstack.WithCode(errorstack.HTTPStatusToCode(status)),
	)

	b, err := json.Marshal(body)
	if err != nil {
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(http.StatusInternalServerError)
		rw.Write(fallbackErrorBody)

		return
	}

	rw.Header().Set("Content-Type", "application/json")
	rw.WriteHeader(status)
	rw.Write(b)
}

// HTTPProbes answers the liveness and readiness endpoints of a server integration,
// and the status one when it is enabled.
//
// It exists once rather than once per server: the HTTP servers in this repository
// answered the same paths, with the same bodies and the same status mapping, in
// copies that had to be kept in agreement by hand.
//
// This is also the seam where health becomes a transport concern. A Dependency
// reports health as an error because a connection pool has no opinion about HTTP;
// the server exposing the probe is the only component that does.
type HTTPProbes struct {

	// CheckHealth is what the readiness probe reports on. Server integrations pass
	// the Service's own, so that the probe covers every integration attached to
	// it. A nil CheckHealth reports ready.
	CheckHealth func(ctx context.Context) error

	// Readiness replaces the probe entirely, returning the status code to answer
	// with. Set it for a service whose readiness means something other than "every
	// attached integration is reachable". A status outside 100–999 is answered as
	// 500, rather than handed to net/http, which would panic on it.
	Readiness func(req *http.Request) int

	// Status configures the status probe.
	Status ConfigStatus
}

// Serves reports whether path is one of the probes': the liveness and the readiness
// probe, and the status one when it is enabled. A server integration asks it for
// whatever a probe bypasses.
func (p HTTPProbes) Serves(path string) bool {
	switch path {
	case PathLiveness, PathReadiness:
		return true
	case PathStatus:
		return p.Status.Enabled
	default:
		return false
	}
}

// HandleLiveness answers the liveness probe. It returns 200 as soon as the
// process is serving, and checks nothing: a liveness probe that fails because a
// database is unreachable gets the container restarted, which does not fix the
// database.
func (p HTTPProbes) HandleLiveness(rw http.ResponseWriter, _ *http.Request) {
	WriteSuccess(rw, http.StatusOK)
}

// HandleReadiness answers the readiness probe.
//
// A failure is answered with the same generic 503 envelope whatever caused it.
// The probe is served on the same listener as the application, to callers helix
// knows nothing about, and the reason a dependency is unhealthy — a driver error —
// routinely names hosts, users and databases. What failed, and why, goes to the
// log and to the request's span instead, which is where an operator looks.
func (p HTTPProbes) HandleReadiness(rw http.ResponseWriter, req *http.Request) {
	if p.Readiness != nil {
		status := p.Readiness(req)
		switch {
		case status < 100 || status > 999:
			WriteError(rw, req, http.StatusInternalServerError)
		case status >= http.StatusMultipleChoices:
			WriteError(rw, req, status)
		default:
			WriteSuccess(rw, status)
		}

		return
	}

	if p.CheckHealth == nil {
		WriteSuccess(rw, http.StatusOK)
		return
	}

	if err := p.CheckHealth(req.Context()); err != nil {
		recordException(req.Context(), err)
		log.Warn(req.Context(), "Service is not ready", log.Err(err))

		WriteError(rw, req, http.StatusServiceUnavailable)
		return
	}

	WriteSuccess(rw, http.StatusOK)
}

// statusBody is the body of the status probe. Its members are in the order they are
// written in.
type statusBody struct {
	Data       any              `json:"data"`
	Extensions statusExtensions `json:"extensions"`
}

// statusExtensions carries what the status probe says, where every envelope carries
// its metadata.
type statusExtensions struct {
	Metadata statusMetadata `json:"metadata"`
}

// statusMetadata is what the status probe says: the service's own status, and that
// of each component it reports on.
type statusMetadata struct {
	Status     Status                     `json:"status"`
	Components map[string]statusComponent `json:"components"`
}

// statusComponent is the status of one component.
type statusComponent struct {
	Status Status `json:"status"`
}

// HandleStatus answers the status probe.
//
// The answer is a 200 whatever it says: the body is the signal, so that a caller
// always reads the same one. The service's status is the worst of its readiness, an
// outage while the readiness probe would refuse, and of its components'. Like the
// readiness probe it says nothing of why, for the reasons HandleReadiness gives, and
// no cache keeps it.
func (p HTTPProbes) HandleStatus(rw http.ResponseWriter, req *http.Request) {
	metadata := statusMetadata{
		Status:     p.readinessStatus(req),
		Components: map[string]statusComponent{},
	}

	if p.Status.Components != nil {
		for name, status := range p.Status.Components(req.Context()) {
			status = knownStatus(status)
			metadata.Components[name] = statusComponent{Status: status}
			metadata.Status = worstStatus(metadata.Status, status)
		}
	}

	// Deterministic so that the components are written in the order of their names.
	b, err := json.Marshal(statusBody{Extensions: statusExtensions{Metadata: metadata}}, json.Deterministic(true))
	if err != nil {
		recordException(req.Context(), err)
		WriteError(rw, req, http.StatusInternalServerError)

		return
	}

	rw.Header().Set("Content-Type", "application/json")
	rw.Header().Set("Cache-Control", "no-store")
	rw.WriteHeader(http.StatusOK)
	rw.Write(b)
}

// readinessStatus returns the status the readiness of the service amounts to:
// operational while the readiness probe would answer a success, and an outage
// otherwise, the reason recorded as the readiness probe records it.
func (p HTTPProbes) readinessStatus(req *http.Request) Status {
	switch {
	case p.Readiness != nil:
		if status := p.Readiness(req); status < http.StatusContinue || status >= http.StatusMultipleChoices {
			return StatusOutage
		}
	case p.CheckHealth != nil:
		if err := p.CheckHealth(req.Context()); err != nil {
			recordException(req.Context(), err)
			log.Warn(req.Context(), "Service is not ready", log.Err(err))

			return StatusOutage
		}
	}

	return StatusOperational
}

// knownStatus returns status when it is one of the three, and StatusDegraded
// otherwise: a value nobody declared is never written to a caller.
func knownStatus(status Status) Status {
	switch status {
	case StatusOperational, StatusDegraded, StatusOutage:
		return status
	default:
		return StatusDegraded
	}
}

// worstStatus returns the worse of two statuses.
func worstStatus(a, b Status) Status {
	rank := map[Status]int{StatusOperational: 0, StatusDegraded: 1, StatusOutage: 2}
	if rank[b] > rank[a] {
		return b
	}

	return a
}

// recordException records err as an exception on the span ctx carries, without
// touching the span's status: the status is the business of whatever answers the
// request. The error goes through the sanitizer an application may have
// registered (trace.SetErrorSanitizer), as every error a span records does.
func recordException(ctx context.Context, err error) {
	if err = trace.SanitizeError(err); err != nil {
		oteltrace.SpanFromContext(ctx).RecordError(err)
	}
}
