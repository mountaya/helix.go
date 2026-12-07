package bucket

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/mountaya/helix.go/service/servicetest"

	"cloud.google.com/go/storage"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"gocloud.dev/gcerrors"
	"google.golang.org/api/googleapi"
)

// leaks returns where the telemetry rec holds names one of words: a span's name,
// status, attributes or events, or a measurement's attributes.
func leaks(rec *servicetest.Recorder, words []string) []string {
	var found []string
	check := func(where, text string) {
		for _, word := range words {
			if strings.Contains(text, word) {
				found = append(found, where+" names "+word)
			}
		}
	}

	for _, span := range rec.Spans() {
		check(span.Name()+": name", span.Name())
		check(span.Name()+": status", span.Status().Description)

		for _, attr := range span.Attributes() {
			check(span.Name()+": "+string(attr.Key), attr.Value.String())
		}

		for _, ev := range span.Events() {
			for _, attr := range ev.Attributes {
				check(span.Name()+": event "+string(attr.Key), attr.Value.String())
			}
		}
	}

	for _, m := range rec.Metrics() {
		histogram, ok := m.Data.(metricdata.Histogram[float64])
		if !ok {
			continue
		}

		for _, point := range histogram.DataPoints {
			for _, attr := range point.Attributes.ToSlice() {
				check(m.Name+": "+string(attr.Key), attr.Value.String())
			}
		}
	}

	return found
}

// exercise runs every method of b once on key, so that each records what it
// records of a failure: the store refuses every request by then.
func exercise(t *testing.T, b Bucket, key string) {
	t.Helper()

	ctx := t.Context()

	_ = b.Write(ctx, key, []byte("x"), nil)
	_, _ = b.Read(ctx, key)
	_, _ = b.ReadRange(ctx, key, 0, 1)
	_, _ = b.Exists(ctx, key)
	_ = b.Delete(ctx, key)

	if r, err := b.NewReader(ctx, key); err == nil {
		_ = r.Close()
	}

	if w, err := b.NewWriter(ctx, key, nil); err == nil {
		_, _ = w.Write([]byte("x"))
		_ = w.Close()
	}

	for _, err := range b.List(ctx, key) {
		if err != nil {
			break
		}
	}

	_, _ = b.DeletePrefix(ctx, key)
}

// TestRedactIdentifiers_TelemetryNamesNothing pins Config.RedactIdentifiers on
// every cloud driver: with every request refused, no span nor measurement names
// the bucket, the subfolder, the key or the endpoint — not even the errors, whose
// text quotes them (a Blob Storage error, the request's whole URL). Without the
// option, the same run names them, which is what makes the check worth anything.
func TestRedactIdentifiers_TelemetryNamesNothing(t *testing.T) {
	for _, cloud := range cloudCases() {
		for _, redacted := range []bool{true, false} {
			name := cloud.name + " redacted"
			if !redacted {
				name = cloud.name + " not redacted"
			}

			t.Run(name, func(t *testing.T) {
				store := cloud.fake(t)
				store.put("secret-folder/secret-key", rangeBlob)

				endpoint, err := url.Parse(store.URL)
				require.NoError(t, err)

				cfg := cloud.config(t, store.URL)
				cfg.Name = "external"
				cfg.Bucket = "secret-bucket"
				cfg.Subfolder = "secret-folder"
				cfg.RedactIdentifiers = redacted

				b, rec := connectFake(t, cfg)

				store.status.Store(http.StatusUnauthorized)
				exercise(t, b, "secret-key")

				found := leaks(rec, []string{"secret-bucket", "secret-folder", "secret-key", endpoint.Host})
				if redacted {
					assert.Empty(t, found)
					assert.NotEmpty(t, rec.Spans())
					return
				}

				assert.NotEmpty(t, found, "the run named nothing even without redaction: it checks nothing")
			})
		}
	}
}

