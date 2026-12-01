package temporal

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mountaya/helix.go/integration"

	otelmetric "go.opentelemetry.io/otel/metric"
	"go.temporal.io/sdk/client"
)

// reachabilityInterval is how often an optional connection asks its server's health
// for the temporal.reachable gauge, and reachabilityTimeout bounds each time,
// Connect's included. Variables, so tests can shorten them.
var (
	reachabilityInterval = 15 * time.Second
	reachabilityTimeout  = 5 * time.Second
)

// prober asks an optional connection's server its health every reachabilityInterval
// and reports whether it answered on the temporal.reachable gauge, so the gauge
// follows the server although the connection's own health check never asks it.
// Asking is also what has the connection dialed again while nothing else uses it.
type prober struct {
	client client.Client

	// reachable is whether the server answered the last time it was asked.
	reachable atomic.Bool

	// ctx ends when the prober is closed, ending the request in flight with it.
	ctx    context.Context
	cancel context.CancelFunc

	mu           sync.Mutex
	started      bool
	registration otelmetric.Registration
	done         chan struct{}
}

// newProber returns the prober of c, not started, reporting reachable until it has
// asked.
func newProber(c client.Client, reachable bool) *prober {
	ctx, cancel := context.WithCancel(context.Background())

	p := &prober{client: c, ctx: ctx, cancel: cancel, done: make(chan struct{})}
	p.reachable.Store(reachable)

	return p
}

// start registers the gauge and starts asking, once. A provider that rejects the
// gauge leaves it unreported rather than failing a connection over telemetry.
func (p *prober) start(inst *integration.Instrument) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.started || p.ctx.Err() != nil {
		return
	}

	meter := inst.Meter()
	identity := otelmetric.WithAttributes(inst.AppendIdentity(nil)...)

	gauge, err := meter.Int64ObservableGauge(identifier+".reachable",
		otelmetric.WithUnit("1"),
		otelmetric.WithDescription("Whether the server answered the last time it was asked its health: 1 when it did, 0 when it did not."),
	)
	if err == nil {
		p.registration, _ = meter.RegisterCallback(func(_ context.Context, observer otelmetric.Observer) error {
			var value int64
			if p.reachable.Load() {
				value = 1
			}

			observer.ObserveInt64(gauge, value, identity)

			return nil
		}, gauge)
	}

	p.started = true
	go p.run()
}

// run asks the server on every tick until the prober is closed. A request that
// lasts delays the next one rather than stacking them.
func (p *prober) run() {
	defer close(p.done)

	ticker := time.NewTicker(reachabilityInterval)
	defer ticker.Stop()

	for {
		select {
		case <-p.ctx.Done():
			return
		case <-ticker.C:
		}

		ctx, cancel := context.WithTimeout(p.ctx, reachabilityTimeout)
		answered := checkHealth(ctx, p.client) == nil
		cancel()

		if p.ctx.Err() == nil {
			p.reachable.Store(answered)
		}
	}
}

// close stops asking, withdraws the gauge, and waits for a request in flight within
// ctx. It does nothing on the nil prober of a connection that is not optional.
func (p *prober) close(ctx context.Context) {
	if p == nil {
		return
	}

	p.mu.Lock()
	started := p.started
	registration := p.registration
	p.cancel()
	p.mu.Unlock()

	if registration != nil {
		_ = registration.Unregister()
	}

	if !started {
		return
	}

	select {
	case <-p.done:
	case <-ctx.Done():
	}
}
