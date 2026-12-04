package temporal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"time"

	"github.com/mountaya/helix.go/errorstack"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
)

// scheduleFingerprintMemo is the memo key CreateSchedule records the fingerprint
// of the schedule it asked for under, on the action of the schedule.
//
// It is how a later CreateSchedule tells whether the schedule still matches what
// the code asks for. The server turns cron expressions into calendar specs and
// does not keep the expressions, so the spec it describes cannot be compared with
// the one requested; and a schedule's own memo cannot be updated, while its action
// can. The memo is therefore also on every workflow the schedule starts.
const scheduleFingerprintMemo = "helix.schedule.fingerprint"

// scheduleDescribedMemo is the memo key CreateSchedule records, on the action of
// the schedule, the digest of the spec and the input the server describes for the
// schedule once CreateSchedule has created or updated it.
//
// It is how a later CreateSchedule tells a change made outside the code, in the
// Temporal UI or with the CLI: such a change keeps the action's memo, and with it
// the fingerprint of the request. The spec the server describes is compared with
// the one it described after the last write rather than with the request, since
// the request's cron expressions are described as the calendars they compile to.
const scheduleDescribedMemo = "helix.schedule.described"

// ScheduleOptions holds the options to pass for creating a new schedule of a
// workflow.
type ScheduleOptions struct {

	// ID identifies the schedule, and the workflows it starts.
	//
	// Default:
	//
	//   the workflow's name
	ID string

	// TaskQueue is the task queue the scheduled workflows are started on.
	//
	// Required.
	TaskQueue string

	// CronExpressions are the times the workflow is started at, as cron
	// expressions. The schedule starts it at the union of all of them.
	CronExpressions []string

	// OverlapPolicy controls what happens when an Action would be started by a
	// Schedule at the same time that an older Action is still running.
	//
	// Default:
	//
	//   enumspb.SCHEDULE_OVERLAP_POLICY_SKIP
	OverlapPolicy enumspb.ScheduleOverlapPolicy

	// CatchupWindow is how late a run the server missed, because it was down or could
	// not take the Action, may still be started once it is back. A run missed for
	// longer is dropped. It must be at least 10 seconds, the server's own minimum.
	//
	// Default:
	//
	//   the server's, one year
	CatchupWindow time.Duration

	// WorkflowExecutionTimeout bounds each workflow the schedule starts, its retries
	// and continuations included. Set it on a schedule whose OverlapPolicy skips:
	// without it, a run that never closes holds back every run after it.
	//
	// Default:
	//
	//   none
	WorkflowExecutionTimeout time.Duration
}

// minCatchupWindow is the shortest catch-up window the server accepts.
const minCatchupWindow = 10 * time.Second

// validate returns the validation entries of what opts holds that no schedule can be
// created from.
func (opts ScheduleOptions) validate() []errorstack.Entry {
	var entries []errorstack.Entry

	if opts.CatchupWindow != 0 && opts.CatchupWindow < minCatchupWindow {
		entries = append(entries, errorstack.Entry{
			Message: "Must be 0 or at least 10 seconds",
			Path:    []any{"options", "catchup_window"},
		})
	}

	if opts.WorkflowExecutionTimeout < 0 {
		entries = append(entries, errorstack.Entry{
			Message: "Must not be negative",
			Path:    []any{"options", "workflow_execution_timeout"},
		})
	}

	return entries
}

