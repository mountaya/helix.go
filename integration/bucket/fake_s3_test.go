package bucket

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"html"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// fakeS3PageSize is the most keys one listing of newFakeS3 holds, whatever the
// request asks for, so that a test of pagination needs only a few blobs.
const fakeS3PageSize = 2

// s3NullVersion is the version id S3 lists an object with in a bucket that keeps
// no versions, which is how the fake lists every blob it holds.
const s3NullVersion = "null"

// newFakeS3 starts an S3-compatible fakeStore, addressed path-style, answering
// the requests a Bucket makes: listing the bucket, a page of fakeS3PageSize keys
// at most, listing its versions and deleting a batch of them, asking for a blob
// (HEAD), and reading one, whole or by range.
func newFakeS3(t *testing.T) *fakeStore {
	t.Helper()

	return newFakeStore(t, func(store *fakeStore, rw http.ResponseWriter, req *http.Request, status int) {
		_, key, _ := strings.Cut(strings.TrimPrefix(req.URL.Path, "/"), "/")

		switch {
		case key == "" && req.Method == http.MethodPost && req.URL.Query().Has("delete"):
			deleteS3Objects(store, rw, req, status)
		case key == "" && req.URL.Query().Has("versions"):
			listS3Versions(store, rw, req, status)
		case key == "":
			listS3(store, rw, req, status)
		case req.Method == http.MethodHead:
			content, ok := store.blob(key)
			if !ok {
				rw.WriteHeader(http.StatusNotFound)
				return
			}

			rw.Header().Set("Content-Length", strconv.Itoa(len(content)))
			rw.Header().Set("Last-Modified", fakeModTime.Format(http.TimeFormat))
			rw.Header().Set("ETag", s3ETag(content))
			rw.WriteHeader(http.StatusOK)
		default:
			store.read(rw, req, func() {
				readS3(store, rw, req, key, status)
			})
		}
	})
}

// listS3 answers a ListObjectsV2 request with the blobs under its prefix, after
// its continuation token, the last key of the page before.
func listS3(store *fakeStore, rw http.ResponseWriter, req *http.Request, status int) {
	if status != http.StatusOK {
		writeS3Error(rw, status)
		return
	}

	query := req.URL.Query()
	keys := store.keys(query.Get("prefix"))
	if token := query.Get("continuation-token"); token != "" {
		keys = slices.DeleteFunc(keys, func(key string) bool { return key <= token })
	}

	maxKeys, err := strconv.Atoi(query.Get("max-keys"))
	if err != nil || maxKeys <= 0 {
		maxKeys = 1000
	}

	page := keys[:min(len(keys), maxKeys, fakeS3PageSize)]
	truncated := len(page) < len(keys)

	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>`)
	b.WriteString(`<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>my-bucket</Name>`)
	fmt.Fprintf(&b, `<KeyCount>%d</KeyCount><MaxKeys>%d</MaxKeys><IsTruncated>%t</IsTruncated>`, len(page), maxKeys, truncated)

	for _, key := range page {
		content, _ := store.blob(key)
		fmt.Fprintf(&b, `<Contents><Key>%s</Key><LastModified>%s</LastModified><ETag>%s</ETag><Size>%d</Size><StorageClass>STANDARD</StorageClass></Contents>`,
			html.EscapeString(key), fakeModTime.Format("2006-01-02T15:04:05.000Z"), html.EscapeString(s3ETag(content)), len(content))
	}

	if truncated {
		fmt.Fprintf(&b, `<NextContinuationToken>%s</NextContinuationToken>`, html.EscapeString(page[len(page)-1]))
	}

	b.WriteString(`</ListBucketResult>`)

	rw.Header().Set("Content-Type", "application/xml")
	fmt.Fprint(rw, b.String())
}

// listS3Versions answers a ListObjectVersions request with what the store holds
// under its prefix, fakeS3PageSize entries at most: each blob as its current
// version, "null", then each earlier version and delete marker the store keeps.
// A truncated listing names no markers to go on from: DeletePrefix lists again
// from the start.
func listS3Versions(store *fakeStore, rw http.ResponseWriter, req *http.Request, status int) {
	if status != http.StatusOK {
		writeS3Error(rw, status)
		return
	}

	prefix := req.URL.Query().Get("prefix")
	modified := fakeModTime.Format("2006-01-02T15:04:05.000Z")

	var entries []string
	for _, key := range store.keys(prefix) {
		content, _ := store.blob(key)
		entries = append(entries, fmt.Sprintf(`<Version><Key>%s</Key><VersionId>%s</VersionId><IsLatest>true</IsLatest>`+
			`<LastModified>%s</LastModified><ETag>%s</ETag><Size>%d</Size><StorageClass>STANDARD</StorageClass></Version>`,
			html.EscapeString(key), s3NullVersion, modified, html.EscapeString(s3ETag(content)), len(content)))
	}

	for _, v := range store.kept(prefix) {
		element := "Version"
		if v.marker {
			element = "DeleteMarker"
		}

		entries = append(entries, fmt.Sprintf(`<%s><Key>%s</Key><VersionId>%s</VersionId><IsLatest>false</IsLatest><LastModified>%s</LastModified></%s>`,
			element, html.EscapeString(v.key), html.EscapeString(v.id), modified, element))
	}

	page := entries[:min(len(entries), fakeS3PageSize)]

	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>`)
	b.WriteString(`<ListVersionsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>my-bucket</Name>`)
	fmt.Fprintf(&b, `<Prefix>%s</Prefix><MaxKeys>%d</MaxKeys><IsTruncated>%t</IsTruncated>`, html.EscapeString(prefix), fakeS3PageSize, len(page) < len(entries))
	b.WriteString(strings.Join(page, ""))
	b.WriteString(`</ListVersionsResult>`)

	rw.Header().Set("Content-Type", "application/xml")
	fmt.Fprint(rw, b.String())
}

