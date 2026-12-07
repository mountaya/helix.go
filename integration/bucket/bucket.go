package bucket

import (
	"context"
	"errors"
	"io"
	"iter"
	"sync"
	"time"

	"github.com/mountaya/helix.go/errorstack"
	"github.com/mountaya/helix.go/integration"
	"github.com/mountaya/helix.go/service"
	"github.com/mountaya/helix.go/telemetry/trace"

	"go.opentelemetry.io/otel/attribute"
	"gocloud.dev/blob"
)

// Bucket exposes an opinionated and standardized way to interact with buckets across
// different providers through drivers.
//
// Every method is traced and measured as one operation, named after the method. A
// missing blob is reported as an error wrapping ErrNotFound and is not recorded as
// an error on the operation: see IsNotFound.
//
// A Bucket is safe for concurrent use. The readers and writers it opens are not.
//
// Its methods grow with the package: implement it outside the package, as a test
// double does, by embedding a Bucket, so that a method added later does not break
// the build.
type Bucket interface {

	// Exists reports whether a blob exists at key. A missing blob is false with a
	// nil error. An error means the question could not be answered — an
	// unreachable bucket is not an absent blob — and is returned as such.
	Exists(ctx context.Context, key string) (bool, error)

	// Read returns the content of the blob at key, read whole into memory. Use
	// NewReader for a blob too large for that.
	//
	// Returns an error wrapping ErrNotFound when there is no blob at key.
	Read(ctx context.Context, key string) ([]byte, error)

	// NewReader opens the blob at key for reading as a stream.
	//
	// The caller must Close the reader. The operation lasts until then, so that its
	// span and its duration cover the whole transfer: a reader never closed is an
	// operation never recorded. ctx applies to every read for as long as the
	// reader is open.
	//
	// Returns an error wrapping ErrNotFound when there is no blob at key.
	NewReader(ctx context.Context, key string) (io.ReadCloser, error)

	// ReadRange returns length bytes of the blob at key, starting at offset:
	// exactly length bytes, or an error. It is meant for random access into a
	// large blob, a few kilobytes to a few megabytes at a time; use NewReader to
	// stream more.
	//
	// offset must not be negative and length must be positive, or a validation
	// error is returned without anything being read.
	//
	// Returns an error wrapping ErrNotFound when there is no blob at key,
	// ErrOutOfRange when the range starts at or ends past the blob's last byte,
	// and ErrShortRead when the blob holds the range but fewer bytes arrived.
	//
	// With Config.HedgeAfter set, a read that has not completed in time is sent a
	// second time, and the first to answer is returned. With
	// Config.MaxConcurrentRangeReads set, a read waits for a slot, for as long as
	// ctx allows.
	ReadRange(ctx context.Context, key string, offset, length int64) ([]byte, error)

	// List returns the blobs whose key starts with prefix, every one under it
	// rather than one level of a hierarchy, in the order the provider lists them.
	// An empty prefix lists the whole bucket, or the whole Subfolder.
	//
	// The blobs are fetched a page at a time, as the sequence is ranged over: a
	// range that stops early asks for no further page. A listing that fails
	// yields its error, with a zero BlobInfo, and ends:
	//
	//	for blob, err := range b.List(ctx, "logs/") {
	//	  if err != nil {
	//	    return err
	//	  }
	//
	//	  // Use blob.Key, blob.Size, ...
	//	}
	//
	// Each range over the sequence lists the bucket anew, as one operation that
	// lasts until the range ends. ctx applies to every page.
	List(ctx context.Context, prefix string) iter.Seq2[BlobInfo, error]

	// Write writes value as the blob at key, with the optional opts, replacing any
	// blob already there.
	Write(ctx context.Context, key string, value []byte, opts *OptionsWrite) error

	// NewWriter opens the blob at key for writing as a stream, with the optional
	// opts. The blob replaces any already at key only once Close returns nil:
	// until then readers still see the previous one, and an error from Close means
	// nothing was written.
	//
	// The caller must Close the writer, even to abandon the write — cancel ctx
	// first, so that the write is abandoned rather than committed. The operation
	// lasts until Close, as for NewReader. ctx applies to every write for as long
	// as the writer is open.
	NewWriter(ctx context.Context, key string, opts *OptionsWrite) (io.WriteCloser, error)

	// Delete deletes the blob at key.
	//
	// Returns an error wrapping ErrNotFound when there is no blob at key.
	Delete(ctx context.Context, key string) error

	// DeletePrefix deletes every blob whose key starts with prefix, the blobs
	// List finds under it, and every earlier version of each that the provider
	// keeps: the versions and delete markers of an S3 bucket that keeps versions,
	// the noncurrent generations of Cloud Storage, the versions and snapshots of
	// Blob Storage. It returns how many it deleted, each version, delete marker
	// and snapshot counting once.
	//
	// It lists a page at a time and deletes what the page holds, until a listing
	// finds nothing left under prefix: that last listing is the check that
	// nothing is. A blob written under prefix while it runs is deleted too, so a
	// writer that never stops keeps it running for as long as ctx allows.
	//
	// prefix must not be empty, or a validation error is returned without
	// anything being listed: an empty prefix would name the whole bucket, or the
	// whole Subfolder.
	//
	// A version the provider refuses to delete, such as one under a legal hold or
	// a retention period, fails it with an error wrapping ErrDeleteRefused, which
	// a retry would meet again. Any other error is a failure on the way, a listing
	// or a delete that did not go through, which a retry may get past. Once ctx
	// ends, it stops before its next round, with ctx's error. In each case, what
	// was deleted before stays deleted, and is counted. A copy the provider keeps
	// hidden after a delete, under the soft delete of Cloud Storage or Blob
	// Storage, is beyond its reach.
	//
	// On an S3-compatible service, it needs the service to implement
	// ListObjectVersions and DeleteObjects, as Amazon S3 does: it lists and
	// deletes versions with them, and never falls back to deleting what List
	// finds, which would leave the earlier versions behind. A service that
	// answers either with an error fails it, before anything is deleted.
	DeletePrefix(ctx context.Context, prefix string) (int, error)
}