// CreateSchedule makes sure a Temporal Schedule starts wf with input as opts
// describes, and is meant to be called on every startup of every replica, or by a
// versioned worker (ConfigWorker.Versioning) from Worker.OnCurrent: under Worker
// Versioning, a replica of an earlier version that restarts while that version
// drains would otherwise put the schedule back to what the earlier code asked for.
//
// It creates the schedule when there is none. When there is one already, it
// leaves it alone if it matches the request, with no error and none recorded in
// traces, and otherwise puts it back to what the request asks for. The code wins
// over a change made outside it too, in the Temporal UI or with the CLI: a
// schedule whose spec, input, workflow, task queue, execution timeout, overlap
// policy or the catch-up window the request sets was changed is put back on the
// next startup.
//
// What is kept is the schedule's state: a paused schedule stays paused, with its
// note, whether it was put back or not. A replica creating or updating the
// schedule at the same time is not an error either: the schedule ends up as the
// last replica to write it asks.
//
// Whether a schedule matches is decided by the parts the server describes as they
// were requested, and by two digests recorded on the schedule's action: a
// fingerprint of the request, and a digest of the spec and the input as the server
// described them after the last write. Recording the second takes one more update
// after every create or update. The action's memo holds both, and is therefore
// also on every workflow the schedule starts.
//
// A schedule whose workflow or ID the code no longer names is not touched: it goes
// on starting what it starts. Delete it with DeleteSchedule.
func (c *Client) CreateSchedule[Input, Result any](
	ctx context.Context,
	wf Workflow[Input, Result],
	opts ScheduleOptions,
	input Input,
) error {
	request, err := c.scheduleOptions(wf.name, opts, input)
	if err != nil {
		return err
	}

	return c.createSchedule(ctx, request)
}

// scheduleOptions builds the SDK options CreateSchedule asks for, with the
// fingerprint of the request on the action's memo.
func (c *Client) scheduleOptions(workflowName string, opts ScheduleOptions, input any) (client.ScheduleOptions, error) {
	if entries := opts.validate(); len(entries) > 0 {
		return client.ScheduleOptions{}, errorstack.NewValidation(entries...)
	}

	id := opts.ID
	if id == "" {
		id = workflowName
	}

	overlap := opts.OverlapPolicy
	if overlap == enumspb.SCHEDULE_OVERLAP_POLICY_UNSPECIFIED {
		overlap = enumspb.SCHEDULE_OVERLAP_POLICY_SKIP
	}

	fingerprint, err := scheduleFingerprint(workflowName, opts, overlap, input)
	if err != nil {
		return client.ScheduleOptions{}, err
	}

	return client.ScheduleOptions{
		ID: id,
		Spec: client.ScheduleSpec{
			CronExpressions: opts.CronExpressions,
		},
		Action: &client.ScheduleWorkflowAction{
			ID:        id,
			Workflow:  workflowName,
			TaskQueue: opts.TaskQueue,
			Args:      []any{input},
			Memo: map[string]any{
				scheduleFingerprintMemo: fingerprint,
			},
			WorkflowExecutionTimeout: opts.WorkflowExecutionTimeout,
		},
		Overlap:       overlap,
		CatchupWindow: opts.CatchupWindow,
	}, nil
}

// createSchedule creates the schedule opts describes, or brings the existing one
// in line with it.
func (c *Client) createSchedule(ctx context.Context, opts client.ScheduleOptions) error {
	schedules := c.client.ScheduleClient()
	handle := schedules.GetHandle(ctx, opts.ID)

	// Describe first rather than create and handle the conflict: the tracing
	// interceptor records a failed Create as a span error, and a schedule that
	// already exists is the normal case on every startup but the first.
	desc, err := handle.Describe(ctx)
	if err == nil {
		return c.reconcileSchedule(ctx, handle, desc, opts)
	}

	if _, ok := errors.AsType[*serviceerror.NotFound](err); !ok {
		return err
	}

	_, err = schedules.Create(ctx, opts)
	if err == nil {
		return c.recordDescription(ctx, handle, opts)
	}

	if !errors.Is(err, temporal.ErrScheduleAlreadyRunning) {
		return err
	}

	// Another replica created it between Describe and Create. That is not a
	// conflict: check what it created the same way as a schedule found by Describe.
	desc, err = handle.Describe(ctx)
	if err != nil {
		return err
	}

	return c.reconcileSchedule(ctx, handle, desc, opts)
}