// deleteS3Objects answers a DeleteObjects request: each version it names is
// deleted, unless it is held, which is refused with AccessDenied, failing, which
// is answered InternalError, or gone, which is answered NoSuchVersion. A quiet
// request is answered its failures alone.
func deleteS3Objects(store *fakeStore, rw http.ResponseWriter, req *http.Request, status int) {
	if status != http.StatusOK {
		writeS3Error(rw, status)
		return
	}

	var request struct {
		Objects []struct {
			Key       string `xml:"Key"`
			VersionID string `xml:"VersionId"`
		} `xml:"Object"`
		Quiet bool `xml:"Quiet"`
	}

	if err := xml.NewDecoder(req.Body).Decode(&request); err != nil {
		rw.WriteHeader(http.StatusBadRequest)
		return
	}

	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)

	for _, obj := range request.Objects {
		key, version := html.EscapeString(obj.Key), html.EscapeString(obj.VersionID)
		if store.fails(obj.Key, obj.VersionID) {
			fmt.Fprintf(&b, `<Error><Key>%s</Key><VersionId>%s</VersionId><Code>InternalError</Code><Message>We encountered an internal error. Please try again.</Message></Error>`, key, version)
			continue
		}

		var answer fakeDelete
		if obj.VersionID == s3NullVersion {
			answer = store.deleteCurrent(obj.Key, obj.VersionID)
		} else {
			answer = store.deleteKept(obj.Key, obj.VersionID, false)
		}

		switch {
		case answer == fakeRefused:
			fmt.Fprintf(&b, `<Error><Key>%s</Key><VersionId>%s</VersionId><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`, key, version)
		case answer == fakeMissing:
			fmt.Fprintf(&b, `<Error><Key>%s</Key><VersionId>%s</VersionId><Code>NoSuchVersion</Code><Message>The specified version does not exist.</Message></Error>`, key, version)
		case !request.Quiet:
			fmt.Fprintf(&b, `<Deleted><Key>%s</Key><VersionId>%s</VersionId></Deleted>`, key, version)
		}
	}

	b.WriteString(`</DeleteResult>`)

	rw.Header().Set("Content-Type", "application/xml")
	fmt.Fprint(rw, b.String())
}

