package bucket

import (
	"context"
	"errors"

	"github.com/mountaya/helix.go/errorstack"
	"github.com/mountaya/helix.go/integration"
)

// errNotAccessible reports a bucket the driver found not accessible — mostly, one
// that does not exist — so that the "why" of a health or Connect failure is never
// empty.
var errNotAccessible = errors.New("bucket is not accessible")

// Ensure dependency complies to the integration.Dependency type, and owned to the
// Owned one.
var (
	_ integration.Dependency = dependency{}
	_ Owned                  = owned{}
)

// dependency adapts a connection to integration.Dependency, and is what gets
// registered with the Service.
//
// It is a distinct type rather than methods on connection so that the value handed
// back to the caller does not carry the lifecycle contract — not even reachable
// through a type assertion. The Service owns the bucket;
// the caller only gets to use it.
type dependency struct {
	conn *connection
}

// Close tries to gracefully close the connection with the bucket. Only the first
// call reaches the driver; a later one returns nil.
func (d dependency) Close(ctx context.Context) error {
	return closeConnection(d.conn)
}

// CheckHealth reports whether the integration can reach the bucket, by listing
// it — the same check Connect makes.
//
// An optional bucket (Config.Optional) is reported healthy at once, without a
// listing: what it reaches never gates the Service's readiness, and a listing of
// a bucket that hangs would hold a readiness probe until its context ends.
func (d dependency) CheckHealth(ctx context.Context) error {
	if d.conn.optional {
		return nil
	}

	return integration.Unhealthy(accessible(ctx, d.conn.client))
}

// owned is the Owned that Open hands its caller: the connection, along with the
// Close that a connected bucket keeps from its caller. It has no CheckHealth, so
// that nothing mistakes it for a dependency of a Service.
type owned struct {
	*connection
}

// Close tries to gracefully close the connection with the bucket. Only the first
// call reaches the driver; a later one returns nil.
func (o owned) Close() error {
	return closeConnection(o.connection)
}

// closeConnection closes conn, and reports a failure of the driver's as an error
// whose "reason" extension carries the driver's message.
func closeConnection(conn *connection) error {
	if err := conn.close(); err != nil {
		return errorstack.Wrap(err, "Failed to gracefully close connection",
			errorstack.WithExtension("reason", integration.NormalizeErrorMessage(err)),
		)
	}

	return nil
}
