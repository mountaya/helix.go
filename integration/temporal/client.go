package temporal

import (
	"context"
	"errors"
	"time"

	"github.com/mountaya/helix.go/errorstack"
	"github.com/mountaya/helix.go/service"

	deploymentpb "go.temporal.io/api/deployment/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
)

// Client exposes an opinionated way to interact with Temporal's client capabilities.
// It wraps the Temporal client for automatic tracing and error recording.
//
// Client is a concrete type, not an interface, because its methods are generic and
// Go does not permit interface methods to declare type parameters. Its exported
// methods take a Workflow, Signal, Query or Update handle and infer the payload
// types from it, so callers never hand untyped values to Temporal.
type Client struct {
	client client.Client

	// converter is the DataConverter the client encodes with, which reads back
	// what CreateSchedule stored in a schedule.
	converter converter.DataConverter
}

// newClient returns the Client handed to the caller for c, dialed from cfg.
func newClient(c client.Client, cfg *ConfigClient) *Client {
	return &Client{
		client:    c,
		converter: cfg.dataConverter(),
	}
}

// Connect creates a client-only Temporal connection. Use this for services that
// need to start or schedule workflows without processing them.
//
// The connection is attached to svc from inside, which owns it from there. The
// Client handed back can start and signal workflows; it carries no lifecycle
// methods, so the connection it uses cannot be closed through it.
//
// The server is dialed and its health checked before Connect returns, so one that
// cannot be reached fails it with a SERVICE_UNAVAILABLE error, unless
// ConfigClient.Optional is set and nothing refused the connection: it is then
// attached anyway, and a warning is logged.
func Connect(ctx context.Context, svc *service.Service, cfg ConfigClient) (*Client, error) {

	// No need to continue if ConfigClient is not valid.
	if err := cfg.sanitize(); err != nil {
		return nil, err
	}

	if cfg.Optional {
		return connectOptional(ctx, svc, &cfg)
	}

	c, err := dial(ctx, svc, &cfg, cfg.name(), "config")
	if err != nil {
		return nil, err
	}

	// Hand the connection to the Service, which owns its lifecycle from here. The
	// Client returned to the caller carries no lifecycle methods of its own.
	if err := service.Attach(svc, cfg.name(), &clientConnection{client: c}); err != nil {
		c.Close()
		return nil, err
	}

	return newClient(c, &cfg), nil
}

// ExecuteWorkflow starts a workflow execution and returns a WorkflowRun handle, or
// nil and the error when the workflow could not be started.
//
// Input and Result are inferred from wf, so input is checked against the workflow's
// declared input type at compile time and the returned run yields the workflow's
// declared result type.
//
// The Event set on ctx with event.NewContext travels to the workflow in its
// header. See ConfigClient.PropagateFullEvent for what that includes.
func (c *Client) ExecuteWorkflow[Input, Result any](
	ctx context.Context,
	wf Workflow[Input, Result],
	opts client.StartWorkflowOptions,
	input Input,
) (*WorkflowRun[Result], error) {
	run, err := c.client.ExecuteWorkflow(ctx, opts, wf.name, input)
	if err != nil {
		return nil, err
	}

	return &WorkflowRun[Result]{run: run}, nil
}

// WorkflowRun returns a handle on an existing workflow run, to await its result.
// An empty runID targets the latest run for workflowID. Result is inferred from wf.
//
// No request is made until the handle is used, so an unknown workflow is reported
// by Await rather than here.
func (c *Client) WorkflowRun[Input, Result any](
	ctx context.Context,
	wf Workflow[Input, Result],
	workflowID, runID string,
) *WorkflowRun[Result] {
	return &WorkflowRun[Result]{run: c.client.GetWorkflow(ctx, workflowID, runID)}
}

// SignalWorkflow sends a payload to a running workflow execution. Payload is
// inferred from sig, so the value is checked against the signal's declared payload
// type at compile time. A run ID is optional; an empty string targets the latest run
// for the workflow ID.
func (c *Client) SignalWorkflow[Payload any](
	ctx context.Context,
	sig Signal[Payload],
	workflowID, runID string,
	payload Payload,
) error {
	return c.client.SignalWorkflow(ctx, workflowID, runID, sig.name, payload)
}

// SignalWithStartWorkflow sends a payload to the workflow whose ID is opts.ID,
// starting it with input first if it is not running. It returns a handle on the
// run that received the signal.
//
// Input and Result are inferred from wf, and Payload from sig.
func (c *Client) SignalWithStartWorkflow[Input, Result, Payload any](
	ctx context.Context,
	wf Workflow[Input, Result],
	sig Signal[Payload],
	opts client.StartWorkflowOptions,
	input Input,
	payload Payload,
) (*WorkflowRun[Result], error) {
	run, err := c.client.SignalWithStartWorkflow(ctx, opts.ID, sig.name, payload, opts, wf.name, input)
	if err != nil {
		return nil, err
	}

	return &WorkflowRun[Result]{run: run}, nil
}

