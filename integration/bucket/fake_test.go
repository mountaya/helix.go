package bucket

import (
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeRequest is what a fakeStore records of a request it answered.
type fakeRequest struct {
	method        string
	path          string
	query         string
	authorization string
}

// fakeModTime is when every blob a fakeStore holds was last modified.
var fakeModTime = time.Date(2024, time.January, 2, 3, 4, 5, 0, time.UTC)

// fakeVersion is what a fakeStore keeps of a blob beside its current content,
// under an id of its own: an earlier version, a delete marker of S3, or a
// snapshot of Blob Storage. A provider lists them with the blobs when it is asked
// for versions.
type fakeVersion struct {
	key      string
	id       string
	marker   bool
	snapshot bool
}

// fakeStore is an httptest server standing for a storage service. It records
// every request, and answers each with what the provider's respond function
// writes for the status the test sets: 200, or the error the test wants the driver
// to see. It holds the blobs a test puts in it, none unless it does.
type fakeStore struct {
	*httptest.Server

	// status is what the next listing, and the next read of a blob, answers.
	status atomic.Int32

	mu       sync.Mutex
	received []fakeRequest

	// blobs are the blobs the store holds, by key, the bucket's name left out.
	blobs map[string]string

	// versions are what the store keeps beside its blobs, in the order they were
	// kept.
	versions []fakeVersion

	// versioned makes a delete of a blob keep its current content as an earlier
	// version, as a Blob Storage container keeping versions does.
	versioned bool

	// held are the versions a delete is refused for, by key and id, as a version
	// under a legal hold is.
	held map[[2]string]bool

	// failing are the versions a batch delete of S3 fails on, by key and id, as S3
	// fails on one with an InternalError another request may get past.
	failing map[[2]string]bool

	// keepOnDelete makes every delete of a version answer that it succeeded,
	// and keep the version: a service whose listings lag behind its deletes looks
	// so.
	keepOnDelete bool

	// redirect, when set, is the URL every request but a token exchange is
	// redirected to with a 307, its path and query appended.
	redirect string

	// beforeRead, when set, runs before a read of a blob's content is answered,
	// with the read's number, the first being 1. It may hold the read there, to
	// give it latency, or answer it itself, and report that it did.
	beforeRead func(n int, rw http.ResponseWriter, req *http.Request) bool

	// reads counts the reads of a blob's content received, inFlight those under
	// way, and peak the most there ever were under way at once.
	reads    int
	inFlight int
	peak     int
}

// newFakeStore starts a fakeStore answering through respond with 200, stopped
// when the test ends. respond is handed the store, whose blobs it serves.
func newFakeStore(t *testing.T, respond func(store *fakeStore, rw http.ResponseWriter, req *http.Request, status int)) *fakeStore {
	t.Helper()

	store := &fakeStore{blobs: map[string]string{}, held: map[[2]string]bool{}, failing: map[[2]string]bool{}}
	store.status.Store(http.StatusOK)
	store.Server = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		store.mu.Lock()
		store.received = append(store.received, fakeRequest{
			method:        req.Method,
			path:          req.URL.Path,
			query:         req.URL.RawQuery,
			authorization: req.Header.Get("Authorization"),
		})
		redirect := store.redirect
		store.mu.Unlock()

		if redirect != "" && req.URL.Path != "/token" {
			http.Redirect(rw, req, redirect+req.URL.RequestURI(), http.StatusTemporaryRedirect)
			return
		}

		respond(store, rw, req, int(store.status.Load()))
	}))
	t.Cleanup(store.Close)

	return store
}

// requests returns the requests answered so far whose path starts with prefix.
func (store *fakeStore) requests(prefix string) []fakeRequest {
	store.mu.Lock()
	defer store.mu.Unlock()

	var found []fakeRequest
	for _, req := range store.received {
		if strings.HasPrefix(req.path, prefix) {
			found = append(found, req)
		}
	}

	return found
}

// put stores content as the blob at key.
func (store *fakeStore) put(key, content string) {
	store.mu.Lock()
	defer store.mu.Unlock()

	store.blobs[key] = content
}

// blob returns the content of the blob at key, and whether there is one.
func (store *fakeStore) blob(key string) (string, bool) {
	store.mu.Lock()
	defer store.mu.Unlock()

	content, ok := store.blobs[key]
	return content, ok
}

