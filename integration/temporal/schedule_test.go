package temporal

import (
	"context"
	"crypto/rand"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mountaya/helix.go/service/servicetest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/mocks"
	"go.temporal.io/sdk/temporal"
)

// nonceEncoding is the encoding nonceCodec gives the payloads it encodes.
const nonceEncoding = "binary/nonce"

// nonceCodec encodes the same payload differently every time, the way a codec
// that encrypts does, by giving each a random nonce. It encrypts nothing.
type nonceCodec struct{}

// Encode gives each payload a nonce, and keeps its metadata under a prefix.
func (nonceCodec) Encode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	encoded := make([]*commonpb.Payload, len(payloads))
	for i, payload := range payloads {
		metadata := map[string][]byte{
			converter.MetadataEncoding: []byte(nonceEncoding),
			"nonce":                    []byte(rand.Text()),
		}

		for k, v := range payload.GetMetadata() {
			metadata["inner/"+k] = v
		}

		encoded[i] = &commonpb.Payload{Metadata: metadata, Data: payload.GetData()}
	}

	return encoded, nil
}

// Decode returns the payloads Encode encoded as they were, and any other as it is.
func (nonceCodec) Decode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	decoded := make([]*commonpb.Payload, len(payloads))
	for i, payload := range payloads {
		if string(payload.GetMetadata()[converter.MetadataEncoding]) != nonceEncoding {
			decoded[i] = payload
			continue
		}

		metadata := make(map[string][]byte)
		for k, v := range payload.GetMetadata() {
			if inner, ok := strings.CutPrefix(k, "inner/"); ok {
				metadata[inner] = v
			}
		}

		decoded[i] = &commonpb.Payload{Metadata: metadata, Data: payload.GetData()}
	}

	return decoded, nil
}

// newNonceConverter returns the SDK's default DataConverter with nonceCodec as its
// codec: it encodes the same value differently every time.
func newNonceConverter() converter.DataConverter {
	return converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), nonceCodec{})
}

// compiledCron stands in for the calendar the server compiles cron to: the same
// expression always compiles to the same calendar, and Describe never gives the
// expression back as one.
func compiledCron(cron string) client.ScheduleCalendarSpec {
	return client.ScheduleCalendarSpec{Comment: "compiled from " + cron}
}

// scheduleServer stands in for the server's side of the schedule "process-order",
// behind a mocked SDK client. Create and Update store what they are given, and
// Describe answers what is stored the way the server describes it: the input and
// the memo values as the payloads they were encoded to, each cron expression as
// the calendar it compiles to, and the policies with the server's defaults.
type scheduleServer struct {
	t         *testing.T
	converter converter.DataConverter
	handle    *mocks.ScheduleHandle
	stored    *client.Schedule

	// writes holds every schedule an Update wrote, in order. An Update whose
	// DoUpdate skipped it wrote nothing.
	writes []client.Schedule

	// calls counts the Updates, written or not.
	calls int

	// beforeUpdate, when set, runs at the start of every Update with its number,
	// before the schedule is described: what it writes stands for another replica
	// writing in between. The Updates it makes itself do not run it.
	beforeUpdate func(call int)
}

// newScheduleServer returns a Client over a mocked SDK client whose schedule a new
// scheduleServer holds, and the server. Both encode with newNonceConverter.
func newScheduleServer(t *testing.T) (*Client, *scheduleServer) {
	t.Helper()

	mockClient := mocks.NewClient(t)
	mockScheduleClient := mocks.NewScheduleClient(t)

	s := &scheduleServer{
		t:         t,
		converter: newNonceConverter(),
		handle:    mocks.NewScheduleHandle(t),
	}

	mockClient.On("ScheduleClient").Return(mockScheduleClient).Maybe()
	mockScheduleClient.On("GetHandle", mock.Anything, "process-order").Return(s.handle).Maybe()
	mockScheduleClient.On("Create", mock.Anything, mock.Anything).Return(s.create).Maybe()
	s.handle.On("Describe", mock.Anything).Return(s.describe).Maybe()
	s.handle.On("Update", mock.Anything, mock.Anything).Return(s.update).Maybe()

	return newClient(mockClient, &ConfigClient{DataConverter: s.converter}), s
}

