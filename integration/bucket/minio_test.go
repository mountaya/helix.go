package bucket

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mountaya/helix.go/errorstack"
	"github.com/mountaya/helix.go/service/servicetest"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"go.opentelemetry.io/otel/codes"
)

// minioImage is the MinIO server the tests needing a real S3 service run
// against. MinIO no longer publishes images of its own, so this is pgsty's
// build of its community edition (github.com/pgsty/minio), at a MinIO release,
// for linux/amd64 and linux/arm64. A third party's tag can be pointed at other
// contents later, so the image is pinned by the digest of its index too: Docker
// runs what the digest names, whatever the tag says.
const minioImage = "pgsty/minio:RELEASE.2026-08-04T00-00-00Z@sha256:b6bfe7239bfc83fb90d31612d9704d86039dd714f7904b3f1ad68f211e602372"

// The root user of the MinIO server, which every request of the tests is signed
// as, and the region it signs for.
const (
	minioUser     = "helix-test"
	minioPassword = "helix-test-secret"
	minioRegion   = "us-east-1"
)

// minio is the MinIO server the package's tests share. Starting one takes
// seconds, so it is started once, by the first test that needs it, and each test
// gets buckets of its own on it, which keeps the tests independent of each other
// and of -count.
var minio struct {
	once      sync.Once
	container testcontainers.Container
	endpoint  string
	err       error
}

// minioBuckets numbers the buckets newMinIOBucket creates.
var minioBuckets atomic.Int64

// TestMain terminates the shared MinIO server once every test has run.
func TestMain(m *testing.M) {
	code := m.Run()

	if minio.container != nil {
		_ = testcontainers.TerminateContainer(minio.container)
	}

	os.Exit(code)
}

// startMinIO starts the shared MinIO server unless a test already did, and
// returns its endpoint, an http URL.
//
// A real server rather than a fake: what a deletion of every version leaves
// depends on how the service keeps versions, delete markers and legal holds,
// which a fake would describe only as this package understands them.
//
// Call it *before* servicetest.New. testcontainers-go instruments its own Docker
// API calls with otelhttp against the global tracer provider, which servicetest
// installs; starting the container while the Recorder is live puts several dozen
// Docker API spans in the middle of what the test records.
func startMinIO(tb testing.TB) string {
	tb.Helper()

	minio.once.Do(func() {
		minio.container, minio.err = testcontainers.Run(context.Background(), minioImage,
			testcontainers.WithExposedPorts("9000/tcp"),
			testcontainers.WithEnv(map[string]string{
				"MINIO_ROOT_USER":     minioUser,
				"MINIO_ROOT_PASSWORD": minioPassword,
			}),
			testcontainers.WithCmd("server", "/data"),
			testcontainers.WithWaitStrategy(wait.ForHTTP("/minio/health/ready").WithPort("9000/tcp")),
		)
		if minio.err != nil {
			return
		}

		minio.endpoint, minio.err = minio.container.PortEndpoint(context.Background(), "9000/tcp", "http")
	})

	require.NoError(tb, minio.err)
	return minio.endpoint
}

// minioDriver returns a DriverS3 reaching the MinIO server at endpoint, signing
// as its root user with secret.
func minioDriver(endpoint, secret string) DriverS3 {
	return DriverS3{
		Region:          minioRegion,
		Endpoint:        endpoint,
		AccessKeyID:     minioUser,
		SecretAccessKey: secret,
	}
}

// minioAdmin is an S3 client of the MinIO server, signing as its root user, that
// the tests set buckets up with and look into, apart from the Bucket under test.
type minioAdmin struct {
	t      *testing.T
	client *s3.Client
}

// newMinIOAdmin returns the minioAdmin of the server at endpoint.
func newMinIOAdmin(t *testing.T, endpoint string) *minioAdmin {
	t.Helper()

	return &minioAdmin{t: t, client: newS3Client(minioDriver(endpoint, minioPassword), nil)}
}

// bucket creates a bucket of its own, with object locking, and so keeping
// versions, when locked is set, and returns its name, which starts with prefix.
func (a *minioAdmin) bucket(prefix string, locked bool) string {
	a.t.Helper()

	name := fmt.Sprintf("%s-%d", prefix, minioBuckets.Add(1))
	_, err := a.client.CreateBucket(a.t.Context(), &s3.CreateBucketInput{
		Bucket:                     aws.String(name),
		ObjectLockEnabledForBucket: aws.Bool(locked),
	})
	require.NoError(a.t, err)

	return name
}