// Owned is a Bucket its caller owns: the one Open returns. No Service holds it,
// so its caller closes it once done with it.
type Owned interface {
	Bucket

	// Close closes the bucket, then what the driver opened beside it. Only the
	// first call does anything; a later one returns nil. Every operation after
	// it fails.
	Close() error
}

// openBucket opens the bucket a valid Config names through its driver, along with
// what the connection must close after it. It is a variable so that a test can
// observe the bucket a failed Connect opened, which nothing else hands back.
var openBucket = func(ctx context.Context, cfg *Config) (*blob.Bucket, io.Closer, error) {
	return cfg.Driver.open(ctx, cfg.Bucket, cfg.Transport)
}

// connection is the Bucket handed to the caller. Its lifecycle is reachable only
// through dependency, which is what the Service holds, or through owned, which is
// what Open hands its caller.
type connection struct {

	// inst names this connection to the telemetry pipeline. Every span below is
	// opened through it, which is what keeps the naming the same here as in the
	// eight other integrations.
	inst *integration.Instrument

	// client is the connection made with the Bucket client.
	client *blob.Bucket

	// driver is Config.Driver, which knows how its provider refuses a range,
	// lists an entity tag and deletes every version under a prefix.
	driver Driver

	// bucket is Config.Bucket, which a driver names when it reaches past the Go
	// CDK to its provider's own client.
	bucket string

	// owned is what the driver opened beside the bucket and the connection closes
	// after it — the Cloud Storage client — or nil when there is nothing.
	owned io.Closer

	// optional is Config.Optional: Connect did not list the bucket, and the
	// connection is reported healthy without listing it.
	optional bool

	// redacted is Config.RedactIdentifiers: no key, prefix or driver error text
	// reaches a span.
	redacted bool

	// hedgeAfter is Config.HedgeAfter: zero hedges nothing.
	hedgeAfter time.Duration

	// slots caps the range reads in flight (Config.MaxConcurrentRangeReads), and is
	// nil when nothing is capped.
	slots slots

	// closeOnce makes close idempotent. The driver reports a second Close as an
	// error, and a bucket closed by a failed Connect must not then fail the
	// Service's own shutdown.
	closeOnce sync.Once
}

// Connect opens the bucket cfg describes, checks that it can be reached, and
// attaches it to svc, which owns its lifecycle from then on.
//
// Returns a validation error, before anything is opened, if cfg is not valid. A
// bucket the driver cannot open, or cannot list within ctx — a missing bucket,
// credentials that are refused, an endpoint that does not answer — is an error
// coded SERVICE_UNAVAILABLE, whose "reason" extension carries the driver's
// message: the service fails at start-up rather than at its first request.
//
// An optional bucket (Config.Optional) is not listed: Connect sends no request,
// and fails only when the driver cannot open the bucket at all.
//
// A bucket the Service does not hold for its whole life, such as one opened for
// a single piece of work, is opened with Open instead.
func Connect(ctx context.Context, svc *service.Service, cfg Config) (Bucket, error) {
	conn, err := newConnection(ctx, svc, &cfg)
	if err != nil {
		return nil, err
	}

	// Hand the connection to the Service, which owns its lifecycle from here. A
	// Service that refuses it owns nothing, so the bucket is closed here.
	if err := service.Attach(svc, cfg.name(), dependency{conn: conn}); err != nil {
		_ = conn.close()
		return nil, err
	}

	return conn, nil
}