// create stores the schedule opts describes, unless there is one.
func (s *scheduleServer) create(_ context.Context, opts client.ScheduleOptions) (client.ScheduleHandle, error) {
	if s.stored != nil {
		return nil, temporal.ErrScheduleAlreadyRunning
	}

	s.store(client.Schedule{
		Action: opts.Action,
		Spec:   &opts.Spec,
		Policy: &client.SchedulePolicies{Overlap: opts.Overlap, CatchupWindow: opts.CatchupWindow},
	})

	return s.handle, nil
}

// describe returns the description of the stored schedule.
func (s *scheduleServer) describe(context.Context) (*client.ScheduleDescription, error) {
	if s.stored == nil {
		return nil, serviceerror.NewNotFound("schedule not found")
	}

	return s.description(), nil
}

// update describes the stored schedule to opts.DoUpdate, and stores what it
// returns, as the SDK's Update does.
func (s *scheduleServer) update(_ context.Context, opts client.ScheduleUpdateOptions) error {
	s.calls++

	if before := s.beforeUpdate; before != nil {
		s.beforeUpdate = nil
		before(s.calls)
		s.beforeUpdate = before
	}

	if s.stored == nil {
		return serviceerror.NewNotFound("schedule not found")
	}

	update, err := opts.DoUpdate(client.ScheduleUpdateInput{Description: *s.description()})
	if errors.Is(err, temporal.ErrSkipScheduleUpdate) {
		return nil
	}

	if err != nil {
		return err
	}

	s.writes = append(s.writes, *update.Schedule)
	s.store(*update.Schedule)

	return nil
}

// description returns what Describe answers of the stored schedule, as a copy the
// caller may change.
func (s *scheduleServer) description() *client.ScheduleDescription {
	stored := *s.stored

	action := *stored.Action.(*client.ScheduleWorkflowAction)
	action.Args = slices.Clone(action.Args)
	action.Memo = maps.Clone(action.Memo)

	spec := *stored.Spec
	policy := *stored.Policy
	state := *stored.State

	return &client.ScheduleDescription{
		Schedule: client.Schedule{
			Action: &action,
			Spec:   &spec,
			Policy: &policy,
			State:  &state,
		},
	}
}

// store stores schedule as the server would describe it.
func (s *scheduleServer) store(schedule client.Schedule) {
	written := schedule.Action.(*client.ScheduleWorkflowAction)

	action := *written
	action.Args = make([]any, len(written.Args))
	for i, arg := range written.Args {
		action.Args[i] = s.encode(arg)
	}

	action.Memo = make(map[string]any, len(written.Memo))
	for k, v := range written.Memo {
		action.Memo[k] = s.encode(v)
	}

	spec := client.ScheduleSpec{}
	if schedule.Spec != nil {
		spec = *schedule.Spec
	}

	spec.Calendars = slices.Clone(spec.Calendars)
	for _, cron := range spec.CronExpressions {
		spec.Calendars = append(spec.Calendars, compiledCron(cron))
	}

	spec.CronExpressions = nil

	policy := client.SchedulePolicies{}
	if schedule.Policy != nil {
		policy = *schedule.Policy
	}

	if policy.Overlap == enumspb.SCHEDULE_OVERLAP_POLICY_UNSPECIFIED {
		policy.Overlap = enumspb.SCHEDULE_OVERLAP_POLICY_SKIP
	}

	if policy.CatchupWindow == 0 {
		policy.CatchupWindow = 365 * 24 * time.Hour
	}

	state := client.ScheduleState{}
	if schedule.State != nil {
		state = *schedule.State
	}

	s.stored = &client.Schedule{Action: &action, Spec: &spec, Policy: &policy, State: &state}
}

// encode returns v as the payload the server stores: a payload as it is, and any
// other value encoded with the server's DataConverter.
func (s *scheduleServer) encode(v any) *commonpb.Payload {
	if payload, ok := v.(*commonpb.Payload); ok {
		return payload
	}

	payload, err := s.converter.ToPayload(v)
	require.NoError(s.t, err)

	return payload
}

