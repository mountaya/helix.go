package bucket

import (
	"crypto/md5"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/codes"
)

// listedBlobs are the blobs the listing tests put in a bucket: two under "a/",
// one under "b/".
var listedBlobs = map[string]string{
	"a/1": "one",
	"a/2": "two!",
	"b/1": "x",
}

// collect ranges over b.List(prefix) to its end, and returns what it yielded.
func collect(t *testing.T, b Bucket, prefix string) []BlobInfo {
	t.Helper()

	var blobs []BlobInfo
	for blob, err := range b.List(t.Context(), prefix) {
		require.NoError(t, err)
		blobs = append(blobs, blob)
	}

	return blobs
}

// keysOf returns the keys of blobs, in their order.
func keysOf(blobs []BlobInfo) []string {
	keys := make([]string, 0, len(blobs))
	for _, blob := range blobs {
		keys = append(keys, blob.Key)
	}

	return keys
}

// md5Of returns the MD5 hash of content.
func md5Of(content string) []byte {
	sum := md5.Sum([]byte(content))
	return sum[:]
}

func TestList_Local(t *testing.T) {
	b, rec := connectLocal(t, Config{Subfolder: "sub"})
	for key, content := range listedBlobs {
		require.NoError(t, b.Write(t.Context(), key, []byte(content), nil))
	}

	blobs := collect(t, b, "a/")
	require.Equal(t, []string{"a/1", "a/2"}, keysOf(blobs))

	for _, blob := range blobs {
		content := listedBlobs[blob.Key]
		assert.Equal(t, int64(len(content)), blob.Size, "size of %s", blob.Key)
		assert.False(t, blob.ModTime.IsZero(), "modification time of %s", blob.Key)
		assert.Equal(t, md5Of(content), blob.MD5, "MD5 of %s, which the driver wrote", blob.Key)
		assert.Empty(t, blob.ETag, "the local driver lists no entity tag")
	}

	assert.Equal(t, []string{"a/1", "a/2", "b/1"}, keysOf(collect(t, b, "")))
	assert.Empty(t, collect(t, b, "c/"))

	// One operation per range over the sequence, carrying the prefix.
	var prefixes []string
	for _, span := range rec.Spans() {
		if span.Name() != "Bucket: List" {
			continue
		}

		assert.Equal(t, codes.Unset, span.Status().Code)

		prefix, ok := attributeOf(span, attrKeyPrefix)
		require.True(t, ok, "a List span carries no bucket.prefix")
		prefixes = append(prefixes, prefix.AsString())
	}

	assert.Equal(t, []string{"a/", "", "c/"}, prefixes)
}

// TestList_EachCloudDriver pins what every cloud driver lists of a blob: its key,
// size and modification time, its MD5, and its entity tag, quoted the way an
// HTTP ETag header quotes it whether the provider lists it quoted (S3) or bare
// (Cloud Storage, Blob Storage).
func TestList_EachCloudDriver(t *testing.T) {
	etags := map[string]func(content string) string{
		"s3":     s3ETag,
		"azure":  func(content string) string { return `"` + azureETag(content) + `"` },
		"google": func(content string) string { return `"` + gcsETag(content) + `"` },
	}

	for _, cloud := range cloudCases() {
		t.Run(cloud.name, func(t *testing.T) {
			store := cloud.fake(t)
			for key, content := range listedBlobs {
				store.put(key, content)
			}

			b, _ := connectFake(t, cloud.config(t, store.URL))

			blobs := collect(t, b, "a/")
			require.Equal(t, []string{"a/1", "a/2"}, keysOf(blobs))

			for _, blob := range blobs {
				content := listedBlobs[blob.Key]
				assert.Equal(t, int64(len(content)), blob.Size, "size of %s", blob.Key)
				assert.True(t, fakeModTime.Equal(blob.ModTime), "modification time of %s: %s", blob.Key, blob.ModTime)
				assert.Equal(t, md5Of(content), blob.MD5, "MD5 of %s", blob.Key)
				assert.Equal(t, etags[cloud.name](content), blob.ETag, "entity tag of %s", blob.Key)
			}
		})
	}
}

// listRequests returns how many listings of the bucket store received.
func listRequests(store *fakeStore) int {
	var n int
	for _, req := range store.requests("/my-bucket") {
		if strings.Contains(req.query, "list-type=2") {
			n++
		}
	}

	return n
}

// TestList_Paginates pins that a listing is fetched a page at a time, as it is
// ranged over: every page when the range goes to the end, no page past the one a
// range stopped in.
func TestList_Paginates(t *testing.T) {
	store := newFakeS3(t)
	for _, key := range []string{"k1", "k2", "k3", "k4", "k5"} {
		store.put(key, key)
	}

	b, _ := connectS3(t, store, Config{})
	before := listRequests(store)

	assert.Equal(t, []string{"k1", "k2", "k3", "k4", "k5"}, keysOf(collect(t, b, "")))
	assert.Equal(t, 3, listRequests(store)-before, "five keys, two to a page")

	before = listRequests(store)
	for blob, err := range b.List(t.Context(), "") {
		require.NoError(t, err)
		assert.Equal(t, "k1", blob.Key)

		break
	}

	assert.Equal(t, 1, listRequests(store)-before, "a range stopped in the first page asked for another")
}

// TestList_SubfolderKeys pins that a listing is of the Subfolder, its keys below
// it, like every key a Bucket takes.
func TestList_SubfolderKeys(t *testing.T) {
	store := newFakeS3(t)
	store.put("sub/a", "1")
	store.put("sub/b", "2")
	store.put("other", "3")

	b, _ := connectS3(t, store, Config{Subfolder: "sub"})

	assert.Equal(t, []string{"a", "b"}, keysOf(collect(t, b, "")))
}

// TestList_Failure pins that a listing the store refuses yields its error once,
// with a zero BlobInfo, and ends, recorded as a failure.
func TestList_Failure(t *testing.T) {
	store := newFakeS3(t)
	store.put("k1", "1")

	b, rec := connectS3(t, store, Config{})
	store.status.Store(http.StatusForbidden)

	var (
		yielded int
		failure error
	)
	for blob, err := range b.List(t.Context(), "") {
		yielded++
		assert.Equal(t, BlobInfo{}, blob)
		failure = err
	}

	assert.Equal(t, 1, yielded)
	require.Error(t, failure)
	assert.Contains(t, failure.Error(), "AccessDenied")

	assert.Equal(t, codes.Error, spanNamed(t, rec, "Bucket: List").Status().Code)
	assert.Equal(t, []string{"List=error"}, outcomes(t, rec))
}