// reconcileSchedule puts the schedule handle refers to, which desc describes, back
// to what opts asks for, unless it already matches it.
func (c *Client) reconcileSchedule(
	ctx context.Context,
	handle client.ScheduleHandle,
	desc *client.ScheduleDescription,
	opts client.ScheduleOptions,
) error {
	if schedulesMatch(desc, opts) && c.fingerprintMatches(desc, opts) && c.descriptionMatches(desc) {
		return nil
	}

	err := handle.Update(ctx, client.ScheduleUpdateOptions{
		DoUpdate: func(in client.ScheduleUpdateInput) (*client.ScheduleUpdate, error) {
			return requestedUpdate(in.Description, opts, opts.Action), nil
		},
	})
	if err != nil {
		return err
	}

	return c.recordDescription(ctx, handle, opts)
}

// recordDescription records on the action of the schedule handle refers to, which
// was just created or updated from opts, the digest of its spec and input as the
// server describes them, for a later CreateSchedule to tell a change made outside
// the code by.
//
// The update writes the request again, and the digest is taken of the description
// that update starts from, so that what is recorded is what is written. The spec is
// written as requested: the server compiles the same cron expressions to the same
// calendars, which it then describes as it did. The input is written back as
// described instead: a DataConverter whose codec encrypts encodes the same input
// differently every time, so encoding it again would change what was digested.
//
// Nothing is written to a schedule that no longer holds the request, or whose
// digest is already recorded: another replica wrote it in the meantime. One that
// wrote the same request records the digest itself. One that wrote another request
// records it too, or the next startup puts it back: recording it here would put the
// fingerprint of this request on the input of the other.
func (c *Client) recordDescription(ctx context.Context, handle client.ScheduleHandle, opts client.ScheduleOptions) error {
	return handle.Update(ctx, client.ScheduleUpdateOptions{
		DoUpdate: func(in client.ScheduleUpdateInput) (*client.ScheduleUpdate, error) {
			desc := &in.Description
			if !schedulesMatch(desc, opts) || !c.fingerprintMatches(desc, opts) || c.descriptionMatches(desc) {
				return nil, temporal.ErrSkipScheduleUpdate
			}

			// A description that cannot be digested is not one the SDK gives today.
			// Recording nothing then is safe: the next startup puts the schedule back
			// again, as it would a schedule changed outside the code.
			digest, ok := describedDigest(desc)
			if !ok {
				return nil, temporal.ErrSkipScheduleUpdate
			}

			// schedulesMatch matched a workflow action on both sides.
			described, _ := desc.Schedule.Action.(*client.ScheduleWorkflowAction)
			requested, _ := opts.Action.(*client.ScheduleWorkflowAction)

			action := *requested
			action.Args = described.Args
			action.Memo = make(map[string]any, len(requested.Memo)+1)
			maps.Copy(action.Memo, requested.Memo)
			action.Memo[scheduleDescribedMemo] = digest

			return requestedUpdate(in.Description, opts, &action), nil
		},
	})
}

// requestedUpdate returns the update that puts the schedule desc describes back to
// what opts asks for, with action as its action. The schedule's state is kept, and
// so are the policies opts does not set.
func requestedUpdate(desc client.ScheduleDescription, opts client.ScheduleOptions, action client.ScheduleAction) *client.ScheduleUpdate {
	schedule := desc.Schedule
	schedule.Spec = &opts.Spec
	schedule.Action = action

	policies := client.SchedulePolicies{}
	if schedule.Policy != nil {
		policies = *schedule.Policy
	}

	policies.Overlap = opts.Overlap
	policies.CatchupWindow = opts.CatchupWindow
	schedule.Policy = &policies

	return &client.ScheduleUpdate{Schedule: &schedule}
}

// DeleteSchedule deletes the schedule id identifies. A schedule that does not exist is
// no error, so a program may delete on every startup a schedule it no longer creates.
//
// The workflows the schedule started are left running.
func (c *Client) DeleteSchedule(ctx context.Context, id string) error {
	err := c.client.ScheduleClient().GetHandle(ctx, id).Delete(ctx)
	if _, ok := errors.AsType[*serviceerror.NotFound](err); ok {
		return nil
	}

	return err
}