// betweenUpdateAndRecord runs write once, between the two updates of the next
// CreateSchedule that puts the schedule back: after it wrote the request, and
// before it describes the schedule to record its digest. What write writes stands
// for another replica starting at the same time.
func (s *scheduleServer) betweenUpdateAndRecord(write func()) {
	record := s.calls + 2

	var ran bool
	s.beforeUpdate = func(call int) {
		if call == record {
			ran = true
			write()
		}
	}

	s.t.Cleanup(func() {
		assert.True(s.t, ran, "the other replica never wrote")
	})
}

// editOutsideTheCode changes the stored schedule the way the Temporal UI does: the
// action's memo, and with it what CreateSchedule recorded, is kept as it was.
func (s *scheduleServer) editOutsideTheCode(edit func(*client.Schedule)) {
	schedule := s.description().Schedule
	edit(&schedule)
	s.store(schedule)
}

// input returns the input the stored schedule starts its workflows with.
func (s *scheduleServer) input() orderInput {
	payload := s.stored.Action.(*client.ScheduleWorkflowAction).Args[0].(*commonpb.Payload)

	var input orderInput
	require.NoError(s.t, s.converter.FromPayload(payload, &input))

	return input
}

// everyTwoMinutes is an edit made outside the code that replaces the cron
// expressions of a schedule with an interval.
func everyTwoMinutes(schedule *client.Schedule) {
	schedule.Spec = &client.ScheduleSpec{
		Intervals: []client.ScheduleIntervalSpec{{Every: 2 * time.Minute}},
	}
}

// hourly is a request of testWorkflow started every hour.
var hourly = ScheduleOptions{TaskQueue: "orders", CronExpressions: []string{"0 * * * *"}}

func TestCreateSchedule_RecordsWhatTheServerDescribes(t *testing.T) {
	c, server := newScheduleServer(t)
	request := testScheduleOptions(t, c, hourly, orderInput{OrderID: "o1"})

	require.NoError(t, c.createSchedule(t.Context(), request))

	// One write after the create, to record the digest of what the server
	// describes. It writes the spec as requested, and the input as stored.
	require.Len(t, server.writes, 1)
	assert.Equal(t, request.Spec.CronExpressions, server.writes[0].Spec.CronExpressions)

	desc := server.description()
	assert.True(t, c.fingerprintMatches(desc, request))
	assert.True(t, c.descriptionMatches(desc))
	assert.Equal(t, orderInput{OrderID: "o1"}, server.input())
	assert.Equal(t, []client.ScheduleCalendarSpec{compiledCron("0 * * * *")}, desc.Schedule.Spec.Calendars)
}

func TestCreateSchedule_NothingChangedWritesNothing(t *testing.T) {
	c, server := newScheduleServer(t)
	request := testScheduleOptions(t, c, hourly, orderInput{OrderID: "o1"})

	require.NoError(t, c.createSchedule(t.Context(), request))
	written := len(server.writes)

	// The input is encoded differently on every write, and that is not a change.
	for range 3 {
		require.NoError(t, c.createSchedule(t.Context(), request))
	}

	assert.Len(t, server.writes, written)
}

func TestCreateSchedule_ChangedOutsideTheCodeIsPutBack(t *testing.T) {
	testcases := map[string]struct {
		edit func(*client.Schedule)
	}{
		"its cron expressions replaced with an interval": {
			edit: everyTwoMinutes,
		},
		"an interval added to its cron expressions": {
			edit: func(schedule *client.Schedule) {
				schedule.Spec.Intervals = []client.ScheduleIntervalSpec{{Every: 5 * time.Minute}}
			},
		},
		"its spec bounded in time": {
			edit: func(schedule *client.Schedule) {
				schedule.Spec.EndAt = time.Date(2030, time.January, 1, 0, 0, 0, 0, time.UTC)
			},
		},
		"its input": {
			edit: func(schedule *client.Schedule) {
				schedule.Action.(*client.ScheduleWorkflowAction).Args = []any{orderInput{OrderID: "edited"}}
			},
		},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			c, server := newScheduleServer(t)
			request := testScheduleOptions(t, c, hourly, orderInput{OrderID: "o1"})

			require.NoError(t, c.createSchedule(t.Context(), request))
			want := server.description().Schedule.Spec

			server.editOutsideTheCode(tc.edit)
			written := len(server.writes)

			require.NoError(t, c.createSchedule(t.Context(), request))

			// Put back, then recorded.
			assert.Len(t, server.writes, written+2)
			assert.Equal(t, want, server.description().Schedule.Spec)
			assert.Equal(t, orderInput{OrderID: "o1"}, server.input())

			// Put back once: the next startup finds nothing to do.
			written = len(server.writes)
			require.NoError(t, c.createSchedule(t.Context(), request))
			assert.Len(t, server.writes, written)
		})
	}
}

