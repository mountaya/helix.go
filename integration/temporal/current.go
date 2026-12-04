package temporal

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/mountaya/helix.go/telemetry/log"

	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
)

// currentCheckInterval is how often a versioned worker with functions registered by
// Worker.OnCurrent asks whether its version is the current one of its deployment,
// and how long it waits before running again the functions of a round that failed.
// currentCheckTimeout bounds each question. Variables, so tests can shorten them.
var (
	currentCheckInterval = 15 * time.Second
	currentCheckTimeout  = 5 * time.Second
)

// currentWatch runs the functions Worker.OnCurrent registered: each time the
// worker's version becomes the current one of its deployment, and once for an
// unversioned worker, as soon as it polls.
//
// It is owned by the worker's serverConnection, which starts it once the worker
// polls and stops it with the worker. Every function runs on its goroutine, with a
// context cancelled when the worker stops.
type currentWatch struct {
	client client.Client

	// version is the version the worker runs, nil for an unversioned worker.
	version *worker.WorkerDeploymentVersion

	// logCtx carries the Service's logger, which reports a round that failed, and
	// name the worker the lines are about.
	logCtx context.Context
	name   string

	// ctx ends when the watch is stopped, ending a request or a function in flight
	// with it.
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	// mu guards hooks and started.
	mu      sync.Mutex
	hooks   []func(ctx context.Context) error
	started bool
}

// newCurrentWatch returns the watch of a worker polling with c, running version,
// or nil for an unversioned one. It is not started.
func newCurrentWatch(c client.Client, version *worker.WorkerDeploymentVersion, logCtx context.Context, name string) *currentWatch {
	ctx, cancel := context.WithCancel(context.Background())

	return &currentWatch{
		client:  c,
		version: version,
		logCtx:  logCtx,
		name:    name,
		ctx:     ctx,
		cancel:  cancel,
		done:    make(chan struct{}),
	}
}

// register adds fn to the functions run once the worker's version is current.
func (w *currentWatch) register(fn func(ctx context.Context) error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.hooks = append(w.hooks, fn)
}

// start starts watching, once, when there is a function to run and the watch was
// not closed first. It does nothing on the nil watch of a serverConnection built
// without one.
func (w *currentWatch) start() {
	if w == nil {
		return
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	if w.started || len(w.hooks) == 0 || w.ctx.Err() != nil {
		return
	}

	w.started = true
	go w.run()
}

// close ends the watch: no function runs any more, and the context of one in
// flight is cancelled. It does not wait: wait does. It does nothing on the nil
// watch of a serverConnection built without one.
func (w *currentWatch) close() {
	if w == nil {
		return
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	w.cancel()
}

// wait waits, within ctx, for the goroutine of a watch that was started and then
// closed to end, so that a function that ignores its context is not waited for
// past the shutdown budget.
func (w *currentWatch) wait(ctx context.Context) {
	if w == nil {
		return
	}

	w.mu.Lock()
	started := w.started
	w.mu.Unlock()

	if !started {
		return
	}

	select {
	case <-w.done:
	case <-ctx.Done():
	}
}

// run asks on every tick whether the worker's version is current, and runs the
// functions when it becomes so, until they succeed or it stops being current. An
// unversioned worker's version is current from the start, and its functions run
// once, until they succeed.
//
// A round that succeeded counts for the promotion it ran in, which the server dates.
// The version becoming current anew, as a rollback to it makes it, is a promotion of
// its own, even when it was made current again before the watch saw another
// version be: the functions run again then.
func (w *currentWatch) run() {
	defer close(w.done)

	ticker := time.NewTicker(currentCheckInterval)
	defer ticker.Stop()

	// done is whether the functions succeeded for the promotion dated doneFor, and
	// failing whether the last question failed, so that a failure that lasts is
	// reported once rather than on every tick.
	var (
		done, failing bool
		doneFor       time.Time
	)
	for {
		promotion, err := w.currentSince()
		switch {
		case err == nil:
			failing = false

			if promotion == nil || !promotion.Equal(doneFor) {
				done = false
			}
		case !failing && w.ctx.Err() == nil:
			failing = true
			log.Warn(w.logCtx, "Could not tell whether the worker's version is current, and asks again on the next check",
				log.String("name", w.name),
				log.Any("reason", err),
			)
		}

		if err == nil && promotion != nil && !done {
			if err := w.runHooks(); err == nil {
				done, doneFor = true, *promotion

				if w.version == nil {
					return
				}
			} else if w.ctx.Err() == nil {
				log.Error(w.logCtx, "A function the worker runs once its version is current failed, and runs again on the next check",
					log.String("name", w.name),
					log.Any("reason", err),
				)
			}
		}

		select {
		case <-w.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// currentSince returns when the worker's version last became the current one of its
// deployment, or nil when it is not current. A deployment the server does not know
// yet has no current version. An unversioned worker's version is current, since a
// zero time.
func (w *currentWatch) currentSince() (*time.Time, error) {
	if w.version == nil {
		return &time.Time{}, nil
	}

	ctx, cancel := context.WithTimeout(w.ctx, currentCheckTimeout)
	defer cancel()

	desc, err := w.client.WorkerDeploymentClient().GetHandle(w.version.DeploymentName).Describe(ctx, client.WorkerDeploymentDescribeOptions{})
	if _, ok := errors.AsType[*serviceerror.NotFound](err); ok {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	routing := desc.Info.RoutingConfig
	if routing.CurrentVersion == nil || *routing.CurrentVersion != *w.version {
		return nil, nil
	}

	return &routing.CurrentVersionChangedTime, nil
}

// runHooks runs every function in the order they were registered, and returns the
// first error one returns, without running the ones after it: the round runs again
// from its start.
func (w *currentWatch) runHooks() error {
	w.mu.Lock()
	hooks := w.hooks
	w.mu.Unlock()

	for _, hook := range hooks {
		if err := hook(w.ctx); err != nil {
			return err
		}
	}

	return nil
}
