# helix.go - Bucket integration

[![Go API reference](https://pkg.go.dev/badge/github.com/mountaya/helix.go.svg)](https://pkg.go.dev/github.com/mountaya/helix.go/integration/bucket)
[![Latest version](https://img.shields.io/github/v/tag/mountaya/helix.go?filter=v*&sort=semver&label=version)](https://github.com/mountaya/helix.go/tags)
[![License: MIT](https://img.shields.io/badge/License-MIT-green.svg)](https://opensource.org/licenses/MIT)

The bucket integration provides a standardized way to interact with blob storage
providers through drivers. It is a **dependency** integration: calling
`bucket.Connect(ctx, svc, cfg)` opens the bucket, checks that it can be listed
(unless it is [optional](#optional-buckets)), and registers it with the Service
through `service.Attach()`. The Service owns its lifecycle from then on; the
`bucket.Bucket` you get back can read, write, list and delete blobs, not close the
bucket. A bucket opened for one piece of work is opened with `bucket.Open`
instead, and closed by you: see [Buckets you close](#buckets-you-close).

Supported drivers:
- [Amazon S3](https://aws.amazon.com/s3/), and S3-compatible services such as MinIO,
  Cloudflare R2 or LocalStack — `bucket.DriverS3`
- [Azure Blob Storage](https://azure.microsoft.com/products/storage/blobs) —
  `bucket.DriverAzure`
- [Google Cloud Storage](https://cloud.google.com/storage) —
  `bucket.DriverGoogleCloud`
- Local files — `bucket.DriverLocal`

## Installation

```sh
$ go get github.com/mountaya/helix.go/integration/bucket
```

## Configuration

- `Name` (`string`) — Identifies the connection in health output, error context and
  telemetry (`bucket.name`). Two buckets attached to the same Service must have
  different names; buckets opened with `Open` are attached to none, and may share
  one. Default: `"bucket"`.
- `Driver` (`bucket.Driver`) — Storage provider, with everything needed to reach
  it: one of `bucket.DriverS3{…}`, `bucket.DriverAzure{…}`,
  `bucket.DriverGoogleCloud{…}` or `bucket.DriverLocal{}`, each holding the fields
  of its own provider and no other. **Required**.
- `Bucket` (`string`) — Bucket name: the container for Azure, the directory for
  the local driver. Checked against the provider's naming rules. **Required**.
- `Subfolder` (`string`) — Optional folder inside the bucket where every key is
  stored: operations on `"<key>"` are translated to `"<subfolder><key>"`. It is
  normalized: a leading `/` is dropped and a single trailing `/` is added, so
  `"my/subfolder"`, `"/my/subfolder"` and `"my/subfolder/"` are the same folder.
  Default: `""`, the bucket root (`"/"` is the root too).
- `Transport` (`http.RoundTripper`) — The transport the S3, Google Cloud and Azure
  drivers send every request through, retries and Google Cloud's token exchange
  included; with it set, no request follows a redirect. The local driver ignores
  it. Default: each provider SDK's own. See
  [Choosing where requests go](#choosing-where-requests-go).
- `HedgeAfter` (`time.Duration`) — How long a range read may go without completing
  before a second, identical read is sent beside it. Default: `0`, which never
  hedges. See [Hedging range reads](#hedging-range-reads).
- `MaxConcurrentRangeReads` (`int`) — The most range reads in flight at once,
  hedges included; a read beyond it waits for a slot within its context. Default:
  `0`, which caps nothing.
- `Optional` (`bool`) — `Connect` does not list the bucket, and its health never
  gates the Service's readiness. Default: `false`. See
  [Optional buckets](#optional-buckets).
- `RedactIdentifiers` (`bool`) — Keep the bucket's name, the subfolder, the
  endpoint and every key out of the connection's spans and metrics. Default:
  `false`. See [Storage you do not own](#storage-you-do-not-own).

A `Config` names one provider and configures it with that provider's fields
alone: a field of another provider does not compile. A validation error names the
field — `config.driver.region`, `config.driver.account_key` — never its value.

A `Config` encodes to JSON with its driver's own fields, credentials excluded. A
`"driver"` cannot be decoded from JSON: the driver is set in code, along with the
credentials it holds. Nor is a `Transport`.

### `DriverS3`

- `Region` (`string`) — Region of the bucket, which every request is signed for.
  An S3-compatible service names its own — `"us-east-1"` for MinIO, `"auto"` for
  Cloudflare R2. **Required**.
- `Endpoint` (`string`) — URL of the service requests are sent to, when it is not
  Amazon S3: an S3-compatible service or a VPC endpoint, such as
  `"http://localhost:9000"`. Requests are path-style (the bucket in the URL path),
  which every S3-compatible service accepts. `DeletePrefix` needs more of the
  service than the other methods: its `ListObjectVersions` and `DeleteObjects`
  (see [Deleting under a prefix](#deleting-under-a-prefix)).
- `AccessKeyID` (`string`) — Access key of the static key pair the requests are
  signed with. **Required**.
- `SecretAccessKey` (`string`) — Secret key of that key pair. **Required**.

### `DriverAzure`

- `AccountName` (`string`) — Name of the storage account: 3 to 24 lowercase
  letters or digits. **Required**.
- `AccountKey` (`string`) — One of the account's access keys, base64-encoded as
  Azure issues it. **Required**.
- `Endpoint` (`string`) — URL of the account's Blob service, used as given: a
  sovereign cloud (`"https://myaccount.blob.core.usgovcloudapi.net"`), a custom
  domain, or Azurite with the account in the path
  (`"http://127.0.0.1:10000/devstoreaccount1"`, under any host name). Default:
  `"https://<AccountName>.blob.core.windows.net"`.

### `DriverGoogleCloud`

- `CredentialsJSON` (`string`) — Key of the service account the requests are made
  as: the JSON key Google Cloud issues for it, whose `"type"` is
  `"service_account"`. **Required**.
- `Endpoint` (`string`) — Scheme and domain of the Cloud Storage service, with no
  path, when it is not the public one: an emulator such as fake-gcs-server
  (`"http://localhost:4443"`), or a Private Service Connect endpoint.

### `DriverLocal`

It takes no field. `Config.Bucket` is the directory, which must exist; a relative
one is resolved against the working directory when `Connect` is called.

### Credentials

Every cloud driver takes its static credential from its own fields:

- **S3** — the key pair `AccessKeyID` and `SecretAccessKey`, signed for
  `Region`.
- **Azure** — the storage account's shared key, `AccountName` and `AccountKey`.
- **Google Cloud** — the service account key in `CredentialsJSON`, exchanged for
  an access token at the key's `token_uri`.

Each client is built from its driver alone. No `AWS_*`, `AZURE_*` or `GOOGLE_*`
variable, no `STORAGE_EMULATOR_HOST`, shared configuration or credentials file,
Application Default Credentials, instance metadata, or managed or workload
identity is read, so neither the credentials nor the service the requests go to
can change behind the caller's back. Where a credential comes from — the
environment, a mounted file, a secret store — is the caller's to decide, under
names of its own. Workload identities — IAM roles for service accounts, GKE
Workload Identity, Azure managed identities — are therefore not supported.

A Cloud Storage emulator reached through `Endpoint` still receives requests
authorized with the key, whose token is fetched from the key's `token_uri`: that
exchange must succeed for the emulator to be reached.

The identity needs permission to **list** the bucket (`s3:ListBucket`,
`storage.objects.list`, or listing blobs on Azure) as well as to read and write
blobs: `Connect`, `Open` and the readiness probe all check that the bucket can be
listed, unless the bucket is optional, and `List` lists it. `DeletePrefix` lists
and deletes versions: on S3 it needs `s3:ListBucketVersions` and
`s3:DeleteObjectVersion`, and on Cloud Storage `storage.objects.list` and
`storage.objects.delete`. An Azure account key may do both.

## Usage

### Connecting

```go
import (
  "context"
  "os"
  "os/signal"
  "syscall"

  "github.com/mountaya/helix.go/integration/bucket"
  "github.com/mountaya/helix.go/service"
)

func run() error {
  ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
  defer stop()

  svc, err := service.New(ctx, service.Config{})
  if err != nil {
    return err
  }

  b, err := bucket.Connect(ctx, svc, bucket.Config{
    Name:      "uploads",
    Bucket:    "my-bucket",
    Subfolder: "path/to/subfolder/",
    Driver: bucket.DriverS3{
      Region:          "eu-west-1",
      AccessKeyID:     os.Getenv("UPLOADS_ACCESS_KEY_ID"),
      SecretAccessKey: os.Getenv("UPLOADS_SECRET_ACCESS_KEY"),
    },
  })
  if err != nil {
    return err
  }

  // Hand b to the servers that use it. Its lifecycle belongs to svc.
  _ = b

  // Run blocks until ctx is cancelled, then closes the bucket along with the
  // rest of the Service.
  return svc.Run(ctx)
}
```

An S3-compatible service is the S3 driver with an `Endpoint`:

```go
b, err := bucket.Connect(ctx, svc, bucket.Config{
  Bucket: "my-bucket",
  Driver: bucket.DriverS3{
    Region:          "us-east-1",
    Endpoint:        "http://localhost:9000",
    AccessKeyID:     os.Getenv("STORAGE_ACCESS_KEY_ID"),
    SecretAccessKey: os.Getenv("STORAGE_SECRET_ACCESS_KEY"),
  },
})
```

Azure Blob Storage, where `Bucket` is the container:

```go
b, err := bucket.Connect(ctx, svc, bucket.Config{
  Bucket: "my-container",
  Driver: bucket.DriverAzure{
    AccountName: "mystorageaccount",
    AccountKey:  os.Getenv("STORAGE_ACCOUNT_KEY"),
  },
})
```

Google Cloud Storage, with the service account key read from a mounted file:

```go
key, err := os.ReadFile("/var/secrets/storage/key.json")
if err != nil {
  return err
}

b, err := bucket.Connect(ctx, svc, bucket.Config{
  Bucket: "my-bucket",
  Driver: bucket.DriverGoogleCloud{
    CredentialsJSON: string(key),
  },
})
```

A local directory, where `Bucket` is the directory:

```go
b, err := bucket.Connect(ctx, svc, bucket.Config{
  Bucket: "./data/uploads",
  Driver: bucket.DriverLocal{},
})
```

`Connect` returns:
- a `VALIDATION_FAILED` error, before anything is opened, when the `Config` is not
  valid;
- a `SERVICE_UNAVAILABLE` error — `"Failed to open bucket"` or `"Failed to reach
  bucket"` — when the driver cannot open the bucket or cannot list it within
  `ctx`: a missing bucket or directory, refused credentials, an unreachable
  endpoint. The driver's message is in the entry's `reason` extension. An
  optional bucket is not listed, so only the first can happen to it.

### Buckets you close

`Connect` suits the buckets a Service holds for its whole life. A bucket opened
for one piece of work and closed after it — one per storage a Service reaches on
someone else's behalf, say — is opened with `Open`, which attaches it to no
Service:

```go
b, err := bucket.Open(ctx, svc, bucket.Config{
  Name:   "storage",
  Bucket: "their-bucket",
  Driver: driver,
})
if err != nil {
  return err
}
defer b.Close()
```

`Open` checks that the bucket can be listed and returns the errors `Connect`
returns, and an optional bucket is not listed either. The `bucket.Owned` it hands
back is a `bucket.Bucket` with a `Close` you call once done: the Service neither
closes it when it stops nor lists it for its readiness, so a bucket that cannot be
reached never makes a replica unready. `Open` may be called once the Service has
started, when `Connect` can no longer attach anything, and any number of buckets
may share a `Name`. `svc` supplies the telemetry, which is the same as a connected
bucket's.

`Close` closes the bucket, once however often it is called, and every operation
after it fails.

### Reading

`Read` loads the whole blob into memory:

```go
data, err := b.Read(ctx, "blob.json")
if bucket.IsNotFound(err) {
  // There is no blob at "blob.json".
}
if err != nil {
  // ...
}
```

`NewReader` streams it. The caller must `Close` the reader:

```go
r, err := b.NewReader(ctx, "archive.tar")
if err != nil {
  // ...
}
defer r.Close()

_, err = io.Copy(dst, r)
```

### Reading a range

`ReadRange` returns `length` bytes of a blob from `offset` — exactly that many, or
an error. It is meant for random access into a large blob, a few kilobytes to a few
megabytes at a time:

```go
// The 4 KiB at offset 1 MiB.
data, err := b.ReadRange(ctx, "archive.bin", 1<<20, 4<<10)
switch {
case bucket.IsNotFound(err):
  // There is no blob at "archive.bin".
case errors.Is(err, bucket.ErrOutOfRange):
  // The blob ends before offset+length.
case errors.Is(err, bucket.ErrShortRead):
  // The blob holds the range, but fewer bytes arrived: the transfer was cut short.
case err != nil:
  // ...
}
```

`offset` must not be negative and `length` must be positive, or a
`VALIDATION_FAILED` error is returned and nothing is read. A storage service, or a
proxy in front of it, that answers a range read with the whole blob is an error
too, rather than the blob's first bytes returned as the range's.

#### Hedging range reads

A range read that is usually quick and occasionally slow can be hedged: when it has
not completed after `HedgeAfter`, a second, identical read is sent beside it. The
first of the two to answer — the range, a missing blob, or a range past the end,
which the other would only repeat — is returned, and the other is cancelled. A
failure does not answer: the other read may yet, and when both fail, the first
read's error is returned. A read sends one hedge at most.

```go
b, err := bucket.Connect(ctx, svc, bucket.Config{
  Bucket:                  "my-bucket",
  Driver:                  driver,
  HedgeAfter:              150 * time.Millisecond,
  MaxConcurrentRangeReads: 64,
})
```

Set `HedgeAfter` near the latency most range reads stay under, so that only the
slowest few are read twice: every hedge is one more request to the storage
service.

`MaxConcurrentRangeReads` caps the range reads in flight, hedges included. A read
beyond the cap waits for a slot for as long as its context allows, and fails with
the context's error when it ends first; a hedge beyond it is not sent. A cap of
`1` therefore never hedges. No other method is capped.

### Writing

`Write` writes a blob from memory, replacing any blob already at the key:

```go
err := b.Write(ctx, "report.json", []byte(`{"status":"ok"}`), &bucket.OptionsWrite{
  ContentType: "application/json",
  Metadata: map[string]string{
    "generated-by": "my-service",
  },
})
```

`NewWriter` streams it. The blob is written only when `Close` returns `nil`:
until then, readers still see the previous blob, and an error from `Close` means
nothing was written. To abandon a write, cancel `ctx`, then `Close`:

```go
ctx, cancel := context.WithCancel(ctx)
defer cancel()

w, err := b.NewWriter(ctx, "archive.tar", &bucket.OptionsWrite{
  ContentType: "application/x-tar",
})
if err != nil {
  // ...
}

if _, err := io.Copy(w, src); err != nil {
  cancel() // Abandon the write rather than commit what was copied.
  w.Close()
  // ...
}

if err := w.Close(); err != nil {
  // Nothing was written.
}
```

`OptionsWrite` sets `CacheControl`, `ContentDisposition`, `ContentEncoding`,
`ContentLanguage`, `ContentType` (sniffed from the content when empty),
`ContentMD5` (checked against what was written) and `Metadata`.

### Checking and deleting

```go
exists, err := b.Exists(ctx, "report.json")

err = b.Delete(ctx, "report.json")
if bucket.IsNotFound(err) {
  // There was no blob at "report.json".
}
```

### Deleting under a prefix

`DeletePrefix` deletes every blob under a prefix, the blobs `List` finds there,
and every earlier version of each that the provider keeps, so that nothing under
the prefix is left to restore. It returns how many it deleted:

```go
deleted, err := b.DeletePrefix(ctx, "exports/2025/")
switch {
case errors.Is(err, bucket.ErrDeleteRefused):
  // A version is under a legal hold or a retention period, or the credentials
  // may not delete it: a retry would be refused too.
case err != nil:
  // A listing or a delete failed on the way: a retry may get further.
}
// Either way, what was deleted stays deleted, and is counted in deleted.
```

| Driver | What it deletes |
|---|---|
| S3 | every version and delete marker, the version `"null"` of an object written while the bucket kept no versions included |
| Google Cloud | every generation, live and noncurrent |
| Azure | every blob, version and snapshot |
| Local | every file |

It lists a page at a time and deletes what the page holds, until a listing finds
nothing left: that last listing is the check that nothing is. A blob written under
the prefix while it runs is deleted too. Once `ctx` ends, it stops before its next
round and returns the context's error. An empty prefix, which would name the
whole bucket, is refused with a `VALIDATION_FAILED` error before anything is
listed. A copy a provider keeps hidden after a delete, under the soft delete of
Cloud Storage or Blob Storage, is beyond its reach.

A version the provider refuses to delete fails it with an error wrapping
`bucket.ErrDeleteRefused`, alongside the provider's own error when there is one.
The refusal is permanent: a retry meets it again until whatever protects the
version is lifted. Any other error is a failure on the way, which a retry may get
past.

| Driver | What `ErrDeleteRefused` stands for |
|---|---|
| S3 | a version of a batch delete answered `AccessDenied` (a legal hold, a retention period, or an identity that may not delete it), or `InvalidRequest`, which MinIO answers for a version it locks |
| Google Cloud | a generation's delete answered `403 Forbidden`: a hold, a retention policy or the object's own retention, or an account that may not delete it |
| Azure | a delete answered `BlobImmutableDueToPolicy` (a retention policy or a legal hold), or `403 Forbidden` |
| Local | never reported |

On an S3-compatible service, `DeletePrefix` needs the service to implement
`ListObjectVersions` and `DeleteObjects`, as Amazon S3 does: check that yours
implements both before relying on it. It lists and deletes versions with them, and
never falls back to deleting what `List` finds, which would leave the earlier
versions behind. A service that answers either with an error fails it, before
anything is deleted.

### Listing

`List` returns the blobs whose key starts with a prefix — every one under it, not
one level of a hierarchy — as an iterator. It fetches them a page at a time, as
you range over it; a range that stops early asks for no further page:

```go
for blob, err := range b.List(ctx, "logs/2025/") {
  if err != nil {
    // The listing failed. It ends here.
    return err
  }

  fmt.Println(blob.Key, blob.Size, blob.ModTime, blob.ETag)
}
```

Each `bucket.BlobInfo` carries the blob's `Key` (below `Subfolder`, like every key
a `Bucket` takes), `Size`, `ModTime`, and, where the provider lists them, its
`MD5` and its `ETag`, quoted as an HTTP `ETag` header quotes it:

| Driver | `MD5` | `ETag` |
|---|---|---|
| S3 | read from the `ETag`, so none for a blob uploaded in parts | yes |
| Google Cloud | none for a composite object | yes |
| Azure | when the blob was stored with one | yes |
| Local | for a file the driver wrote | no |

### Missing blobs

`Read`, `NewReader`, `ReadRange` and `Delete` report a missing blob as an error
wrapping `bucket.ErrNotFound`: test for it with `bucket.IsNotFound(err)` or
`errors.Is(err, bucket.ErrNotFound)`. `Exists` reports it as `false` with a `nil`
error. A missing blob is an answer rather than a failure, so it is not recorded as
an error on the span and is measured with the outcome `ok`. A range past the end of
a blob is a failure, recorded as one.

### Choosing where requests go

`Transport` is the `http.RoundTripper` the S3, Google Cloud and Azure drivers send
every request through: each request to the storage service, each retry of one, and
Google Cloud's exchange of the service account key for an access token. Supply one
to decide where those requests may go — one whose dialer refuses some
destinations keeps every request of the connection away from them:

```go
b, err := bucket.Connect(ctx, svc, bucket.Config{
  Bucket: "my-bucket",
  Driver: driver,
  Transport: &http.Transport{
    DialContext: guardedDialer.DialContext, // Refuses the destinations you rule out.
  },
})
```

It replaces each SDK's own transport, timeouts and proxy settings included: set on
it whatever of those you need. The local driver sends no request, and ignores it.

With a `Transport` set, no request follows a redirect, which would let the
storage service choose where the request goes next: the redirect fails the
request as any answer the provider's SDK does not expect, and nothing is sent
where it points. Without one, each SDK follows the redirects its own client
follows: the S3 client follows a `307` or a `308` to any host.

### Optional buckets

A bucket that serves part of the Service's work, and that the Service can keep
running without, should not stop the Service from starting, nor gate its
readiness. Mark it `Optional`:

- `Connect` opens the driver's client and attaches it without a request: it does
  not list the bucket. A driver that cannot open the bucket at all — the local
  driver without its directory — still fails `Connect`.
- `CheckHealth` answers healthy at once, without listing the bucket, so a bucket
  that is down or hangs leaves every replica ready.

A bucket that is missing, refuses the credentials or cannot be reached is then
found out on use: every operation fails as the driver fails it, with the driver's
error returned to you, recorded on the operation's span, and measured under
`bucket.operation.duration` with the outcome `error`. That metric's error rate,
by `bucket.name`, is how to watch an optional bucket: unlike the HTTP client and
ClickHouse, the bucket has no background probe and no reachability gauge.

A bucket opened with `Open` never gates the readiness, optional or not: `Optional`
only spares it the listing `Open` would make.

### Storage you do not own

`RedactIdentifiers` keeps the names of what the connection reaches out of its
telemetry, for storage whose names are not yours to export. No span carries the
bucket's name (`bucket.bucket`), the subfolder (`bucket.subfolder`), the endpoint
(`bucket.endpoint`), a key (`bucket.key`) or a prefix (`bucket.prefix`), and an
error is recorded as the kind of failure alone — `blob operation failed
(code=PermissionDenied)` — since the driver's text quotes the key, and, for a Blob
Storage error or a transport error, the URL of the request. The code is the one
the Go CDK gives the failure, also for the calls `DeletePrefix` makes with the
provider's own client to list and delete versions, which the Go CDK never sees.
A batch deletion S3 answered with an error for some versions is recorded by its
counts alone, `storage service refused to delete 1 of 3 blob versions`, and a
version Cloud Storage or Blob Storage refused as `storage service refused to
delete a blob version`. Measurements never carry any of them.

What stays is what names the connection rather than the storage: the operations'
names, `bucket.name`, `bucket.driver` and, for S3, `bucket.region`. Choose a
`Name` that does not name the bucket. The errors returned to you are left as the
driver wrote them, and can name all of the above: record them with the same care.

## Health

`CheckHealth` lists the bucket, the same check `Connect` makes. When it fails, the
Service's readiness probe answers a generic `503` with no detail; the failure, with
the driver's message in its `reason`, goes to the log and the span. An optional
bucket is reported healthy without a listing. A bucket opened with `Open` is no
dependency of the Service, and its readiness never lists it.

## Telemetry

### Traces

Every operation is a `client` span named after the method:

- `Bucket: Exists`
- `Bucket: Read`
- `Bucket: NewReader` — ends when the reader is closed
- `Bucket: ReadRange` — covers the wait for a slot, and a hedge
- `Bucket: List` — ends when the range over it ends
- `Bucket: Write`
- `Bucket: NewWriter` — ends when the writer is closed
- `Bucket: Delete`
- `Bucket: DeletePrefix` — covers every round of listing and deleting

Every span carries:
- `bucket.name`
- `bucket.driver` — `"s3"`, `"azure"`, `"google"` or `"local"`
- `bucket.bucket`
- `bucket.key` — on every span but `List`'s and `DeletePrefix`'s, which carry
  `bucket.prefix`

When set, these are carried as well:
- `bucket.subfolder`
- `bucket.region` (S3)
- `bucket.endpoint`

With `HedgeAfter` set, a `ReadRange` span also carries:
- `bucket.hedge.sent` — whether a hedge was sent
- `bucket.hedge.answered` — when one was, whether its answer is the one returned

A `DeletePrefix` span also carries:
- `bucket.deleted` — how many versions, delete markers and snapshots it deleted,
  before it failed when it did

A credential is never carried. With `RedactIdentifiers` set, neither are
`bucket.bucket`, `bucket.key`, `bucket.prefix`, `bucket.subfolder` nor
`bucket.endpoint`: see [Storage you do not own](#storage-you-do-not-own).

Example:
```
bucket.name: "uploads"
bucket.driver: "s3"
bucket.bucket: "my-bucket"
bucket.key: "blob.json"
bucket.subfolder: "path/to/subfolder/"
bucket.region: "eu-west-1"
```

The Go CDK, which the drivers are built on, opens a span of its own for each
operation through the global tracer provider. The Service suppresses that
instrumentation scope, so one operation is one span.

### Metrics

- `bucket.operation.duration` (histogram, seconds) — duration of every operation,
  with the attributes `bucket.name`, `bucket.operation` (`Exists`, `Read`,
  `NewReader`, `ReadRange`, `List`, `Write`, `NewWriter`, `Delete`,
  `DeletePrefix`) and `bucket.outcome` (`ok` or `error`). A streamed operation is
  measured until its reader or writer is closed, and a listing until the range
  over it ends.

The Go CDK also records `gocloud.dev/blob/latency`, `gocloud.dev/blob/bytes_read`
and `gocloud.dev/blob/bytes_written` through the global meter provider.

## Security

- The bucket name is checked against the provider's naming rules, and every client
  is built field by field from its driver. Nothing is formatted into a Go Cloud
  URL, so a `Bucket`, a `Region` or a directory name can never add a parameter of
  its own, such as another endpoint or anonymous access.
- Credentials are never encoded to JSON, stamped on a span or quoted in a
  validation error, and nothing in the environment can stand in for them or
  redirect requests. The standard HTTP proxy variables (`HTTPS_PROXY`,
  `NO_PROXY`) still apply, as for any Go HTTP client, unless a `Transport` is set:
  then they apply only if it reads them.
- With a `Transport` set, no cloud driver sends a request any other way, the
  token exchange of Google Cloud included, nor follows a redirect.
- `DeletePrefix` refuses an empty prefix, and reaches the blobs `List` finds under
  the prefix it is given, under `Subfolder`, and no other. It never bypasses a
  legal hold or a retention period: the provider refuses the version, and it
  reports `ErrDeleteRefused`.
- An `Endpoint` with credentials, a query or a fragment is refused. An `http://`
  endpoint is plaintext: keep it to a local emulator.
- A relative directory for the local driver is resolved against the working
  directory when `Connect` is called.