// keys returns the keys of the blobs under prefix, sorted as a provider lists
// them.
func (store *fakeStore) keys(prefix string) []string {
	store.mu.Lock()
	defer store.mu.Unlock()

	var keys []string
	for _, key := range slices.Sorted(maps.Keys(store.blobs)) {
		if strings.HasPrefix(key, prefix) {
			keys = append(keys, key)
		}
	}

	return keys
}

// keep keeps v beside the store's blobs.
func (store *fakeStore) keep(v fakeVersion) {
	store.mu.Lock()
	defer store.mu.Unlock()

	store.versions = append(store.versions, v)
}

// kept returns what the store keeps beside its blobs under prefix, sorted by key
// as a provider lists them, then in the order they were kept.
func (store *fakeStore) kept(prefix string) []fakeVersion {
	store.mu.Lock()
	defer store.mu.Unlock()

	var found []fakeVersion
	for _, v := range store.versions {
		if strings.HasPrefix(v.key, prefix) {
			found = append(found, v)
		}
	}

	slices.SortStableFunc(found, func(a, b fakeVersion) int { return strings.Compare(a.key, b.key) })
	return found
}

// hold makes a delete of the version id of key refused.
func (store *fakeStore) hold(key, id string) {
	store.mu.Lock()
	defer store.mu.Unlock()

	store.held[[2]string{key, id}] = true
}

// failOn makes a batch delete of S3 fail on the version id of key.
func (store *fakeStore) failOn(key, id string) {
	store.mu.Lock()
	defer store.mu.Unlock()

	store.failing[[2]string{key, id}] = true
}

// fails reports whether a batch delete of S3 fails on the version id of key.
func (store *fakeStore) fails(key, id string) bool {
	store.mu.Lock()
	defer store.mu.Unlock()

	return store.failing[[2]string{key, id}]
}

// setVersioned sets fakeStore.versioned.
func (store *fakeStore) setVersioned() {
	store.mu.Lock()
	defer store.mu.Unlock()

	store.versioned = true
}

// isVersioned reports fakeStore.versioned.
func (store *fakeStore) isVersioned() bool {
	store.mu.Lock()
	defer store.mu.Unlock()

	return store.versioned
}

// isCurrent reports whether the blob at key has a current version: whether the
// store holds it, in a store keeping versions.
func (store *fakeStore) isCurrent(key string) bool {
	store.mu.Lock()
	defer store.mu.Unlock()

	_, ok := store.blobs[key]
	return ok && store.versioned
}

// hasSnapshots reports whether the store keeps a snapshot of the blob at key.
func (store *fakeStore) hasSnapshots(key string) bool {
	store.mu.Lock()
	defer store.mu.Unlock()

	return slices.ContainsFunc(store.versions, func(v fakeVersion) bool { return v.key == key && v.snapshot })
}

// dropSnapshots deletes the snapshots of the blob at key, unless the store keeps
// what it deletes.
func (store *fakeStore) dropSnapshots(key string) {
	store.mu.Lock()
	defer store.mu.Unlock()

	if !store.keepOnDelete {
		store.versions = slices.DeleteFunc(store.versions, func(v fakeVersion) bool { return v.key == key && v.snapshot })
	}
}

// keepDeleted sets fakeStore.keepOnDelete.
func (store *fakeStore) keepDeleted() {
	store.mu.Lock()
	defer store.mu.Unlock()

	store.keepOnDelete = true
}

// redirectTo sets fakeStore.redirect.
func (store *fakeStore) redirectTo(url string) {
	store.mu.Lock()
	defer store.mu.Unlock()

	store.redirect = url
}

// fakeDelete is what a fakeStore answers a delete of one version with.
type fakeDelete int

const (
	fakeDeleted fakeDelete = iota
	fakeMissing
	fakeRefused
)

// deleteKept deletes the version id of key that the store keeps beside its
// blobs, a snapshot when snapshot is set: refused when it is held, kept when the
// store keeps what it deletes, and missing when there is none.
func (store *fakeStore) deleteKept(key, id string, snapshot bool) fakeDelete {
	store.mu.Lock()
	defer store.mu.Unlock()

	if store.held[[2]string{key, id}] {
		return fakeRefused
	}

	i := slices.IndexFunc(store.versions, func(v fakeVersion) bool {
		return v.key == key && v.id == id && v.snapshot == snapshot
	})
	if i < 0 {
		return fakeMissing
	}

	if !store.keepOnDelete {
		store.versions = slices.Delete(store.versions, i, i+1)
	}

	return fakeDeleted
}

