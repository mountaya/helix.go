package bucket

import (
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"html"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// azureCurrentVersion is the version id the fake lists the current version of
// every blob with, in a store keeping versions. A delete of the blob keeps the
// version under that id, a previous version then.
const azureCurrentVersion = "2024-01-02T03:04:05.0000000Z"

// newFakeAzure starts a Blob service fakeStore, the account in its path, answering
// the requests a Bucket makes: listing the container, in one page, with the
// versions and snapshots the store keeps when asked, asking for a blob (HEAD),
// reading one, whole or by range, and deleting one, a version or a snapshot.
func newFakeAzure(t *testing.T) *fakeStore {
	t.Helper()

	return newFakeStore(t, func(store *fakeStore, rw http.ResponseWriter, req *http.Request, status int) {
		// The path is /<account>/<container>[/<key>].
		segments := strings.SplitN(strings.TrimPrefix(req.URL.Path, "/"), "/", 3)

		switch {
		case req.URL.Query().Get("comp") == "list":
			listAzure(store, rw, req, status)
		case len(segments) < 3:
			writeAzureError(rw, http.StatusBadRequest, "InvalidUri", "The requested URI does not represent any resource on the server.")
		case req.Method == http.MethodDelete:
			deleteAzure(store, rw, req, segments[2], status)
		case req.Method == http.MethodHead:
			content, ok := store.blob(segments[2])
			if !ok {
				rw.Header().Set("x-ms-error-code", "BlobNotFound")
				rw.WriteHeader(http.StatusNotFound)

				return
			}

			// The driver reads the creation and modification times of a blob it is
			// told of unconditionally.
			rw.Header().Set("Content-Length", strconv.Itoa(len(content)))
			rw.Header().Set("Last-Modified", fakeModTime.Format(http.TimeFormat))
			rw.Header().Set("x-ms-creation-time", fakeModTime.Format(http.TimeFormat))
			rw.Header().Set("ETag", `"`+azureETag(content)+`"`)
			rw.WriteHeader(http.StatusOK)
		default:
			store.read(rw, req, func() {
				readAzure(store, rw, req, segments[2], status)
			})
		}
	})
}

// listAzure answers a List Blobs request with every blob under its prefix and,
// when the request includes them, the versions and the snapshots the store keeps.
// In a store keeping versions, a blob is listed as its current version.
func listAzure(store *fakeStore, rw http.ResponseWriter, req *http.Request, status int) {
	if status != http.StatusOK {
		writeAzureStatusError(rw, status)
		return
	}

	prefix := req.URL.Query().Get("prefix")
	include := strings.Split(req.URL.Query().Get("include"), ",")
	versions := slices.Contains(include, "versions")
	snapshots := slices.Contains(include, "snapshots")

	// The listing must hold a Blobs element, even an empty one: the driver reads
	// the segment it stands for unconditionally.
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?><EnumerationResults ContainerName="my-container"><Blobs>`)

	for _, key := range store.keys(prefix) {
		content, _ := store.blob(key)
		sum := md5.Sum([]byte(content))

		var version string
		if versions && store.isVersioned() {
			version = `<VersionId>` + azureCurrentVersion + `</VersionId><IsCurrentVersion>true</IsCurrentVersion>`
		}

		fmt.Fprintf(&b, `<Blob><Name>%s</Name>%s<Properties><Last-Modified>%s</Last-Modified><Etag>%s</Etag>`+
			`<Content-Length>%d</Content-Length><Content-MD5>%s</Content-MD5><BlobType>BlockBlob</BlobType></Properties></Blob>`,
			html.EscapeString(key), version, fakeModTime.Format(http.TimeFormat), azureETag(content), len(content), base64.StdEncoding.EncodeToString(sum[:]))
	}

	for _, v := range store.kept(prefix) {
		var id string
		switch {
		case v.snapshot && snapshots:
			id = `<Snapshot>` + html.EscapeString(v.id) + `</Snapshot>`
		case !v.snapshot && versions:
			id = `<VersionId>` + html.EscapeString(v.id) + `</VersionId>`
		default:
			continue
		}

		fmt.Fprintf(&b, `<Blob><Name>%s</Name>%s<Properties><Last-Modified>%s</Last-Modified>`+
			`<Content-Length>0</Content-Length><BlobType>BlockBlob</BlobType></Properties></Blob>`,
			html.EscapeString(v.key), id, fakeModTime.Format(http.TimeFormat))
	}

	b.WriteString(`</Blobs><NextMarker></NextMarker></EnumerationResults>`)

	rw.Header().Set("Content-Type", "application/xml")
	fmt.Fprint(rw, b.String())
}

// deleteAzure answers a Delete Blob request for the blob at key: of the snapshot
// or the version the query names, or of the blob itself, which Blob Storage
// refuses while it has snapshots, unless the request deletes them with it. A held
// version is refused as Blob Storage refuses one under a legal hold or a
// retention policy, and one the store does not hold is not found.
//
// A version id naming a current version is refused too, whatever Blob Storage
// would make of it: a driver deleting one by its id, rather than through its
// blob, fails the test.
func deleteAzure(store *fakeStore, rw http.ResponseWriter, req *http.Request, key string, status int) {
	if status != http.StatusOK {
		writeAzureStatusError(rw, status)
		return
	}

	query := req.URL.Query()
	withSnapshots := req.Header.Get("x-ms-delete-snapshots") == "include"

	var answer fakeDelete
	switch {
	case query.Get("snapshot") != "":
		answer = store.deleteKept(key, query.Get("snapshot"), true)
	case query.Get("versionid") == azureCurrentVersion && store.isCurrent(key):
		writeAzureError(rw, http.StatusBadRequest, "InvalidQueryParameterValue", "The fake deletes a current version through its blob.")
		return
	case query.Get("versionid") != "":
		answer = store.deleteKept(key, query.Get("versionid"), false)
	case store.hasSnapshots(key) && !withSnapshots:
		writeAzureError(rw, http.StatusConflict, "SnapshotsPresent", "This operation is not permitted because the blob has snapshots.")
		return
	default:
		answer = store.deleteCurrent(key, azureCurrentVersion)
		if answer == fakeDeleted && withSnapshots {
			store.dropSnapshots(key)
		}
	}

	switch answer {
	case fakeDeleted:
		rw.WriteHeader(http.StatusAccepted)
	case fakeMissing:
		writeAzureError(rw, http.StatusNotFound, "BlobNotFound", "The specified blob does not exist.")
	case fakeRefused:
		writeAzureError(rw, http.StatusConflict, "BlobImmutableDueToPolicy", "This operation is not permitted as the blob is immutable due to a policy.")
	}
}

// readAzure answers a Get Blob request for the blob at key, with the range it
// asks for.
func readAzure(store *fakeStore, rw http.ResponseWriter, req *http.Request, key string, status int) {
	if status != http.StatusOK {
		writeAzureStatusError(rw, status)
		return
	}

	content, ok := store.blob(key)
	if !ok {
		writeAzureError(rw, http.StatusNotFound, "BlobNotFound", "The specified blob does not exist.")
		return
	}

	rw.Header().Set("ETag", `"`+azureETag(content)+`"`)
	rw.Header().Set("x-ms-blob-type", "BlockBlob")
	if !writeRange(rw, req, content) {
		writeAzureError(rw, http.StatusRequestedRangeNotSatisfiable, "InvalidRange", "The range specified is invalid for the current size of the resource.")
	}
}

// writeAzureStatusError answers with the error Blob Storage gives a status: a
// missing container for a 404, and refused credentials for any other.
func writeAzureStatusError(rw http.ResponseWriter, status int) {
	if status == http.StatusNotFound {
		writeAzureError(rw, status, "ContainerNotFound", "The specified container does not exist.")
		return
	}

	writeAzureError(rw, status, "AuthenticationFailed", "Server failed to authenticate the request.")
}

// writeAzureError answers with status and the error code Blob Storage names, in
// its header and in its body.
func writeAzureError(rw http.ResponseWriter, status int, code, message string) {
	rw.Header().Set("Content-Type", "application/xml")
	rw.Header().Set("x-ms-error-code", code)
	rw.WriteHeader(status)
	fmt.Fprintf(rw, `<?xml version="1.0" encoding="utf-8"?><Error><Code>%s</Code><Message>%s</Message></Error>`, code, message)
}

// azureETag returns the entity tag Blob Storage lists a blob with, bare: a hex
// number derived from its content.
func azureETag(content string) string {
	sum := md5.Sum([]byte(content))
	return "0x" + strings.ToUpper(hex.EncodeToString(sum[:8]))
}

// setHostileAzureEnv sets every variable Go Cloud's Azure URL opener reads an
// account, a credential or a service from — the account and its key, a SAS token,
// both connection strings, and the domain, protocol, emulator and CDN switches —
// to values of their own, which no driver of a test names. The service they name
// is a decoy: DriverAzure must follow none of them.
func setHostileAzureEnv(t *testing.T) {
	t.Helper()

	decoy := newDecoy(t)
	key := base64.StdEncoding.EncodeToString([]byte("from-env"))
	connection := "DefaultEndpointsProtocol=http;AccountName=fromenv;AccountKey=" + key +
		";BlobEndpoint=" + decoy.URL + "/fromenv;"

	for name, value := range map[string]string{
		"AZURE_STORAGE_ACCOUNT":              "fromenv",
		"AZURE_STORAGE_KEY":                  key,
		"AZURE_STORAGE_SAS_TOKEN":            "sv=2024-01-01&sig=from-env",
		"AZURE_STORAGE_CONNECTION_STRING":    connection,
		"AZURE_STORAGEBLOB_CONNECTIONSTRING": connection,
		"AZURE_STORAGE_DOMAIN":               strings.TrimPrefix(decoy.URL, "http://"),
		"AZURE_STORAGE_PROTOCOL":             "http",
		"AZURE_STORAGE_IS_LOCAL_EMULATOR":    "true",
		"AZURE_STORAGE_IS_CDN":               "true",
	} {
		t.Setenv(name, value)
	}
}

// azureDriver returns a valid DriverAzure of the account "configaccount",
// reaching endpoint — the account's public service when it is empty.
func azureDriver(endpoint string) DriverAzure {
	return DriverAzure{
		AccountName: "configaccount",
		AccountKey:  base64.StdEncoding.EncodeToString([]byte("config-key")),
		Endpoint:    endpoint,
	}
}