func TestCreateSchedule_PausedScheduleChangedOutsideTheCodeStaysPaused(t *testing.T) {
	c, server := newScheduleServer(t)
	request := testScheduleOptions(t, c, hourly, orderInput{OrderID: "o1"})

	require.NoError(t, c.createSchedule(t.Context(), request))
	want := server.description().Schedule.Spec

	server.editOutsideTheCode(func(schedule *client.Schedule) {
		everyTwoMinutes(schedule)
		schedule.State = &client.ScheduleState{Paused: true, Note: "paused by an operator"}
	})
	written := len(server.writes)

	require.NoError(t, c.createSchedule(t.Context(), request))

	require.Len(t, server.writes, written+2)
	assert.Equal(t, want, server.description().Schedule.Spec)

	// Neither write touched the state.
	for _, schedule := range server.writes[written:] {
		assert.Equal(t, &client.ScheduleState{Paused: true, Note: "paused by an operator"}, schedule.State)
	}
}

func TestCreateSchedule_ScheduleWithoutDescribedDigestIsPutBackOnce(t *testing.T) {
	c, server := newScheduleServer(t)
	request := testScheduleOptions(t, c, hourly, orderInput{OrderID: "o1"})

	// A schedule an earlier release created holds the fingerprint of the request
	// and nothing else: whether its spec is still the one it created is unknown.
	server.store(client.Schedule{Action: request.Action, Spec: &request.Spec})
	server.editOutsideTheCode(everyTwoMinutes)

	require.NoError(t, c.createSchedule(t.Context(), request))

	require.Len(t, server.writes, 2)
	assert.Equal(t, []client.ScheduleCalendarSpec{compiledCron("0 * * * *")}, server.description().Schedule.Spec.Calendars)
	assert.Empty(t, server.description().Schedule.Spec.Intervals)

	require.NoError(t, c.createSchedule(t.Context(), request))
	assert.Len(t, server.writes, 2)
}

func TestCreateSchedule_ConcurrentReplicas(t *testing.T) {
	t.Run("one that writes the same request between the update and the record", func(t *testing.T) {
		c, server := newScheduleServer(t)
		request := testScheduleOptions(t, c, hourly, orderInput{OrderID: "o1"})

		require.NoError(t, c.createSchedule(t.Context(), request))
		server.editOutsideTheCode(everyTwoMinutes)

		// The other replica's update lands before this one records: it encoded the
		// input anew, and dropped the digest.
		server.betweenUpdateAndRecord(func() {
			update := requestedUpdate(*server.description(), request, request.Action)
			server.store(*update.Schedule)
		})

		require.NoError(t, c.createSchedule(t.Context(), request))
		assert.True(t, c.descriptionMatches(server.description()))

		// What the other replica records next, and what the next startup finds, are
		// already there.
		written := len(server.writes)
		server.beforeUpdate = nil
		require.NoError(t, c.recordDescription(t.Context(), server.handle, request))
		require.NoError(t, c.createSchedule(t.Context(), request))
		assert.Len(t, server.writes, written)
	})

	t.Run("one that records first", func(t *testing.T) {
		c, server := newScheduleServer(t)
		request := testScheduleOptions(t, c, hourly, orderInput{OrderID: "o1"})

		require.NoError(t, c.createSchedule(t.Context(), request))
		server.editOutsideTheCode(everyTwoMinutes)

		var recorded int
		server.betweenUpdateAndRecord(func() {
			require.NoError(t, c.createSchedule(t.Context(), request))
			recorded = len(server.writes)
		})

		// This replica's record finds the digest already there, and writes nothing.
		require.NoError(t, c.createSchedule(t.Context(), request))
		assert.Len(t, server.writes, recorded)
		assert.True(t, c.descriptionMatches(server.description()))
	})

	t.Run("one that writes another request between the update and the record", func(t *testing.T) {
		c, server := newScheduleServer(t)
		request := testScheduleOptions(t, c, hourly, orderInput{OrderID: "o1"})
		other := testScheduleOptions(t, c, hourly, orderInput{OrderID: "o2"})

		require.NoError(t, c.createSchedule(t.Context(), request))
		server.editOutsideTheCode(everyTwoMinutes)

		server.betweenUpdateAndRecord(func() {
			update := requestedUpdate(*server.description(), other, other.Action)
			server.store(*update.Schedule)
		})

		// Not an error, and nothing recorded over the other request: recording it
		// would put this request's fingerprint on the other request's input.
		require.NoError(t, c.createSchedule(t.Context(), request))

		desc := server.description()
		assert.True(t, c.fingerprintMatches(desc, other))
		assert.False(t, c.descriptionMatches(desc))
		assert.Equal(t, orderInput{OrderID: "o2"}, server.input())

		// The schedule is the other replica's to record.
		require.NoError(t, c.recordDescription(t.Context(), server.handle, other))
		assert.True(t, c.descriptionMatches(server.description()))
	})
}

