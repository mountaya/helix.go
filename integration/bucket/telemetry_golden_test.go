package bucket

import (
	"io"
	"strings"
	"testing"

	"github.com/mountaya/helix.go/service/servicetest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTelemetryGolden pins what this integration emits, so that changing how a
// span is produced cannot silently change what is produced. It records span
// names, emitting scope, kind and attribute keys - never values, timings or IDs,
// which differ on every run.
//
// A diff here is not automatically a failure: it is a change to the library's
// observable output, and it has to be an intentional one. Update the golden in
// the same commit that changes the instrumentation, never separately.
func TestTelemetryGolden(t *testing.T) {
	// Nine operations, nine spans, and none for the check Connect and Open make
	// that the bucket can be listed. gocloud.dev/blob emits its own span for each
	// operation through the global tracer provider - carrying a single
	// gocdk_method attribute, in a vocabulary nothing else here uses - and the
	// Service suppresses that scope, so one operation means one span. Before the
	// suppression this golden held twice as many.
	//
	// The streamed operations end when their reader or writer is closed, and a
	// listing when the range over it ends. A bucket Open hands back emits what a
	// connected one does.
	want := []string{
		"github.com/mountaya/helix.go | client | Bucket: Write | bucket.bucket,bucket.driver,bucket.key,bucket.name,bucket.subfolder",
		"github.com/mountaya/helix.go | client | Bucket: Read | bucket.bucket,bucket.driver,bucket.key,bucket.name,bucket.subfolder",
		"github.com/mountaya/helix.go | client | Bucket: NewWriter | bucket.bucket,bucket.driver,bucket.key,bucket.name,bucket.subfolder",
		"github.com/mountaya/helix.go | client | Bucket: NewReader | bucket.bucket,bucket.driver,bucket.key,bucket.name,bucket.subfolder",
		"github.com/mountaya/helix.go | client | Bucket: Exists | bucket.bucket,bucket.driver,bucket.key,bucket.name,bucket.subfolder",
		"github.com/mountaya/helix.go | client | Bucket: Delete | bucket.bucket,bucket.driver,bucket.key,bucket.name,bucket.subfolder",
		"github.com/mountaya/helix.go | client | Bucket: ReadRange | bucket.bucket,bucket.driver,bucket.key,bucket.name,bucket.subfolder",
		"github.com/mountaya/helix.go | client | Bucket: List | bucket.bucket,bucket.driver,bucket.name,bucket.prefix,bucket.subfolder",
		"github.com/mountaya/helix.go | client | Bucket: DeletePrefix | bucket.bucket,bucket.deleted,bucket.driver,bucket.name,bucket.prefix,bucket.subfolder",
	}

	for _, opened := range []bool{false, true} {
		name := "connect"
		if opened {
			name = "open"
		}

		t.Run(name, func(t *testing.T) {
			rec := runGolden(t, opened, Config{
				Name:      "golden",
				Driver:    DriverLocal{},
				Bucket:    t.TempDir(),
				Subfolder: "prefix/",
			})

			var got []string
			for _, s := range servicetest.Summarize(rec.Spans()) {
				got = append(got, s.String())
			}

			assert.Equal(t, want, got)
			assertGoldenScope(t, rec)
		})
	}
}

// runGolden connects a bucket with cfg, or opens it when opened is set, runs
// every operation on it, and returns what it recorded.
func runGolden(t *testing.T, opened bool, cfg Config) *servicetest.Recorder {
	t.Helper()

	svc, rec := servicetest.New(t)

	var b Bucket
	if opened {
		owned, err := Open(t.Context(), svc, cfg)
		require.NoError(t, err)
		t.Cleanup(func() { _ = owned.Close() })

		b = owned
	} else {
		connected, err := Connect(t.Context(), svc, cfg)
		require.NoError(t, err)

		b = connected
	}

	runEveryOperation(t, b)

	return rec
}

// assertGoldenScope asserts what the goldens depend on beside their spans: one
// scope, one naming convention, and one histogram in the integration's
// namespace.
func assertGoldenScope(t *testing.T, rec *servicetest.Recorder) {
	t.Helper()

	// The suppression is what the span count above depends on, so it is asserted
	// directly rather than left implied: no gocloud scope may reach the exporter.
	assert.Equal(t, []string{"github.com/mountaya/helix.go"}, servicetest.Scopes(rec.Spans()))

	servicetest.AssertConvention(t, rec.Spans())

	// One histogram in the integration's namespace. gocloud.dev/blob records
	// metrics of its own through the global meter provider, which the Service
	// does not filter, so only this namespace is pinned.
	var metrics []string
	for _, m := range rec.Metrics() {
		if strings.HasPrefix(m.Name, identifier+".") {
			metrics = append(metrics, m.Name)
		}
	}

	assert.Equal(t, []string{"bucket.operation.duration"}, metrics)
}

// TestTelemetryGolden_RedactIdentifiers pins what a connection that redacts its
// identifiers emits: the same operations, carrying the connection's name and the
// driver alone — no bucket, subfolder, key or prefix. See TestTelemetryGolden for
// what a diff here means.
//
// A deletion's count stays: it is a number of versions, which names nothing.
func TestTelemetryGolden_RedactIdentifiers(t *testing.T) {
	want := []string{
		"github.com/mountaya/helix.go | client | Bucket: Write | bucket.driver,bucket.name",
		"github.com/mountaya/helix.go | client | Bucket: Read | bucket.driver,bucket.name",
		"github.com/mountaya/helix.go | client | Bucket: NewWriter | bucket.driver,bucket.name",
		"github.com/mountaya/helix.go | client | Bucket: NewReader | bucket.driver,bucket.name",
		"github.com/mountaya/helix.go | client | Bucket: Exists | bucket.driver,bucket.name",
		"github.com/mountaya/helix.go | client | Bucket: Delete | bucket.driver,bucket.name",
		"github.com/mountaya/helix.go | client | Bucket: ReadRange | bucket.driver,bucket.name",
		"github.com/mountaya/helix.go | client | Bucket: List | bucket.driver,bucket.name",
		"github.com/mountaya/helix.go | client | Bucket: DeletePrefix | bucket.deleted,bucket.driver,bucket.name",
	}

	for _, opened := range []bool{false, true} {
		name := "connect"
		if opened {
			name = "open"
		}

		t.Run(name, func(t *testing.T) {
			rec := runGolden(t, opened, Config{
				Name:              "golden",
				Driver:            DriverLocal{},
				Bucket:            t.TempDir(),
				Subfolder:         "prefix/",
				RedactIdentifiers: true,
			})

			var got []string
			for _, s := range servicetest.Summarize(rec.Spans()) {
				got = append(got, s.String())
			}

			assert.Equal(t, want, got)
			servicetest.AssertConvention(t, rec.Spans())
		})
	}
}

// runEveryOperation runs each method of b once, every one succeeding, in the order
// the goldens list their spans.
func runEveryOperation(t *testing.T, b Bucket) {
	t.Helper()

	require.NoError(t, b.Write(t.Context(), "a/b.txt", []byte("hello"), nil))
	_, err := b.Read(t.Context(), "a/b.txt")
	require.NoError(t, err)

	w, err := b.NewWriter(t.Context(), "a/c.txt", nil)
	require.NoError(t, err)
	_, err = w.Write([]byte("hello"))
	require.NoError(t, err)
	require.NoError(t, w.Close())

	r, err := b.NewReader(t.Context(), "a/c.txt")
	require.NoError(t, err)
	_, err = io.ReadAll(r)
	require.NoError(t, err)
	require.NoError(t, r.Close())

	exists, err := b.Exists(t.Context(), "a/b.txt")
	require.NoError(t, err)
	assert.True(t, exists)
	require.NoError(t, b.Delete(t.Context(), "a/b.txt"))

	data, err := b.ReadRange(t.Context(), "a/c.txt", 1, 3)
	require.NoError(t, err)
	assert.Equal(t, "ell", string(data))

	for blob, err := range b.List(t.Context(), "a/") {
		require.NoError(t, err)
		assert.Equal(t, "a/c.txt", blob.Key)
	}

	deleted, err := b.DeletePrefix(t.Context(), "a/")
	require.NoError(t, err)
	assert.Equal(t, 1, deleted)
}
