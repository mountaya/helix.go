package temporal

import (
	"context"
	"errors"
	"strings"

	"github.com/mountaya/helix.go/service"
	"github.com/mountaya/helix.go/telemetry/log"

	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// connectOptional is Connect for a ConfigClient whose Optional is set: the
// connection is attached whether or not its server answers, unless what answered
// refused it (refused).
//
// The client is the SDK's lazy one, which dials on its first request and on each
// one after it until one gets through, so a server that comes back is used with
// nothing restarted.
func connectOptional(ctx context.Context, svc *service.Service, cfg *ConfigClient) (*Client, error) {
	opts, inst, err := clientOptions(svc, cfg, cfg.name(), "config")
	if err != nil {
		return nil, err
	}

	c, err := client.NewLazyClient(opts)
	if err != nil {
		return nil, failedToConnect(err)
	}

	checkCtx, cancel := context.WithTimeout(ctx, reachabilityTimeout)
	_, checkErr := c.CheckHealth(checkCtx, &client.CheckHealthRequest{})
	cancel()

	// A caller that gave up, and a server that refused, are not waited out.
	if checkErr != nil && (ctx.Err() != nil || refused(checkErr)) {
		c.Close()

		return nil, failedToConnect(checkErr)
	}

	conn := &clientConnection{client: c, prober: newProber(c, checkErr == nil)}

	// Hand the connection to the Service, which owns its lifecycle from here.
	if err := service.Attach(svc, cfg.name(), conn); err != nil {
		c.Close()

		return nil, err
	}

	conn.prober.start(inst)

	if checkErr != nil {
		log.Warn(service.Context(ctx, svc), "Temporal is unreachable; the optional connection is attached and dials it again on use",
			log.String("name", cfg.name()),
			log.Any("reason", checkErr),
		)
	}

	return newClient(c, cfg), nil
}

// refused reports whether err says the server was reached and refused the
// connection, which no reconnect fixes, rather than that it could not be reached:
//
//   - an answer that names what is wrong with the request: credentials it does not
//     accept, a namespace it does not hold, an API it does not serve;
//   - a TLS handshake that failed: a certificate the configuration does not trust or
//     that names another host, a server that does not speak TLS, or an alert either
//     end raised, such as a server that requires a client certificate the
//     configuration does not present. gRPC hands these over as text alone, in which
//     crypto/tls spells every failure of its own "tls: ".
//
// Anything else is an outage to wait out: a server that cannot be reached, that
// closes the connection, or that does not answer in time.
func refused(err error) bool {
	if strings.Contains(err.Error(), "tls: ") {
		return true
	}

	// The SDK hands over the errors of the API as types of its own, which carry the
	// status but are none of gRPC's, and a health check's as gRPC's.
	code := status.Code(err)
	if answered, ok := errors.AsType[serviceerror.ServiceError](err); ok {
		code = answered.Status().Code()
	}

	switch code {
	case codes.InvalidArgument, codes.NotFound, codes.PermissionDenied, codes.FailedPrecondition, codes.Unimplemented, codes.Unauthenticated:
		return true
	default:
		return false
	}
}