// Open opens the bucket cfg describes and checks that it can be reached, as
// Connect does, but attaches it to no Service: its caller owns it, and closes it.
// The Service neither closes it when it stops nor lists it for its readiness, so
// a bucket that cannot be reached never makes a replica unready.
//
// It suits a bucket opened for one piece of work and closed after it, of which a
// Service may hold many at once, such as one per storage it reaches on someone
// else's behalf. Unlike Connect, it may be called once the Service has started,
// and any number of buckets may share a Name. svc supplies the telemetry, which
// is the same as a connected bucket's.
//
// It returns the errors Connect returns, and an optional bucket
// (Config.Optional) is not listed either. A bucket Open opened and then failed to
// reach is closed before it returns.
func Open(ctx context.Context, svc *service.Service, cfg Config) (Owned, error) {
	conn, err := newConnection(ctx, svc, &cfg)
	if err != nil {
		return nil, err
	}

	return owned{connection: conn}, nil
}

// newConnection validates cfg, opens the bucket it describes and, unless it is
// optional, checks that the bucket can be listed: what Connect and Open share,
// all of it but who holds the connection afterwards.
func newConnection(ctx context.Context, svc *service.Service, cfg *Config) (*connection, error) {

	// No need to continue if Config is not valid.
	if err := cfg.sanitize(); err != nil {
		return nil, err
	}

	inst, err := integration.NewInstrument(integration.InstrumentConfig{
		Identifier:     identifier,
		Humanized:      humanized,
		Name:           cfg.name(),
		Attributes:     instrumentAttributes(cfg),
		TracerProvider: service.TracerProvider(svc),
		MeterProvider:  service.MeterProvider(svc),
		Propagator:     service.Propagator(svc),
	})
	if err != nil {
		return nil, err
	}

	client, owned, err := open(ctx, cfg)
	if err != nil {
		return nil, errorstack.Wrap(err, "Failed to open bucket",
			errorstack.WithCode(errorstack.CodeServiceUnavailable),
			errorstack.WithExtension("reason", integration.NormalizeErrorMessage(err)),
		)
	}

	conn := &connection{
		inst:       inst,
		client:     client,
		driver:     cfg.Driver,
		bucket:     cfg.Bucket,
		owned:      owned,
		optional:   cfg.Optional,
		redacted:   cfg.RedactIdentifiers,
		hedgeAfter: cfg.HedgeAfter,
		slots:      newSlots(cfg.MaxConcurrentRangeReads),
	}

	// Opening a bucket makes no request for most drivers, so this is the first
	// moment a wrong name or a refused credential can show. An optional bucket is
	// left to show it on use.
	if !cfg.Optional {
		if err := accessible(ctx, client); err != nil {
			_ = conn.close()

			return nil, errorstack.Wrap(err, "Failed to reach bucket",
				errorstack.WithCode(errorstack.CodeServiceUnavailable),
				errorstack.WithExtension("reason", integration.NormalizeErrorMessage(err)),
			)
		}
	}

	return conn, nil
}

// open opens the bucket through the driver cfg names, inside Subfolder when it
// is set, along with what the connection must close after it.
func open(ctx context.Context, cfg *Config) (*blob.Bucket, io.Closer, error) {
	client, owned, err := openBucket(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}

	if cfg.Subfolder != "" {
		client = blob.PrefixedBucket(client, cfg.Subfolder)
	}

	return client, owned, nil
}

// accessible returns nil when the bucket can be listed, and why not otherwise.
func accessible(ctx context.Context, client *blob.Bucket) error {
	up, err := client.IsAccessible(ctx)
	switch {
	case err != nil:
		return err
	case !up:
		return errNotAccessible
	default:
		return nil
	}
}

// close closes the bucket, then what the driver opened beside it. Only the first
// call reaches the driver; a later one returns nil.
func (conn *connection) close() error {
	var err error
	conn.closeOnce.Do(func() {
		err = conn.client.Close()
		if conn.owned != nil {
			err = errors.Join(err, conn.owned.Close())
		}
	})

	return err
}