// keepVersions makes bucket keep versions of what is written from now on.
func (a *minioAdmin) keepVersions(bucket string) {
	a.t.Helper()

	_, err := a.client.PutBucketVersioning(a.t.Context(), &s3.PutBucketVersioningInput{
		Bucket:                  aws.String(bucket),
		VersioningConfiguration: &s3types.VersioningConfiguration{Status: s3types.BucketVersioningStatusEnabled},
	})
	require.NoError(a.t, err)
}

// put writes content at key, and returns the id of the version it wrote: "null"
// in a bucket keeping no versions.
func (a *minioAdmin) put(bucket, key, content string) string {
	a.t.Helper()

	out, err := a.client.PutObject(a.t.Context(), &s3.PutObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
		Body:   strings.NewReader(content),
	})
	require.NoError(a.t, err)

	return aws.ToString(out.VersionId)
}

// remove deletes key without naming a version, which, in a bucket keeping
// versions, keeps them all and puts a delete marker on top.
func (a *minioAdmin) remove(bucket, key string) {
	a.t.Helper()

	_, err := a.client.DeleteObject(a.t.Context(), &s3.DeleteObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	})
	require.NoError(a.t, err)
}

// hold puts a legal hold on the version id of key, which no delete removes
// until it is lifted.
func (a *minioAdmin) hold(bucket, key, id string) {
	a.t.Helper()

	_, err := a.client.PutObjectLegalHold(a.t.Context(), &s3.PutObjectLegalHoldInput{
		Bucket:    aws.String(bucket),
		Key:       aws.String(key),
		VersionId: aws.String(id),
		LegalHold: &s3types.ObjectLockLegalHold{Status: s3types.ObjectLockLegalHoldStatusOn},
	})
	require.NoError(a.t, err)
}

// retain puts a retention period of governance mode on the version id of key,
// ending in an hour: no delete removes it until then, unless it bypasses the
// governance, which DeletePrefix never asks for.
func (a *minioAdmin) retain(bucket, key, id string) {
	a.t.Helper()

	_, err := a.client.PutObjectRetention(a.t.Context(), &s3.PutObjectRetentionInput{
		Bucket:    aws.String(bucket),
		Key:       aws.String(key),
		VersionId: aws.String(id),
		Retention: &s3types.ObjectLockRetention{
			Mode:            s3types.ObjectLockRetentionModeGovernance,
			RetainUntilDate: aws.Time(time.Now().Add(time.Hour)),
		},
	})
	require.NoError(a.t, err)
}

// versions returns every version and delete marker under prefix, as
// "<key>@<version>" and "<key>@<version> (marker)", sorted.
func (a *minioAdmin) versions(bucket, prefix string) []string {
	a.t.Helper()

	var found []string
	paginator := s3.NewListObjectVersionsPaginator(a.client, &s3.ListObjectVersionsInput{
		Bucket: aws.String(bucket),
		Prefix: aws.String(prefix),
	})

	for paginator.HasMorePages() {
		page, err := paginator.NextPage(a.t.Context())
		require.NoError(a.t, err)

		for _, v := range page.Versions {
			found = append(found, aws.ToString(v.Key)+"@"+aws.ToString(v.VersionId))
		}

		for _, m := range page.DeleteMarkers {
			found = append(found, aws.ToString(m.Key)+"@"+aws.ToString(m.VersionId)+" (marker)")
		}
	}

	slices.Sort(found)
	return found
}

// keysOfVersions returns the keys of versions as minioAdmin.versions lists them,
// each once, sorted.
func keysOfVersions(versions []string) []string {
	var keys []string
	for _, v := range versions {
		key, _, _ := strings.Cut(v, "@")
		keys = append(keys, key)
	}

	slices.Sort(keys)
	return slices.Compact(keys)
}

// openMinIO opens a Bucket on bucket of the MinIO server at endpoint, signing
// with secret, with whatever else cfg sets, and the telemetry recorded.
func openMinIO(t *testing.T, endpoint, bucket, secret string, cfg Config) (Owned, *servicetest.Recorder) {
	t.Helper()

	svc, rec := servicetest.New(t)

	cfg.Bucket = bucket
	cfg.Driver = minioDriver(endpoint, secret)

	b, err := Open(t.Context(), svc, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = b.Close() })

	return b, rec
}

