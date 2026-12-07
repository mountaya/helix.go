package bucket

import (
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json/v2"
	"encoding/pem"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// configServiceAccount is the service account every DriverGoogleCloud of a test
// is configured with.
const configServiceAccount = "config@helix.iam.gserviceaccount.com"

// testRSAKey is the private key of every service account key a test builds,
// generated once: generating one is slow, and the tests tell accounts apart by
// their email, never by their key.
var testRSAKey = sync.OnceValues(func() (*rsa.PrivateKey, error) {
	return rsa.GenerateKey(rand.Reader, 2048)
})

// serviceAccountKey returns the JSON key of the service account email, whose
// token is fetched from tokenURI.
func serviceAccountKey(t *testing.T, email, tokenURI string) string {
	t.Helper()

	key, err := testRSAKey()
	require.NoError(t, err)

	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)

	return encodeKey(t, map[string]string{
		"type":           "service_account",
		"project_id":     "helix-test",
		"private_key_id": "test-key",
		"private_key":    string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"client_email":   email,
		"token_uri":      tokenURI,
	})
}

// encodeKey returns the fields of a key file encoded as JSON.
func encodeKey(t *testing.T, fields map[string]string) string {
	t.Helper()

	encoded, err := json.Marshal(fields)
	require.NoError(t, err)

	return string(encoded)
}

// gcsLiveGeneration is the generation of every blob the fake holds: the live one.
// The generations it keeps beside them are its earlier, noncurrent ones.
const gcsLiveGeneration = "1"

// gcsObjectPath is where the JSON API reaches an object of the bucket, its name
// following.
const gcsObjectPath = "/storage/v1/b/my-bucket/o/"

// newFakeGCS starts a Cloud Storage fakeStore serving the token endpoint a key's
// token_uri names — at "/token" — the JSON API listing a bucket, in one page,
// with its noncurrent generations when asked, asking for an object and deleting a
// generation of one, and the XML API reading one, whole or by range. The token it
// issues for an assertion is "token-for-<email>", the email being the assertion's
// issuer, so that a request's Authorization tells which key it was authorized
// with.
func newFakeGCS(t *testing.T) *fakeStore {
	t.Helper()

	return newFakeStore(t, func(store *fakeStore, rw http.ResponseWriter, req *http.Request, status int) {
		switch {
		case req.URL.Path == "/token":
			issuer, err := assertionIssuer(req.FormValue("assertion"))
			if err != nil {
				t.Errorf("the token request carries no readable assertion: %v", err)
				rw.WriteHeader(http.StatusBadRequest)
				return
			}

			rw.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(rw, `{"access_token":"token-for-%s","token_type":"Bearer","expires_in":3600}`, issuer)
		case req.Method == http.MethodDelete && strings.HasPrefix(req.URL.Path, gcsObjectPath):
			deleteGCS(store, rw, req, status)
		case strings.HasPrefix(req.URL.Path, "/storage/v1/"):
			listGCS(store, rw, req, status)
		default:
			// The XML API reads an object at /<bucket>/<key>.
			_, key, _ := strings.Cut(strings.TrimPrefix(req.URL.Path, "/"), "/")
			store.read(rw, req, func() {
				readGCS(store, rw, req, key, status)
			})
		}
	})
}

// gcsObject is an object as the JSON API lists it.
type gcsObject struct {
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	Bucket     string `json:"bucket"`
	Generation string `json:"generation"`
	Size       string `json:"size"`
	Updated    string `json:"updated"`
	MD5Hash    string `json:"md5Hash,omitempty"`
	ETag       string `json:"etag,omitempty"`
}

// listGCS answers a JSON API request: a listing, with every object under its
// prefix, and the noncurrent generations the store keeps when it asks for
// versions, or a request for one object, which is Exists asking for a blob, which
// the fake never holds.
func listGCS(store *fakeStore, rw http.ResponseWriter, req *http.Request, status int) {
	if strings.Contains(req.URL.Path, "/o/") {
		writeGCSJSONError(rw, http.StatusNotFound)
		return
	}

	if status != http.StatusOK {
		writeGCSJSONError(rw, status)
		return
	}

	prefix := req.URL.Query().Get("prefix")

	items := []gcsObject{}
	for _, key := range store.keys(prefix) {
		content, _ := store.blob(key)
		sum := md5.Sum([]byte(content))

		items = append(items, gcsObject{
			Kind:       "storage#object",
			Name:       key,
			Bucket:     "my-bucket",
			Generation: gcsLiveGeneration,
			Size:       strconv.Itoa(len(content)),
			Updated:    fakeModTime.Format(time.RFC3339),
			MD5Hash:    base64.StdEncoding.EncodeToString(sum[:]),
			ETag:       gcsETag(content),
		})
	}

	if req.URL.Query().Get("versions") == "true" {
		for _, v := range store.kept(prefix) {
			items = append(items, gcsObject{
				Kind:       "storage#object",
				Name:       v.key,
				Bucket:     "my-bucket",
				Generation: v.id,
				Size:       "0",
				Updated:    fakeModTime.Format(time.RFC3339),
			})
		}
	}

	body, err := json.Marshal(map[string]any{"kind": "storage#objects", "items": items})
	if err != nil {
		rw.WriteHeader(http.StatusInternalServerError)
		return
	}

	rw.Header().Set("Content-Type", "application/json")
	_, _ = rw.Write(body)
}

