package bucket

import (
	"errors"

	"gocloud.dev/gcerrors"
)

// redactedError is what a connection that redacts its identifiers
// (Config.RedactIdentifiers) records on a span in place of an error: the kind of
// failure, and nothing else. A driver's text names what it failed on, and the Go
// CDK's around it quotes the key: an S3 or a Blob Storage error, the URL of the
// request, endpoint, bucket and key; a transport error, the same URL.
//
// It keeps nothing of the error it stands for, not even in a chain: whatever
// prints one would print it.
type redactedError struct {
	text string
}

// Error returns the kind of failure.
func (e *redactedError) Error() string {
	return e.text
}

// redact returns what a connection that redacts its identifiers records of err:
// the text of this package's own errors, which hold numbers alone or nothing
// variable, the counts alone of a batch delete the storage service kept versions
// of, the text of ErrDeleteRefused alone for a version Cloud Storage or Blob
// Storage refused, and otherwise the code of the failure (codeOf), such as "blob
// operation failed (code=NotFound)". d is the driver whose provider failed.
func redact(err error, d Driver) error {
	if rangeErr, ok := errors.AsType[*rangeError](err); ok {
		return &redactedError{text: rangeErr.Error()}
	}

	if kept, ok := errors.AsType[*batchDeleteError](err); ok {
		return &redactedError{text: kept.summary()}
	}

	for _, own := range []error{errRangeIgnored, errStillListed, errHandover, ErrDeleteRefused} {
		if errors.Is(err, own) {
			return &redactedError{text: own.Error()}
		}
	}

	return &redactedError{text: "blob operation failed (code=" + codeOf(err, d).String() + ")"}
}

// codeOf returns the code of err: the one the Go CDK gave it, which it gives the
// failures of its own calls and an ended context, or, when it gave none, the one
// d reads from it, which the failure of a call d made with its provider's own
// client needs (Driver.errorCode).
func codeOf(err error, d Driver) gcerrors.ErrorCode {
	if code := gcerrors.Code(err); code != gcerrors.Unknown {
		return code
	}

	return d.errorCode(err)
}
