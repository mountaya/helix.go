package bucket

import (
	"context"
	"errors"
	"io"
	"iter"
	"time"

	"github.com/mountaya/helix.go/telemetry/trace"

	"go.opentelemetry.io/otel/attribute"
	"gocloud.dev/blob"
)

// BlobInfo describes a blob as List finds it, without its content.
type BlobInfo struct {

	// Key is the blob's key, below Config.Subfolder like every key a Bucket takes.
	Key string `json:"key"`

	// Size is the size of the blob's content, in bytes.
	Size int64 `json:"size"`

	// ModTime is when the blob was last modified.
	ModTime time.Time `json:"mod_time"`

	// MD5 is the MD5 hash of the blob's content, when the provider lists one, and
	// nil otherwise: S3 lists none for a blob uploaded in parts, Cloud Storage none
	// for a composite object, Blob Storage none for a blob written without one, and
	// the local driver none for a file it did not write itself.
	MD5 []byte `json:"md5,omitempty"`

	// ETag is the entity tag of the blob's current version, quoted as an HTTP ETag
	// header quotes it, when the provider lists one: S3, Cloud Storage and Blob
	// Storage do, the local driver does not. Compare it to the ETag of a response
	// to tell whether the blob changed in between.
	ETag string `json:"etag,omitempty"`
}

// List returns the blobs whose key starts with prefix, a page at a time.
//
// It automatically handles tracing and error recording, for as long as the
// sequence is ranged over.
func (conn *connection) List(ctx context.Context, prefix string) iter.Seq2[BlobInfo, error] {
	return func(yield func(BlobInfo, error) bool) {
		ctx, op := conn.inst.StartOperation(ctx, trace.SpanKindClient, "List", conn.prefixAttrs(prefix)...)
		defer op.End(ctx)

		// No delimiter: every blob under prefix is listed, rather than a level of
		// a hierarchy with its "directories".
		it := conn.client.List(&blob.ListOptions{Prefix: prefix})
		for {
			obj, err := it.Next(ctx)
			if errors.Is(err, io.EOF) {
				return
			}

			if err != nil {
				conn.recordError(op, "failed to list blobs", err)
				yield(BlobInfo{}, err)

				return
			}

			// A listing without a delimiter holds no directory; a driver that
			// returned one anyway would be describing no blob.
			if obj.IsDir {
				continue
			}

			if !yield(conn.blobInfo(obj), nil) {
				return
			}
		}
	}
}

// prefixAttrs returns the attributes recording a listing's prefix on its span,
// and none when the connection redacts its identifiers: a prefix is a key's
// beginning.
func (conn *connection) prefixAttrs(prefix string) []attribute.KeyValue {
	if conn.redacted {
		return nil
	}

	return []attribute.KeyValue{attrKeyPrefix.String(prefix)}
}

// blobInfo returns the BlobInfo of a blob the driver listed.
func (conn *connection) blobInfo(obj *blob.ListObject) BlobInfo {
	return BlobInfo{
		Key:     obj.Key,
		Size:    obj.Size,
		ModTime: obj.ModTime,
		MD5:     obj.MD5,
		ETag:    conn.driver.etag(obj),
	}
}
