package bucket

import (
	"github.com/mountaya/helix.go/integration"

	"go.opentelemetry.io/otel/attribute"
)

// Pre-computed attribute keys to avoid allocations on every call.
//
// Only the key, the prefix, the hedging of a read and the count of a delete vary
// per operation. The driver, bucket, subfolder, region and endpoint are fixed for
// the life of the connection, so they are handed to the Instrument once and
// stamped by it rather than rebuilt on every span.
var (
	attrKeyKey           = integration.Key(identifier, "key")
	attrKeyPrefix        = integration.Key(identifier, "prefix")
	attrKeyHedgeSent     = integration.Key(identifier, "hedge.sent")
	attrKeyHedgeAnswered = integration.Key(identifier, "hedge.answered")
	attrKeyDeleted       = integration.Key(identifier, "deleted")
	attrKeyBucket        = integration.Key(identifier, "bucket")
	attrKeySubfolder     = integration.Key(identifier, "subfolder")
	attrKeyEndpoint      = integration.Key(identifier, "endpoint")
)

// instrumentAttributes returns the attributes every span of this connection
// carries, derived from the sanitized Config: the driver's name, the bucket, the
// subfolder when set, then whatever the driver adds. A credential is never one of
// them.
//
// A connection that redacts its identifiers (Config.RedactIdentifiers) carries
// neither the bucket, the subfolder nor the endpoint: the driver's name and, for
// S3, the region are all that is left.
func instrumentAttributes(cfg *Config) []attribute.KeyValue {
	attrs := []attribute.KeyValue{
		integration.Key(identifier, "driver").String(cfg.Driver.name()),
	}

	if !cfg.RedactIdentifiers {
		attrs = append(attrs, attrKeyBucket.String(cfg.Bucket))

		if cfg.Subfolder != "" {
			attrs = append(attrs, attrKeySubfolder.String(cfg.Subfolder))
		}
	}

	for _, attr := range cfg.Driver.attributes() {
		if cfg.RedactIdentifiers && attr.Key == attrKeyEndpoint {
			continue
		}

		attrs = append(attrs, attr)
	}

	return attrs
}

// endpointAttributes returns the attribute of a driver's endpoint, or none when it
// is empty.
func endpointAttributes(endpoint string) []attribute.KeyValue {
	if endpoint == "" {
		return nil
	}

	return []attribute.KeyValue{attrKeyEndpoint.String(endpoint)}
}

// hedgeAttributes returns the attributes recording what came of hedging a read:
// whether a hedge was sent and, when one was, whether its answer is the one
// returned.
func hedgeAttributes(sent, answered bool) []attribute.KeyValue {
	if !sent {
		return []attribute.KeyValue{attrKeyHedgeSent.Bool(false)}
	}

	return []attribute.KeyValue{attrKeyHedgeSent.Bool(true), attrKeyHedgeAnswered.Bool(answered)}
}
