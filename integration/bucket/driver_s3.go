package bucket

import (
	"context"
	"errors"
	"io"
	"net/http"
	"regexp"

	"github.com/mountaya/helix.go/errorstack"
	"github.com/mountaya/helix.go/integration"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/ratelimit"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"go.opentelemetry.io/otel/attribute"
	"gocloud.dev/blob"
	"gocloud.dev/blob/s3blob"
	"gocloud.dev/gcerrors"
)

// DriverS3 uses Amazon S3, or any S3-compatible service reached through
// Endpoint: MinIO, Cloudflare R2, LocalStack, Ceph. Bucket.DeletePrefix needs
// more of the service than the other methods do: ListObjectVersions and
// DeleteObjects, which a service may not implement. One without them cannot be
// used with DeletePrefix.
//
// The requests are signed with the static key pair in AccessKeyID and
// SecretAccessKey, for Region, and go to Endpoint when it is set. The client is
// built from these fields alone. Nothing is read from the environment, the shared
// configuration and credentials files, web identity federation or an instance
// role: an AWS_* variable set beside the service changes neither the credentials,
// the region nor the endpoint the requests go to.
//
// Config example:
//
//	bucket.Config{
//	  Bucket: "my-bucket",
//	  Driver: bucket.DriverS3{
//	    Region:          "eu-west-1",
//	    AccessKeyID:     os.Getenv("MY_ACCESS_KEY_ID"),
//	    SecretAccessKey: os.Getenv("MY_SECRET_ACCESS_KEY"),
//	  },
//	}
type DriverS3 struct {

	// Region is the region the bucket lives in, which every request is signed
	// for. An S3-compatible service names its own: "us-east-1" for MinIO, "auto"
	// for Cloudflare R2.
	//
	// Required.
	//
	// Example:
	//
	//   "eu-west-1"
	Region string `json:"region"`

	// Endpoint is the URL of the service the requests go to, when it is not Amazon
	// S3 itself: an S3-compatible service, or a VPC endpoint. A custom endpoint is
	// addressed path-style, with the bucket in the URL path.
	//
	// Examples:
	//
	//   "http://localhost:9000"
	//   "https://<account-id>.r2.cloudflarestorage.com"
	Endpoint string `json:"endpoint,omitempty"`

	// AccessKeyID is the access key of the static key pair the requests are signed
	// with. It is never encoded to JSON, nor quoted in a validation error.
	//
	// Required.
	AccessKeyID string `json:"-"`

	// SecretAccessKey is the secret key of the static key pair the requests are
	// signed with. It is never encoded to JSON, nor quoted in a validation error.
	//
	// Required.
	SecretAccessKey string `json:"-"`
}