// TestMinIO_DeletePrefix pins a deletion in a bucket keeping versions: every
// version under the prefix goes, with every delete marker and the version an
// object was written with before the bucket kept any ("null"), down to the
// versions of objects deleted before, which no listing of objects finds. Nothing
// beside the prefix goes, and every one is counted once.
func TestMinIO_DeletePrefix(t *testing.T) {
	endpoint := startMinIO(t)
	admin := newMinIOAdmin(t, endpoint)

	name := admin.bucket("versions", false)
	admin.put(name, "a/old", "written before versions were kept")
	admin.keepVersions(name)
	admin.put(name, "a/old", "written since")

	for _, content := range []string{"one", "two", "three"} {
		admin.put(name, "a/1", content)
	}

	admin.remove(name, "a/1")
	admin.put(name, "a/2", "two")
	admin.remove(name, "a/2")
	admin.put(name, "a/b/3", "deep")
	admin.put(name, "ab", "beside")
	admin.put(name, "b/1", "beside")

	under := admin.versions(name, "a/")
	require.Len(t, under, 9)
	require.Contains(t, under, "a/old@null")

	b, rec := openMinIO(t, endpoint, name, minioPassword, Config{Name: "storage"})

	deleted, err := b.DeletePrefix(t.Context(), "a/")
	require.NoError(t, err)
	assert.Equal(t, 9, deleted)

	assert.Empty(t, admin.versions(name, "a/"))
	assert.Equal(t, []string{"ab", "b/1"}, keysOfVersions(admin.versions(name, "")))

	assertDeletedSpan(t, rec, "a/", 9, codes.Unset)
	assert.Equal(t, []string{"DeletePrefix=ok"}, outcomes(t, rec))
}

// TestMinIO_DeletePrefixWithoutVersions pins a deletion in a bucket that never
// kept versions, which lists every object as the version "null": each goes, and
// nothing beside the prefix. A second deletion finds nothing left.
func TestMinIO_DeletePrefixWithoutVersions(t *testing.T) {
	endpoint := startMinIO(t)
	admin := newMinIOAdmin(t, endpoint)

	name := admin.bucket("plain", false)
	for key, content := range deletedBlobs {
		admin.put(name, key, content)
	}

	b, _ := openMinIO(t, endpoint, name, minioPassword, Config{})

	deleted, err := b.DeletePrefix(t.Context(), "a/")
	require.NoError(t, err)
	assert.Equal(t, 3, deleted)
	assert.Equal(t, deletedOutside, keysOfVersions(admin.versions(name, "")))

	deleted, err = b.DeletePrefix(t.Context(), "a/")
	require.NoError(t, err)
	assert.Zero(t, deleted)
}

// TestMinIO_DeletePrefixSubfolder pins that a deletion stays inside the
// Subfolder, its prefix below it like every key.
func TestMinIO_DeletePrefixSubfolder(t *testing.T) {
	endpoint := startMinIO(t)
	admin := newMinIOAdmin(t, endpoint)

	name := admin.bucket("subfolder", false)
	admin.keepVersions(name)
	admin.put(name, "sub/a/1", "inside")
	admin.put(name, "sub/a/1", "inside, again")
	admin.put(name, "a/1", "outside")

	b, _ := openMinIO(t, endpoint, name, minioPassword, Config{Subfolder: "sub"})

	deleted, err := b.DeletePrefix(t.Context(), "a/")
	require.NoError(t, err)
	assert.Equal(t, 2, deleted)
	assert.Equal(t, []string{"a/1"}, keysOfVersions(admin.versions(name, "")))
}

// TestMinIO_DeletePrefixEmptyOrNothingUnder pins the two deletions that delete
// nothing: an empty prefix, refused before anything is listed, and a prefix
// nothing is under, which is no failure.
func TestMinIO_DeletePrefixEmptyOrNothingUnder(t *testing.T) {
	endpoint := startMinIO(t)
	admin := newMinIOAdmin(t, endpoint)

	name := admin.bucket("nothing", false)
	admin.keepVersions(name)
	admin.put(name, "a/1", "one")
	before := admin.versions(name, "")

	b, rec := openMinIO(t, endpoint, name, minioPassword, Config{})

	deleted, err := b.DeletePrefix(t.Context(), "")
	assert.Zero(t, deleted)
	assert.Equal(t, errorstack.CodeValidationFailed, codeOfFirst(err))

	deleted, err = b.DeletePrefix(t.Context(), "c/")
	require.NoError(t, err)
	assert.Zero(t, deleted)

	assert.Equal(t, before, admin.versions(name, ""))
	assert.Equal(t, []string{"DeletePrefix=error", "DeletePrefix=ok"}, outcomes(t, rec))
}