// deleteCurrent deletes the current content of the blob at key, which id names:
// refused when it is held, kept when the store keeps what it deletes, and missing
// when there is none. A store keeping versions keeps it as an earlier version,
// under id.
func (store *fakeStore) deleteCurrent(key, id string) fakeDelete {
	store.mu.Lock()
	defer store.mu.Unlock()

	if store.held[[2]string{key, id}] {
		return fakeRefused
	}

	if _, ok := store.blobs[key]; !ok {
		return fakeMissing
	}

	if !store.keepOnDelete {
		delete(store.blobs, key)
		if store.versioned {
			store.versions = append(store.versions, fakeVersion{key: key, id: id})
		}
	}

	return fakeDeleted
}

// onRead sets what runs before a read of a blob's content is answered: see
// fakeStore.beforeRead.
func (store *fakeStore) onRead(fn func(n int, rw http.ResponseWriter, req *http.Request) bool) {
	store.mu.Lock()
	defer store.mu.Unlock()

	store.beforeRead = fn
}

// read runs one read of a blob's content: it counts it, runs beforeRead and,
// unless beforeRead answered it, answers it through answer.
func (store *fakeStore) read(rw http.ResponseWriter, req *http.Request, answer func()) {
	store.mu.Lock()
	store.reads++
	n := store.reads
	store.inFlight++
	store.peak = max(store.peak, store.inFlight)
	before := store.beforeRead
	store.mu.Unlock()

	defer func() {
		store.mu.Lock()
		store.inFlight--
		store.mu.Unlock()
	}()

	if before != nil && before(n, rw, req) {
		return
	}

	answer()
}

// readCounts returns how many reads of a blob's content the store received, and
// the most it had under way at once.
func (store *fakeStore) readCounts() (total, peak int) {
	store.mu.Lock()
	defer store.mu.Unlock()

	return store.reads, store.peak
}

// byteRange returns the part of a blob of size bytes that the Range header value
// asks for, as its first and last byte, and the status a storage service answers
// it with: 200 when it asks for none, the whole blob; 206 for a range starting
// within the blob, its last byte cut to the blob's; 416 for one starting past it.
func byteRange(value string, size int) (first, last, status int) {
	spec, ok := strings.CutPrefix(value, "bytes=")
	if !ok {
		return 0, size - 1, http.StatusOK
	}

	from, to, _ := strings.Cut(spec, "-")
	first, _ = strconv.Atoi(from)
	if first >= size {
		return 0, 0, http.StatusRequestedRangeNotSatisfiable
	}

	last = size - 1
	if end, err := strconv.Atoi(to); err == nil && end < last {
		last = end
	}

	return first, last, http.StatusPartialContent
}

// rangeHeader returns the range a read asks for: in x-ms-range, where Blob
// Storage's client moves it, or in Range, where every other provider's sends it.
func rangeHeader(req *http.Request) string {
	if value := req.Header.Get("x-ms-range"); value != "" {
		return value
	}

	return req.Header.Get("Range")
}

// writeRange answers a read of content with what byteRange makes of the
// request's range (rangeHeader), as status 200 or 206, along with the headers
// every provider sends: its length, its range for a 206, and when it was
// modified. A 416 is left to the caller, every provider answering it in its own
// words, and reported false.
func writeRange(rw http.ResponseWriter, req *http.Request, content string) bool {
	first, last, status := byteRange(rangeHeader(req), len(content))
	if status == http.StatusRequestedRangeNotSatisfiable {
		return false
	}

	part := content[first : last+1]

	rw.Header().Set("Content-Length", strconv.Itoa(len(part)))
	rw.Header().Set("Last-Modified", fakeModTime.Format(http.TimeFormat))
	if status == http.StatusPartialContent {
		rw.Header().Set("Content-Range", "bytes "+strconv.Itoa(first)+"-"+strconv.Itoa(last)+"/"+strconv.Itoa(len(content)))
	}

	rw.WriteHeader(status)
	_, _ = rw.Write([]byte(part))

	return true
}

// newDecoy starts a server standing for wherever a request must never go: the
// endpoint, the token service or the metadata server a hostile environment
// names, or where a storage service redirects a request. Any request reaching it
// fails the test, since a driver must follow neither.
func newDecoy(t *testing.T) *httptest.Server {
	t.Helper()

	decoy := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		t.Errorf("a request reached a decoy: %s %s", req.Method, req.URL.Path)
		rw.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(decoy.Close)

	return decoy
}
