package bucket

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/mountaya/helix.go/errorstack"
	"github.com/mountaya/helix.go/service/servicetest"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/bloberror"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"gocloud.dev/blob/fileblob"
	"google.golang.org/api/googleapi"
)

// deletedBlobs are the blobs the deletion tests put in a bucket: three under
// "a/", the deepest two levels down, and two beside it, one of them sharing its
// first letter.
var deletedBlobs = map[string]string{
	"a/1":   "one",
	"a/2":   "two",
	"a/b/3": "three",
	"ab":    "beside",
	"b/1":   "beside",
}

// deletedOutside are the keys of deletedBlobs that a deletion of "a/" leaves.
var deletedOutside = []string{"ab", "b/1"}

// keptVersions returns what each cloud's fake keeps beside deletedBlobs: earlier
// versions and delete markers for S3, noncurrent generations for Cloud Storage,
// versions and snapshots for Blob Storage. Under "a/", a blob with earlier
// versions, and "a/gone", which is no blob any more and has only earlier versions
// left, which a listing of blobs never finds. Beside it, an earlier version of
// "b/1".
func keptVersions(cloud string) []fakeVersion {
	switch cloud {
	case "s3":
		return []fakeVersion{
			{key: "a/1", id: "v1"},
			{key: "a/1", id: "v2"},
			{key: "a/gone", id: "v3"},
			{key: "a/gone", id: "m1", marker: true},
			{key: "b/1", id: "v4"},
		}
	case "google":
		return []fakeVersion{
			{key: "a/1", id: "7"},
			{key: "a/1", id: "8"},
			{key: "a/gone", id: "9"},
			{key: "b/1", id: "10"},
		}
	default:
		return []fakeVersion{
			{key: "a/1", id: "2023-01-01T00:00:00.0000000Z"},
			{key: "a/1", id: "2023-01-02T00:00:00.0000000Z", snapshot: true},
			{key: "a/gone", id: "2023-01-03T00:00:00.0000000Z"},
			{key: "b/1", id: "2023-01-04T00:00:00.0000000Z"},
		}
	}
}

// fillFake puts deletedBlobs and the cloud's keptVersions in store, and returns
// how many of them a deletion of "a/" deletes.
func fillFake(store *fakeStore, cloud string) int {
	under := 0
	for key, content := range deletedBlobs {
		store.put(key, content)
		if strings.HasPrefix(key, "a/") {
			under++
		}
	}

	for _, v := range keptVersions(cloud) {
		store.keep(v)
		if strings.HasPrefix(v.key, "a/") {
			under++
		}
	}

	return under
}

// assertDeletedSpan asserts the one DeletePrefix span rec holds: its prefix, how
// many it deleted, and its status.
func assertDeletedSpan(t *testing.T, rec *servicetest.Recorder, prefix string, deleted int, status codes.Code) {
	t.Helper()

	span := spanNamed(t, rec, "Bucket: DeletePrefix")
	assert.Equal(t, status, span.Status().Code)
	assert.Contains(t, span.Attributes(), attribute.String("bucket.prefix", prefix))
	assert.Contains(t, span.Attributes(), attribute.Int("bucket.deleted", deleted))
}

// TestDeletePrefix_Local pins a deletion on the local driver: every file under
// the prefix, at any depth, and none beside it, not even one whose key merely
// starts with the same letters; then nothing left to delete. Under a Subfolder,
// the prefix is below it like every key.
func TestDeletePrefix_Local(t *testing.T) {
	b, rec := connectLocal(t, Config{Subfolder: "sub"})
	for key, content := range deletedBlobs {
		require.NoError(t, b.Write(t.Context(), key, []byte(content), nil))
	}

	deleted, err := b.DeletePrefix(t.Context(), "a/")
	require.NoError(t, err)
	assert.Equal(t, 3, deleted)
	assert.Equal(t, deletedOutside, keysOf(collect(t, b, "")))

	assertDeletedSpan(t, rec, "a/", 3, codes.Unset)

	deleted, err = b.DeletePrefix(t.Context(), "a/")
	require.NoError(t, err)
	assert.Zero(t, deleted)

	assert.Equal(t, []string{"DeletePrefix=ok", "List=ok", "Write=ok"}, outcomes(t, rec))
}