// deleteGCS answers a JSON API delete of the generation of the object the path
// names: 204 once deleted, 404 when there is no such generation, and 403 when it
// is held.
func deleteGCS(store *fakeStore, rw http.ResponseWriter, req *http.Request, status int) {
	if status != http.StatusOK {
		writeGCSJSONError(rw, status)
		return
	}

	name := strings.TrimPrefix(req.URL.Path, gcsObjectPath)

	var answer fakeDelete
	if generation := req.URL.Query().Get("generation"); generation == gcsLiveGeneration {
		answer = store.deleteCurrent(name, generation)
	} else {
		answer = store.deleteKept(name, generation, false)
	}

	switch answer {
	case fakeDeleted:
		rw.WriteHeader(http.StatusNoContent)
	case fakeMissing:
		writeGCSJSONError(rw, http.StatusNotFound)
	case fakeRefused:
		writeGCSJSONError(rw, http.StatusForbidden)
	}
}

// writeGCSJSONError answers with status and an error of the JSON API.
func writeGCSJSONError(rw http.ResponseWriter, status int) {
	rw.Header().Set("Content-Type", "application/json")
	rw.WriteHeader(status)
	fmt.Fprintf(rw, `{"error":{"code":%d,"message":"%s"}}`, status, http.StatusText(status))
}

// readGCS answers an XML API read of the object at key, with the range it asks
// for.
func readGCS(store *fakeStore, rw http.ResponseWriter, req *http.Request, key string, status int) {
	if status != http.StatusOK {
		writeGCSError(rw, status, "AccessDenied", "Access denied.")
		return
	}

	content, ok := store.blob(key)
	if !ok {
		writeGCSError(rw, http.StatusNotFound, "NoSuchKey", "The specified key does not exist.")
		return
	}

	rw.Header().Set("Content-Type", "application/octet-stream")
	rw.Header().Set("X-Goog-Generation", "1")
	rw.Header().Set("X-Goog-Metageneration", "1")
	if !writeRange(rw, req, content) {
		writeGCSError(rw, http.StatusRequestedRangeNotSatisfiable, "InvalidRange", "The requested range cannot be satisfied.")
	}
}

// writeGCSError answers with status and an error of the XML API.
func writeGCSError(rw http.ResponseWriter, status int, code, message string) {
	rw.Header().Set("Content-Type", "application/xml")
	rw.WriteHeader(status)
	fmt.Fprintf(rw, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>%s</Message></Error>`, code, message)
}

// gcsETag returns the entity tag Cloud Storage lists an object with, bare: a token
// derived from its content.
func gcsETag(content string) string {
	sum := md5.Sum([]byte(content))
	return "C" + base64.RawStdEncoding.EncodeToString(sum[:6])
}

// assertionIssuer returns the issuer of a JWT assertion, read from its claims
// without checking its signature.
func assertionIssuer(assertion string) (string, error) {
	parts := strings.Split(assertion, ".")
	if len(parts) != 3 {
		return "", fmt.Errorf("want 3 JWT segments, got %d", len(parts))
	}

	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", err
	}

	var claims struct {
		Issuer string `json:"iss"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return "", err
	}

	return claims.Issuer, nil
}

// setHostileGoogleEnv sets every source the Google libraries read credentials,
// an endpoint or a metadata server from to values of their own, which no driver
// of a test names:
//   - Application Default Credentials, a key of another account whose token comes
//     from the decoy;
//   - the emulator and the metadata server, both at the decoy;
//   - a universe domain and the mTLS switch;
//   - client metrics, which would look up both credentials and metadata.
//
// DriverGoogleCloud must follow none of them. STORAGE_EMULATOR_HOST takes the
// library down another path, so a test that wants the default one unsets it
// afterwards.
func setHostileGoogleEnv(t *testing.T) {
	t.Helper()

	decoy := newDecoy(t)
	host := strings.TrimPrefix(decoy.URL, "http://")

	credentials := filepath.Join(t.TempDir(), "credentials.json")
	require.NoError(t, os.WriteFile(credentials,
		[]byte(serviceAccountKey(t, "env@hostile.iam.gserviceaccount.com", decoy.URL+"/token")), 0o600))

	for name, value := range map[string]string{
		"GOOGLE_APPLICATION_CREDENTIALS":           credentials,
		"STORAGE_EMULATOR_HOST":                    host,
		"GCE_METADATA_HOST":                        host,
		"GOOGLE_CLOUD_UNIVERSE_DOMAIN":             "hostile.example",
		"GOOGLE_API_USE_MTLS_ENDPOINT":             "always",
		"GCP_STORAGE_GO_ENABLE_OTEL_METRICS":       "true",
		"GCP_STORAGE_GO_ENABLE_OTEL_DEBUG_METRICS": "true",
	} {
		t.Setenv(name, value)
	}
}

// googleDriver returns a valid DriverGoogleCloud of configServiceAccount reaching
// endpoint — Cloud Storage itself when it is empty — whose token comes from the
// endpoint's "/token".
func googleDriver(t *testing.T, endpoint string) DriverGoogleCloud {
	t.Helper()

	return DriverGoogleCloud{
		CredentialsJSON: serviceAccountKey(t, configServiceAccount, endpoint+"/token"),
		Endpoint:        endpoint,
	}
}
