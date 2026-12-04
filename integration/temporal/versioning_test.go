package temporal

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mountaya/helix.go/service/servicetest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	deploymentpb "go.temporal.io/api/deployment/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

// shortenCurrentChecks has the watches of the test ask every 50ms whether their
// version is current, rather than every 15s.
func shortenCurrentChecks(t *testing.T) {
	t.Helper()

	interval := currentCheckInterval
	currentCheckInterval = 50 * time.Millisecond
	t.Cleanup(func() { currentCheckInterval = interval })
}

// setCurrentVersion makes buildID the current version of deployment through the
// SDK's own client, as an operator's tooling does. The server takes a version only
// once its workers have polled, so the call is tried until it does.
func setCurrentVersion(t *testing.T, c client.Client, deployment, buildID string) {
	t.Helper()

	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		_, err := c.WorkerDeploymentClient().GetHandle(deployment).SetCurrentVersion(t.Context(), client.WorkerDeploymentSetCurrentVersionOptions{
			BuildID: buildID,
		})
		assert.NoError(collect, err)
	}, 30*time.Second, 200*time.Millisecond, "the server did not make %s the current version of %s", buildID, deployment)
}

// newLazyWorker returns a Worker over an SDK worker built with opts, whose client
// has not connected to anything: enough to register on.
func newLazyWorker(t *testing.T, opts worker.Options) *Worker {
	t.Helper()

	c, err := client.NewLazyClient(client.Options{HostPort: "127.0.0.1:1"})
	require.NoError(t, err)
	t.Cleanup(c.Close)

	return &Worker{worker: worker.New(c, "registration", opts)}
}

// A versioned worker needs each workflow's behavior, as the SDK does: given at
// registration, or by default. An unversioned worker takes one and ignores it.
func TestRegisterWorkflow_VersioningBehavior(t *testing.T) {
	impl := func(workflow.Context, string) (string, error) { return "", nil }
	versioned := ConfigVersioning{Enabled: true, DeploymentName: "registration", BuildID: "v1"}

	w := newLazyWorker(t, worker.Options{DeploymentOptions: versioned.deploymentOptions()})
	assert.Panics(t, func() {
		w.RegisterWorkflow(NewWorkflow[string, string]("without-behavior"), impl)
	}, "a versioned worker registered a workflow without a behavior")
	assert.NotPanics(t, func() {
		w.RegisterWorkflow(NewWorkflow[string, string]("pinned"), impl, WithVersioningBehavior(workflow.VersioningBehaviorPinned))
	})

	versioned.DefaultBehavior = workflow.VersioningBehaviorAutoUpgrade
	w = newLazyWorker(t, worker.Options{DeploymentOptions: versioned.deploymentOptions()})
	assert.NotPanics(t, func() {
		w.RegisterWorkflow(NewWorkflow[string, string]("defaulted"), impl)
	}, "the default behavior did not apply")

	w = newLazyWorker(t, worker.Options{})
	assert.NotPanics(t, func() {
		w.RegisterWorkflow(NewWorkflow[string, string]("unversioned"), impl, WithVersioningBehavior(workflow.VersioningBehaviorPinned))
	}, "an unversioned worker refused a behavior")
}

// No option can register a workflow under another name than its handle's.
func TestRegisterWorkflow_NameIsTheHandles(t *testing.T) {
	var registered workflow.RegisterOptions
	rename := func(opts *workflow.RegisterOptions) { opts.Name = "renamed" }
	record := func(opts *workflow.RegisterOptions) { registered = *opts }

	w := newLazyWorker(t, worker.Options{})
	w.RegisterWorkflow(NewWorkflow[string, string]("declared"), func(workflow.Context, string) (string, error) { return "", nil },
		WithVersioningBehavior(workflow.VersioningBehaviorPinned), rename, record)

	assert.Equal(t, workflow.VersioningBehaviorPinned, registered.VersioningBehavior)
	assert.Equal(t, "renamed", registered.Name, "the options ran in order, each seeing the previous ones")

	// The SDK refuses a name registered twice, which tells which name was taken.
	assert.NotPanics(t, func() {
		w.RegisterWorkflow(NewWorkflow[string, string]("renamed"), func(workflow.Context, string) (string, error) { return "", nil })
	}, "the workflow was registered under the name an option set rather than its handle's")
	assert.Panics(t, func() {
		w.RegisterWorkflow(NewWorkflow[string, string]("declared"), func(workflow.Context, string) (string, error) { return "", nil })
	}, "the workflow was not registered under its handle's name")
}

