package bucket

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/mountaya/helix.go/errorstack"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azblobblob "github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/bloberror"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"go.opentelemetry.io/otel/attribute"
	"gocloud.dev/blob"
	"gocloud.dev/blob/azureblob"
	"gocloud.dev/gcerrors"
)

// DriverAzure uses Azure Blob Storage. Config.Bucket is the container.
//
// The requests are signed with the storage account's shared key, AccountName and
// AccountKey, and go to Endpoint, or to the account's public Blob service when it
// is empty. The client is built from these fields alone. Nothing is read from the
// environment: no AZURE_STORAGE_* variable, connection string,
// DefaultAzureCredential, or managed or workload identity, so neither the
// credentials nor the service the requests go to can change behind the caller's
// back.
//
// Config example:
//
//	bucket.Config{
//	  Bucket: "my-container",
//	  Driver: bucket.DriverAzure{
//	    AccountName: "mystorageaccount",
//	    AccountKey:  os.Getenv("MY_ACCOUNT_KEY"),
//	  },
//	}
type DriverAzure struct {

	// AccountName is the name of the storage account the shared key belongs to. It
	// is never encoded to JSON, nor quoted in a validation error.
	//
	// Required.
	//
	// Example:
	//
	//   "mystorageaccount"
	AccountName string `json:"-"`

	// AccountKey is one of the storage account's access keys, base64-encoded as
	// Azure issues it. It is never encoded to JSON, nor quoted in a validation
	// error.
	//
	// Required.
	AccountKey string `json:"-"`

	// Endpoint is the URL of the account's Blob service, used as given, when it is
	// not the public one: a sovereign cloud, a custom domain, or the Azurite
	// emulator, whose URL carries the account in its path.
	//
	// Default:
	//
	//   "https://<AccountName>.blob.core.windows.net"
	//
	// Examples:
	//
	//   "https://mystorageaccount.blob.core.usgovcloudapi.net"
	//   "http://127.0.0.1:10000/devstoreaccount1"
	Endpoint string `json:"endpoint,omitempty"`
}

// azureContainerName is the Blob Storage naming rule for a container: lowercase
// letters and digits, with hyphens that are never leading, trailing or doubled.
// The 3 to 63 character length is checked apart, being awkward to express here.
var azureContainerName = regexp.MustCompile(`^[a-z0-9](?:-?[a-z0-9])*$`)

// azureReservedContainers are the containers Azure names itself, which the rule
// above would refuse: the root container, and the ones holding a static website
// and the storage analytics logs.
var azureReservedContainers = map[string]bool{
	"$root": true,
	"$web":  true,
	"$logs": true,
}

// azureAccountName is the Storage naming rule for an account: 3 to 24 lowercase
// letters and digits. It also keeps the account name a single host label of the
// default service URL.
var azureAccountName = regexp.MustCompile(`^[a-z0-9]{3,24}$`)

// name returns "azure".
func (DriverAzure) name() string {
	return "azure"
}

// validate ensures the container name is one Blob Storage accepts, that the
// account name and key are set and well-formed, and that Endpoint, when set, is a
// URL requests can be sent to.
func (d DriverAzure) validate(bucket string) []errorstack.Entry {
	var entries []errorstack.Entry

	valid := azureReservedContainers[bucket] ||
		(len(bucket) >= 3 && len(bucket) <= 63 && azureContainerName.MatchString(bucket))

	if bucket != "" && !valid {
		entries = append(entries, errorstack.Entry{
			Message: "Must be 3 to 63 lowercase letters, digits or single hyphens, starting and ending with a letter or digit",
			Path:    []any{"config", "bucket"},
		})
	}

	entries = append(entries, required("account_name", d.AccountName)...)
	if d.AccountName != "" && !azureAccountName.MatchString(d.AccountName) {
		entries = append(entries, errorstack.Entry{
			Message: "Must be 3 to 24 lowercase letters or digits",
			Path:    driverPath("account_name"),
		})
	}

	entries = append(entries, required("account_key", d.AccountKey)...)
	if d.AccountKey != "" {
		if _, err := base64.StdEncoding.DecodeString(d.AccountKey); err != nil {
			entries = append(entries, errorstack.Entry{
				Message: "Must be a base64-encoded key",
				Path:    driverPath("account_key"),
			})
		}
	}

	return append(entries, validateEndpoint(d.Endpoint)...)
}

