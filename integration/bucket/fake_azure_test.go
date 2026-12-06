package bucket

import (
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"html"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

// newFakeAzure starts a Blob service fakeStore, the account in its path, answering
// the requests a Bucket makes: listing the container, in one page, asking for a
// blob (HEAD), and reading one, whole or by range.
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

// listAzure answers a List Blobs request with every blob under its prefix.
func listAzure(store *fakeStore, rw http.ResponseWriter, req *http.Request, status int) {
	if status != http.StatusOK {
		writeAzureStatusError(rw, status)
		return
	}

	// The listing must hold a Blobs element, even an empty one: the driver reads
	// the segment it stands for unconditionally.
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?><EnumerationResults ContainerName="my-container"><Blobs>`)

	for _, key := range store.keys(req.URL.Query().Get("prefix")) {
		content, _ := store.blob(key)
		sum := md5.Sum([]byte(content))

		fmt.Fprintf(&b, `<Blob><Name>%s</Name><Properties><Last-Modified>%s</Last-Modified><Etag>%s</Etag>`+
			`<Content-Length>%d</Content-Length><Content-MD5>%s</Content-MD5><BlobType>BlockBlob</BlobType></Properties></Blob>`,
			html.EscapeString(key), fakeModTime.Format(http.TimeFormat), azureETag(content), len(content), base64.StdEncoding.EncodeToString(sum[:]))
	}

	b.WriteString(`</Blobs><NextMarker></NextMarker></EnumerationResults>`)

	rw.Header().Set("Content-Type", "application/xml")
	fmt.Fprint(rw, b.String())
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