// A poller runs a version only when it polls versioned: an unversioned worker may
// send its deployment's name and Build ID all the same.
func TestPollerVersion(t *testing.T) {
	assert.Nil(t, pollerVersion(nil))
	assert.Nil(t, pollerVersion(&deploymentpb.WorkerDeploymentOptions{
		DeploymentName:       "orders",
		BuildId:              "v1",
		WorkerVersioningMode: enumspb.WORKER_VERSIONING_MODE_UNVERSIONED,
	}))
	assert.Equal(t, &DeploymentVersion{DeploymentName: "orders", BuildID: "v1"}, pollerVersion(&deploymentpb.WorkerDeploymentOptions{
		DeploymentName:       "orders",
		BuildId:              "v1",
		WorkerVersioningMode: enumspb.WORKER_VERSIONING_MODE_VERSIONED,
	}))

	assert.Nil(t, deploymentVersion(nil), "no version is the unversioned workers")
	assert.Equal(t, &DeploymentVersion{DeploymentName: "orders", BuildID: "v2"}, deploymentVersion(&deploymentpb.WorkerDeploymentVersion{
		DeploymentName: "orders",
		BuildId:        "v2",
	}))
}

// An unversioned worker's functions run once, as soon as it polls, and again after a
// round that failed, until one succeeds.
func TestCurrentWatch_UnversionedRunsUntilItSucceeds(t *testing.T) {
	shortenCurrentChecks(t)

	watch := newCurrentWatch(nil, nil, context.Background(), "unversioned")

	var first, second atomic.Int32
	watch.register(func(context.Context) error {
		if first.Add(1) < 3 {
			return errors.New("refused")
		}

		return nil
	})
	watch.register(func(context.Context) error {
		second.Add(1)
		return nil
	})

	watch.start()
	t.Cleanup(func() {
		watch.close()
		watch.wait(context.Background())
	})

	require.Eventually(t, func() bool { return second.Load() == 1 }, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, int32(3), first.Load(), "the round did not run again until it succeeded")
	assert.Never(t, func() bool { return first.Load() > 3 || second.Load() > 1 }, 300*time.Millisecond, 20*time.Millisecond,
		"the functions of an unversioned worker ran again once they succeeded")
}

// A watch with nothing to run starts nothing, and one closed first starts nothing
// either: wait returns at once.
func TestCurrentWatch_StartsOnlyWithSomethingToRun(t *testing.T) {
	empty := newCurrentWatch(nil, nil, context.Background(), "empty")
	empty.start()
	assert.False(t, empty.started)

	closed := newCurrentWatch(nil, nil, context.Background(), "closed")
	closed.register(func(context.Context) error { return nil })
	closed.close()
	closed.start()
	assert.False(t, closed.started)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	closed.wait(ctx)

	var none *currentWatch
	assert.NotPanics(t, func() {
		none.start()
		none.close()
		none.wait(context.Background())
	}, "a serverConnection built without a watch")
}

// Closing a watch cancels the context of the function in flight, and wait does not
// wait for one that ignores it past its own context.
func TestCurrentWatch_StopHonoursItsBudget(t *testing.T) {
	watch := newCurrentWatch(nil, nil, context.Background(), "budget")

	entered := make(chan struct{})
	cancelled := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	watch.register(func(ctx context.Context) error {
		close(entered)
		<-ctx.Done()
		close(cancelled)

		// It goes on past its context's end, as a function ignoring it would.
		<-release
		return nil
	})

	watch.start()
	<-entered

	watch.close()
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("closing the watch did not cancel the context of the function in flight")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()
	watch.wait(ctx)
	assert.Less(t, time.Since(start), 2*time.Second, "wait outlasted its budget")
}

// TestVersionedWorker pins Worker Versioning against a server: a versioned worker
// polls as its version, OnCurrent waits until that version is current and runs then,
// once, and a Pinned workflow runs on the version and is recorded as Pinned to it.
func TestVersionedWorker(t *testing.T) {
	shortenCurrentChecks(t)
	address := startTemporal(t)
	svc, _ := servicetest.New(t)

	c, w, err := New(t.Context(), svc, ConfigWorker{
		Client:    ConfigClient{Address: address},
		TaskQueue: "versioned",
		Versioning: ConfigVersioning{
			Enabled:        true,
			DeploymentName: "versioned",
			BuildID:        "v1",
		},
	})
	require.NoError(t, err)

	greet := NewWorkflow[string, string]("versioned-greet")
	w.RegisterWorkflow(greet, func(_ workflow.Context, name string) (string, error) {
		return "hello " + name, nil
	}, WithVersioningBehavior(workflow.VersioningBehaviorPinned))

	var ran atomic.Int32
	w.OnCurrent(func(context.Context) error {
		ran.Add(1)
		return nil
	})

	require.NoError(t, svc.Start(t.Context()))
	t.Cleanup(func() { _ = svc.Stop(context.Background()) })

	v1 := &DeploymentVersion{DeploymentName: "versioned", BuildID: "v1"}

	// The worker polls as its version, which nothing has made current yet: the task
	// queue's new work still goes to unversioned workers, and OnCurrent waits.
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		described, err := c.DescribeTaskQueue(t.Context(), "versioned", enumspb.TASK_QUEUE_TYPE_WORKFLOW)
		require.NoError(collect, err)
		require.NotEmpty(collect, described.Pollers)
		assert.Equal(collect, v1, described.Pollers[0].Version)
		assert.Nil(collect, described.CurrentVersion)
	}, 30*time.Second, 100*time.Millisecond, "the server did not report the worker polling as its version")
	assert.Zero(t, ran.Load(), "OnCurrent ran before the version was current")

	setCurrentVersion(t, c.client, "versioned", "v1")

	require.Eventually(t, func() bool { return ran.Load() == 1 }, 10*time.Second, 20*time.Millisecond,
		"OnCurrent did not run once the version was current")
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		described, err := c.DescribeTaskQueue(t.Context(), "versioned", enumspb.TASK_QUEUE_TYPE_WORKFLOW)
		require.NoError(collect, err)
		assert.Equal(collect, v1, described.CurrentVersion)
	}, 10*time.Second, 100*time.Millisecond, "the task queue did not report the current version")

	run, err := c.ExecuteWorkflow(t.Context(), greet, client.StartWorkflowOptions{ID: "versioned-greet", TaskQueue: "versioned"}, "world")
	require.NoError(t, err)

	result, err := run.Await(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "hello world", result)

	described, err := c.DescribeWorkflow(t.Context(), run.ID(), run.RunID())
	require.NoError(t, err)

	versioning := described.RawResponse.GetWorkflowExecutionInfo().GetVersioningInfo()
	assert.Equal(t, enumspb.VERSIONING_BEHAVIOR_PINNED, versioning.GetBehavior())
	assert.Equal(t, "versioned", versioning.GetDeploymentVersion().GetDeploymentName())
	assert.Equal(t, "v1", versioning.GetDeploymentVersion().GetBuildId())

	assert.Never(t, func() bool { return ran.Load() > 1 }, 300*time.Millisecond, 20*time.Millisecond,
		"OnCurrent ran again while the version stayed current")
}