// TestRedactIdentifiers_ErrorsKeepTheirKind pins what a redacted span says of a
// failure: the code the Go CDK gives it, and this package's own errors as they
// are, which hold numbers alone, or the counts alone of a deletion refused in
// part. The error returned is the driver's, or this package's, whole.
func TestRedactIdentifiers_ErrorsKeepTheirKind(t *testing.T) {
	store := newFakeS3(t)
	store.put("secret-key", rangeBlob)
	store.hold("secret-key", s3NullVersion)

	b, rec := connectS3(t, store, Config{RedactIdentifiers: true})

	_, err := b.ReadRange(t.Context(), "secret-key", 8, 4)
	require.ErrorIs(t, err, ErrOutOfRange)

	_, err = b.DeletePrefix(t.Context(), "secret")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "secret-key", "the error returned to the caller names the version refused")

	store.status.Store(http.StatusUnauthorized)

	_, err = b.Read(t.Context(), "secret-key")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "secret-key", "the error returned to the caller is the driver's")

	assert.Equal(t, []string{
		"blob range of 4 bytes at offset 8 is past the end of the blob, 10 bytes long",
		"storage service refused to delete 1 of 1 blob versions",
		"blob operation failed (code=PermissionDenied)",
	}, exceptionMessages(rec, ""))
}

func TestRedact(t *testing.T) {
	urlErr := &url.Error{
		Op:  "Get",
		URL: "https://secret-host.example/secret-bucket/secret-key",
		Err: errors.New("connection refused"),
	}

	testcases := []struct {
		name   string
		err    error
		driver Driver
		want   string
	}{
		{
			name: "an error naming the URL keeps its code alone",
			err:  urlErr,
			want: "blob operation failed (code=Unknown)",
		},
		{
			name: "a context error keeps its code",
			err:  context.Canceled,
			want: "blob operation failed (code=Canceled)",
		},
		{
			name:   "a context error keeps its code over the driver's",
			err:    fmt.Errorf("deleting %q: %w", "secret-key", context.DeadlineExceeded),
			driver: DriverS3{},
			want:   "blob operation failed (code=DeadlineExceeded)",
		},
		{
			name:   "an error of S3's own client keeps the code the driver reads",
			err:    s3Error(http.StatusForbidden, "AccessDenied"),
			driver: DriverS3{},
			want:   "blob operation failed (code=PermissionDenied)",
		},
		{
			name:   "an error of Cloud Storage's own client keeps the code the driver reads",
			err:    &googleapi.Error{Code: http.StatusTooManyRequests, Message: "secret-bucket"},
			driver: DriverGoogleCloud{},
			want:   "blob operation failed (code=ResourceExhausted)",
		},
		{
			name:   "an error of Blob Storage's own client keeps the code the driver reads",
			err:    &azcore.ResponseError{ErrorCode: "ContainerNotFound", StatusCode: http.StatusNotFound},
			driver: DriverAzure{},
			want:   "blob operation failed (code=NotFound)",
		},
		{
			name:   "a refusal of Cloud Storage or Blob Storage keeps the text of ErrDeleteRefused alone",
			err:    &refusedError{cause: &googleapi.Error{Code: http.StatusForbidden, Message: "secret-key is under a hold"}},
			driver: DriverGoogleCloud{},
			want:   "storage service refused to delete a blob version",
		},
		{
			name: "a range past the end is kept",
			err:  &rangeError{offset: 4, length: 2, size: 5, cause: urlErr},
			want: "blob range of 2 bytes at offset 4 is past the end of the blob, 5 bytes long",
		},
		{
			name: "a short read is kept",
			err:  &rangeError{short: true, offset: 0, length: 4, size: 10, read: 1, cause: urlErr},
			want: "blob range of 4 bytes at offset 0 read short: 1 bytes arrived",
		},
		{
			name: "a range ignored is kept",
			err:  errRangeIgnored,
			want: "storage service answered a range read with the whole blob",
		},
		{
			name: "a deletion refused in part keeps its counts alone",
			err:  &batchDeleteError{refused: 2, asked: 5, code: "AccessDenied", message: "secret-bucket", key: "secret-key", version: "v1"},
			want: "storage service refused to delete 2 of 5 blob versions",
		},
		{
			name: "a deletion failed in part keeps its counts alone",
			err:  &batchDeleteError{failed: 1, asked: 5, code: "InternalError", message: "secret-bucket", key: "secret-key", version: "v1"},
			want: "storage service failed to delete 1 of 5 blob versions",
		},
		{
			name: "a deletion refused and failed in part keeps both counts alone",
			err:  &batchDeleteError{refused: 1, failed: 2, asked: 5, code: "AccessDenied", message: "secret-bucket", key: "secret-key", version: "v1"},
			want: "storage service refused to delete 1 and failed to delete 2 of 5 blob versions",
		},
		{
			name: "versions still listed are kept",
			err:  errStillListed,
			want: "storage service still lists the blob versions it deleted",
		},
		{
			name: "a client not handed over is kept",
			err:  errHandover,
			want: "storage service client or listing request not handed over",
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			driver := tc.driver
			if driver == nil {
				driver = DriverLocal{}
			}

			redacted := redact(tc.err, driver)
			assert.EqualError(t, redacted, tc.want)

			// Nothing of the error it stands for stays in reach, a chain included.
			_, unwraps := redacted.(interface{ Unwrap() error })
			_, unwrapsMany := redacted.(interface{ Unwrap() []error })
			assert.False(t, unwraps || unwrapsMany, "the redacted error keeps a chain")
		})
	}
}

