package bucket

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"strings"

	"github.com/mountaya/helix.go/errorstack"

	"go.opentelemetry.io/otel/attribute"
	"gocloud.dev/blob"
	"gocloud.dev/gcerrors"
)

// Driver is the storage provider a Bucket is backed by, together with everything
// needed to reach it: one of DriverS3, DriverAzure, DriverGoogleCloud or
// DriverLocal. Each holds the fields of its own provider and no other, so a Config
// can neither name two providers nor configure one with another's fields.
//
// Its methods are unexported: a type outside this package implements it only by
// embedding one of the four. A pointer to one of them implements it as well.
type Driver interface {

	// name returns the driver's name, which every span carries as
	// "bucket.driver": "s3", "azure", "google" or "local".
	name() string

	// validate returns an entry for every field the provider cannot accept, and
	// for a bucket name that breaks the provider's naming rules. It runs after the
	// fields every driver shares have been checked, so it has nothing to say about
	// an empty bucket. An entry never quotes a value, a credential being one.
	validate(bucket string) []errorstack.Entry

	// attributes returns the attributes the driver adds to every span. A
	// credential is never one of them.
	attributes() []attribute.KeyValue

	// open opens bucket, outside any Subfolder, through a driver whose validate
	// returned no entry. Next to the bucket, it returns what the connection must
	// close once the bucket is closed, or nil when there is nothing.
	//
	// transport is Config.Transport: when it is not nil, a cloud driver sends every
	// request through it, and no other, under the client newHTTPClient builds. The
	// local driver sends none.
	//
	// ctx bounds the opening only: nothing open builds may keep it.
	open(ctx context.Context, bucket string, transport http.RoundTripper) (*blob.Bucket, io.Closer, error)

	// deletePrefix deletes every blob of b whose key starts with prefix, and every
	// earlier version of each the provider keeps, as Bucket.DeletePrefix
	// describes, and returns how many it deleted. b is the bucket open returned,
	// under Config.Subfolder when it is set; bucket is its name, and prefix is
	// not empty.
	deletePrefix(ctx context.Context, b *blob.Bucket, bucket, prefix string) (int, error)

	// errorCode returns the code of err, a failure of a call the driver made with
	// its provider's own client, past the Go CDK, which codes the failures of its
	// own calls alone: the code the Go CDK gives the same failure when it makes
	// the call, or Unknown when err carries nothing it reads. A connection that
	// redacts its identifiers records it (redact).
	errorCode(err error) gcerrors.ErrorCode

	// rangeNotSatisfiable reports whether err is the provider refusing a range
	// read because the range starts past the blob's last byte: an HTTP 416, which
	// the Go CDK reports with no code of its own.
	rangeNotSatisfiable(err error) bool

	// rangeIgnored reports whether r, opened for a range starting at offset, holds
	// the blob from its first byte instead: the provider, or a proxy in front of
	// it, answered the range read with the whole blob, and the bytes at the start
	// of r are not the range's.
	rangeIgnored(r *blob.Reader, offset int64) bool

	// etag returns the entity tag of a blob the way List found it, quoted as an
	// HTTP ETag header quotes one, or the empty string when the provider's listing
	// carries none.
	etag(obj *blob.ListObject) string
}

// newHTTPClient returns the HTTP client a cloud driver sends its requests with
// when Config.Transport is set: one sending through transport, and following no
// redirect (refuseRedirect).
func newHTTPClient(transport http.RoundTripper) *http.Client {
	return &http.Client{Transport: transport, CheckRedirect: refuseRedirect}
}

// refuseRedirect is the redirect policy of every HTTP client a cloud driver
// builds around Config.Transport: no redirect is followed. The 3xx response is
// handed to the provider's SDK, which fails the request with it, so that no
// request goes where the storage service points rather than where the driver
// sent it.
func refuseRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// isNil reports whether d holds no driver: nil itself, or a nil pointer to one,
// whose first method call would panic.
func isNil(d Driver) bool {
	if d == nil {
		return true
	}

	v := reflect.ValueOf(d)
	return v.Kind() == reflect.Pointer && v.IsNil()
}

// driverPath returns the path of a driver field in a validation entry.
func driverPath(field string) []any {
	return []any{"config", "driver", field}
}

// validateName returns an entry when name is set and does not match the
// provider's naming rule. An empty name is left to the check every driver shares.
func validateName(name string, rule *regexp.Regexp, message string) []errorstack.Entry {
	if name == "" || rule.MatchString(name) {
		return nil
	}

	return []errorstack.Entry{{
		Message: message,
		Path:    []any{"config", "bucket"},
	}}
}

// required returns an entry for a driver field the provider cannot work without,
// when it is empty. The entry never quotes a value, a credential being one.
func required(field, value string) []errorstack.Entry {
	if value != "" {
		return nil
	}

	return []errorstack.Entry{{
		Message: "Must be set",
		Path:    driverPath(field),
	}}
}

// parseEndpoint returns endpoint as a URL when it is an absolute http or https
// URL, and false otherwise. Credentials, a query and a fragment are refused rather
// than passed on: none of them means anything in the base URL of a storage
// service, and a query would ride along on every request sent to it.
func parseEndpoint(endpoint string) (*url.URL, bool) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, false
	}

	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, false
	}

	if u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, false
	}

	return u, true
}

// validateEndpoint returns an entry when endpoint is set and is not a URL a
// request can be sent to: an absolute http or https URL, with no credentials,
// query or fragment. A path is allowed.
func validateEndpoint(endpoint string) []errorstack.Entry {
	if endpoint == "" {
		return nil
	}

	if _, ok := parseEndpoint(endpoint); ok {
		return nil
	}

	return []errorstack.Entry{{
		Message: "Must be an http or https URL without credentials, query or fragment",
		Path:    driverPath("endpoint"),
	}}
}

// quoteETag returns etag quoted as an HTTP ETag header quotes it, strong or weak.
// Cloud Storage and Blob Storage list a blob's entity tag bare, where S3 lists it
// quoted and every provider sends it quoted in a header: quoting the bare ones is
// what lets a caller compare a tag List found to one a response carried.
func quoteETag(etag string) string {
	if etag == "" || strings.HasPrefix(etag, `"`) || strings.HasPrefix(etag, `W/"`) {
		return etag
	}

	return `"` + etag + `"`
}

// validateServiceDomain returns an entry when endpoint is set and is not the
// scheme and domain of a service alone: an absolute http or https URL, with no
// path, credentials, query or fragment.
func validateServiceDomain(endpoint string) []errorstack.Entry {
	if endpoint == "" {
		return nil
	}

	if u, ok := parseEndpoint(endpoint); ok && (u.Path == "" || u.Path == "/") {
		return nil
	}

	return []errorstack.Entry{{
		Message: "Must be an http or https URL of the service domain, without path, credentials, query or fragment",
		Path:    driverPath("endpoint"),
	}}
}