func TestRecordDescription_SkipsWhatItCannotRecord(t *testing.T) {
	c, server := newScheduleServer(t)
	request := testScheduleOptions(t, c, hourly, orderInput{OrderID: "o1"})

	// A schedule the request did not write, for one.
	other := testScheduleOptions(t, c, hourly, orderInput{OrderID: "o2"})
	server.store(client.Schedule{Action: other.Action, Spec: &other.Spec})

	require.NoError(t, c.recordDescription(t.Context(), server.handle, request))
	assert.Empty(t, server.writes)
}

func TestDescribedDigest(t *testing.T) {
	payload := func(data string) *commonpb.Payload {
		return &commonpb.Payload{
			Metadata: map[string][]byte{"encoding": []byte("json/plain")},
			Data:     []byte(data),
		}
	}

	described := func(spec *client.ScheduleSpec, args ...any) *client.ScheduleDescription {
		return &client.ScheduleDescription{
			Schedule: client.Schedule{
				Action: &client.ScheduleWorkflowAction{Workflow: "process-order", Args: args},
				Spec:   spec,
			},
		}
	}

	hour := func() *client.ScheduleSpec {
		return &client.ScheduleSpec{
			Calendars: []client.ScheduleCalendarSpec{{
				Second: []client.ScheduleRange{{Start: 0}},
				Minute: []client.ScheduleRange{{Start: 0}},
				Hour:   []client.ScheduleRange{{Start: 0, End: 23, Step: 1}},
			}},
			Intervals: []client.ScheduleIntervalSpec{},
			Skip:      []client.ScheduleCalendarSpec{},
		}
	}

	digest := func(desc *client.ScheduleDescription) string {
		got, ok := describedDigest(desc)
		require.True(t, ok)

		return got
	}

	t.Run("every part of the spec and of the input changes it", func(t *testing.T) {
		baseline := digest(described(hour(), payload(`{"OrderID":"o1"}`)))
		assert.Equal(t, baseline, digest(described(hour(), payload(`{"OrderID":"o1"}`))), "the same description has the same digest")

		edits := map[string]func(*client.ScheduleSpec){
			"calendars": func(spec *client.ScheduleSpec) { spec.Calendars[0].Hour[0].Step = 2 },
			"intervals": func(spec *client.ScheduleSpec) {
				spec.Intervals = []client.ScheduleIntervalSpec{{Every: 2 * time.Minute}}
			},
			"skip": func(spec *client.ScheduleSpec) {
				spec.Skip = []client.ScheduleCalendarSpec{{Month: []client.ScheduleRange{{Start: 8}}}}
			},
			"start":     func(spec *client.ScheduleSpec) { spec.StartAt = time.Date(2030, time.January, 1, 0, 0, 0, 0, time.UTC) },
			"end":       func(spec *client.ScheduleSpec) { spec.EndAt = time.Date(2030, time.January, 1, 0, 0, 0, 0, time.UTC) },
			"jitter":    func(spec *client.ScheduleSpec) { spec.Jitter = time.Minute },
			"time zone": func(spec *client.ScheduleSpec) { spec.TimeZoneName = "Europe/Paris" },
			"cron":      func(spec *client.ScheduleSpec) { spec.CronExpressions = []string{"0 * * * *"} },
		}

		for name, edit := range edits {
			spec := hour()
			edit(spec)
			assert.NotEqual(t, baseline, digest(described(spec, payload(`{"OrderID":"o1"}`))), name)
		}

		assert.NotEqual(t, baseline, digest(described(hour(), payload(`{"OrderID":"o2"}`))), "input data")
		assert.NotEqual(t, baseline, digest(described(hour())), "no input")

		encoded := payload(`{"OrderID":"o1"}`)
		encoded.Metadata["nonce"] = []byte("1")
		assert.NotEqual(t, baseline, digest(described(hour(), encoded)), "input metadata")
	})

	t.Run("a description without a spec has the digest of an empty one", func(t *testing.T) {
		assert.Equal(t, digest(described(&client.ScheduleSpec{})), digest(described(nil)))
	})

	t.Run("a description it cannot digest", func(t *testing.T) {
		_, ok := describedDigest(&client.ScheduleDescription{})
		assert.False(t, ok, "no action")

		_, ok = describedDigest(described(hour(), orderInput{OrderID: "o1"}))
		assert.False(t, ok, "an input that is not a payload")
	})

	// Every schedule carries the digest the release that last wrote it recorded, so
	// a change to how it is computed puts every schedule back once.
	t.Run("the digest is the one this release records", func(t *testing.T) {
		spec := hour()
		spec.Jitter = 30 * time.Second
		spec.TimeZoneName = "UTC"

		assert.Equal(t, "3e453ac65ba1a27a962f3f24e818792c3d00a7d3751a62c769c3a9c36180cbad", digest(described(spec, payload(`{"OrderID":"<o1>"}`))))
	})
}