// fingerprintMatches reports whether the schedule desc describes was last created
// or updated from the request opts holds.
func (c *Client) fingerprintMatches(desc *client.ScheduleDescription, opts client.ScheduleOptions) bool {
	requested, ok := opts.Action.(*client.ScheduleWorkflowAction)
	if !ok {
		return false
	}

	fingerprint, ok := c.recordedMemo(desc, scheduleFingerprintMemo)

	return ok && fingerprint == requested.Memo[scheduleFingerprintMemo]
}

// descriptionMatches reports whether the spec and the input of the schedule desc
// describes are those it was described with after the last write CreateSchedule
// made, so that nothing changed them since.
func (c *Client) descriptionMatches(desc *client.ScheduleDescription) bool {
	recorded, ok := c.recordedMemo(desc, scheduleDescribedMemo)
	if !ok {
		return false
	}

	digest, ok := describedDigest(desc)

	return ok && digest == recorded
}

// recordedMemo returns the string CreateSchedule recorded under key on the action
// of the schedule desc describes, and false when there is none.
func (c *Client) recordedMemo(desc *client.ScheduleDescription, key string) (string, bool) {
	action, ok := desc.Schedule.Action.(*client.ScheduleWorkflowAction)
	if !ok {
		return "", false
	}

	// Describe hands memo values back as the payloads the server stores, encoded
	// with the client's DataConverter.
	payload, ok := action.Memo[key].(*commonpb.Payload)
	if !ok {
		return "", false
	}

	var value string
	if err := c.converter.FromPayload(payload, &value); err != nil {
		return "", false
	}

	return value, true
}

// schedulesMatch reports whether the existing schedule matches the requested
// schedule options by comparing overlap policy, workflow name, task queue, and the
// catch-up window and execution timeout the request sets: the parts of a schedule
// that can be compared as they are described. It catches a schedule changed outside
// the code; fingerprintMatches catches the rest.
func schedulesMatch(desc *client.ScheduleDescription, opts client.ScheduleOptions) bool {

	// Compare overlap policy. The server normalizes UNSPECIFIED (0) to SKIP (1),
	// so treat UNSPECIFIED as SKIP for comparison purposes.
	existingOverlap := enumspb.SCHEDULE_OVERLAP_POLICY_SKIP
	if desc.Schedule.Policy != nil && desc.Schedule.Policy.Overlap != enumspb.SCHEDULE_OVERLAP_POLICY_UNSPECIFIED {
		existingOverlap = desc.Schedule.Policy.Overlap
	}

	requestedOverlap := opts.Overlap
	if requestedOverlap == enumspb.SCHEDULE_OVERLAP_POLICY_UNSPECIFIED {
		requestedOverlap = enumspb.SCHEDULE_OVERLAP_POLICY_SKIP
	}

	if existingOverlap != requestedOverlap {
		return false
	}

	// A window left to the server is described as whatever the server defaults it to,
	// so it is compared only when the request sets one.
	if opts.CatchupWindow != 0 && (desc.Schedule.Policy == nil || desc.Schedule.Policy.CatchupWindow != opts.CatchupWindow) {
		return false
	}

	existing, ok := desc.Schedule.Action.(*client.ScheduleWorkflowAction)
	if !ok {
		return false
	}

	requested, ok := opts.Action.(*client.ScheduleWorkflowAction)
	if !ok {
		return false
	}

	existingWorkflow, _ := existing.Workflow.(string)
	requestedWorkflow, _ := requested.Workflow.(string)
	if existingWorkflow != requestedWorkflow {
		return false
	}

	return existing.TaskQueue == requested.TaskQueue &&
		existing.WorkflowExecutionTimeout == requested.WorkflowExecutionTimeout
}

