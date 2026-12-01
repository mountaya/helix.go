package temporal

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"testing"
	"time"

	"github.com/mountaya/helix.go/errorstack"
	"github.com/mountaya/helix.go/integration"
	"github.com/mountaya/helix.go/service/servicetest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// probeEvery has every optional connection the test makes ask its server every
// interval, and wait timeout for it, until the test ends.
func probeEvery(t *testing.T, interval, timeout time.Duration) {
	t.Helper()

	beforeInterval, beforeTimeout := reachabilityInterval, reachabilityTimeout
	reachabilityInterval, reachabilityTimeout = interval, timeout
	t.Cleanup(func() { reachabilityInterval, reachabilityTimeout = beforeInterval, beforeTimeout })
}

// reachable returns what temporal.reachable reports for the connection named name,
// and -1 when it reports nothing for it.
func reachable(t *testing.T, rec *servicetest.Recorder, name string) int64 {
	t.Helper()

	for _, m := range rec.Metrics() {
		if m.Name != "temporal.reachable" {
			continue
		}

		gauge, ok := m.Data.(metricdata.Gauge[int64])
		require.True(t, ok, "temporal.reachable is a %T, not an int64 gauge", m.Data)

		for _, point := range gauge.DataPoints {
			if got, _ := point.Attributes.Value(integration.Key(identifier, "name")); got.AsString() == name {
				return point.Value
			}
		}
	}

	return -1
}

// closedPort returns an address nothing listens on.
func closedPort(t *testing.T) string {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())

	return address
}

// silentServer returns the address of a server that accepts every connection and
// never answers: a server that hangs.
func silentServer(t *testing.T) string {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = conn.Close() })
		}
	}()

	return listener.Addr().String()
}

// answering returns the address of a gRPC server that answers every request with
// code.
func answering(t *testing.T, code codes.Code) string {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	server := grpc.NewServer(grpc.UnknownServiceHandler(func(any, grpc.ServerStream) error {
		return status.Error(code, "answered by the test")
	}))
	t.Cleanup(server.Stop)

	go func() { _ = server.Serve(listener) }()

	return listener.Addr().String()
}

// selfSigned returns the address of a server of TLS whose certificate nothing
// trusts.
func selfSigned(t *testing.T) string {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "self-signed"},
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	require.NoError(t, err)

	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		NextProtos:   []string{"h2"},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(io.Discard, conn) }()
		}
	}()

	return listener.Addr().String()
}

// forward listens on address and hands every connection to target, until the test
// ends.
func forward(t *testing.T, address, target string) {
	t.Helper()

	listener, err := net.Listen("tcp", address)
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	go func() {
		for {
			in, err := listener.Accept()
			if err != nil {
				return
			}

			out, err := net.Dial("tcp", target)
			if err != nil {
				_ = in.Close()
				continue
			}

			t.Cleanup(func() { _, _ = in.Close(), out.Close() })
			go func() { _, _ = io.Copy(out, in) }()
			go func() { _, _ = io.Copy(in, out) }()
		}
	}()
}

// An optional connection is attached while its server cannot be reached: Connect
// succeeds, the Service is ready, the gauge says the server is down and a request
// fails. Once the server answers, the same client uses it, nothing restarted, and
// the gauge follows.
func TestConnect_OptionalIsAttachedAndDialsAgain(t *testing.T) {
	probeEvery(t, 50*time.Millisecond, time.Second)

	target := startTemporal(t)
	address := closedPort(t)
	svc, rec := servicetest.New(t)

	c, err := Connect(t.Context(), svc, ConfigClient{Name: "orders", Address: address, Optional: true})
	require.NoError(t, err)

	require.NoError(t, svc.CheckHealth(t.Context()), "a server that is down must not gate readiness")
	assert.Equal(t, int64(0), reachable(t, rec, "orders"))

	_, err = c.ExecuteWorkflow(t.Context(), goldenWorkflow, client.StartWorkflowOptions{TaskQueue: "orders"}, "")
	require.Error(t, err, "a request to a server that is down fails")

	forward(t, address, target)

	require.Eventually(t, func() bool { return reachable(t, rec, "orders") == 1 },
		60*time.Second, 50*time.Millisecond, "the gauge never followed the server")

	_, err = c.ExecuteWorkflow(t.Context(), goldenWorkflow, client.StartWorkflowOptions{TaskQueue: "orders"}, "")
	assert.NoError(t, err, "the client must use the server once it answers")
}

// A server that hangs, or that answers an outage of its own, is waited out too, and
// holds Connect no longer than the one request it makes.
func TestConnect_OptionalWaitsOutAnOutage(t *testing.T) {
	probeEvery(t, time.Hour, 300*time.Millisecond)

	for name, address := range map[string]string{
		"nothing listens":            closedPort(t),
		"the server never answers":   silentServer(t),
		"the server is unavailable":  answering(t, codes.Unavailable),
		"the server is overloaded":   answering(t, codes.ResourceExhausted),
		"the server fails":           answering(t, codes.Internal),
		"the request outlives it":    answering(t, codes.DeadlineExceeded),
		"its name does not resolve":  "temporal.invalid:7233",
		"it closes every connection": func() string { address, _ := countingListener(t); return address }(),
	} {
		t.Run(name, func(t *testing.T) {
			svc, rec := servicetest.New(t)

			started := time.Now()
			c, err := Connect(t.Context(), svc, ConfigClient{Name: "orders", Address: address, Optional: true})
			require.NoError(t, err)
			require.NotNil(t, c)

			assert.Less(t, time.Since(started), 3*time.Second)
			assert.Equal(t, int64(0), reachable(t, rec, "orders"))
			assert.NoError(t, svc.CheckHealth(t.Context()))
		})
	}
}

