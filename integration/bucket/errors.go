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