// TestDeletePrefix_EachCloudDriver pins, for every cloud driver, that a
// deletion reaches every version its provider keeps under the prefix: the
// blobs, their earlier versions, delete markers and snapshots, and the earlier
// versions of a blob deleted before, which a listing of blobs never finds. It
// counts each once, and leaves everything beside the prefix.
func TestDeletePrefix_EachCloudDriver(t *testing.T) {
	for _, cloud := range cloudCases() {
		t.Run(cloud.name, func(t *testing.T) {
			cloud.hostile(t)

			store := cloud.fake(t)
			want := fillFake(store, cloud.name)

			b, rec := connectFake(t, cloud.config(t, store.URL))

			deleted, err := b.DeletePrefix(t.Context(), "a/")
			require.NoError(t, err)
			assert.Equal(t, want, deleted)

			assert.Empty(t, store.keys("a/"))
			assert.Empty(t, store.kept("a/"))
			assert.Equal(t, deletedOutside, store.keys(""))
			assert.Len(t, store.kept(""), 1, "the earlier version of b/1 was deleted")

			assertDeletedSpan(t, rec, "a/", want, codes.Unset)
			assert.Equal(t, []string{"DeletePrefix=ok"}, outcomes(t, rec))
		})
	}
}

// TestDeletePrefix_S3Rounds pins how a deletion goes through more versions than
// a listing holds: it lists again from the start once a page is deleted, rather
// than from where the page ended, until a listing finds nothing. The fake lists
// two versions a page, so seven take four rounds and a fifth, empty, listing.
func TestDeletePrefix_S3Rounds(t *testing.T) {
	store := newFakeS3(t)
	want := fillFake(store, "s3")
	require.Equal(t, 7, want)

	b, _ := connectS3(t, store, Config{})

	deleted, err := b.DeletePrefix(t.Context(), "a/")
	require.NoError(t, err)
	assert.Equal(t, want, deleted)

	var listings, deletes int
	for _, req := range store.requests("/my-bucket") {
		query, err := url.ParseQuery(req.query)
		require.NoError(t, err)

		switch {
		case query.Has("versions"):
			listings++
			assert.Equal(t, "a/", query.Get("prefix"))
			assert.False(t, query.Has("key-marker"), "a listing went on from a marker rather than from the start")
		case query.Has("delete"):
			deletes++
		}
	}

	assert.Equal(t, 5, listings)
	assert.Equal(t, 4, deletes)
}

// TestDeletePrefix_AzureCurrentVersion pins a deletion in a Blob Storage
// container keeping versions: a blob's snapshot is deleted on its own, then its
// current version through its blob, which keeps the version as a previous one,
// and the next round deletes that by its id. The fake refuses a current version
// deleted by its id.
func TestDeletePrefix_AzureCurrentVersion(t *testing.T) {
	store := newFakeAzure(t)
	store.setVersioned()
	store.put("a/1", "one")
	store.keep(fakeVersion{key: "a/1", id: "2023-01-02T00:00:00.0000000Z", snapshot: true})
	store.put("b/1", "beside")

	b, _ := connectFake(t, Config{Bucket: "my-container", Driver: azureDriver(store.URL + "/configaccount")})

	deleted, err := b.DeletePrefix(t.Context(), "a/")
	require.NoError(t, err)

	// The snapshot, the blob, then its current version, which the delete of the
	// blob kept as a previous one.
	assert.Equal(t, 3, deleted)
	assert.Empty(t, store.keys("a/"))
	assert.Empty(t, store.kept(""))
	assert.Equal(t, []string{"b/1"}, store.keys(""))
}

