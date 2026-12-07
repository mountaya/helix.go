package bucket

import (
	"errors"
	"strconv"
	"strings"

	"gocloud.dev/gcerrors"
)

// ErrNotFound is the error a Bucket reports when there is no blob at the key it
// was asked to read or delete. The error returned is not ErrNotFound itself but
// wraps it, alongside the driver's own error, so test for it with errors.Is or
// IsNotFound:
//
//	value, err := b.Read(ctx, key)
//	if bucket.IsNotFound(err) {
//	  // There is no blob at key.
//	}
//
// A missing blob is an answer rather than a failure, so it is not recorded as an
// error on the operation's span.
var ErrNotFound = errors.New("blob not found")

// IsNotFound reports whether err means there is no blob at the key. It is a
// shorthand for errors.Is(err, ErrNotFound).
func IsNotFound(err error) bool {
	return errors.Is(err, ErrNotFound)
}

// notFoundError is a driver's not-found error marked as ErrNotFound. It keeps the
// driver's error in the chain and its message as its own, so that neither
// gcerrors.Code nor anything matching on the message stops working.
type notFoundError struct {
	cause error
}

// Error returns the driver's message.
func (e *notFoundError) Error() string {
	return e.cause.Error()
}

// Unwrap returns both ErrNotFound and the driver's error, so that errors.Is and
// errors.As reach either.
func (e *notFoundError) Unwrap() []error {
	return []error{ErrNotFound, e.cause}
}

// asNotFound returns err marked as ErrNotFound when it is the driver reporting a
// missing blob, and nil otherwise.
func asNotFound(err error) error {
	if err == nil || gcerrors.Code(err) != gcerrors.NotFound {
		return nil
	}

	return &notFoundError{cause: err}
}

// ErrOutOfRange is the error ReadRange reports when the range it was asked for
// does not lie within the blob: it starts at or ends past the blob's last byte.
// The error returned wraps it, and says how long the blob is when the provider
// said so, so test for it with errors.Is:
//
//	data, err := b.ReadRange(ctx, key, offset, length)
//	if errors.Is(err, bucket.ErrOutOfRange) {
//	  // The blob is shorter than offset+length.
//	}
//
// Unlike a missing blob, it is recorded as an error on the operation's span: a
// read past the end comes from a caller whose idea of the blob is wrong.
var ErrOutOfRange = errors.New("blob range is past the end of the blob")

// errRangeIgnored is what ReadRange fails with when the provider, or a proxy in
// front of it, answered a range read with the whole blob: the bytes it would
// return from there are not the range's, and are never returned as though they
// were.
var errRangeIgnored = errors.New("storage service answered a range read with the whole blob")

// ErrShortRead is the error ReadRange reports when the blob holds the whole range
// but fewer bytes arrived than were asked for: the transfer was cut short, or the
// provider answered with less than the range. The error returned wraps it,
// alongside the driver's own error when there is one, such as
// io.ErrUnexpectedEOF, so test for it with errors.Is.
var ErrShortRead = errors.New("blob range read short")

// rangeError is ErrOutOfRange or ErrShortRead for one range: what was asked for,
// and what came of it. Its text holds numbers alone, never the key, so that a
// connection that redacts its identifiers can record it as it is.
type rangeError struct {

	// short is true for ErrShortRead, and false for ErrOutOfRange.
	short bool

	// offset and length are the range ReadRange was asked for.
	offset int64
	length int64

	// size is how long the blob is, when the provider said so, and -1 when it
	// refused the range without saying.
	size int64

	// read is how many bytes arrived, for a short read.
	read int

	// cause is the driver's error behind it, when there is one: the refusal of a
	// range past the end, or the io.ErrUnexpectedEOF of a transfer cut short.
	cause error
}

// Error says which range it was, and what was wrong with it.
func (e *rangeError) Error() string {
	var b strings.Builder
	b.WriteString("blob range of ")
	b.WriteString(strconv.FormatInt(e.length, 10))
	b.WriteString(" bytes at offset ")
	b.WriteString(strconv.FormatInt(e.offset, 10))

	if e.short {
		b.WriteString(" read short: ")
		b.WriteString(strconv.Itoa(e.read))
		b.WriteString(" bytes arrived")

		return b.String()
	}

	b.WriteString(" is past the end of the blob")
	if e.size >= 0 {
		b.WriteString(", ")
		b.WriteString(strconv.FormatInt(e.size, 10))
		b.WriteString(" bytes long")
	}

	return b.String()
}

