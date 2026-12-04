package temporal

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
)

// ContinueAsNew continues the run as one of the workflow its handle names, with the
// input and the options it is given.
func TestWorkflow_ContinueAsNew(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()

	countdown := NewWorkflow[int, int]("countdown")
	env.RegisterWorkflowWithOptions(func(ctx workflow.Context, n int) (int, error) {
		return 0, countdown.ContinueAsNew(ctx, workflow.ContinueAsNewErrorOptions{
			InitialVersioningBehavior: workflow.ContinueAsNewVersioningBehaviorAutoUpgrade,
		}, n-1)
	}, workflow.RegisterOptions{Name: countdown.Name()})

	env.ExecuteWorkflow(countdown.Name(), 3)
	require.True(t, env.IsWorkflowCompleted())

	continued, ok := errors.AsType[*workflow.ContinueAsNewError](env.GetWorkflowError())
	require.True(t, ok, "the run did not continue as new: %v", env.GetWorkflowError())

	assert.Equal(t, "countdown", continued.WorkflowType.Name)
	assert.Equal(t, workflow.ContinueAsNewVersioningBehavior(workflow.ContinueAsNewVersioningBehaviorAutoUpgrade), continued.InitialVersioningBehavior)

	var next int
	require.NoError(t, converter.GetDefaultDataConverter().FromPayloads(continued.Input, &next))
	assert.Equal(t, 2, next)
}

// childResult is what the parent of TestWorkflow_ExecuteChild reports of its
// children.
type childResult struct {
	StartedID  string
	Doubled    int
	Into       int
	NilRefused bool
}

// ExecuteChild starts a child under the options on the context, and its handle
// reports the child's start and yields its result, into a destination too, which
// must not be nil.
func TestWorkflow_ExecuteChild(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()

	double := NewWorkflow[int, int]("double")
	parent := NewWorkflow[int, childResult]("parent")

	env.RegisterWorkflowWithOptions(func(_ workflow.Context, n int) (int, error) {
		return 2 * n, nil
	}, workflow.RegisterOptions{Name: double.Name()})

	env.RegisterWorkflowWithOptions(func(ctx workflow.Context, n int) (childResult, error) {
		var result childResult

		first := double.ExecuteChild(workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{WorkflowID: "double-1"}), n)

		started, err := first.AwaitStarted(ctx)
		if err != nil {
			return result, err
		}

		result.StartedID = started.ID
		if result.Doubled, err = first.Await(ctx); err != nil {
			return result, err
		}

		second := double.ExecuteChild(workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{WorkflowID: "double-2"}), n+1)
		if err := second.AwaitInto(ctx, &result.Into); err != nil {
			return result, err
		}

		result.NilRefused = second.AwaitInto(ctx, nil) != nil

		return result, nil
	}, workflow.RegisterOptions{Name: parent.Name()})

	env.ExecuteWorkflow(parent.Name(), 21)
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())

	var got childResult
	require.NoError(t, env.GetWorkflowResult(&got))
	assert.Equal(t, childResult{StartedID: "double-1", Doubled: 42, Into: 44, NilRefused: true}, got)
}