// TestErrorCode pins how each driver codes an error of its provider's own
// client, which the Go CDK never sees: as the Go CDK codes the same failure of
// one of its own calls, so that a redacted span records one code for a failure
// whichever client met it.
func TestErrorCode(t *testing.T) {
	testcases := []struct {
		name   string
		driver Driver
		err    error
		want   gcerrors.ErrorCode
	}{
		{
			name:   "S3, a missing bucket",
			driver: DriverS3{},
			err:    s3Error(http.StatusNotFound, "NoSuchBucket"),
			want:   gcerrors.NotFound,
		},
		{
			name:   "S3, access denied",
			driver: DriverS3{},
			err:    s3Error(http.StatusForbidden, "AccessDenied"),
			want:   gcerrors.PermissionDenied,
		},
		{
			name:   "S3, a precondition",
			driver: DriverS3{},
			err:    s3Error(http.StatusPreconditionFailed, "PreconditionFailed"),
			want:   gcerrors.FailedPrecondition,
		},
		{
			name:   "S3, a code the Go CDK does not know, whatever the status",
			driver: DriverS3{},
			err:    s3Error(http.StatusForbidden, "SignatureDoesNotMatch"),
			want:   gcerrors.Unknown,
		},
		{
			name:   "S3, a status with no code",
			driver: DriverS3{},
			err:    s3Error(http.StatusForbidden, ""),
			want:   gcerrors.PermissionDenied,
		},
		{
			name:   "S3, a redirect with no code",
			driver: DriverS3{},
			err:    s3Error(http.StatusMovedPermanently, ""),
			want:   gcerrors.NotFound,
		},
		{
			name:   "S3, a server error with no code",
			driver: DriverS3{},
			err:    s3Error(http.StatusInternalServerError, ""),
			want:   gcerrors.Unknown,
		},
		{
			name:   "S3, no answer",
			driver: DriverS3{},
			err:    errors.New("connection refused"),
			want:   gcerrors.Unknown,
		},
		{
			name:   "Cloud Storage, a missing object",
			driver: DriverGoogleCloud{},
			err:    storage.ErrObjectNotExist,
			want:   gcerrors.NotFound,
		},
		{
			name:   "Cloud Storage, a missing bucket",
			driver: DriverGoogleCloud{},
			err:    storage.ErrBucketNotExist,
			want:   gcerrors.NotFound,
		},
		{
			name:   "Cloud Storage, a 404",
			driver: DriverGoogleCloud{},
			err:    &googleapi.Error{Code: http.StatusNotFound},
			want:   gcerrors.NotFound,
		},
		{
			name:   "Cloud Storage, a 403, read as not found",
			driver: DriverGoogleCloud{},
			err:    &googleapi.Error{Code: http.StatusForbidden},
			want:   gcerrors.NotFound,
		},
		{
			name:   "Cloud Storage, a precondition",
			driver: DriverGoogleCloud{},
			err:    &googleapi.Error{Code: http.StatusPreconditionFailed},
			want:   gcerrors.FailedPrecondition,
		},
		{
			name:   "Cloud Storage, too many requests, wrapped",
			driver: DriverGoogleCloud{},
			err:    fmt.Errorf("retry failed: %w", &googleapi.Error{Code: http.StatusTooManyRequests}),
			want:   gcerrors.ResourceExhausted,
		},
		{
			name:   "Cloud Storage, a server error",
			driver: DriverGoogleCloud{},
			err:    &googleapi.Error{Code: http.StatusServiceUnavailable},
			want:   gcerrors.Unknown,
		},
		{
			name:   "Blob Storage, a key refused",
			driver: DriverAzure{},
			err:    &azcore.ResponseError{ErrorCode: "AuthenticationFailed", StatusCode: http.StatusForbidden},
			want:   gcerrors.PermissionDenied,
		},
		{
			name:   "Blob Storage, a condition",
			driver: DriverAzure{},
			err:    &azcore.ResponseError{ErrorCode: "ConditionNotMet", StatusCode: http.StatusPreconditionFailed},
			want:   gcerrors.FailedPrecondition,
		},
		{
			name:   "Blob Storage, a missing blob",
			driver: DriverAzure{},
			err:    &azcore.ResponseError{ErrorCode: "BlobNotFound", StatusCode: http.StatusNotFound},
			want:   gcerrors.NotFound,
		},
		{
			name:   "Blob Storage, a missing container",
			driver: DriverAzure{},
			err:    &azcore.ResponseError{ErrorCode: "ContainerNotFound", StatusCode: http.StatusNotFound},
			want:   gcerrors.NotFound,
		},
		{
			name:   "Blob Storage, a permission the Go CDK does not read",
			driver: DriverAzure{},
			err:    &azcore.ResponseError{ErrorCode: "AuthorizationPermissionMismatch", StatusCode: http.StatusForbidden},
			want:   gcerrors.Unknown,
		},
		{
			name:   "Blob Storage, an account that does not resolve",
			driver: DriverAzure{},
			err:    errors.New("dial tcp: lookup missing.blob.core.windows.net: no such host"),
			want:   gcerrors.NotFound,
		},
		{
			name:   "Blob Storage, a server error",
			driver: DriverAzure{},
			err:    &azcore.ResponseError{ErrorCode: "InternalError", StatusCode: http.StatusInternalServerError},
			want:   gcerrors.Unknown,
		},
		{
			name:   "local, a missing file",
			driver: DriverLocal{},
			err:    fmt.Errorf("open: %w", fs.ErrNotExist),
			want:   gcerrors.NotFound,
		},
		{
			name:   "local, another failure",
			driver: DriverLocal{},
			err:    fs.ErrPermission,
			want:   gcerrors.Unknown,
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.driver.errorCode(tc.err))
		})
	}
}

