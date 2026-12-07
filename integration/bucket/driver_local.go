package bucket

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"

	"github.com/mountaya/helix.go/errorstack"

	"go.opentelemetry.io/otel/attribute"
	"gocloud.dev/blob"
	"gocloud.dev/blob/fileblob"
	"gocloud.dev/gcerrors"
)

// DriverLocal uses a directory of the local filesystem. Config.Bucket is the
// directory, which must exist; a relative one is resolved against the working
// directory when Connect is called. It takes no field, and sends no request, so
// Config.Transport does not apply to it.
//
// Config example:
//
//	bucket.Config{
//	  Bucket: "/path/to/folder",
//	  Driver: bucket.DriverLocal{},
//	}
type DriverLocal struct{}

// name returns "local".
func (DriverLocal) name() string {
	return "local"
}

// validate accepts every directory: any path is a valid name, and whether it
// exists is for Connect to find out.
func (DriverLocal) validate(string) []errorstack.Entry {
	return nil
}

// attributes returns none: the directory is already the bucket.
func (DriverLocal) attributes() []attribute.KeyValue {
	return nil
}

// open opens the directory dir through fileblob, which resolves a relative one
// against the working directory. Nothing is formatted into a URL, so a directory
// name cannot reshape what is opened. The bucket holds nothing the connection has
// to close beside it. It sends no request, so there is nothing for a transport to
// carry.
func (DriverLocal) open(_ context.Context, dir string, _ http.RoundTripper) (*blob.Bucket, io.Closer, error) {
	b, err := fileblob.OpenBucket(dir, nil)
	if err != nil {
		return nil, nil, err
	}

	return b, nil, nil
}

// errorCode returns the code the Go CDK gives a filesystem error: NotFound for a
// file that does not exist. The local driver makes every call through the Go
// CDK, which codes it already.
func (DriverLocal) errorCode(err error) gcerrors.ErrorCode {
	if errors.Is(err, fs.ErrNotExist) {
		return gcerrors.NotFound
	}

	return gcerrors.Unknown
}

// rangeNotSatisfiable reports false: a file read past its end ends, and
// ReadRange tells it from the file's size instead.
func (DriverLocal) rangeNotSatisfiable(error) bool {
	return false
}

// rangeIgnored reports false: a file is read from the offset it is asked for.
func (DriverLocal) rangeIgnored(*blob.Reader, int64) bool {
	return false
}

// etag returns the empty string: the local driver lists no entity tag.
func (DriverLocal) etag(*blob.ListObject) string {
	return ""
}

// localFile is a file as a listing finds it. Its modification time tells a file
// written again apart from the one deleted.
type localFile struct {
	key      string
	modified int64
}

// deletePrefix deletes the files List finds under prefix, a page at a time: a
// directory keeps no earlier version of a file. A file found already gone was
// deleted by someone else, and is not counted.
func (DriverLocal) deletePrefix(ctx context.Context, b *blob.Bucket, _, prefix string) (int, error) {
	list := func(ctx context.Context) ([]localFile, error) {
		it := b.List(&blob.ListOptions{Prefix: prefix})

		var found []localFile
		for len(found) < deletePage {
			obj, err := it.Next(ctx)
			if errors.Is(err, io.EOF) {
				break
			}

			if err != nil {
				return nil, err
			}

			if !obj.IsDir {
				found = append(found, localFile{key: obj.Key, modified: obj.ModTime.UnixNano()})
			}
		}

		return found, nil
	}

	del := func(ctx context.Context, found []localFile) (int, error) {
		var deleted int
		for _, f := range found {
			err := b.Delete(ctx, f.key)
			if gcerrors.Code(err) == gcerrors.NotFound {
				continue
			}

			if err != nil {
				return deleted, err
			}

			deleted++
		}

		return deleted, nil
	}

	return deleteRounds(ctx, list, del)
}
