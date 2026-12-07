// Package bucket exposes an opinionated and standardized way to interact with bucket
// providers through drivers.
//
// A Bucket reads and writes blobs whole or as streams, reads byte ranges of them
// for random access into large blobs, lists them under a prefix, and deletes
// everything under a prefix, every version the provider keeps included. Range
// reads can be hedged against slow answers (Config.HedgeAfter) and capped in
// number (Config.MaxConcurrentRangeReads). The cloud drivers send every request
// through the transport the Config names, when it names one, and follow no
// redirect then (Config.Transport), and a connection can keep the names of the
// storage it reaches out of its telemetry (Config.RedactIdentifiers).
//
// Connect attaches the bucket to a Service, which closes it when it stops and
// lists it for its readiness. Open hands it to its caller instead, who closes it:
// a bucket opened for one piece of work, of which a Service may hold many.
package bucket

// identifier represents the integration's unique identifier.
const identifier = "bucket"

// humanized represents the integration's humanized name.
const humanized = "Bucket"