// TestMinIO_DeletePrefixLocked pins the versions a real service refuses to
// delete, one under a legal hold and one under a retention period: each stays,
// and fails the deletion with ErrDeleteRefused, while the other version of the
// same request is deleted, and counted. MinIO refuses them with InvalidRequest,
// where S3 says AccessDenied.
func TestMinIO_DeletePrefixLocked(t *testing.T) {
	endpoint := startMinIO(t)
	admin := newMinIOAdmin(t, endpoint)

	name := admin.bucket("locked", true)
	held := admin.put(name, "a/1", "held")
	retained := admin.put(name, "a/2", "retained")
	admin.put(name, "a/3", "free")
	admin.hold(name, "a/1", held)
	admin.retain(name, "a/2", retained)

	b, rec := openMinIO(t, endpoint, name, minioPassword, Config{})

	deleted, err := b.DeletePrefix(t.Context(), "a/")
	require.ErrorIs(t, err, ErrDeleteRefused)
	assert.Equal(t, 1, deleted)

	kept, ok := errors.AsType[*batchDeleteError](err)
	require.True(t, ok, "err=%v", err)
	assert.Equal(t, 2, kept.refused)
	assert.Zero(t, kept.failed)
	assert.Equal(t, 3, kept.asked)
	assert.Equal(t, "InvalidRequest", kept.code)
	assert.Equal(t, "a/1", kept.key)
	assert.Equal(t, held, kept.version)

	assert.Equal(t, []string{"a/1@" + held, "a/2@" + retained}, admin.versions(name, ""))
	assertDeletedSpan(t, rec, "a/", 1, codes.Error)
}

// TestMinIO_DeletePrefixCredentialsRefused pins a deletion whose requests the
// service refuses whole: it fails at its first listing, and nothing is deleted.
// No version was refused a delete, so it is no ErrDeleteRefused.
func TestMinIO_DeletePrefixCredentialsRefused(t *testing.T) {
	endpoint := startMinIO(t)
	admin := newMinIOAdmin(t, endpoint)

	name := admin.bucket("refused", false)
	admin.put(name, "a/1", "one")

	b, rec := openMinIO(t, endpoint, name, "not-the-secret", Config{Optional: true})

	deleted, err := b.DeletePrefix(t.Context(), "a/")
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrDeleteRefused)
	assert.Zero(t, deleted)
	assert.Contains(t, err.Error(), "SignatureDoesNotMatch")

	assert.Equal(t, []string{"a/1@null"}, admin.versions(name, ""))
	assertDeletedSpan(t, rec, "a/", 0, codes.Error)
}

// TestMinIO_Open pins Open against a real service: it lists the bucket, which
// fails when the bucket is missing or the credentials are refused, and closes
// what it opened then; the bucket it hands back reads and writes until its
// owner closes it, and fails after, never as a missing blob.
func TestMinIO_Open(t *testing.T) {
	endpoint := startMinIO(t)
	admin := newMinIOAdmin(t, endpoint)
	name := admin.bucket("open", false)

	t.Run("reachable", func(t *testing.T) {
		svc, rec := servicetest.New(t)

		b, err := Open(t.Context(), svc, Config{Bucket: name, Driver: minioDriver(endpoint, minioPassword)})
		require.NoError(t, err)

		require.NoError(t, b.Write(t.Context(), "blob", []byte("hello"), nil))
		content, err := b.Read(t.Context(), "blob")
		require.NoError(t, err)
		assert.Equal(t, "hello", string(content))

		require.NoError(t, b.Close())
		require.NoError(t, b.Close())

		_, err = b.Read(t.Context(), "blob")
		require.Error(t, err)
		assert.False(t, IsNotFound(err))
		assert.Equal(t, []string{"Read=error", "Read=ok", "Write=ok"}, outcomes(t, rec))
	})

	unreachable := map[string]Config{
		"missing bucket":      {Bucket: "missing-bucket", Driver: minioDriver(endpoint, minioPassword)},
		"refused credentials": {Bucket: name, Driver: minioDriver(endpoint, "not-the-secret")},
	}

	for kind, cfg := range unreachable {
		t.Run(kind, func(t *testing.T) {
			opened := captureOpened(t)
			svc, _ := servicetest.New(t)

			_, err := Open(t.Context(), svc, cfg)

			assertServiceUnavailable(t, err, "Failed to reach bucket")
			require.Len(t, *opened, 1)
			assertClosed(t, (*opened)[0])
		})
	}
}