// s3BucketName is the S3 naming rule, widened to the legacy one that buckets
// created before March 2018 may still follow — uppercase letters, underscores
// and up to 255 characters — so that an old bucket is not refused here while S3
// still serves it.
var s3BucketName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{1,253}[a-zA-Z0-9]$`)

// name returns "s3".
func (DriverS3) name() string {
	return "s3"
}

// validate ensures the bucket name is one S3 accepts, that the region and the
// key pair are set, and that Endpoint, when set, is a URL the SDK can send
// requests to.
func (d DriverS3) validate(bucket string) []errorstack.Entry {
	entries := validateName(bucket, s3BucketName,
		"Must be 3 to 255 letters, digits, '.', '-' or '_', starting and ending with a letter or digit")

	entries = append(entries, required("region", d.Region)...)
	entries = append(entries, validateEndpoint(d.Endpoint)...)
	entries = append(entries, required("access_key_id", d.AccessKeyID)...)
	entries = append(entries, required("secret_access_key", d.SecretAccessKey)...)

	return entries
}

// attributes returns the region and, when set, the endpoint.
func (d DriverS3) attributes() []attribute.KeyValue {
	return append([]attribute.KeyValue{
		integration.Key(identifier, "region").String(d.Region),
	}, endpointAttributes(d.Endpoint)...)
}

// open opens the bucket through an S3 client built from d alone (newS3Client),
// sending through transport when it is set. The client holds nothing the
// connection has to close.
func (d DriverS3) open(ctx context.Context, bucket string, transport http.RoundTripper) (*blob.Bucket, io.Closer, error) {
	b, err := s3blob.OpenBucket(ctx, newS3Client(d, transport), bucket, nil)
	if err != nil {
		return nil, nil, err
	}

	return b, nil, nil
}

// s3CodedError is an error S3 answered with, carrying its error code: what the
// SDK makes of an answer whose body it could read.
type s3CodedError interface {
	error
	ErrorCode() string
}

// s3StatusError is an error carrying the HTTP status S3 answered with: what the
// SDK makes of every answer that is not a success.
type s3StatusError interface {
	error
	HTTPStatusCode() int
}

// errorCode returns the code the Go CDK gives an S3 error: from the error code S3
// answered with, or, when the SDK read none, from the HTTP status. A code the Go
// CDK does not know is Unknown, such as SignatureDoesNotMatch, even though its
// status says more.
func (DriverS3) errorCode(err error) gcerrors.ErrorCode {
	if coded, ok := errors.AsType[s3CodedError](err); ok {
		switch coded.ErrorCode() {
		case "NoSuchBucket", "NoSuchKey", "NotFound", "ObjectNotInActiveTierError":
			return gcerrors.NotFound
		case "PreconditionFailed":
			return gcerrors.FailedPrecondition
		case "AccessDenied", "Forbidden":
			return gcerrors.PermissionDenied
		default:
			return gcerrors.Unknown
		}
	}

	if status, ok := errors.AsType[s3StatusError](err); ok {
		switch status.HTTPStatusCode() {
		case http.StatusNotFound, http.StatusMovedPermanently:
			return gcerrors.NotFound
		case http.StatusUnauthorized, http.StatusForbidden:
			return gcerrors.PermissionDenied
		}
	}

	return gcerrors.Unknown
}

// rangeNotSatisfiable reports whether err is S3 answering 416 Range Not
// Satisfiable, which it does for a range starting past the object's last byte.
// The status is read rather than the error code, InvalidRange, so that an
// S3-compatible service naming it otherwise is recognised as well.
func (DriverS3) rangeNotSatisfiable(err error) bool {
	status, ok := errors.AsType[s3StatusError](err)
	return ok && status.HTTPStatusCode() == http.StatusRequestedRangeNotSatisfiable
}

// rangeIgnored reports whether the GetObject behind r answered a range starting
// past the first byte with no Content-Range: the whole object, from its first
// byte.
func (DriverS3) rangeIgnored(r *blob.Reader, offset int64) bool {
	var out s3.GetObjectOutput
	return offset > 0 && r.As(&out) && out.ContentRange == nil
}

// etag returns the entity tag S3 lists the object with, which it quotes.
func (DriverS3) etag(obj *blob.ListObject) string {
	var object s3types.Object
	if !obj.As(&object) {
		return ""
	}

	return quoteETag(aws.ToString(object.ETag))
}

// s3Version is a version or a delete marker as ListObjectVersions lists it. Its
// modification time tells an object written again under the version "null", in a
// bucket that keeps no versions, apart from the one deleted.
type s3Version struct {
	key      string
	id       string
	modified int64
}

// s3Refusals are the error codes S3 and the services compatible with it answer a
// version of a batch delete with when they will not delete it, and would not on
// a second request (ErrDeleteRefused): AccessDenied, which S3 answers for a
// version under a legal hold or a retention period, or one the identity may not
// delete, and InvalidRequest, which MinIO answers for a version it locks. Any
// other code, such as InternalError, is a failure another request may get past.
var s3Refusals = map[string]bool{
	"AccessDenied":   true,
	"InvalidRequest": true,
}

// deletePrefix lists the versions and delete markers under prefix with
// ListObjectVersions, a page at a time, and deletes each page with one
// DeleteObjects request naming every one by its version id: "null" for an object
// written while the bucket kept no versions, which is what a bucket that never
// kept any lists. A version the request finds already gone was deleted by someone
// else, and is not counted. One it keeps fails the deletion, as refused when its
// code is one of s3Refusals.
//
// The identity the requests are signed with needs s3:ListBucketVersions and
// s3:DeleteObjectVersion, and an S3-compatible service must implement both
// requests: a service answering either with an error fails the deletion before
// anything is deleted.
func (DriverS3) deletePrefix(ctx context.Context, b *blob.Bucket, bucket, prefix string) (int, error) {
	var client *s3.Client
	if !b.As(&client) {
		return 0, errHandover
	}

	stored, err := storedPrefix(ctx, b, prefix, func(as func(any) bool) (string, bool) {
		var in *s3.ListObjectsV2Input
		if !as(&in) {
			return "", false
		}

		return aws.ToString(in.Prefix), true
	})
	if err != nil {
		return 0, err
	}

	list := func(ctx context.Context) ([]s3Version, error) {
		out, err := client.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{
			Bucket:  aws.String(bucket),
			Prefix:  aws.String(stored),
			MaxKeys: aws.Int32(deletePage),
		})
		if err != nil {
			return nil, err
		}

		found := make([]s3Version, 0, len(out.Versions)+len(out.DeleteMarkers))
		for _, v := range out.Versions {
			found = append(found, s3Version{key: aws.ToString(v.Key), id: aws.ToString(v.VersionId), modified: modifiedAt(v.LastModified)})
		}

		for _, m := range out.DeleteMarkers {
			found = append(found, s3Version{key: aws.ToString(m.Key), id: aws.ToString(m.VersionId), modified: modifiedAt(m.LastModified)})
		}

		return found, nil
	}

	del := func(ctx context.Context, found []s3Version) (int, error) {
		objects := make([]s3types.ObjectIdentifier, len(found))
		for i, v := range found {
			objects[i] = s3types.ObjectIdentifier{Key: aws.String(v.key)}
			if v.id != "" {
				objects[i].VersionId = aws.String(v.id)
			}
		}

		out, err := client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
			Bucket: aws.String(bucket),
			Delete: &s3types.Delete{Objects: objects, Quiet: aws.Bool(true)},
		})
		if err != nil {
			return 0, err
		}

		// Quiet, the answer lists the versions not deleted alone.
		deleted := len(found) - len(out.Errors)

		var kept *batchDeleteError
		for _, e := range out.Errors {
			code := aws.ToString(e.Code)
			if code == "NoSuchKey" || code == "NoSuchVersion" {
				continue
			}

			if kept == nil {
				kept = &batchDeleteError{asked: len(found)}
			}

			kept.keep(code, aws.ToString(e.Message), aws.ToString(e.Key), aws.ToString(e.VersionId), s3Refusals[code])
		}

		if kept != nil {
			return deleted, kept
		}

		return deleted, nil
	}

	return deleteRounds(ctx, list, del)
}

// newS3Client returns the S3 client d describes, built from d and from nothing
// else. The aws.Config is assembled here rather than loaded, so that it carries
// no configuration source: the SDK resolves an endpoint, a region or a credential
// from those sources alone, and with none it finds nothing in the environment or
// the shared files to resolve them from.
//
// A custom endpoint is addressed path-style — the bucket in the URL path rather
// than in the host name — because that is the one form every S3-compatible
// service accepts, and the only one MinIO accepts without extra configuration.
//
// Retries are the SDK's standard ones without its client-side retry quota, as
// Go Cloud configures the clients it loads itself: a burst of failed requests
// would otherwise exhaust the quota and fail every request after it without
// retrying, long after the service has recovered.
//
// A transport replaces the one the SDK builds for itself, so that every request
// it sends, a retry included, goes through it, and none follows a redirect
// (newHTTPClient). The SDK's own client follows a 307 or a 308 anywhere.
func newS3Client(d DriverS3, transport http.RoundTripper) *s3.Client {
	awsCfg := aws.Config{
		Region:      d.Region,
		Credentials: credentials.NewStaticCredentialsProvider(d.AccessKeyID, d.SecretAccessKey, ""),
		Retryer: func() aws.Retryer {
			return retry.NewStandard(func(o *retry.StandardOptions) {
				o.RateLimiter = ratelimit.None
			})
		},
	}

	if d.Endpoint != "" {
		awsCfg.BaseEndpoint = aws.String(d.Endpoint)
	}

	if transport != nil {
		awsCfg.HTTPClient = newHTTPClient(transport)
	}

	return s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		o.UsePathStyle = d.Endpoint != ""
	})
}