// TestRefused pins which errors of Cloud Storage and Blob Storage refuse a
// deletion (ErrDeleteRefused): the answers a retry would meet again, and no
// other.
func TestRefused(t *testing.T) {
	t.Run("Cloud Storage", func(t *testing.T) {
		assert.True(t, gcsRefused(&googleapi.Error{Code: http.StatusForbidden}))
		assert.True(t, gcsRefused(fmt.Errorf("delete: %w", &googleapi.Error{Code: http.StatusForbidden})))

		for _, status := range []int{http.StatusNotFound, http.StatusTooManyRequests, http.StatusServiceUnavailable} {
			assert.False(t, gcsRefused(&googleapi.Error{Code: status}), "status %d", status)
		}

		assert.False(t, gcsRefused(storage.ErrObjectNotExist))
		assert.False(t, gcsRefused(errors.New("connection reset")))
	})

	t.Run("Blob Storage", func(t *testing.T) {
		refused := []*azcore.ResponseError{
			{ErrorCode: "BlobImmutableDueToPolicy", StatusCode: http.StatusConflict},
			{ErrorCode: "AuthorizationPermissionMismatch", StatusCode: http.StatusForbidden},
			{ErrorCode: "AuthorizationFailure", StatusCode: http.StatusForbidden},
		}

		for _, err := range refused {
			assert.True(t, azureRefused(err), "code %s", err.ErrorCode)
			assert.True(t, azureRefused(fmt.Errorf("delete: %w", err)), "code %s, wrapped", err.ErrorCode)
		}

		kept := []*azcore.ResponseError{
			{ErrorCode: "SnapshotsPresent", StatusCode: http.StatusConflict},
			{ErrorCode: "LeaseIdMissing", StatusCode: http.StatusPreconditionFailed},
			{ErrorCode: "BlobNotFound", StatusCode: http.StatusNotFound},
			{ErrorCode: "ServerBusy", StatusCode: http.StatusServiceUnavailable},
		}

		for _, err := range kept {
			assert.False(t, azureRefused(err), "code %s", err.ErrorCode)
		}

		assert.False(t, azureRefused(errors.New("connection reset")))
	})
}