// keyAttrs returns the attributes recording key on an operation's span, and none
// when the connection redacts its identifiers. They are handed to
// StartOperation, so that a sampler deciding on attributes sees them.
func (conn *connection) keyAttrs(key string) []attribute.KeyValue {
	if conn.redacted {
		return nil
	}

	return []attribute.KeyValue{attrKeyKey.String(key)}
}

// recordError records err on op under msg, as op.RecordError does: as it is, or,
// when the connection redacts its identifiers, as redact makes it. A nil err
// records nothing.
func (conn *connection) recordError(op *integration.Operation, msg string, err error) {
	if err == nil {
		return
	}

	if conn.redacted {
		err = redact(err, conn.driver)
	}

	op.RecordError(msg, err)
}

// Exists reports whether a blob exists at key.
//
// The error is returned rather than discarded: an unreachable bucket and an
// absent object are not the same answer, and a caller told only "false" cannot
// tell them apart — nor could a trace, since the failure was not recorded either.
//
// It automatically handles tracing and error recording.
func (conn *connection) Exists(ctx context.Context, key string) (bool, error) {
	ctx, op := conn.inst.StartOperation(ctx, trace.SpanKindClient, "Exists", conn.keyAttrs(key)...)
	defer op.End(ctx)

	exists, err := conn.client.Exists(ctx, key)
	conn.recordError(op, "failed to check blob existence", err)

	return exists, err
}

// Read reads the blob at key and returns its byte representation.
//
// It automatically handles tracing and error recording.
func (conn *connection) Read(ctx context.Context, key string) ([]byte, error) {
	ctx, op := conn.inst.StartOperation(ctx, trace.SpanKindClient, "Read", conn.keyAttrs(key)...)
	defer op.End(ctx)

	value, err := conn.client.ReadAll(ctx, key)
	if missing := asNotFound(err); missing != nil {
		return nil, missing
	}

	conn.recordError(op, "failed to read blob", err)

	return value, err
}

// NewReader opens the blob at key for reading as a stream.
//
// It automatically handles tracing and error recording, until the reader is
// closed.
func (conn *connection) NewReader(ctx context.Context, key string) (io.ReadCloser, error) {
	ctx, op := conn.inst.StartOperation(ctx, trace.SpanKindClient, "NewReader", conn.keyAttrs(key)...)

	r, err := conn.client.NewReader(ctx, key, nil)
	if missing := asNotFound(err); missing != nil {
		op.End(ctx)
		return nil, missing
	}

	if err != nil {
		conn.recordError(op, "failed to read blob", err)
		op.End(ctx)

		return nil, err
	}

	return &reader{r: r, ctx: ctx, op: op, conn: conn}, nil
}

// Write writes bytes representation of blob at key, with some optional options.
//
// It automatically handles tracing and error recording.
func (conn *connection) Write(ctx context.Context, key string, value []byte, opts *OptionsWrite) error {
	ctx, op := conn.inst.StartOperation(ctx, trace.SpanKindClient, "Write", conn.keyAttrs(key)...)
	defer op.End(ctx)

	err := conn.client.WriteAll(ctx, key, value, opts.writerOptions())
	conn.recordError(op, "failed to write blob", err)

	return err
}

// NewWriter opens the blob at key for writing as a stream.
//
// It automatically handles tracing and error recording, until the writer is
// closed.
func (conn *connection) NewWriter(ctx context.Context, key string, opts *OptionsWrite) (io.WriteCloser, error) {
	ctx, op := conn.inst.StartOperation(ctx, trace.SpanKindClient, "NewWriter", conn.keyAttrs(key)...)

	w, err := conn.client.NewWriter(ctx, key, opts.writerOptions())
	if err != nil {
		conn.recordError(op, "failed to write blob", err)
		op.End(ctx)

		return nil, err
	}

	return &writer{w: w, ctx: ctx, op: op, conn: conn}, nil
}

// Delete deletes existing blob at key.
//
// It automatically handles tracing and error recording.
func (conn *connection) Delete(ctx context.Context, key string) error {
	ctx, op := conn.inst.StartOperation(ctx, trace.SpanKindClient, "Delete", conn.keyAttrs(key)...)
	defer op.End(ctx)

	err := conn.client.Delete(ctx, key)
	if missing := asNotFound(err); missing != nil {
		return missing
	}

	conn.recordError(op, "failed to delete blob", err)

	return err
}
