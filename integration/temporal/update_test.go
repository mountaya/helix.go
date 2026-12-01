package temporal

import (
	"context"
	"testing"

	"github.com/mountaya/helix.go/service/servicetest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
