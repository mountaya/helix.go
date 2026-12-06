package bucket

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/mountaya/helix.go/service/servicetest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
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
// failure: the code the Go CDK gives it, and this package's own range errors as
// they are, which hold numbers alone. The error returned is the driver's, whole.
func TestRedactIdentifiers_ErrorsKeepTheirKind(t *testing.T) {
	store := newFakeS3(t)
	store.put("secret-key", rangeBlob)

	b, rec := connectS3(t, store, Config{RedactIdentifiers: true})

	_, err := b.ReadRange(t.Context(), "secret-key", 8, 4)
	require.ErrorIs(t, err, ErrOutOfRange)

	store.status.Store(http.StatusUnauthorized)

	_, err = b.Read(t.Context(), "secret-key")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "secret-key", "the error returned to the caller is the driver's")

	var messages []string
	for _, span := range rec.Spans() {
		for _, ev := range span.Events() {
			for _, attr := range ev.Attributes {
				if attr.Key == "exception.message" {
					messages = append(messages, attr.Value.AsString())
				}
			}
		}
	}

	assert.Equal(t, []string{
		"blob range of 4 bytes at offset 8 is past the end of the blob, 10 bytes long",
		"blob operation failed (code=PermissionDenied)",
	}, messages)
}

func TestRedact(t *testing.T) {
	urlErr := &url.Error{
		Op:  "Get",
		URL: "https://secret-host.example/secret-bucket/secret-key",
		Err: errors.New("connection refused"),
	}

	testcases := []struct {
		name string
		err  error
		want string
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
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			redacted := redact(tc.err)
			assert.EqualError(t, redacted, tc.want)

			// Nothing of the error it stands for stays in reach, a chain included.
			_, unwraps := redacted.(interface{ Unwrap() error })
			_, unwrapsMany := redacted.(interface{ Unwrap() []error })
			assert.False(t, unwraps || unwrapsMany, "the redacted error keeps a chain")
		})
	}
}