// TestDeletePrefix_Subfolder pins that a deletion stays inside the Subfolder,
// its prefix below it like every key, as the listing it sends names it.
func TestDeletePrefix_Subfolder(t *testing.T) {
	store := newFakeS3(t)
	store.put("sub/a/1", "inside")
	store.put("a/1", "outside")

	b, _ := connectS3(t, store, Config{Subfolder: "sub"})

	deleted, err := b.DeletePrefix(t.Context(), "a/")
	require.NoError(t, err)
	assert.Equal(t, 1, deleted)
	assert.Equal(t, []string{"a/1"}, store.keys(""))

	for _, req := range store.requests("/my-bucket") {
		if query, _ := url.ParseQuery(req.query); query.Has("versions") {
			assert.Equal(t, "sub/a/", query.Get("prefix"))
		}
	}
}

// TestDeletePrefix_EscapedPrefix pins that a deletion reaches the blobs List
// finds under its prefix when the Go CDK stores their keys escaped: "a/../b/1"
// is stored as "a/..__0x2f__b/1", and the prefix "a/../b" must be sent escaped
// the same way to find it.
func TestDeletePrefix_EscapedPrefix(t *testing.T) {
	store := newFakeS3(t)
	store.put("a/..__0x2f__b/1", "escaped")
	store.put("a/b/1", "beside")

	b, _ := connectS3(t, store, Config{})
	require.Equal(t, []string{"a/../b/1"}, keysOf(collect(t, b, "a/../b")))

	deleted, err := b.DeletePrefix(t.Context(), "a/../b")
	require.NoError(t, err)
	assert.Equal(t, 1, deleted)
	assert.Equal(t, []string{"a/b/1"}, store.keys(""))
}

// TestDeletePrefix_EmptyPrefixIsRefused pins that an empty prefix, which would
// name the whole bucket, is refused before anything is listed, on every driver,
// and recorded as the failure it is.
func TestDeletePrefix_EmptyPrefixIsRefused(t *testing.T) {
	assertRefused := func(t *testing.T, b Bucket, rec *servicetest.Recorder) {
		t.Helper()

		deleted, err := b.DeletePrefix(t.Context(), "")
		assert.Zero(t, deleted)

		entries := errorstack.EntriesOf(err)
		require.Len(t, entries, 1, "err=%v", err)
		assert.Equal(t, []any{"prefix"}, entries[0].Path)
		assert.Equal(t, errorstack.CodeValidationFailed, entries[0].Extensions["code"])

		assertDeletedSpan(t, rec, "", 0, codes.Error)
	}

	t.Run("local", func(t *testing.T) {
		b, rec := connectLocal(t, Config{})
		require.NoError(t, b.Write(t.Context(), "a/1", []byte("one"), nil))

		assertRefused(t, b, rec)
		assert.Equal(t, []string{"a/1"}, keysOf(collect(t, b, "")))
	})

	for _, cloud := range cloudCases() {
		t.Run(cloud.name, func(t *testing.T) {
			store := cloud.fake(t)
			fillFake(store, cloud.name)

			b, rec := connectFake(t, cloud.config(t, store.URL))
			before := len(store.requests("/"))

			assertRefused(t, b, rec)
			assert.Len(t, store.requests("/"), before, "an empty prefix sent a request")
		})
	}
}

// TestDeletePrefix_NothingUnder pins that a prefix nothing is under deletes
// nothing, and is no failure.
func TestDeletePrefix_NothingUnder(t *testing.T) {
	for _, cloud := range cloudCases() {
		t.Run(cloud.name, func(t *testing.T) {
			store := cloud.fake(t)
			fillFake(store, cloud.name)

			b, rec := connectFake(t, cloud.config(t, store.URL))

			deleted, err := b.DeletePrefix(t.Context(), "c/")
			require.NoError(t, err)
			assert.Zero(t, deleted)
			assert.Len(t, store.keys(""), len(deletedBlobs))

			assertDeletedSpan(t, rec, "c/", 0, codes.Unset)
		})
	}
}