// TestMinIO_TelemetryGolden pins what a bucket Open hands back emits against a
// real S3 service, S3's own attributes included: the region and the endpoint.
// See TestTelemetryGolden for what a diff here means.
func TestMinIO_TelemetryGolden(t *testing.T) {
	endpoint := startMinIO(t)
	admin := newMinIOAdmin(t, endpoint)
	name := admin.bucket("golden", false)

	rec := runGolden(t, true, Config{
		Name:      "golden",
		Bucket:    name,
		Subfolder: "prefix/",
		Driver:    minioDriver(endpoint, minioPassword),
	})

	var got []string
	for _, s := range servicetest.Summarize(rec.Spans()) {
		got = append(got, s.String())
	}

	attrs := "bucket.bucket,bucket.driver,bucket.endpoint,bucket.key,bucket.name,bucket.region,bucket.subfolder"
	want := []string{
		"github.com/mountaya/helix.go | client | Bucket: Write | " + attrs,
		"github.com/mountaya/helix.go | client | Bucket: Read | " + attrs,
		"github.com/mountaya/helix.go | client | Bucket: NewWriter | " + attrs,
		"github.com/mountaya/helix.go | client | Bucket: NewReader | " + attrs,
		"github.com/mountaya/helix.go | client | Bucket: Exists | " + attrs,
		"github.com/mountaya/helix.go | client | Bucket: Delete | " + attrs,
		"github.com/mountaya/helix.go | client | Bucket: ReadRange | " + attrs,
		"github.com/mountaya/helix.go | client | Bucket: List | bucket.bucket,bucket.driver,bucket.endpoint,bucket.name,bucket.prefix,bucket.region,bucket.subfolder",
		"github.com/mountaya/helix.go | client | Bucket: DeletePrefix | bucket.bucket,bucket.deleted,bucket.driver,bucket.endpoint,bucket.name,bucket.prefix,bucket.region,bucket.subfolder",
	}

	assert.Equal(t, want, got)
	assertGoldenScope(t, rec)
}

// TestMinIO_RedactIdentifiers pins Config.RedactIdentifiers against a real S3
// service: a deletion refused in part, and every operation after it, record
// nothing that names the bucket, the subfolder, a key, the prefix or the
// endpoint, and a refusal keeps its counts alone. The versions the operations
// write beside the one held are deleted by the second deletion, which the held
// one fails too.
func TestMinIO_RedactIdentifiers(t *testing.T) {
	endpoint := startMinIO(t)
	admin := newMinIOAdmin(t, endpoint)

	name := admin.bucket("secret-bucket", true)
	held := admin.put(name, "secret-folder/secret-key", "held")
	admin.hold(name, "secret-folder/secret-key", held)

	b, rec := openMinIO(t, endpoint, name, minioPassword, Config{
		Name:              "external",
		Subfolder:         "secret-folder",
		RedactIdentifiers: true,
	})

	_, err := b.DeletePrefix(t.Context(), "secret-key")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "secret-key", "the error returned to the caller names the version refused")

	exercise(t, b, "secret-key")

	host, err := url.Parse(endpoint)
	require.NoError(t, err)

	assert.Empty(t, leaks(rec, []string{name, "secret-folder", "secret-key", host.Host}))

	messages := exceptionMessages(rec, "Bucket: DeletePrefix")
	require.Len(t, messages, 2)
	assert.Equal(t, "storage service refused to delete 1 of 1 blob versions", messages[0])
	assert.Regexp(t, `^storage service refused to delete 1 of [0-9]+ blob versions$`, messages[1])
}

// codeOfFirst returns the code of the first entry of err.
func codeOfFirst(err error) any {
	entries := errorstack.EntriesOf(err)
	if len(entries) == 0 {
		return nil
	}

	return entries[0].Extensions["code"]
}