// TestOnCurrent_RunsAgainWhenItsVersionIsCurrentAnew pins the rollback: a version that
// stops being current and becomes so again runs its OnCurrent functions again, and
// one that is not current runs none.
func TestOnCurrent_RunsAgainWhenItsVersionIsCurrentAnew(t *testing.T) {
	shortenCurrentChecks(t)
	address := startTemporal(t)
	svc, _ := servicetest.New(t)

	runs := map[string]*atomic.Int32{}
	var admin client.Client
	for _, build := range []string{"v1", "v2"} {
		c, w, err := New(t.Context(), svc, ConfigWorker{
			Client:    ConfigClient{Address: address},
			Name:      "rollback-" + build,
			TaskQueue: "rollback",
			Versioning: ConfigVersioning{
				Enabled:         true,
				DeploymentName:  "rollback",
				BuildID:         build,
				DefaultBehavior: workflow.VersioningBehaviorPinned,
			},
		})
		require.NoError(t, err)

		w.RegisterWorkflow(NewWorkflow[string, string]("rollback-workflow"), func(_ workflow.Context, input string) (string, error) {
			return input, nil
		})

		ran := &atomic.Int32{}
		w.OnCurrent(func(context.Context) error {
			ran.Add(1)
			return nil
		})

		runs[build] = ran
		admin = c.client
	}

	require.NoError(t, svc.Start(t.Context()))
	t.Cleanup(func() { _ = svc.Stop(context.Background()) })

	setCurrentVersion(t, admin, "rollback", "v1")
	require.Eventually(t, func() bool { return runs["v1"].Load() == 1 }, 10*time.Second, 20*time.Millisecond)

	setCurrentVersion(t, admin, "rollback", "v2")
	require.Eventually(t, func() bool { return runs["v2"].Load() == 1 }, 10*time.Second, 20*time.Millisecond)
	assert.Equal(t, int32(1), runs["v1"].Load(), "a version that is not current ran its functions")

	setCurrentVersion(t, admin, "rollback", "v1")
	require.Eventually(t, func() bool { return runs["v1"].Load() == 2 }, 10*time.Second, 20*time.Millisecond,
		"the version made current again did not run its functions again")
	assert.Equal(t, int32(1), runs["v2"].Load())
}

// TestOnCurrent_UnversionedWorker pins that an unversioned worker built by New runs
// its OnCurrent functions once it polls, and once only.
func TestOnCurrent_UnversionedWorker(t *testing.T) {
	shortenCurrentChecks(t)
	address := startTemporal(t)
	svc, _ := servicetest.New(t)

	_, w, err := New(t.Context(), svc, ConfigWorker{
		Client:    ConfigClient{Address: address},
		TaskQueue: "unversioned",
	})
	require.NoError(t, err)

	var ran atomic.Int32
	w.OnCurrent(func(context.Context) error {
		ran.Add(1)
		return nil
	})

	require.NoError(t, svc.Start(t.Context()))
	t.Cleanup(func() { _ = svc.Stop(context.Background()) })

	require.Eventually(t, func() bool { return ran.Load() == 1 }, 10*time.Second, 20*time.Millisecond)
	assert.Never(t, func() bool { return ran.Load() > 1 }, 300*time.Millisecond, 20*time.Millisecond)
}