// attributes returns the endpoint, when set.
func (d DriverAzure) attributes() []attribute.KeyValue {
	return endpointAttributes(d.Endpoint)
}

// open opens the container through a client built from d alone
// (newContainerClient), sending through transport when it is set. The client
// holds nothing the connection has to close.
func (d DriverAzure) open(ctx context.Context, bucket string, transport http.RoundTripper) (*blob.Bucket, io.Closer, error) {
	client, err := newContainerClient(d, bucket, transport)
	if err != nil {
		return nil, nil, err
	}

	b, err := azureblob.OpenBucket(ctx, client, nil)
	if err != nil {
		return nil, nil, err
	}

	return b, nil, nil
}

// errorCode returns the code the Go CDK gives a Blob Storage error: from the
// error code Blob Storage answered with, then from a 404 Not Found, then from a
// host that does not resolve, which the public service of an account that does
// not exist leaves.
func (DriverAzure) errorCode(err error) gcerrors.ErrorCode {
	if respErr, ok := errors.AsType[*azcore.ResponseError](err); ok {
		switch bloberror.Code(respErr.ErrorCode) {
		case bloberror.AuthenticationFailed:
			return gcerrors.PermissionDenied
		case bloberror.BlobAlreadyExists, bloberror.ConditionNotMet,
			bloberror.TargetConditionNotMet, bloberror.SourceConditionNotMet:
			return gcerrors.FailedPrecondition
		case bloberror.BlobNotFound:
			return gcerrors.NotFound
		}

		if respErr.StatusCode == http.StatusNotFound {
			return gcerrors.NotFound
		}
	}

	if strings.Contains(err.Error(), "no such host") {
		return gcerrors.NotFound
	}

	return gcerrors.Unknown
}

// azureRefused reports whether err is Blob Storage refusing to delete a blob, a
// version or a snapshot (ErrDeleteRefused): BlobImmutableDueToPolicy, which it
// answers for one under a retention policy or a legal hold, or a 403 Forbidden,
// for a credential that may not delete it. The listing before it was answered,
// so the credential reaches the container.
func azureRefused(err error) bool {
	respErr, ok := errors.AsType[*azcore.ResponseError](err)
	return ok && (respErr.StatusCode == http.StatusForbidden ||
		bloberror.Code(respErr.ErrorCode) == bloberror.BlobImmutableDueToPolicy)
}

// rangeNotSatisfiable reports whether err is Blob Storage refusing a range that
// starts past the blob's last byte, which it answers with the error code
// InvalidRange.
func (DriverAzure) rangeNotSatisfiable(err error) bool {
	return bloberror.HasCode(err, bloberror.InvalidRange)
}

// rangeIgnored reports whether the download behind r answered a range starting
// past the first byte with no Content-Range: the whole blob, from its first byte.
func (DriverAzure) rangeIgnored(r *blob.Reader, offset int64) bool {
	var resp azblobblob.DownloadStreamResponse
	return offset > 0 && r.As(&resp) && resp.ContentRange == nil
}

// etag returns the entity tag Blob Storage lists the blob with, which it lists
// bare.
func (DriverAzure) etag(obj *blob.ListObject) string {
	var item container.BlobItem
	if !obj.As(&item) || item.Properties == nil || item.Properties.ETag == nil {
		return ""
	}

	return quoteETag(string(*item.Properties.ETag))
}

// azureVersion is a blob, a version of one or a snapshot of one, as a listing
// that includes versions and snapshots lists it. current tells the current
// version of a blob apart from the same version once a delete has made it a
// previous one, and modified a blob written again apart from the one deleted, in
// a container that keeps no versions.
type azureVersion struct {
	name     string
	version  string
	snapshot string
	current  bool
	modified int64
}