// TestDeletePrefix_ListingRefused pins, for every cloud driver, that a listing
// the storage service refuses fails the deletion before anything is deleted,
// and is recorded as a failure. It is no refused deletion: nothing was refused
// a delete.
func TestDeletePrefix_ListingRefused(t *testing.T) {
	for _, cloud := range cloudCases() {
		t.Run(cloud.name, func(t *testing.T) {
			store := cloud.fake(t)
			fillFake(store, cloud.name)

			b, rec := connectFake(t, cloud.config(t, store.URL))
			store.status.Store(http.StatusForbidden)

			deleted, err := b.DeletePrefix(t.Context(), "a/")
			require.Error(t, err)
			assert.NotErrorIs(t, err, ErrDeleteRefused)
			assert.Zero(t, deleted)
			assert.Len(t, store.keys(""), len(deletedBlobs))

			assertDeletedSpan(t, rec, "a/", 0, codes.Error)
			assert.Equal(t, []string{"DeletePrefix=error"}, outcomes(t, rec))
		})
	}
}

// TestDeletePrefix_VersionRefused pins, for every cloud driver, a version the
// storage service refuses to delete, such as one under a legal hold: the
// deletion fails with ErrDeleteRefused, counting what it deleted before, which
// stays deleted, and the refused version stays. S3 refuses it inside a batch
// whose other versions it deletes, and says so in a refusal of its own; Cloud
// Storage and Blob Storage refuse the request naming it, whose error stays in
// the chain.
func TestDeletePrefix_VersionRefused(t *testing.T) {
	held := map[string]string{"s3": s3NullVersion, "google": gcsLiveGeneration, "azure": azureCurrentVersion}

	for _, cloud := range cloudCases() {
		t.Run(cloud.name, func(t *testing.T) {
			store := cloud.fake(t)
			store.put("a/1", "one")
			store.put("a/2", "two")
			store.hold("a/2", held[cloud.name])

			b, rec := connectFake(t, cloud.config(t, store.URL))

			deleted, err := b.DeletePrefix(t.Context(), "a/")
			require.ErrorIs(t, err, ErrDeleteRefused)
			assert.Equal(t, 1, deleted)
			assert.Equal(t, []string{"a/2"}, store.keys(""))

			switch cloud.name {
			case "s3":
				kept, ok := errors.AsType[*batchDeleteError](err)
				require.True(t, ok, "err=%v", err)
				assert.Equal(t, 1, kept.refused)
				assert.Zero(t, kept.failed)
				assert.Equal(t, 2, kept.asked)
				assert.EqualError(t, err, `storage service refused to delete 1 of 2 blob versions: AccessDenied: Access Denied (key "a/2", version "null")`)
			case "google":
				apiErr, ok := errors.AsType[*googleapi.Error](err)
				require.True(t, ok, "err=%v", err)
				assert.Equal(t, http.StatusForbidden, apiErr.Code)
			case "azure":
				assert.True(t, bloberror.HasCode(err, bloberror.BlobImmutableDueToPolicy), "err=%v", err)
			}

			assertDeletedSpan(t, rec, "a/", 1, codes.Error)
		})
	}
}