// QueryWorkflow runs a query against a workflow execution and returns its result.
// Input and Result are inferred from q. An empty runID targets the latest run for
// workflowID.
func (c *Client) QueryWorkflow[Input, Result any](
	ctx context.Context,
	q Query[Input, Result],
	workflowID, runID string,
	input Input,
) (Result, error) {
	var result Result

	value, err := c.client.QueryWorkflow(ctx, workflowID, runID, q.name, input)
	if err != nil {
		return result, err
	}

	if value == nil || !value.HasValue() {
		return result, nil
	}

	err = value.Get(&result)
	return result, err
}

// UpdateWorkflow sends an update to a workflow execution and waits for it to
// complete, returning its result. Input and Result are inferred from u. An empty
// runID targets the latest run for workflowID.
//
// An update the workflow's validator rejects returns that rejection as the error,
// and is not recorded in the workflow's history.
//
// WithUpdateID names the update, so one sent again after its answer was lost is
// answered with the first one's outcome rather than handled a second time.
func (c *Client) UpdateWorkflow[Input, Result any](
	ctx context.Context,
	u Update[Input, Result],
	workflowID, runID string,
	input Input,
	opts ...UpdateOption,
) (Result, error) {
	var result Result

	options := client.UpdateWorkflowOptions{
		WorkflowID:   workflowID,
		RunID:        runID,
		UpdateName:   u.name,
		Args:         []any{input},
		WaitForStage: client.WorkflowUpdateStageCompleted,
	}
	for _, opt := range opts {
		opt(&options)
	}

	handle, err := c.client.UpdateWorkflow(ctx, options)
	if err != nil {
		return result, err
	}

	err = handle.Get(ctx, &result)
	return result, err
}

// UpdateWithStartWorkflow sends an update to the workflow whose ID is opts.ID,
// starting it with input first when it is not running, and waits for the update to
// complete. It returns a handle on the run the update was sent to, and the update's
// result. Input and Result are inferred from wf, and UpdateInput and UpdateResult
// from u.
//
// It is how a client has a workflow answer early, before the workflow finishes: the
// update's handler answers while the run goes on. opts.WorkflowIDConflictPolicy says
// what a run already open under opts.ID means.
// enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING sends it the update, which is how
// a client reaches a workflow it creates on first use, and
// enumspb.WORKFLOW_ID_CONFLICT_POLICY_FAIL refuses it, for one run per request. Both
// opts.ID and opts.WorkflowIDConflictPolicy are required: either left unset is a
// validation error, returned before any request.
//
// The start and the update are not one atomic operation: a run can be started that
// the update did not reach. A client that tries again then finds the run open, and
// under USE_EXISTING sends it the update again, which WithUpdateID makes the same
// update rather than a second one.
//
// An update the workflow's validator rejects returns that rejection as the error,
// along with the handle on the run, which was started or found all the same.
func (c *Client) UpdateWithStartWorkflow[Input, Result, UpdateInput, UpdateResult any](
	ctx context.Context,
	wf Workflow[Input, Result],
	u Update[UpdateInput, UpdateResult],
	opts client.StartWorkflowOptions,
	input Input,
	updateInput UpdateInput,
	updateOpts ...UpdateOption,
) (*WorkflowRun[Result], UpdateResult, error) {
	var result UpdateResult

	if entries := updateWithStartEntries(opts); len(entries) > 0 {
		return nil, result, errorstack.NewValidation(entries...)
	}

	options := client.UpdateWorkflowOptions{
		UpdateName:   u.name,
		Args:         []any{updateInput},
		WaitForStage: client.WorkflowUpdateStageCompleted,
	}
	for _, opt := range updateOpts {
		opt(&options)
	}

	start := c.client.NewWithStartWorkflowOperation(opts, wf.name, input)
	handle, err := c.client.UpdateWithStartWorkflow(ctx, client.UpdateWithStartWorkflowOptions{
		StartWorkflowOperation: start,
		UpdateOptions:          options,
	})
	if err != nil {
		return nil, result, err
	}

	run, err := start.Get(ctx)
	if err != nil {
		return nil, result, err
	}

	err = handle.Get(ctx, &result)
	return &WorkflowRun[Result]{run: run}, result, err
}