// deletePrefix lists every blob under prefix with its versions and snapshots, a
// page at a time, and deletes each: a snapshot by its time, a previous version by
// its id, and a blob itself, its snapshots with it. In a container that keeps
// versions, deleting a blob makes its current version a previous one, which the
// next round lists and deletes by its id. A version or a snapshot found already
// gone was deleted by someone else, and is not counted. One Blob Storage refuses
// to delete fails the deletion as refused (azureRefused).
//
// The account key may do both, so it needs nothing more.
func (DriverAzure) deletePrefix(ctx context.Context, b *blob.Bucket, _, prefix string) (int, error) {
	var client *container.Client
	if !b.As(&client) {
		return 0, errHandover
	}

	stored, err := storedPrefix(ctx, b, prefix, func(as func(any) bool) (string, bool) {
		var opts *container.ListBlobsHierarchyOptions
		if !as(&opts) || opts.Prefix == nil {
			return "", false
		}

		return *opts.Prefix, true
	})
	if err != nil {
		return 0, err
	}

	list := func(ctx context.Context) ([]azureVersion, error) {
		pager := client.NewListBlobsFlatPager(&container.ListBlobsFlatOptions{
			Prefix:     &stored,
			MaxResults: new(int32(deletePage)),
			Include:    container.ListBlobsInclude{Versions: true, Snapshots: true},
		})

		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, err
		}

		var found []azureVersion
		if page.Segment == nil {
			return found, nil
		}

		for _, item := range page.Segment.BlobItems {
			v := azureVersion{
				name:     deref(item.Name),
				version:  deref(item.VersionID),
				snapshot: deref(item.Snapshot),
				current:  item.IsCurrentVersion != nil && *item.IsCurrentVersion,
			}

			if item.Properties != nil {
				v.modified = modifiedAt(item.Properties.LastModified)
			}

			found = append(found, v)
		}

		return found, nil
	}

	// The snapshots and the previous versions go before the blobs, so that each
	// is deleted, and counted, on its own rather than along with its blob.
	del := func(ctx context.Context, found []azureVersion) (int, error) {
		var deleted int
		for _, blobs := range []bool{false, true} {
			for _, v := range found {
				if v.isBlob() != blobs {
					continue
				}

				err := v.delete(ctx, client)
				switch {
				case bloberror.HasCode(err, bloberror.BlobNotFound):
					continue
				case azureRefused(err):
					return deleted, &refusedError{cause: err}
				case err != nil:
					return deleted, err
				}

				deleted++
			}
		}

		return deleted, nil
	}

	return deleteRounds(ctx, list, del)
}

// isBlob reports whether v is a blob itself, which a delete names by its name
// alone: a blob of a container that keeps no versions, or the current version of
// one that does. A current version is never deleted by its id: Blob Storage
// deletes the blob instead, which keeps the version as a previous one.
func (v azureVersion) isBlob() bool {
	return v.snapshot == "" && (v.version == "" || v.current)
}

// delete deletes v from the container client reaches: a snapshot by its time, a
// previous version by its id, and a blob by its name, with its snapshots.
func (v azureVersion) delete(ctx context.Context, client *container.Client) error {
	target := client.NewBlobClient(v.name)

	var (
		opts *azblobblob.DeleteOptions
		err  error
	)

	switch {
	case v.snapshot != "":
		target, err = target.WithSnapshot(v.snapshot)
	case !v.isBlob():
		target, err = target.WithVersionID(v.version)
	default:
		opts = &azblobblob.DeleteOptions{DeleteSnapshots: new(azblobblob.DeleteSnapshotsOptionTypeInclude)}
	}

	if err != nil {
		return err
	}

	_, err = target.Delete(ctx, opts)
	return err
}

// deref returns the string s points to, or the empty string when it is nil.
func deref(s *string) string {
	if s == nil {
		return ""
	}

	return *s
}

// newContainerClient returns the client of the container named name that d
// describes, built from d and from nothing else: the shared key of the account,
// and the container's URL under Endpoint, or under the account's public Blob
// service. Endpoint is used as given rather than guessed from its host name, so
// that Azurite is reached under any host, its account in the path.
//
// The container is joined to the service URL as a path segment, so that its name
// cannot carry a query of its own into the URL.
//
// A transport replaces the one the SDK builds for itself, so that every request
// its pipeline sends, a retry included, goes through it, and none follows a
// redirect (newHTTPClient).
func newContainerClient(d DriverAzure, name string, transport http.RoundTripper) (*container.Client, error) {
	cred, err := container.NewSharedKeyCredential(d.AccountName, d.AccountKey)
	if err != nil {
		return nil, err
	}

	service := d.Endpoint
	if service == "" {
		service = (&url.URL{Scheme: "https", Host: d.AccountName + ".blob.core.windows.net"}).String()
	}

	containerURL, err := url.JoinPath(service, name)
	if err != nil {
		return nil, err
	}

	var opts *container.ClientOptions
	if transport != nil {
		opts = &container.ClientOptions{}
		opts.Transport = newHTTPClient(transport)
	}

	return container.NewClientWithSharedKeyCredential(containerURL, cred, opts)
}
