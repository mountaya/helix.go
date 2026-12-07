package bucket

import (
	"net/http"
	"strings"
	"time"

	"github.com/mountaya/helix.go/errorstack"
)

// Config is used to configure the Bucket integration.
type Config struct {

	// Name identifies this connection in health output, error context and
	// telemetry, where every span carries it as "bucket.name". Two buckets
	// attached to the same Service — uploads and exports, say — are told apart by
	// it, so they must not share it. Buckets opened with Open are attached to
	// none, and may. Defaults to the integration's identifier, "bucket", when
	// left empty.
	Name string `json:"name"`

	// Driver is the storage provider, with everything needed to reach it: one of
	// DriverS3, DriverAzure, DriverGoogleCloud or DriverLocal, each holding the
	// fields of its own provider and no other.
	//
	// It is set in code, along with the credentials it holds: a "driver" in JSON
	// fails to decode. Encoded, it carries its own fields, never a credential.
	//
	// Required.
	//
	// Example:
	//
	//   bucket.DriverLocal{}
	Driver Driver `json:"driver"`

	// Bucket is the name of the bucket: the container for DriverAzure, and the
	// directory for DriverLocal. It is checked against the provider's naming
	// rules.
	//
	// Required.
	//
	// Example:
	//
	//   "my-bucket"
	Bucket string `json:"bucket"`

	// Subfolder sets an optional folder inside the bucket where all keys are
	// stored. Operations on "<key>" are translated to "<subfolder><key>".
	//
	// It is normalized to the prefix it stands for: a leading "/" is dropped and a
	// single trailing "/" is added, so "my/subfolder", "/my/subfolder" and
	// "my/subfolder/" are the same folder. Empty, or "/", is the bucket root.
	//
	// Default:
	//
	//   ""
	//
	// Example:
	//
	//   "my/subfolder/"
	Subfolder string `json:"subfolder,omitempty"`

	// Transport is the http.RoundTripper the S3, Google Cloud and Azure drivers
	// send every request through: each request to the storage service, each retry
	// the provider's SDK makes of one, and, for Google Cloud, the exchange of the
	// service account key for an access token. Supplying one decides where those
	// requests may go: one whose dialer refuses some destinations keeps every
	// request of this connection away from them.
	//
	// With it set, no request follows a redirect: the storage service would decide
	// where the request goes next, rather than the caller. A redirect fails the
	// request as the provider's SDK fails any answer it does not expect, and
	// nothing is sent where it points. Without it, each SDK follows the redirects
	// its own client follows.
	//
	// The local driver sends no request, and ignores it. It is never encoded to
	// JSON.
	//
	// Default: each provider SDK's own transport.
	Transport http.RoundTripper `json:"-"`

	// HedgeAfter is how long a range read (Bucket.ReadRange) may go without
	// completing before a second, identical read is sent beside it. Whichever of
	// the two answers first is returned, and the other is cancelled. One read
	// sends one hedge at most, and only when MaxConcurrentRangeReads leaves a slot
	// free: a hedge never waits for one.
	//
	// It trades a little more load on the storage service for a shorter tail of
	// slow reads. Set it near the latency most range reads stay under, so that
	// only the slowest few are sent twice. Zero, the default, never hedges.
	//
	// Example:
	//
	//   150 * time.Millisecond
	HedgeAfter time.Duration `json:"hedge_after,omitzero"`

	// MaxConcurrentRangeReads caps how many range reads (Bucket.ReadRange) this
	// connection has in flight at once, hedges included. A read beyond it waits
	// for a slot for as long as its context allows; a hedge beyond it is not
	// sent. No other method is capped. Zero, the default, caps nothing.
	//
	// A cap of 1 leaves a hedge no slot ever: the read it would duplicate holds
	// the only one.
	MaxConcurrentRangeReads int `json:"max_concurrent_range_reads,omitzero"`

	// Optional marks the bucket as one the Service can run without, for a while.
	// It changes two things:
	//
	//   - Connect does not check that the bucket can be listed: it opens the
	//     driver's client and attaches it without a request. A bucket that is
	//     missing, refuses the credentials or cannot be reached is not found out
	//     at start-up, and every operation on it fails as the driver fails it:
	//     its error is returned, recorded on its span and measured with the
	//     outcome "error". A driver that cannot open the bucket at all, such as
	//     the local driver without its directory, still fails Connect.
	//   - Its health never gates the Service's readiness: CheckHealth answers at
	//     once, healthy, without listing the bucket, so a bucket that is down or
	//     hangs leaves every replica ready.
	//
	// Set it for a service whose work does not all need the bucket, and that
	// handles a failed operation itself. A bucket opened with Open never gates
	// the readiness, optional or not; Optional only spares it the listing.
	//
	// Default:
	//
	//   false
	Optional bool `json:"optional,omitzero"`

	// RedactIdentifiers keeps the names of what this connection reaches out of its
	// telemetry. No span carries the bucket's name, the subfolder, the driver's
	// endpoint or a key — as an attribute, or in the text of an error, which is
	// recorded as the kind of failure alone, such as "blob operation failed
	// (code=PermissionDenied)" — and no measurement carries one either. The
	// operations' names, the connection's Name, the driver and the S3 region stay.
	//
	// Set it for storage the Service does not own, whose names are not its to
	// export. The errors returned to the caller are left as the driver wrote them,
	// and can name all of the above.
	//
	// Default:
	//
	//   false
	RedactIdentifiers bool `json:"redact_identifiers,omitzero"`
}

// sanitize sets default values - when applicable - and validates the configuration.
// Returns an error if configuration is not valid.
func (cfg *Config) sanitize() error {
	var entries []errorstack.Entry

	noDriver := isNil(cfg.Driver)
	if noDriver {
		entries = append(entries, errorstack.Entry{
			Message: "Must be set",
			Path:    []any{"config", "driver"},
		})
	}

	if cfg.Bucket == "" {
		entries = append(entries, errorstack.Entry{
			Message: "Must be set",
			Path:    []any{"config", "bucket"},
		})
	}

	if !noDriver {
		entries = append(entries, cfg.Driver.validate(cfg.Bucket)...)
	}

	if cfg.HedgeAfter < 0 {
		entries = append(entries, errorstack.Entry{
			Message: "Must not be negative",
			Path:    []any{"config", "hedge_after"},
		})
	}

	if cfg.MaxConcurrentRangeReads < 0 {
		entries = append(entries, errorstack.Entry{
			Message: "Must not be negative",
			Path:    []any{"config", "max_concurrent_range_reads"},
		})
	}

	cfg.Subfolder = normalizeSubfolder(cfg.Subfolder)

	if len(entries) > 0 {
		return errorstack.NewValidation(entries...)
	}

	return nil
}

// normalizeSubfolder returns subfolder as the key prefix it stands for. A
// leading "/" would become part of every key — "/key" rather than "key" — and a
// missing trailing one would glue the folder to the key, so both are fixed here
// rather than refused. A subfolder of nothing but slashes is the bucket root,
// which is no prefix at all.
func normalizeSubfolder(subfolder string) string {
	subfolder = strings.Trim(subfolder, "/")
	if subfolder == "" {
		return ""
	}

	return subfolder + "/"
}

// name returns the name the connection registers under, falling back to the
// integration's identifier when the Config leaves it empty.
func (cfg *Config) name() string {
	if cfg.Name != "" {
		return cfg.Name
	}

	return identifier
}
