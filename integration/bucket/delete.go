package bucket

import (
	"context"
	"errors"
	"io"
	"slices"
	"time"

	"github.com/mountaya/helix.go/errorstack"
	"github.com/mountaya/helix.go/telemetry/trace"

	"gocloud.dev/blob"
)

// deletePage is the most versions one round of DeletePrefix lists and deletes:
// the most S3 lists in a page, and deletes in a request.
const deletePage = 1000

// errStillListed is what DeletePrefix fails with when a listing finds nothing but
// versions the round before it deleted: the storage service answered that it
// deleted them, and lists them still. Another round would only list them again,
// so it stops rather than send the same requests until its context ends. A
// service whose listings lag behind its deletes may answer so once, and not on
// the next call.
var errStillListed = errors.New("storage service still lists the blob versions it deleted")

// errHandover is what DeletePrefix fails with when the Go CDK does not hand over
// what a driver reaches past it for: the provider's client, or the listing
// request it is about to send. It hands both over for every driver of this
// package.
var errHandover = errors.New("storage service client or listing request not handed over")

// errPrefixRead ends the listing storedPrefix starts, once its hook has read the
// prefix, before the listing sends anything.
var errPrefixRead = errors.New("listing prefix read")

// DeletePrefix deletes every blob under prefix, and every earlier version of each
// the provider keeps, a page at a time.
//
// It automatically handles tracing and error recording. The span records how
// many versions were deleted, failure or not, none for a prefix refused.
func (conn *connection) DeletePrefix(ctx context.Context, prefix string) (int, error) {
	ctx, op := conn.inst.StartOperation(ctx, trace.SpanKindClient, "DeletePrefix", conn.prefixAttrs(prefix)...)
	defer op.End(ctx)

	// The error is this package's own, and names nothing a redacted connection
	// keeps out of its telemetry.
	if prefix == "" {
		err := errorstack.NewValidation(errorstack.Entry{
			Message: "Must be set",
			Path:    []any{"prefix"},
		})

		op.SetAttributes(attrKeyDeleted.Int(0))
		op.RecordError("invalid blob prefix", err)

		return 0, err
	}

	deleted, err := conn.driver.deletePrefix(ctx, conn.client, conn.bucket, prefix)
	op.SetAttributes(attrKeyDeleted.Int(deleted))
	conn.recordError(op, "failed to delete blobs", err)

	return deleted, err
}

// storedPrefix returns prefix as the driver of b sends it to the storage service
// in a listing: under Config.Subfolder, and escaped as the Go CDK escapes every
// key it writes, such as a "../" whose slash it hides. A listing of versions made
// with the provider's own client under it finds the blobs List finds under
// prefix, and no other.
//
// read pulls the prefix out of the request the driver is about to send, which
// the listing's BeforeList hook hands over, and reports whether it could. The
// hook then ends the listing, so that no request is sent.
func storedPrefix(ctx context.Context, b *blob.Bucket, prefix string, read func(as func(any) bool) (string, bool)) (string, error) {
	var (
		stored string
		ok     bool
	)

	it := b.List(&blob.ListOptions{
		Prefix: prefix,
		BeforeList: func(as func(any) bool) error {
			stored, ok = read(as)
			return errPrefixRead
		},
	})

	// The listing fails with the hook's error once it ran, and with its own when
	// it never did: a closed bucket, say. A prefix read empty would list the whole
	// bucket, so it fails as a prefix not read does.
	_, err := it.Next(ctx)
	switch {
	case !errors.Is(err, errPrefixRead):
		if err == nil || errors.Is(err, io.EOF) {
			err = errHandover
		}

		return "", err
	case !ok || stored == "":
		return "", errHandover
	}

	return stored, nil
}

// deleteRounds deletes what list finds, a round at a time, until a round's
// listing finds nothing, and returns how many versions del deleted. list returns
// the first versions left, deletePage at most, from the start of the listing
// rather than from where the round before ended: a version deleted is no longer
// listed, so each round reaches further, and the listing that ends the rounds is
// the check that nothing is left.
//
// V identifies a version as listed, its key and its id, and whatever tells a
// blob written again under the same id apart from the one deleted. A round
// listing nothing but versions the round before deleted ends the rounds with
// errStillListed.
//
// The rounds stop once ctx ends, with its error, before the next one lists
// anything: a driver whose provider does not look at ctx, as the local one does
// not, would otherwise go on until nothing is left.
func deleteRounds[V comparable](
	ctx context.Context, list func(context.Context) ([]V, error), del func(context.Context, []V) (int, error),
) (int, error) {
	var (
		deleted int
		last    map[V]bool
	)

	for {
		if err := ctx.Err(); err != nil {
			return deleted, err
		}

		found, err := list(ctx)
		if err != nil {
			return deleted, err
		}

		if len(found) == 0 {
			return deleted, nil
		}

		if !slices.ContainsFunc(found, func(v V) bool { return !last[v] }) {
			return deleted, errStillListed
		}

		n, err := del(ctx, found)
		deleted += n
		if err != nil {
			return deleted, err
		}

		last = make(map[V]bool, len(found))
		for _, v := range found {
			last[v] = true
		}
	}
}

// modifiedAt returns t as nanoseconds since the Unix epoch, for a version's
// identity in deleteRounds, or 0 when a listing gave no time.
func modifiedAt(t *time.Time) int64 {
	if t == nil {
		return 0
	}

	return t.UnixNano()
}