// TestDeletePrefix_S3VersionFailed pins S3 failing on a version of a batch
// delete with an error that is no refusal, InternalError: the deletion fails in
// the provider's words, without ErrDeleteRefused, since another call may delete
// the version. Beside a refusal in the same batch, the refusal decides, and is
// the one quoted.
func TestDeletePrefix_S3VersionFailed(t *testing.T) {
	t.Run("a failure alone", func(t *testing.T) {
		store := newFakeS3(t)
		store.put("a/1", "one")
		store.put("a/2", "two")
		store.failOn("a/2", s3NullVersion)

		b, rec := connectS3(t, store, Config{})

		deleted, err := b.DeletePrefix(t.Context(), "a/")
		require.Error(t, err)
		assert.NotErrorIs(t, err, ErrDeleteRefused)
		assert.Equal(t, 1, deleted)
		assert.EqualError(t, err, `storage service failed to delete 1 of 2 blob versions: InternalError: `+
			`We encountered an internal error. Please try again. (key "a/2", version "null")`)
		assert.Equal(t, []string{"a/2"}, store.keys(""))

		assertDeletedSpan(t, rec, "a/", 1, codes.Error)
	})

	t.Run("a failure beside a refusal", func(t *testing.T) {
		store := newFakeS3(t)
		store.put("a/1", "one")
		store.put("a/2", "two")
		store.failOn("a/1", s3NullVersion)
		store.hold("a/2", s3NullVersion)

		b, _ := connectS3(t, store, Config{})

		deleted, err := b.DeletePrefix(t.Context(), "a/")
		require.ErrorIs(t, err, ErrDeleteRefused)
		assert.Zero(t, deleted)
		assert.EqualError(t, err, `storage service refused to delete 1 and failed to delete 1 of 2 blob versions: `+
			`AccessDenied: Access Denied (key "a/2", version "null")`)
		assert.Equal(t, []string{"a/1", "a/2"}, store.keys(""))
	})
}

// TestDeletePrefix_ContextEnded pins that a deletion whose context has ended
// lists and deletes nothing, on every driver, the local one included, whose
// filesystem never looks at a context: it fails with the context's error, and
// sends no request.
func TestDeletePrefix_ContextEnded(t *testing.T) {
	assertStopped := func(t *testing.T, b Bucket, rec *servicetest.Recorder) {
		t.Helper()

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		deleted, err := b.DeletePrefix(ctx, "a/")
		require.ErrorIs(t, err, context.Canceled)
		assert.Zero(t, deleted)

		assertDeletedSpan(t, rec, "a/", 0, codes.Error)
	}

	t.Run("local", func(t *testing.T) {
		b, rec := connectLocal(t, Config{})
		for key, content := range deletedBlobs {
			require.NoError(t, b.Write(t.Context(), key, []byte(content), nil))
		}

		assertStopped(t, b, rec)
		assert.Len(t, collect(t, b, ""), len(deletedBlobs))
	})

	for _, cloud := range cloudCases() {
		t.Run(cloud.name, func(t *testing.T) {
			store := cloud.fake(t)
			fillFake(store, cloud.name)

			b, rec := connectFake(t, cloud.config(t, store.URL))
			before := len(store.requests("/"))

			assertStopped(t, b, rec)
			assert.Len(t, store.requests("/"), before, "a deletion whose context had ended sent a request")
			assert.Len(t, store.keys(""), len(deletedBlobs))
		})
	}
}

// TestDeletePrefix_StillListed pins, for every cloud driver, a storage service
// that answers every delete as done and keeps the versions: the deletion stops
// with errStillListed once a listing finds nothing but what it deleted, rather
// than send the same requests until its context ends.
func TestDeletePrefix_StillListed(t *testing.T) {
	for _, cloud := range cloudCases() {
		t.Run(cloud.name, func(t *testing.T) {
			store := cloud.fake(t)
			store.put("a/1", "one")
			store.keepDeleted()

			b, _ := connectFake(t, cloud.config(t, store.URL))

			_, err := b.DeletePrefix(t.Context(), "a/")
			require.ErrorIs(t, err, errStillListed)
			assert.Equal(t, []string{"a/1"}, store.keys(""))
		})
	}
}