// updateWithStartEntries returns the validation entries of what opts lacks for
// UpdateWithStartWorkflow: the workflow ID the update is sent to, and what a run
// already open under it means.
func updateWithStartEntries(opts client.StartWorkflowOptions) []errorstack.Entry {
	var entries []errorstack.Entry

	if opts.ID == "" {
		entries = append(entries, errorstack.Entry{
			Message: "Must be set",
			Path:    []any{"options", "id"},
		})
	}

	if opts.WorkflowIDConflictPolicy == enumspb.WORKFLOW_ID_CONFLICT_POLICY_UNSPECIFIED {
		entries = append(entries, errorstack.Entry{
			Message: "Must be set",
			Path:    []any{"options", "workflow_id_conflict_policy"},
		})
	}

	return entries
}

// CancelWorkflow requests the cancellation of a workflow execution. The workflow
// sees its context cancelled and decides how to wind down. An empty runID targets
// the latest run for workflowID.
func (c *Client) CancelWorkflow(ctx context.Context, workflowID, runID string) error {
	return c.client.CancelWorkflow(ctx, workflowID, runID)
}

// TerminateWorkflow ends a workflow execution immediately, without giving it a
// chance to clean up, and records reason in its history. An empty runID targets
// the latest run for workflowID.
func (c *Client) TerminateWorkflow(ctx context.Context, workflowID, runID, reason string) error {
	return c.client.TerminateWorkflow(ctx, workflowID, runID, reason)
}

// DescribeWorkflow returns the status and metadata of a workflow execution. An
// empty runID targets the latest run for workflowID.
func (c *Client) DescribeWorkflow(ctx context.Context, workflowID, runID string) (*client.WorkflowExecutionDescription, error) {
	return c.client.DescribeWorkflow(ctx, workflowID, runID)
}

// DataConverter returns the converter the client encodes with: the one configured,
// or the SDK's default. It decodes what the SDK hands back encoded, such as the memo
// of a workflow DescribeWorkflow describes.
func (c *Client) DataConverter() converter.DataConverter {
	return c.converter
}

// WorkflowResultIfClosed retrieves a workflow run's result by workflowID (runID
// optional; empty targets the latest run) WITHOUT blocking on a run that has not
// closed. Result is inferred from wf.
//
// The bool reports whether the run had closed. It is false, with the zero Result,
// for a run that is still running or paused, and for an unknown one. Once it is
// true, result holds a completed run's result, or err carries the reason the run
// closed without one: its failure, cancellation, termination or timeout.
//
// A run that continued as new is closed too, and reported as such rather than
// followed: err is then a *workflow.ContinueAsNewError, and the result belongs to
// the run it continued into, which WorkflowResultIfClosed reads when given an
// empty runID. Retries and cron runs are not followed either.
//
// It is the non-blocking counterpart to WorkflowRun.Await.
func (c *Client) WorkflowResultIfClosed[Input, Result any](
	ctx context.Context,
	wf Workflow[Input, Result],
	workflowID, runID string,
) (Result, bool, error) {
	var output Result
	closed, err := c.closedWorkflowResult(ctx, workflowID, runID, &output)

	return output, closed, err
}

// closedWorkflowResult deserializes the result of a workflow run that has already
// closed into valuePtr, without blocking on a run that has not. The bool reports
// whether the run had closed: an open or unknown run reports false and leaves
// valuePtr untouched, so a caller polling a long-lived run never parks a goroutine
// on it; a closed run reports true, with valuePtr holding a completed run's result
// or the returned error carrying why there is none (in which case valuePtr is
// unreliable).
func (c *Client) closedWorkflowResult(ctx context.Context, workflowID, runID string, valuePtr any) (bool, error) {
	desc, err := c.client.DescribeWorkflow(ctx, workflowID, runID)
	if err != nil {

		// An unknown or history-expired run is not an error for a best-effort terminal
		// read: report it as not-closed so the caller proceeds rather than failing.
		if _, ok := errors.AsType[*serviceerror.NotFound](err); ok {
			return false, nil
		}

		return false, err
	}

	// Only a run in a terminal state can be read without blocking: reading any other
	// waits for it to close. The statuses are allow-listed rather than "not running",
	// because a paused run is not running either, and has not closed.
	if !closedStatus(desc.Status) {
		return false, nil
	}

	// Read the run that was described rather than whichever is latest by now: an
	// empty runID resolves to the latest run on every request, and a retry or a cron
	// run may have started in between.
	if described := desc.WorkflowExecution.RunID; described != "" {
		runID = described
	}

	// Following runs is disabled for the same reason. A closed run that continued as
	// new, was retried or runs on a cron would otherwise be followed into its next
	// run, which is still open — and waited on.
	return true, c.client.GetWorkflow(ctx, workflowID, runID).GetWithOptions(ctx, valuePtr, client.WorkflowRunGetOptions{
		DisableFollowingRuns: true,
	})
}

