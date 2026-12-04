package temporal

import (
	"context"

	"github.com/mountaya/helix.go/errorstack"
	"github.com/mountaya/helix.go/service"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

// Worker exposes an opinionated way to interact with Temporal's worker capabilities.
// It wraps the Temporal worker for following best practices.
//
// Worker is a concrete type, not an interface, because its methods are generic and
// Go does not permit interface methods to declare type parameters. Its Register
// methods take a Workflow or Activity handle and check the implementation's
// signature against the handle's declared types at compile time.
type Worker struct {
	worker worker.Worker

	// current runs the functions OnCurrent registers.
	current *currentWatch
}

// RegisterWorkflowOption configures how Worker.RegisterWorkflow registers a
// workflow. The workflow's name is always the one its handle declares, whatever an
// option sets.
type RegisterWorkflowOption func(*workflow.RegisterOptions)

// WithVersioningBehavior declares the versioning behavior of the workflow
// registered: workflow.VersioningBehaviorPinned keeps each run on the version of the
// Worker Deployment it started on, so a change to the workflow's code never needs a
// patch, and workflow.VersioningBehaviorAutoUpgrade moves each run to every new
// current version, so a change needs workflow.GetVersion. See ConfigVersioning.
//
// Temporal's guidance: a workflow that finishes before the next deploy is Pinned. A
// long one that continues as new is Pinned too, and moves to the current version at
// a continue-as-new (Workflow.ContinueAsNew). A long one that does not is
// AutoUpgrade.
//
// An unversioned worker ignores it, so the same registration runs versioned or not.
func WithVersioningBehavior(behavior workflow.VersioningBehavior) RegisterWorkflowOption {
	return func(opts *workflow.RegisterOptions) {
		opts.VersioningBehavior = behavior
	}
}

// SetWorkflowCacheSize sets how many workflow executions the process keeps in memory
// between their workflow tasks. A kept execution goes on where it was; one that is not
// is rebuilt by replaying its history, which costs time and no action. What an
// execution holds in memory is its own state and what the SDK keeps of its history, so
// size it from what a workflow of the process holds and how many of them wait at once.
//
// The cache is the process's, shared by every worker in it: call SetWorkflowCacheSize
// once, before New builds the first of them. It returns an error when size is below 1.
//
// Default:
//
//	10 000
func SetWorkflowCacheSize(size int) error {
	if size < 1 {
		return errorstack.NewValidation(errorstack.Entry{
			Message: "Must be at least 1",
			Path:    []any{"size"},
		})
	}

	worker.SetStickyWorkflowCacheSize(size)

	return nil
}

// New creates a Temporal worker polling cfg.TaskQueue, along with the client it
// polls with. Use this for worker services that process workflows and activities.
//
// Both are registered with svc from inside, which owns them from there: the worker
// as a server, started by Run and drained by Stop, and its client as a dependency,
// closed once every server has drained. The Worker handed back registers workflows
// and activities, and the Client starts and signals workflows; neither carries
// lifecycle methods. Register everything before the Service starts.
func New(ctx context.Context, svc *service.Service, cfg ConfigWorker) (*Client, *Worker, error) {

	// No need to continue if ConfigWorker is not valid.
	if err := cfg.sanitize(); err != nil {
		return nil, nil, err
	}

	name := cfg.name()

	c, err := dial(ctx, svc, &cfg.Client, name, "config", "client")
	if err != nil {
		return nil, nil, err
	}

	server := newServerConnection()
	server.worker = worker.New(c, cfg.TaskQueue, workerOptions(&cfg, server, svc))
	server.current = newCurrentWatch(c, cfg.Versioning.version(), service.Context(context.Background(), svc), name)

	// The client is attached before the worker is served, so that every path out of
	// here leaves it with exactly one owner: this function until Attach succeeds,
	// the Service from then on, which closes it whether or not Serve does.
	if err := service.Attach(svc, name, &clientConnection{client: c}); err != nil {
		c.Close()
		return nil, nil, err
	}

	if err := service.Serve(svc, name, server); err != nil {
		return nil, nil, err
	}

	return newClient(c, &cfg.Client), &Worker{worker: server.worker, current: server.current}, nil
}

// workerOptions returns the SDK options of a worker configured by cfg, run by
// server and served by svc. A concurrency limit left at zero is handed on as zero,
// which the SDK reads as its own default.
//
// Registration aliasing is disabled, as the SDK recommends when every registration
// gives a name of its own, as every one here does: a workflow or an activity is
// then reached by the name its handle declares, never by its function.
func workerOptions(cfg *ConfigWorker, server *serverConnection, svc *service.Service) worker.Options {
	return worker.Options{
		MaxConcurrentActivityExecutionSize:      cfg.MaxConcurrentActivities,
		MaxConcurrentLocalActivityExecutionSize: cfg.MaxConcurrentLocalActivities,
		MaxConcurrentWorkflowTaskExecutionSize:  cfg.MaxConcurrentWorkflowTasks,
		WorkerActivitiesPerSecond:               cfg.WorkerActivitiesPerSecond,
		TaskQueueActivitiesPerSecond:            cfg.TaskQueueActivitiesPerSecond,
		EnableSessionWorker:                     cfg.EnableSessionWorker,
		DisableWorkflowWorker:                   cfg.DisableWorkflowWorker,
		DisableRegistrationAliasing:             true,
		DeploymentOptions:                       cfg.Versioning.deploymentOptions(),
		WorkerStopTimeout:                       cfg.StopTimeout,
		SysInfoProvider:                         cfg.SysInfoProvider,
		Interceptors:                            workerInterceptors(svc),
		OnFatalError:                            server.fail,
	}
}

// RegisterWorkflow links a workflow implementation to its name on the worker. Input
// and Result are inferred from wf, so impl's signature is checked against the
// workflow's declared types at compile time.
//
// A versioned worker (ConfigWorker.Versioning) needs the workflow's versioning
// behavior, given by WithVersioningBehavior or by ConfigVersioning.DefaultBehavior:
// registering a workflow that has neither panics, as the SDK does.
func (w *Worker) RegisterWorkflow[Input, Result any](
	wf Workflow[Input, Result],
	impl func(ctx workflow.Context, input Input) (Result, error),
	opts ...RegisterWorkflowOption,
) {
	var options workflow.RegisterOptions
	for _, opt := range opts {
		opt(&options)
	}

	// Set last, so that no option can register the workflow under another name than
	// the one its handle declares.
	options.Name = wf.name

	w.worker.RegisterWorkflowWithOptions(impl, options)
}

// OnCurrent registers fn to run once the worker's version is the current version of
// its Worker Deployment, and again each time it becomes so anew, as a rollback to it
// makes it. An unversioned worker runs fn once, as soon as it polls.
//
// It is where a versioned service does what the version that serves new work alone
// may do, such as bringing its schedules in line with the code (Client.CreateSchedule
// and Client.DeleteSchedule). Done at every startup instead, a replica of an earlier
// version that restarts while that version drains would put each schedule back to
// what the earlier code asked for.
//
// fn runs on a goroutine the worker owns, with a context cancelled when the worker
// stops. Functions run one at a time, in the order they were registered. One that
// returns an error is logged, and every function runs again from the first after
// the next check, for as long as the version is still current: fn must be safe to
// run again. Register every function before the Service starts.
func (w *Worker) OnCurrent(fn func(ctx context.Context) error) {
	w.current.register(fn)
}

// RegisterActivity links an activity implementation to its name on the worker. Input
// and Result are inferred from a, so impl's signature is checked against the
// activity's declared types at compile time.
func (w *Worker) RegisterActivity[Input, Result any](
	a Activity[Input, Result],
	impl func(ctx context.Context, input Input) (Result, error),
) {
	w.worker.RegisterActivityWithOptions(impl, activity.RegisterOptions{
		Name: a.name,
	})
}

// RegisterRepeatableActivity links a repeatable activity implementation to its name
// on the worker. Input, Config and Result are inferred from a, so impl's signature is
// checked against the activity's declared types at compile time.
func (w *Worker) RegisterRepeatableActivity[Input, Config, Result any](
	a RepeatableActivity[Input, Config, Result],
	impl func(ctx context.Context, input Input, config Config) (Result, error),
) {
	w.worker.RegisterActivityWithOptions(impl, activity.RegisterOptions{
		Name: a.name,
	})
}