// TestDeletePrefix_ClosedBucket pins that a deletion on a closed bucket fails,
// on every driver, with nothing sent.
func TestDeletePrefix_ClosedBucket(t *testing.T) {
	svc, _ := servicetest.New(t)

	local, err := Open(t.Context(), svc, Config{Bucket: t.TempDir(), Driver: DriverLocal{}})
	require.NoError(t, err)
	require.NoError(t, local.Close())

	_, err = local.DeletePrefix(t.Context(), "a/")
	assert.Error(t, err)

	for _, cloud := range cloudCases() {
		t.Run(cloud.name, func(t *testing.T) {
			store := cloud.fake(t)
			store.put("a/1", "one")

			b, err := Open(t.Context(), svc, cloud.config(t, store.URL))
			require.NoError(t, err)
			require.NoError(t, b.Close())
			before := len(store.requests("/"))

			_, err = b.DeletePrefix(t.Context(), "a/")
			assert.Error(t, err)
			assert.Len(t, store.requests("/"), before)
			assert.Equal(t, []string{"a/1"}, store.keys(""))
		})
	}
}

// TestStoredPrefix pins the two ways a driver may fail to hand over the prefix
// it would list under, each failing closed rather than list the whole bucket: a
// listing whose request is not the one read expects, and a driver that never
// calls the hook.
func TestStoredPrefix(t *testing.T) {
	store := newFakeS3(t)
	b, _ := connectS3(t, store, Config{})

	_, err := storedPrefix(t.Context(), b.(*connection).client, "a/", func(func(any) bool) (string, bool) {
		return "", false
	})
	assert.ErrorIs(t, err, errHandover)

	// The local driver lists without the hook.
	local, err := fileblob.OpenBucket(t.TempDir(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = local.Close() })

	_, err = storedPrefix(t.Context(), local, "a/", func(func(any) bool) (string, bool) {
		return "a/", true
	})
	assert.ErrorIs(t, err, errHandover)
}

// TestDeleteRounds pins the loop every driver deletes with: a failure to list
// or to delete ends it, with what was deleted before counted, a listing of
// nothing but what the round before deleted ends it with errStillListed, and a
// context that ends stops it before the next round lists.
func TestDeleteRounds(t *testing.T) {
	failure := errors.New("failure")

	t.Run("a context ended between rounds", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		listings := 0
		deleted, err := deleteRounds(ctx,
			func(context.Context) ([]string, error) {
				listings++
				return []string{"a", "b"}, nil
			},
			func(_ context.Context, found []string) (int, error) {
				cancel()
				return len(found), nil
			},
		)

		// Without the check, the second round would list "a" and "b" again, and
		// end with errStillListed.
		assert.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, 2, deleted)
		assert.Equal(t, 1, listings, "a round listed after the context ended")
	})

	t.Run("a failed listing", func(t *testing.T) {
		calls := 0
		deleted, err := deleteRounds(t.Context(),
			func(context.Context) ([]string, error) {
				calls++
				if calls == 2 {
					return nil, failure
				}

				return []string{"a"}, nil
			},
			func(_ context.Context, found []string) (int, error) { return len(found), nil },
		)

		assert.ErrorIs(t, err, failure)
		assert.Equal(t, 1, deleted)
	})

	t.Run("a failed delete", func(t *testing.T) {
		deleted, err := deleteRounds(t.Context(),
			func(context.Context) ([]string, error) { return []string{"a", "b"}, nil },
			func(context.Context, []string) (int, error) { return 1, failure },
		)

		assert.ErrorIs(t, err, failure)
		assert.Equal(t, 1, deleted)
	})

	t.Run("a version listed again beside a new one", func(t *testing.T) {
		pages := [][]string{{"a", "b"}, {"b", "c"}, {"b"}, nil}
		calls := 0
		deleted, err := deleteRounds(t.Context(),
			func(context.Context) ([]string, error) {
				calls++
				return pages[calls-1], nil
			},
			func(_ context.Context, found []string) (int, error) { return len(found), nil },
		)

		// "b" listed again beside "c" is progress; "b" alone, listed again after
		// the round that deleted it with "c", is not.
		assert.ErrorIs(t, err, errStillListed)
		assert.Equal(t, 4, deleted)
	})
}