// TestCreateSchedule_AgainstAServer runs CreateSchedule against a Temporal dev
// server rather than scheduleServer: how the server describes the spec it compiled
// from cron expressions, and whether it describes it the same way after every
// write, is the server's to say.
func TestCreateSchedule_AgainstAServer(t *testing.T) {
	address := startTemporal(t)
	svc, _ := servicetest.New(t)

	c, err := Connect(t.Context(), svc, ConfigClient{Address: address, DataConverter: newNonceConverter()})
	require.NoError(t, err)

	input := orderInput{OrderID: "o1"}
	opts := func(id string) ScheduleOptions {
		opts := hourly
		opts.ID = id

		return opts
	}

	handle := func(id string) client.ScheduleHandle {
		return c.client.ScheduleClient().GetHandle(t.Context(), id)
	}

	describe := func(t *testing.T, id string) *client.ScheduleDescription {
		t.Helper()

		desc, err := handle(id).Describe(t.Context())
		require.NoError(t, err)

		return desc
	}

	start := func(t *testing.T, id string) {
		t.Helper()

		require.NoError(t, c.CreateSchedule(t.Context(), testWorkflow, opts(id), input))
	}

	// editOutsideTheCode changes the schedule the way the Temporal UI does: the
	// whole schedule is written back, its action's memo as it was.
	editOutsideTheCode := func(t *testing.T, id string, edit func(*client.Schedule)) {
		t.Helper()

		err := handle(id).Update(t.Context(), client.ScheduleUpdateOptions{
			DoUpdate: func(in client.ScheduleUpdateInput) (*client.ScheduleUpdate, error) {
				schedule := in.Description.Schedule
				edit(&schedule)

				return &client.ScheduleUpdate{Schedule: &schedule}, nil
			},
		})
		require.NoError(t, err)
	}

	// startAgainWritesNothing starts once more, and asserts the schedule was not
	// written: the server moves its update time on every write.
	startAgainWritesNothing := func(t *testing.T, id string) {
		t.Helper()

		before := describe(t, id).Info.LastUpdateAt
		require.True(t, before.After(time.Unix(0, 0)), "the server describes no update time: a write could not be told")

		start(t, id)
		assert.Equal(t, before, describe(t, id).Info.LastUpdateAt, "the schedule was written although nothing changed it")
	}

	assertInput := func(t *testing.T, desc *client.ScheduleDescription) {
		t.Helper()

		payload, ok := desc.Schedule.Action.(*client.ScheduleWorkflowAction).Args[0].(*commonpb.Payload)
		require.True(t, ok)

		var got orderInput
		require.NoError(t, c.converter.FromPayload(payload, &got))
		assert.Equal(t, input, got)
	}

	// compiled is the spec the server describes for the request's cron expressions.
	start(t, "reference")
	compiled := describe(t, "reference").Schedule.Spec
	require.NotEmpty(t, compiled.Calendars)
	require.Empty(t, compiled.Intervals)

	t.Run("a schedule nothing changed is not written again", func(t *testing.T) {
		assert.True(t, c.descriptionMatches(describe(t, "reference")))
		startAgainWritesNothing(t, "reference")
	})

	t.Run("a spec changed outside the code is put back", func(t *testing.T) {
		start(t, "spec")
		editOutsideTheCode(t, "spec", everyTwoMinutes)
		require.NotEqual(t, compiled, describe(t, "spec").Schedule.Spec)

		start(t, "spec")

		desc := describe(t, "spec")
		assert.Equal(t, compiled, desc.Schedule.Spec)
		assert.False(t, desc.Schedule.State.Paused)
		startAgainWritesNothing(t, "spec")
	})

	t.Run("a paused schedule changed outside the code is put back, paused", func(t *testing.T) {
		start(t, "paused")
		require.NoError(t, handle("paused").Pause(t.Context(), client.SchedulePauseOptions{Note: "paused by an operator"}))
		editOutsideTheCode(t, "paused", everyTwoMinutes)

		start(t, "paused")

		desc := describe(t, "paused")
		assert.Equal(t, compiled, desc.Schedule.Spec)
		assert.True(t, desc.Schedule.State.Paused)
		assert.Equal(t, "paused by an operator", desc.Schedule.State.Note)
		startAgainWritesNothing(t, "paused")
	})

	t.Run("an input changed outside the code is put back", func(t *testing.T) {
		start(t, "input")

		edited, err := c.converter.ToPayload(orderInput{OrderID: "edited"})
		require.NoError(t, err)

		editOutsideTheCode(t, "input", func(schedule *client.Schedule) {
			schedule.Action.(*client.ScheduleWorkflowAction).Args = []any{edited}
		})

		start(t, "input")

		assertInput(t, describe(t, "input"))
		startAgainWritesNothing(t, "input")
	})

	t.Run("a schedule an earlier release created is put back once", func(t *testing.T) {
		request, err := c.scheduleOptions(testWorkflow.Name(), opts("earlier"), input)
		require.NoError(t, err)

		_, err = c.client.ScheduleClient().Create(t.Context(), request)
		require.NoError(t, err)
		editOutsideTheCode(t, "earlier", everyTwoMinutes)

		start(t, "earlier")

		desc := describe(t, "earlier")
		assert.Equal(t, compiled, desc.Schedule.Spec)
		assert.True(t, c.descriptionMatches(desc))
		startAgainWritesNothing(t, "earlier")
	})

	t.Run("replicas starting at once", func(t *testing.T) {
		startAll := func(t *testing.T) {
			t.Helper()

			errs := make([]error, 8)

			var wg sync.WaitGroup
			for i := range errs {
				wg.Go(func() {
					errs[i] = c.CreateSchedule(t.Context(), testWorkflow, opts("replicas"), input)
				})
			}

			wg.Wait()

			for _, err := range errs {
				require.NoError(t, err)
			}
		}

		// All of them creating it, then all of them putting it back.
		startAll(t)
		editOutsideTheCode(t, "replicas", everyTwoMinutes)
		startAll(t)

		desc := describe(t, "replicas")
		assert.Equal(t, compiled, desc.Schedule.Spec)
		assertInput(t, desc)
		startAgainWritesNothing(t, "replicas")
	})
}
