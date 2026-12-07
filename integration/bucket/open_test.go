package bucket

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/mountaya/helix.go/errorstack"
	"github.com/mountaya/helix.go/service/servicetest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gocloud.dev/blob"
)

// TestOpen_AttachesNothing pins what sets Open apart from Connect: the Service
// holds none of its buckets. Any number of them share a Name, they are opened
// once the Service has started, when Connect no longer attaches anything, and
// they outlive the Service's Stop, until their owner closes them.
func TestOpen_AttachesNothing(t *testing.T) {
	svc, _ := servicetest.New(t)
	cfg := Config{Name: "storage", Bucket: t.TempDir(), Driver: DriverLocal{}}

	first, err := Open(t.Context(), svc, cfg)
	require.NoError(t, err)

	second, err := Open(t.Context(), svc, cfg)
	require.NoError(t, err, "two buckets opened under one Name")

	require.NoError(t, svc.Start(t.Context()))

	third, err := Open(t.Context(), svc, cfg)
	require.NoError(t, err, "a bucket opened once the Service started")

	_, err = Connect(t.Context(), svc, cfg)
	entries := errorstack.EntriesOf(err)
	require.Len(t, entries, 1, "err=%v", err)
	assert.Equal(t, "Must be attached before the Service starts", entries[0].Message)

	require.NoError(t, svc.Stop(t.Context()))

	for _, b := range []Owned{first, second, third} {
		require.NoError(t, b.Write(t.Context(), "blob", []byte("hello"), nil), "the Service's Stop closed a bucket it does not own")
		require.NoError(t, b.Close())
	}
}

// TestOpen_ReadinessIgnoresIt pins, for every cloud driver, that a bucket Open
// hands back never gates the Service's readiness, however unreachable it
// becomes: the Service does not list it.
func TestOpen_ReadinessIgnoresIt(t *testing.T) {
	for _, cloud := range cloudCases() {
		t.Run(cloud.name, func(t *testing.T) {
			store := cloud.fake(t)
			svc, _ := servicetest.New(t)

			b, err := Open(t.Context(), svc, cloud.config(t, store.URL))
			require.NoError(t, err)
			t.Cleanup(func() { _ = b.Close() })

			store.status.Store(http.StatusForbidden)
			before := len(store.requests("/"))

			assert.NoError(t, svc.CheckHealth(t.Context()))
			assert.Len(t, store.requests("/"), before, "the Service listed a bucket it does not own")
		})
	}
}

// TestOpen_Close pins the Close an owner holds: it closes the bucket and what
// the driver opened beside it, once however often it is called, after which
// every operation fails as on a closed bucket, never as a missing blob.
func TestOpen_Close(t *testing.T) {
	owned := &closeCounter{}
	opened := captureOpened(t)

	withOwned := openBucket
	openBucket = func(ctx context.Context, cfg *Config) (*blob.Bucket, io.Closer, error) {
		b, _, err := withOwned(ctx, cfg)
		return b, owned, err
	}

	svc, rec := servicetest.New(t)

	b, err := Open(t.Context(), svc, Config{Bucket: t.TempDir(), Driver: DriverLocal{}})
	require.NoError(t, err)
	require.NoError(t, b.Write(t.Context(), "blob", []byte("hello"), nil))

	require.NoError(t, b.Close())
	assert.NoError(t, b.Close(), "a second Close must be a no-op")

	require.Len(t, *opened, 1)
	assertClosed(t, (*opened)[0])
	assert.Equal(t, int32(1), owned.calls.Load())

	_, err = b.Read(t.Context(), "blob")
	require.Error(t, err)
	assert.False(t, IsNotFound(err))
	assert.Equal(t, []string{"Read=error", "Write=ok"}, outcomes(t, rec))
}