// Unwrap returns ErrShortRead or ErrOutOfRange and, when there is one, the
// driver's error, so that errors.Is and errors.As reach either.
func (e *rangeError) Unwrap() []error {
	kind := ErrOutOfRange
	if e.short {
		kind = ErrShortRead
	}

	if e.cause == nil {
		return []error{kind}
	}

	return []error{kind, e.cause}
}

// ErrDeleteRefused is the error DeletePrefix reports when the storage service
// refuses to delete a version under the prefix, and would refuse it again: a
// version under a legal hold or a retention period, or one the credentials may
// not delete. Unlike a failure on the way, which a later call may get past, a
// retry deletes nothing more until whatever protects the version is lifted. The
// error returned wraps it, alongside the provider's own error when there is one,
// so test for it with errors.Is:
//
//	deleted, err := b.DeletePrefix(ctx, prefix)
//	switch {
//	case errors.Is(err, bucket.ErrDeleteRefused):
//	  // A version under prefix is protected: a retry would be refused too.
//	case err != nil:
//	  // The deletion failed on the way: a retry may get further.
//	}
//
// Each cloud driver reads it from its provider's answer: S3 answering a version
// of a batch delete with AccessDenied, or with InvalidRequest, as MinIO does for
// a version it locks; Cloud Storage answering 403 Forbidden; Blob Storage
// answering 403 Forbidden, or BlobImmutableDueToPolicy. The local driver never
// reports it.
var ErrDeleteRefused = errors.New("storage service refused to delete a blob version")

// refusedError is a provider's error refusing to delete a version, marked as
// ErrDeleteRefused: what Cloud Storage and Blob Storage, asked a request per
// version, answer the request with when they refuse it. It keeps the provider's
// error in the chain and its message as its own, as notFoundError does.
type refusedError struct {
	cause error
}

// Error returns the provider's message.
func (e *refusedError) Error() string {
	return e.cause.Error()
}

// Unwrap returns both ErrDeleteRefused and the provider's error, so that
// errors.Is and errors.As reach either.
func (e *refusedError) Unwrap() []error {
	return []error{ErrDeleteRefused, e.cause}
}

// batchDeleteError is S3 answering a batch delete of DeletePrefix with an error
// for some of the versions the request named, one per version it kept. It counts
// the versions it refused (ErrDeleteRefused) apart from those it failed on, and
// keeps one in the provider's words, key and version included: the first it
// refused when there is one, and the first it failed on otherwise.
type batchDeleteError struct {

	// refused and failed are how many versions the service kept, refusing them or
	// failing on them, of the asked the request named.
	refused int
	failed  int
	asked   int

	// code and message are the provider's words for the version kept, and key
	// and version which version it was.
	code    string
	message string
	key     string
	version string
}

// keep counts one version the service kept, as refused when refused is set, and
// keeps the provider's words for it when they are the first of a refusal, or the
// first at all.
func (e *batchDeleteError) keep(code, message, key, version string, refused bool) {
	first := e.refused+e.failed == 0 || (refused && e.refused == 0)
	if refused {
		e.refused++
	} else {
		e.failed++
	}

	if first {
		e.code, e.message, e.key, e.version = code, message, key, version
	}
}

// Error says how many versions were kept, then why one was, and which it was.
func (e *batchDeleteError) Error() string {
	return e.summary() + ": " + e.code + ": " + e.message +
		" (key " + strconv.Quote(e.key) + ", version " + strconv.Quote(e.version) + ")"
}

// summary returns the counts alone, which name nothing a connection that redacts
// its identifiers keeps out of its telemetry: the code and the message are the
// service's words, which a service that is not the caller's may fill with
// anything.
func (e *batchDeleteError) summary() string {
	var b strings.Builder
	b.WriteString("storage service ")

	if e.refused > 0 {
		b.WriteString("refused to delete ")
		b.WriteString(strconv.Itoa(e.refused))

		if e.failed > 0 {
			b.WriteString(" and failed to delete ")
			b.WriteString(strconv.Itoa(e.failed))
		}
	} else {
		b.WriteString("failed to delete ")
		b.WriteString(strconv.Itoa(e.failed))
	}

	b.WriteString(" of ")
	b.WriteString(strconv.Itoa(e.asked))
	b.WriteString(" blob versions")

	return b.String()
}

// Unwrap returns ErrDeleteRefused when the service refused a version, and nil
// when it only failed on some, which another request may delete.
func (e *batchDeleteError) Unwrap() error {
	if e.refused > 0 {
		return ErrDeleteRefused
	}

	return nil
}