// A server that answers and refuses the connection fails Connect all the same, and
// so does a TLS handshake that fails: an optional connection waits out an outage,
// never a configuration to fix. Nothing is attached.
func TestConnect_OptionalStillRefusesWhatAnsweredNo(t *testing.T) {
	probeEvery(t, time.Hour, 5*time.Second)

	for name, cfg := range map[string]ConfigClient{
		"the credentials are refused":       {Address: answering(t, codes.Unauthenticated)},
		"the permission is refused":         {Address: answering(t, codes.PermissionDenied)},
		"the namespace is unknown":          {Address: answering(t, codes.NotFound)},
		"the request is not valid":          {Address: answering(t, codes.InvalidArgument)},
		"the state refuses it":              {Address: answering(t, codes.FailedPrecondition)},
		"the API is not served there":       {Address: answering(t, codes.Unimplemented)},
		"the certificate is not trusted":    {Address: selfSigned(t), TLS: integration.ConfigTLS{Enabled: true}},
		"the server does not speak any TLS": {Address: answering(t, codes.OK), TLS: integration.ConfigTLS{Enabled: true}},
	} {
		t.Run(name, func(t *testing.T) {
			svc, rec := servicetest.New(t)

			cfg.Name, cfg.Optional = "orders", true
			c, err := Connect(t.Context(), svc, cfg)
			assert.Nil(t, c)

			var e *errorstack.Error
			require.ErrorAs(t, err, &e)
			assert.Equal(t, "Failed to connect to Temporal", e.Entries[0].Message)
			assert.Equal(t, errorstack.CodeServiceUnavailable, e.Entries[0].Extensions["code"])
			assert.Equal(t, int64(-1), reachable(t, rec, "orders"), "nothing is attached, so nothing is reported")
		})
	}
}

// A caller that gives up gets its connection refused: nothing it stopped waiting for
// is attached.
func TestConnect_OptionalEndsWithItsCaller(t *testing.T) {
	probeEvery(t, time.Hour, 5*time.Second)

	svc, _ := servicetest.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	c, err := Connect(ctx, svc, ConfigClient{Address: silentServer(t), Optional: true})
	assert.Nil(t, c)
	assert.Error(t, err)
}

// What configures a client wrongly is refused before anything is dialed, optional
// or not.
func TestConnect_OptionalRefusesAnInvalidConfiguration(t *testing.T) {
	address, accepted := countingListener(t)
	svc, _ := servicetest.New(t)

	c, err := Connect(t.Context(), svc, ConfigClient{Address: address, TLS: invalidTLS, Optional: true})
	assert.Nil(t, c)

	var e *errorstack.Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, []any{"config", "tls"}, e.Entries[0].Path)
	assert.Equal(t, int32(0), accepted.Load())
}

// The Service closes an optional connection: its background requests end, and its
// gauge is withdrawn with it.
func TestConnect_OptionalIsClosedByTheService(t *testing.T) {
	probeEvery(t, 10*time.Millisecond, time.Second)

	svc, rec := servicetest.New(t)
	_, err := Connect(t.Context(), svc, ConfigClient{Name: "orders", Address: closedPort(t), Optional: true})
	require.NoError(t, err)

	require.NoError(t, svc.Stop(context.WithoutCancel(t.Context())))
	assert.Equal(t, int64(-1), reachable(t, rec, "orders"))
}

// A second connection under a name already attached is refused by the Service, and
// what was opened for it is closed.
func TestConnect_OptionalRefusedByTheService(t *testing.T) {
	probeEvery(t, time.Hour, time.Second)

	svc, _ := servicetest.New(t)
	_, err := Connect(t.Context(), svc, ConfigClient{Name: "orders", Address: closedPort(t), Optional: true})
	require.NoError(t, err)

	c, err := Connect(t.Context(), svc, ConfigClient{Name: "orders", Address: closedPort(t), Optional: true})
	assert.Nil(t, c)
	assert.ErrorContains(t, err, "Must be unique")
}

// A worker has nothing to do without the server it polls: Optional changes nothing
// for it.
func TestNew_IgnoresOptional(t *testing.T) {
	svc, _ := servicetest.New(t)

	_, _, err := New(t.Context(), svc, ConfigWorker{
		Client:    ConfigClient{Address: closedPort(t), Optional: true},
		TaskQueue: "orders",
	})
	assert.ErrorContains(t, err, "Failed to connect to Temporal")
}

// refused reads a status through whatever the SDK wraps it in: its own error types,
// and gRPC's.
func TestRefused(t *testing.T) {
	assert.True(t, refused(fmt.Errorf("failed reaching server: %w", serviceerror.NewPermissionDenied("no", ""))))
	assert.True(t, refused(fmt.Errorf("failed reaching server: %w", serviceerror.NewNamespaceNotFound("orders"))))
	assert.True(t, refused(fmt.Errorf("health check error: %w", status.Error(codes.Unauthenticated, "no"))))
	assert.True(t, refused(serviceerror.NewUnavailable(`connection error: desc = "error reading server preface: remote error: tls: expired certificate"`)))

	assert.False(t, refused(fmt.Errorf("failed reaching server: %w", serviceerror.NewUnavailable("down"))))
	assert.False(t, refused(fmt.Errorf("failed reaching server: %w", serviceerror.NewDeadlineExceeded("slow"))))
	assert.False(t, refused(fmt.Errorf("health check error: %w", status.Error(codes.Unavailable, "down"))))
	assert.False(t, refused(context.DeadlineExceeded))
	assert.False(t, refused(errors.New("health check returned unhealthy status: NOT_SERVING")))
}
