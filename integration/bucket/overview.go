// Package bucket exposes an opinionated and standardized way to interact with bucket
// providers through drivers.
//
// A Bucket reads and writes blobs whole or as streams, reads byte ranges of them
// for random access into large blobs, and lists them under a prefix. Range reads
// can be hedged against slow answers (Config.HedgeAfter) and capped in number
// (Config.MaxConcurrentRangeReads). The cloud drivers send every request through
// the transport the Config names, when it names one (Config.Transport), and a
// connection can keep the names of the storage it reaches out of its telemetry
// (Config.RedactIdentifiers).
package bucket

// identifier represents the integration's unique identifier.
const identifier = "bucket"

// humanized represents the integration's humanized name.
const humanized = "Bucket"
