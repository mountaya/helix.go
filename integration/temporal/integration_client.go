package temporal

import (
	"context"

	"github.com/mountaya/helix.go/integration"

	"go.temporal.io/sdk/client"
)

// Ensure *clientConnection complies to the integration.Dependency type.
var _ integration.Dependency = (*clientConnection)(nil)

// clientConnection represents a Temporal client connection registered as a
// dependency: the one Connect dials, and the one a worker built by New polls with.
//
// It is a separate, unexported type rather than methods on Client for a reason:
// Client is handed to the end-user so they can execute and signal workflows, and
// putting Close on it would let them tear down a connection the Service owns.
//
// A worker's client is a dependency rather than part of the worker's server for
// the same reason a database is: the Service closes dependencies only once every
// server has drained, and a REST handler still draining may be starting a workflow
// through the Client New returned when the worker stops.
type clientConnection struct {
	client client.Client

	// prober asks the server of an optional connection (ConfigClient.Optional) its
	// health in the background. It is nil for any other.
	prober *prober
}

// Close stops the background requests of an optional connection, waiting for one in
// flight within ctx, then gracefully closes the Temporal client's connection with
// the server.
func (conn *clientConnection) Close(ctx context.Context) error {
	conn.prober.close(ctx)
	conn.client.Close()

	return nil
}

// CheckHealth reports whether the integration can reach the Temporal server.
//
// An optional connection (ConfigClient.Optional) is reported healthy at once,
// without a request: what it reaches does not gate the Service's readiness, and a
// server that hangs would hold a readiness probe. Its prober reports the server on
// the temporal.reachable gauge instead.
func (conn *clientConnection) CheckHealth(ctx context.Context) error {
	if conn.prober != nil {
		return nil
	}

	return checkHealth(ctx, conn.client)
}
