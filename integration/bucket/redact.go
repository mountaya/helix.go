package bucket

import (
	"errors"

	"github.com/mountaya/helix.go/integration"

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
// the text of this package's own range errors, which hold numbers alone, and
// otherwise the code the Go CDK gives the failure, such as "blob operation failed
// (code=NotFound)".
func redact(err error) error {
	if rangeErr, ok := errors.AsType[*rangeError](err); ok {
		return &redactedError{text: rangeErr.Error()}
	}

	if errors.Is(err, errRangeIgnored) {
		return &redactedError{text: errRangeIgnored.Error()}
	}

	return &redactedError{text: "blob operation failed (code=" + gcerrors.Code(err).String() + ")"}
}

// recordError records err on op under msg, as op.RecordError does: as it is, or,
// when redacted is set, as redact makes it. A nil err records nothing.
func recordError(op *integration.Operation, msg string, err error, redacted bool) {
	if err == nil {
		return
	}

	if redacted {
		err = redact(err)
	}

	op.RecordError(msg, err)
}