// readS3 answers a GetObject request for the blob at key, with the range it asks
// for.
func readS3(store *fakeStore, rw http.ResponseWriter, req *http.Request, key string, status int) {
	if status != http.StatusOK {
		writeS3Error(rw, status)
		return
	}

	content, ok := store.blob(key)
	if !ok {
		rw.Header().Set("Content-Type", "application/xml")
		rw.WriteHeader(http.StatusNotFound)
		fmt.Fprint(rw, `<Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message></Error>`)

		return
	}

	rw.Header().Set("ETag", s3ETag(content))
	if !writeRange(rw, req, content) {
		rw.Header().Set("Content-Type", "application/xml")
		rw.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		fmt.Fprint(rw, `<Error><Code>InvalidRange</Code><Message>The requested range is not satisfiable</Message></Error>`)
	}
}

// writeS3Error answers with the error S3 gives a status: a missing bucket for a
// 404, and refused credentials for any other.
func writeS3Error(rw http.ResponseWriter, status int) {
	rw.Header().Set("Content-Type", "application/xml")
	rw.WriteHeader(status)

	if status == http.StatusNotFound {
		fmt.Fprint(rw, `<Error><Code>NoSuchBucket</Code><Message>The specified bucket does not exist</Message></Error>`)
		return
	}

	fmt.Fprint(rw, `<Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`)
}

// s3ETag returns the entity tag S3 gives a blob uploaded whole: the hex MD5 of its
// content, quoted.
func s3ETag(content string) string {
	sum := md5.Sum([]byte(content))
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

// setHostileS3Env sets every source the AWS SDK's default chain reads
// credentials, a region and an endpoint from — the AWS_* variables, a profile,
// and the shared configuration and credentials files — to values of their own,
// which no driver of a test names. The endpoint they name is a decoy: DriverS3
// must follow none of them.
func setHostileS3Env(t *testing.T) {
	t.Helper()

	decoy := newDecoy(t)

	dir := t.TempDir()
	config := filepath.Join(dir, "config")
	credentials := filepath.Join(dir, "credentials")

	require.NoError(t, os.WriteFile(config, []byte(
		"[default]\nregion = ap-south-1\nendpoint_url = "+decoy.URL+"\n"+
			"[profile hostile]\nregion = ap-south-1\nendpoint_url = "+decoy.URL+"\n"), 0o600))
	require.NoError(t, os.WriteFile(credentials, []byte(
		"[default]\naws_access_key_id = from-file\naws_secret_access_key = from-file\n"+
			"[hostile]\naws_access_key_id = from-file\naws_secret_access_key = from-file\n"), 0o600))

	for key, value := range map[string]string{
		"AWS_ACCESS_KEY_ID":           "from-env",
		"AWS_SECRET_ACCESS_KEY":       "from-env",
		"AWS_SESSION_TOKEN":           "from-env",
		"AWS_REGION":                  "us-west-2",
		"AWS_DEFAULT_REGION":          "us-west-2",
		"AWS_PROFILE":                 "hostile",
		"AWS_ENDPOINT_URL":            decoy.URL,
		"AWS_ENDPOINT_URL_S3":         decoy.URL,
		"AWS_CONFIG_FILE":             config,
		"AWS_SHARED_CREDENTIALS_FILE": credentials,
		"AWS_EC2_METADATA_DISABLED":   "true",
	} {
		t.Setenv(key, value)
	}
}

// s3Driver returns a valid DriverS3 reaching endpoint — the provider's own
// when it is empty — signed for eu-west-3 with the key pair "config-key".
func s3Driver(endpoint string) DriverS3 {
	return DriverS3{
		Region:          "eu-west-3",
		Endpoint:        endpoint,
		AccessKeyID:     "config-key",
		SecretAccessKey: "config-secret",
	}
}
