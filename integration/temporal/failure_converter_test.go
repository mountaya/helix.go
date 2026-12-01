package temporal

import (
	"testing"

	"github.com/mountaya/helix.go/service/servicetest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
)

// failureOptions returns the options a client encoding with dc is dialed with.
func failureOptions(t *testing.T, dc converter.DataConverter) client.Options {
	t.Helper()

	svc, _ := servicetest.New(t)

	opts, _, err := clientOptions(svc, &ConfigClient{Address: "127.0.0.1:7233", Namespace: "default", DataConverter: dc}, "temporal", "config")
	require.NoError(t, err)

	return opts
}

// TestClientOptions_ErrorDetailsUseTheConfiguredDataConverter pins that a payload
// codec covers the details of an error, both ways, and leaves its message readable.
func TestClientOptions_ErrorDetailsUseTheConfiguredDataConverter(t *testing.T) {
	dc := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), markingCodec{})
	opts := failureOptions(t, dc)
	require.NotNil(t, opts.FailureConverter)

	failure := opts.FailureConverter.ErrorToFailure(temporal.NewApplicationError("card declined", "CardDeclined", "attempt-3"))
	assert.Equal(t, "card declined", failure.GetMessage())

	payloads := failure.GetApplicationFailureInfo().GetDetails().GetPayloads()
	require.Len(t, payloads, 1)
	assert.Equal(t, markingEncoding, string(payloads[0].GetMetadata()[converter.MetadataEncoding]))

	var read string
	var application *temporal.ApplicationError
	require.ErrorAs(t, opts.FailureConverter.FailureToError(failure), &application)
	require.NoError(t, application.Details(&read))
	assert.Equal(t, "attempt-3", read)
}

// TestClientOptions_LastHeartbeatUsesTheConfiguredDataConverter pins that the last
// heartbeat of an activity that timed out, which the server hands back as the worker
// encoded it, is read back.
func TestClientOptions_LastHeartbeatUsesTheConfiguredDataConverter(t *testing.T) {
	dc := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), markingCodec{})
	opts := failureOptions(t, dc)

	heartbeat, err := dc.ToPayloads("page-7")
	require.NoError(t, err)

	failure := opts.FailureConverter.ErrorToFailure(temporal.NewHeartbeatTimeoutError())
	require.NotNil(t, failure.GetTimeoutFailureInfo())
	failure.GetTimeoutFailureInfo().LastHeartbeatDetails = heartbeat

	var timeout *temporal.TimeoutError
	require.ErrorAs(t, opts.FailureConverter.FailureToError(failure), &timeout)

	var read string
	require.NoError(t, timeout.LastHeartbeatDetails(&read))
	assert.Equal(t, "page-7", read)
}

// TestClientOptions_NoDataConverterKeepsTheDefaultFailureConverter pins that a client
// configured without a DataConverter is dialed with the SDK's own.
func TestClientOptions_NoDataConverterKeepsTheDefaultFailureConverter(t *testing.T) {
	assert.Nil(t, failureOptions(t, nil).FailureConverter)
}

// TestClient_DataConverter pins that the client hands out the converter it encodes
// with, the SDK's default when none is configured.
func TestClient_DataConverter(t *testing.T) {
	assert.Same(t, converter.GetDefaultDataConverter(), newClient(nil, &ConfigClient{}).DataConverter())

	custom := converter.NewCompositeDataConverter(converter.NewJSONPayloadConverter())
	assert.Same(t, custom, newClient(nil, &ConfigClient{DataConverter: custom}).DataConverter())
}