// TestOpen_CloseFailure pins that a driver failing to close is reported, with
// its message in the reason, as a Service reports a dependency's.
func TestOpen_CloseFailure(t *testing.T) {
	owned := &closeCounter{err: errors.New("owned failed to close")}

	withOwned := openBucket
	openBucket = func(ctx context.Context, cfg *Config) (*blob.Bucket, io.Closer, error) {
		b, _, err := withOwned(ctx, cfg)
		return b, owned, err
	}
	t.Cleanup(func() { openBucket = withOwned })

	svc, _ := servicetest.New(t)

	b, err := Open(t.Context(), svc, Config{Bucket: t.TempDir(), Driver: DriverLocal{}})
	require.NoError(t, err)

	err = b.Close()
	require.ErrorIs(t, err, owned.err)

	entries := errorstack.EntriesOf(err)
	require.Len(t, entries, 1)
	assert.Equal(t, "Failed to gracefully close connection", entries[0].Message)
	assert.Equal(t, "Owned failed to close", entries[0].Extensions["reason"])
}

// TestOpen_Unreachable pins, for every cloud driver, that Open fails as Connect
// does on a bucket it opened but cannot reach — missing, or refusing the
// credentials — and closes the bucket rather than leave it to its caller.
func TestOpen_Unreachable(t *testing.T) {
	for _, cloud := range cloudCases() {
		for _, status := range []int{http.StatusNotFound, http.StatusForbidden} {
			t.Run(cloud.name+" "+http.StatusText(status), func(t *testing.T) {
				cloud.hostile(t)

				store := cloud.fake(t)
				store.status.Store(int32(status))
				opened := captureOpened(t)

				svc, _ := servicetest.New(t)

				b, err := Open(t.Context(), svc, cloud.config(t, store.URL))

				assert.Nil(t, b)
				assertServiceUnavailable(t, err, "Failed to reach bucket")
				require.Len(t, *opened, 1)
				assertClosed(t, (*opened)[0])
			})
		}
	}
}

// TestOpen_OpenFailure pins the failure Open shares with Connect when the driver
// cannot open the bucket at all, optional or not.
func TestOpen_OpenFailure(t *testing.T) {
	for _, optional := range []bool{false, true} {
		svc, _ := servicetest.New(t)

		_, err := Open(t.Context(), svc, Config{
			Bucket:   filepath.Join(t.TempDir(), "missing"),
			Driver:   DriverLocal{},
			Optional: optional,
		})

		assertServiceUnavailable(t, err, "Failed to open bucket")
	}
}

// TestOpen_InvalidConfig pins that a Config that is not valid opens nothing, as
// for Connect.
func TestOpen_InvalidConfig(t *testing.T) {
	original := openBucket
	openBucket = func(ctx context.Context, cfg *Config) (*blob.Bucket, io.Closer, error) {
		t.Errorf("Open opened %q although its Config is not valid", cfg.Bucket)
		return nil, nil, errors.New("unexpected")
	}
	t.Cleanup(func() { openBucket = original })

	svc, _ := servicetest.New(t)

	_, err := Open(t.Context(), svc, Config{Bucket: "my-bucket", Driver: DriverS3{}, HedgeAfter: -1})

	var paths [][]any
	for _, entry := range errorstack.EntriesOf(err) {
		paths = append(paths, entry.Path)
	}

	assert.Equal(t, [][]any{
		{"config", "driver", "region"},
		{"config", "driver", "access_key_id"},
		{"config", "driver", "secret_access_key"},
		{"config", "hedge_after"},
	}, paths)
}

// TestOpen_Optional pins, for every cloud driver, that an optional bucket is not
// listed by Open either: no request is sent until the first operation.
func TestOpen_Optional(t *testing.T) {
	for _, cloud := range cloudCases() {
		t.Run(cloud.name, func(t *testing.T) {
			store := cloud.fake(t)
			store.status.Store(http.StatusUnauthorized)

			cfg := cloud.config(t, store.URL)
			cfg.Optional = true

			svc, _ := servicetest.New(t)

			b, err := Open(t.Context(), svc, cfg)
			require.NoError(t, err)
			t.Cleanup(func() { _ = b.Close() })

			assert.Empty(t, store.requests("/"), "an optional Open sent a request")
		})
	}
}