// closedStatus reports whether status is one a workflow run ends in.
func closedStatus(status enumspb.WorkflowExecutionStatus) bool {
	switch status {
	case enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED,
		enumspb.WORKFLOW_EXECUTION_STATUS_FAILED,
		enumspb.WORKFLOW_EXECUTION_STATUS_CANCELED,
		enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED,
		enumspb.WORKFLOW_EXECUTION_STATUS_CONTINUED_AS_NEW,
		enumspb.WORKFLOW_EXECUTION_STATUS_TIMED_OUT:
		return true
	default:
		return false
	}
}

// DeploymentVersion identifies a version of a Worker Deployment (ConfigVersioning).
type DeploymentVersion struct {

	// DeploymentName names the Worker Deployment.
	DeploymentName string

	// BuildID identifies the version within the deployment: the code its workers
	// run.
	BuildID string
}

// TaskQueuePoller is a worker that polls a task queue.
type TaskQueuePoller struct {

	// Identity is the identity the worker polls under.
	Identity string

	// LastAccessTime is when the worker last polled the task queue. A worker long-polls,
	// so an idle one polls about once a minute.
	LastAccessTime time.Time

	// Version is the version of its Worker Deployment the worker runs, or nil for an
	// unversioned worker.
	Version *DeploymentVersion
}

// TaskQueueDescription is what the server knows of a task queue.
type TaskQueueDescription struct {

	// Pollers are the workers that polled the task queue in the last few minutes,
	// whatever version each runs.
	Pollers []TaskQueuePoller

	// CurrentVersion is the version the task queue's new work is routed to: new
	// workflows, and the tasks of AutoUpgrade and unversioned ones. It is nil while
	// that work goes to unversioned workers. A Pinned workflow's tasks go to its own
	// version, whichever is current.
	CurrentVersion *DeploymentVersion

	// RampingVersion is the version that takes RampingPercentage of the new work
	// from CurrentVersion while it is rolled out, or nil when none is.
	RampingVersion *DeploymentVersion

	// RampingPercentage is the share of the new work, from 0 to 100, that goes to
	// RampingVersion.
	RampingPercentage float32
}

// DescribeTaskQueue describes the workers polling taskQueue for the tasks of kind,
// workflow or activity ones, and the versions its work is routed to. A task queue
// nobody polls is described with no poller: the server creates a task queue when it
// is first used, so it has no name to refuse.
//
// A worker is healthy for the task queue's new work when it runs CurrentVersion, or
// is unversioned while CurrentVersion is nil: one of a version that is not current
// any more polls only for the Pinned workflows still open on it.
func (c *Client) DescribeTaskQueue(ctx context.Context, taskQueue string, kind enumspb.TaskQueueType) (*TaskQueueDescription, error) {
	described, err := c.client.DescribeTaskQueue(ctx, taskQueue, kind)
	if _, ok := errors.AsType[*serviceerror.NotFound](err); ok {
		return &TaskQueueDescription{}, nil
	}

	if err != nil {
		return nil, err
	}

	description := &TaskQueueDescription{}
	for _, poller := range described.GetPollers() {
		description.Pollers = append(description.Pollers, TaskQueuePoller{
			Identity:       poller.GetIdentity(),
			LastAccessTime: poller.GetLastAccessTime().AsTime(),
			Version:        pollerVersion(poller.GetDeploymentOptions()),
		})
	}

	if info := described.GetVersioningInfo(); info != nil {
		description.CurrentVersion = deploymentVersion(info.GetCurrentDeploymentVersion())
		description.RampingVersion = deploymentVersion(info.GetRampingDeploymentVersion())
		description.RampingPercentage = info.GetRampingVersionPercentage()
	}

	return description, nil
}

// pollerVersion returns the version a poller that sent opts runs, or nil when it
// polls unversioned: a worker may send its deployment's name and Build ID without
// being versioned.
func pollerVersion(opts *deploymentpb.WorkerDeploymentOptions) *DeploymentVersion {
	if opts.GetWorkerVersioningMode() != enumspb.WORKER_VERSIONING_MODE_VERSIONED {
		return nil
	}

	return &DeploymentVersion{
		DeploymentName: opts.GetDeploymentName(),
		BuildID:        opts.GetBuildId(),
	}
}

// deploymentVersion returns the DeploymentVersion of version, or nil when version is
// nil: the unversioned workers.
func deploymentVersion(version *deploymentpb.WorkerDeploymentVersion) *DeploymentVersion {
	if version == nil {
		return nil
	}

	return &DeploymentVersion{
		DeploymentName: version.GetDeploymentName(),
		BuildID:        version.GetBuildId(),
	}
}