// TestRedactIdentifiers_DeletePrefixRecordsTheCode pins, on every cloud driver,
// what a redacted span records of a deletion that fails in a call the driver
// made with its provider's own client: the code the driver reads rather than
// Unknown, the one the Go CDK gives the same failure of a listing of its own,
// and of a version refused, the refusal alone.
func TestRedactIdentifiers_DeletePrefixRecordsTheCode(t *testing.T) {
	held := map[string]string{"s3": s3NullVersion, "google": gcsLiveGeneration, "azure": azureCurrentVersion}
	want := map[string][]string{
		"s3": {
			"storage service refused to delete 1 of 1 blob versions",
			"blob operation failed (code=PermissionDenied)",
			"blob operation failed (code=NotFound)",
		},

		// Cloud Storage answers 403 for a resource that may not exist, which the Go
		// CDK reads as not found, and the driver with it.
		"google": {
			"storage service refused to delete a blob version",
			"blob operation failed (code=NotFound)",
			"blob operation failed (code=NotFound)",
		},
		"azure": {
			"storage service refused to delete a blob version",
			"blob operation failed (code=PermissionDenied)",
			"blob operation failed (code=NotFound)",
		},
	}

	for _, cloud := range cloudCases() {
		t.Run(cloud.name, func(t *testing.T) {
			store := cloud.fake(t)
			store.put("secret-key", "held")
			store.hold("secret-key", held[cloud.name])

			cfg := cloud.config(t, store.URL)
			cfg.RedactIdentifiers = true

			b, rec := connectFake(t, cfg)

			_, err := b.DeletePrefix(t.Context(), "secret")
			require.ErrorIs(t, err, ErrDeleteRefused)

			for _, status := range []int{http.StatusForbidden, http.StatusNotFound} {
				store.status.Store(int32(status))

				_, err := b.DeletePrefix(t.Context(), "secret")
				require.Error(t, err)
				assert.NotErrorIs(t, err, ErrDeleteRefused)
			}

			assert.Equal(t, want[cloud.name], exceptionMessages(rec, "Bucket: DeletePrefix"))
		})
	}
}

// s3Error returns the error the S3 client returns for an answer of status, as
// the SDK makes it: with the error code code, or, when code is empty, with none,
// as for an answer whose body it could not read.
func s3Error(status int, code string) error {
	cause := errors.New("the answer holds no error the SDK could read")
	if code != "" {
		cause = &smithy.GenericAPIError{Code: code, Message: "the service's words"}
	}

	return &smithy.OperationError{
		ServiceID:     "S3",
		OperationName: "ListObjectVersions",
		Err: &awshttp.ResponseError{
			ResponseError: &smithyhttp.ResponseError{
				Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status}},
				Err:      cause,
			},
		},
	}
}

// exceptionMessages returns the message of every error recorded on a span named
// name, or on any span when name is empty, in the order the spans ended.
func exceptionMessages(rec *servicetest.Recorder, name string) []string {
	var messages []string
	for _, span := range rec.Spans() {
		if name != "" && span.Name() != name {
			continue
		}

		for _, ev := range span.Events() {
			for _, attr := range ev.Attributes {
				if attr.Key == "exception.message" {
					messages = append(messages, attr.Value.AsString())
				}
			}
		}
	}

	return messages
}