// scheduleFingerprint returns a digest of everything CreateSchedule was asked for.
//
// The input is encoded as JSON for it, rather than with the client's
// DataConverter: a converter with an encrypting codec encodes the same value
// differently every time, and a fingerprint that changes on every startup would
// update the schedule on every startup.
//
// The encoder is the v1 encoding/json, on purpose. The fingerprint is compared
// with the one an earlier release recorded, so encoding it differently would
// update every schedule once. And json/v2 has no default encoding for a
// time.Duration, which an input, encoded for the workflow by the SDK's v1-based
// converter, is free to hold.
//
// For the same reason a setting added since is encoded only when it is set: a request
// that does not use it keeps the fingerprint it always had.
func scheduleFingerprint(
	workflowName string,
	opts ScheduleOptions,
	overlap enumspb.ScheduleOverlapPolicy,
	input any,
) (string, error) {
	encoded, err := json.Marshal(struct {
		Workflow  string   `json:"workflow"`
		TaskQueue string   `json:"task_queue"`
		Cron      []string `json:"cron"`
		Overlap   int32    `json:"overlap"`
		Input     any      `json:"input"`

		CatchupWindow            time.Duration `json:"catchup_window,omitempty"`
		WorkflowExecutionTimeout time.Duration `json:"workflow_execution_timeout,omitempty"`
	}{
		Workflow:  workflowName,
		TaskQueue: opts.TaskQueue,
		Cron:      opts.CronExpressions,
		Overlap:   int32(overlap),
		Input:     input,

		CatchupWindow:            opts.CatchupWindow,
		WorkflowExecutionTimeout: opts.WorkflowExecutionTimeout,
	})
	if err != nil {
		return "", errorstack.NewValidation(errorstack.Entry{
			Message: "Must be serializable as JSON; " + err.Error(),
			Path:    []any{"input"},
		})
	}

	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}

// describedPayload is a payload of a schedule's input as describedDigest encodes
// it.
type describedPayload struct {
	Metadata map[string][]byte `json:"metadata"`
	Data     []byte            `json:"data"`
}

// describedDigest returns a digest of the spec and the input of the schedule desc
// describes, as the server describes them, and false when desc has no workflow
// action or holds an input that is not the payloads the server stores.
//
// The input is digested as those payloads rather than decoded: they change only
// when the schedule is written, whatever the DataConverter's codec does.
//
// The encoder is the v1 encoding/json, as for scheduleFingerprint. Every schedule
// carries the digest of the release that last wrote it, so encoding it differently,
// or the SDK describing a spec differently, puts every schedule back once: that
// changes nothing a schedule does, since it is then what the code asks for again.
func describedDigest(desc *client.ScheduleDescription) (string, bool) {
	action, ok := desc.Schedule.Action.(*client.ScheduleWorkflowAction)
	if !ok {
		return "", false
	}

	input := make([]describedPayload, len(action.Args))
	for i, arg := range action.Args {
		payload, ok := arg.(*commonpb.Payload)
		if !ok {
			return "", false
		}

		input[i] = describedPayload{
			Metadata: payload.GetMetadata(),
			Data:     payload.GetData(),
		}
	}

	spec := desc.Schedule.Spec
	if spec == nil {
		spec = &client.ScheduleSpec{}
	}

	encoded, err := json.Marshal(struct {
		Calendars    []client.ScheduleCalendarSpec `json:"calendars"`
		Intervals    []client.ScheduleIntervalSpec `json:"intervals"`
		Cron         []string                      `json:"cron,omitempty"`
		Skip         []client.ScheduleCalendarSpec `json:"skip"`
		StartAt      time.Time                     `json:"start_at"`
		EndAt        time.Time                     `json:"end_at"`
		Jitter       time.Duration                 `json:"jitter"`
		TimeZoneName string                        `json:"time_zone_name"`
		Input        []describedPayload            `json:"input"`
	}{
		Calendars:    spec.Calendars,
		Intervals:    spec.Intervals,
		Cron:         spec.CronExpressions,
		Skip:         spec.Skip,
		StartAt:      spec.StartAt,
		EndAt:        spec.EndAt,
		Jitter:       spec.Jitter,
		TimeZoneName: spec.TimeZoneName,
		Input:        input,
	})
	if err != nil {
		return "", false
	}

	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), true
}
