package temporal

import (
	"context"
	"testing"

	"github.com/mountaya/helix.go/errorstack"
	"github.com/mountaya/helix.go/service/servicetest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
	sdktemporal "go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// An update sent again under its id is answered with the outcome of the first and not
// handled a second time, on a real server; one its validator rejects is the rejection,
// and one sent to a workflow that has ended is an error.
func TestUpdateWorkflow_IsHandledOncePerID(t *testing.T) {
	address := startTemporal(t)
	svc, _ := servicetest.New(t)

	c, w, err := New(t.Context(), svc, ConfigWorker{
		Client:    ConfigClient{Address: address},
		TaskQueue: "updates",
	})
	require.NoError(t, err)

	var (
		add    = NewUpdate[int, int]("add")
		finish = NewSignal[string]("finish")
		sum    = NewWorkflow[NoInput, int]("sum")
	)

	w.RegisterWorkflow(sum, func(ctx workflow.Context, _ NoInput) (int, error) {
		total := 0

		err := add.SetHandler(ctx,
			func(_ workflow.Context, n int) (int, error) {
				total += n

				return total, nil
			},
			func(_ workflow.Context, n int) error {
				if n < 0 {
					return sdktemporal.NewApplicationError("negative", "Negative")
				}

				return nil
			},
		)
		if err != nil {
			return 0, err
		}

		finish.Receive(ctx)

		return total, nil
	})

	require.NoError(t, svc.Start(t.Context()))
	t.Cleanup(func() { _ = svc.Stop(context.WithoutCancel(t.Context())) })

	run, err := c.ExecuteWorkflow(t.Context(), sum, client.StartWorkflowOptions{ID: "sum-1", TaskQueue: "updates"}, NoInput{})
	require.NoError(t, err)

	for range 2 {
		total, err := c.UpdateWorkflow(t.Context(), add, "sum-1", "", 5, WithUpdateID("five"))
		require.NoError(t, err)
		assert.Equal(t, 5, total, "an update sent again must be answered with the first one's outcome")
	}

	total, err := c.UpdateWorkflow(t.Context(), add, "sum-1", "", 5)
	require.NoError(t, err)
	assert.Equal(t, 10, total, "an update with no id is a new one")

	_, err = c.UpdateWorkflow(t.Context(), add, "sum-1", "", -1)
	var rejected *sdktemporal.ApplicationError
	require.ErrorAs(t, err, &rejected)
	assert.Equal(t, "Negative", rejected.Type())

	require.NoError(t, c.SignalWorkflow(t.Context(), finish, "sum-1", "", "now"))
	total, err = run.Await(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 10, total)

	_, err = c.UpdateWorkflow(t.Context(), add, "sum-1", "", 5)
	assert.Error(t, err, "a workflow that has ended handles no update")
}

// An update-with-start starts the workflow it is sent to when none is open under its
// ID, and under USE_EXISTING reaches the run that is, whose start input it then
// ignores. Under FAIL, an open run is a refusal.
func TestUpdateWithStartWorkflow(t *testing.T) {
	address := startTemporal(t)
	svc, _ := servicetest.New(t)

	c, w, err := New(t.Context(), svc, ConfigWorker{
		Client:    ConfigClient{Address: address},
		TaskQueue: "update-with-start",
	})
	require.NoError(t, err)

	var (
		add     = NewUpdate[int, int]("add")
		finish  = NewSignal[string]("finish")
		counter = NewWorkflow[int, int]("counter")
	)

	w.RegisterWorkflow(counter, func(ctx workflow.Context, start int) (int, error) {
		total := start

		err := add.SetHandler(ctx, func(_ workflow.Context, n int) (int, error) {
			total += n

			return total, nil
		}, nil)
		if err != nil {
			return 0, err
		}

		finish.Receive(ctx)

		return total, nil
	})

	require.NoError(t, svc.Start(t.Context()))
	t.Cleanup(func() { _ = svc.Stop(context.WithoutCancel(t.Context())) })

	opts := client.StartWorkflowOptions{
		ID:                       "counter-1",
		TaskQueue:                "update-with-start",
		WorkflowIDConflictPolicy: enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING,
	}

	run, total, err := c.UpdateWithStartWorkflow(t.Context(), counter, add, opts, 10, 5)
	require.NoError(t, err)
	assert.Equal(t, 15, total, "the update did not reach the run it started")

	again, total, err := c.UpdateWithStartWorkflow(t.Context(), counter, add, opts, 100, 1)
	require.NoError(t, err)
	assert.Equal(t, 16, total, "the update did not reach the open run")
	assert.Equal(t, run.RunID(), again.RunID(), "a second run was started under USE_EXISTING")

	refusing := opts
	refusing.WorkflowIDConflictPolicy = enumspb.WORKFLOW_ID_CONFLICT_POLICY_FAIL
	_, _, err = c.UpdateWithStartWorkflow(t.Context(), counter, add, refusing, 0, 1)
	assert.Error(t, err, "an open run was not refused under FAIL")

	require.NoError(t, c.SignalWorkflow(t.Context(), finish, "counter-1", "", "now"))
	total, err = run.Await(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 16, total)
}

// An update-with-start needs the ID of the workflow it is sent to and what an open
// run under it means, and says so before any request: the Client below has no
// connection to make one with.
func TestUpdateWithStartWorkflow_RequiresAnIDAndAConflictPolicy(t *testing.T) {
	c := &Client{}

	run, total, err := c.UpdateWithStartWorkflow(t.Context(), NewWorkflow[int, int]("counter"), NewUpdate[int, int]("add"),
		client.StartWorkflowOptions{TaskQueue: "update-with-start"}, 0, 1)

	assert.Nil(t, run)
	assert.Zero(t, total)
	assert.Equal(t, errorstack.NewValidation(
		errorstack.Entry{Message: "Must be set", Path: []any{"options", "id"}},
		errorstack.Entry{Message: "Must be set", Path: []any{"options", "workflow_id_conflict_policy"}},
	), err)
}
