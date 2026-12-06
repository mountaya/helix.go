package bucket

import (
	"io"
	"net/http"
	"strconv"
	"sync"
	"testing"

	"github.com/mountaya/helix.go/errorstack"
	"github.com/mountaya/helix.go/service/servicetest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// rangeBlob is the content of the blob the range tests read: ten bytes, each the
// digit of its offset.
const rangeBlob = "0123456789"

// rangeCase is one ReadRange of rangeBlob, and what it must return: want, or an
// error wrapping err.
type rangeCase struct {
	name   string
	offset int64
	length int64
	want   string
	err    error
}

// rangeCases are the ranges every driver is read with. A range ending past the
// blob is refused from the size the provider sends back; one starting past it,
// by the provider itself, which a cloud driver must recognise.
var rangeCases = []rangeCase{
	{name: "inside the blob", offset: 2, length: 3, want: "234"},
	{name: "the whole blob", offset: 0, length: 10, want: rangeBlob},
	{name: "the last byte", offset: 9, length: 1, want: "9"},
	{name: "ending past the end", offset: 8, length: 5, err: ErrOutOfRange},
	{name: "starting at the end", offset: 10, length: 1, err: ErrOutOfRange},
	{name: "starting past the end", offset: 20, length: 4, err: ErrOutOfRange},
}

// connectFake connects a Bucket to store through cfg, with the telemetry
// recorded.
func connectFake(t *testing.T, cfg Config) (Bucket, *servicetest.Recorder) {
	t.Helper()

	svc, rec := servicetest.New(t)

	b, err := Connect(t.Context(), svc, cfg)
	require.NoError(t, err)

	return b, rec
}

// connectS3 connects a Bucket to the S3 fake store, named my-bucket, with
// whatever else cfg sets.
func connectS3(t *testing.T, store *fakeStore, cfg Config) (Bucket, *servicetest.Recorder) {
	t.Helper()

	cfg.Bucket = "my-bucket"
	cfg.Driver = s3Driver(store.URL)

	return connectFake(t, cfg)
}

// attributeOf returns the value of key on span, and whether it is set.
func attributeOf(span sdktrace.ReadOnlySpan, key attribute.Key) (attribute.Value, bool) {
	for _, attr := range span.Attributes() {
		if attr.Key == key {
			return attr.Value, true
		}
	}

	return attribute.Value{}, false
}

// assertRangeCase reads tc's range of the blob at key through b, and asserts what
// came back.
func assertRangeCase(t *testing.T, b Bucket, key string, tc rangeCase) {
	t.Helper()

	data, err := b.ReadRange(t.Context(), key, tc.offset, tc.length)
	if tc.err != nil {
		require.ErrorIs(t, err, tc.err, "ReadRange(%q, %d, %d)", key, tc.offset, tc.length)
		assert.Nil(t, data)
		assert.Contains(t, err.Error(), "bytes at offset "+strconv.FormatInt(tc.offset, 10))

		return
	}

	require.NoError(t, err, "ReadRange(%q, %d, %d)", key, tc.offset, tc.length)
	assert.Equal(t, tc.want, string(data))
}

func TestReadRange_Local(t *testing.T) {
	b, rec := connectLocal(t, Config{Subfolder: "archives"})
	require.NoError(t, b.Write(t.Context(), "blob", []byte(rangeBlob), nil))

	for _, tc := range rangeCases {
		t.Run(tc.name, func(t *testing.T) {
			assertRangeCase(t, b, "blob", tc)
		})
	}

	// The local driver knows the size of the file even for a range starting past
	// its end, and says it.
	_, err := b.ReadRange(t.Context(), "blob", 20, 4)
	assert.EqualError(t, err, "blob range of 4 bytes at offset 20 is past the end of the blob, 10 bytes long")

	_, err = b.ReadRange(t.Context(), "missing", 0, 1)
	assert.True(t, IsNotFound(err), "ReadRange(missing) err=%v", err)

	// Every range read is one operation, and carries its key.
	var spans int
	for _, span := range rec.Spans() {
		if span.Name() != "Bucket: ReadRange" {
			continue
		}

		spans++
		_, ok := attributeOf(span, attrKeyKey)
		assert.True(t, ok, "a ReadRange span carries no bucket.key")
	}

	assert.Equal(t, len(rangeCases)+2, spans)
}

// TestReadRange_EachCloudDriver reads the same ranges through every cloud driver,
// so that each one's way of refusing a range past the end — S3's and Cloud
// Storage's 416, Blob Storage's InvalidRange — is recognised as ErrOutOfRange,
// and each one is sent a range rather than asked for the whole blob.
func TestReadRange_EachCloudDriver(t *testing.T) {
	for _, cloud := range cloudCases() {
		t.Run(cloud.name, func(t *testing.T) {
			store := cloud.fake(t)
			store.put("blob", rangeBlob)

			var (
				mu     sync.Mutex
				ranges []string
			)
			store.onRead(func(_ int, _ http.ResponseWriter, req *http.Request) bool {
				mu.Lock()
				ranges = append(ranges, rangeHeader(req))
				mu.Unlock()

				return false
			})

			b, _ := connectFake(t, cloud.config(t, store.URL))

			for _, tc := range rangeCases {
				t.Run(tc.name, func(t *testing.T) {
					assertRangeCase(t, b, "blob", tc)
				})
			}

			_, err := b.ReadRange(t.Context(), "missing", 0, 1)
			assert.True(t, IsNotFound(err), "ReadRange(missing) err=%v", err)

			mu.Lock()
			defer mu.Unlock()

			require.NotEmpty(t, ranges)
			assert.Equal(t, "bytes=2-4", ranges[0])
		})
	}
}

// TestReadRange_OutcomeAndSpan pins what a range read records: an answer, a
// missing blob included, is an "ok" outcome with no error on the span, while a
// range past the end is a failure, recorded as one.
func TestReadRange_OutcomeAndSpan(t *testing.T) {
	b, rec := connectLocal(t, Config{})
	require.NoError(t, b.Write(t.Context(), "blob", []byte(rangeBlob), nil))

	_, err := b.ReadRange(t.Context(), "blob", 0, 4)
	require.NoError(t, err)

	_, err = b.ReadRange(t.Context(), "missing", 0, 4)
	require.True(t, IsNotFound(err))

	_, err = b.ReadRange(t.Context(), "blob", 8, 4)
	require.ErrorIs(t, err, ErrOutOfRange)

	var statuses []codes.Code
	for _, span := range rec.Spans() {
		if span.Name() == "Bucket: ReadRange" {
			statuses = append(statuses, span.Status().Code)
		}
	}

	assert.Equal(t, []codes.Code{codes.Unset, codes.Unset, codes.Error}, statuses)
	assert.Equal(t, []string{"ReadRange=error", "ReadRange=ok", "Write=ok"}, outcomes(t, rec))
}

// TestReadRange_InvalidArguments pins that a range that is not one is refused
// before anything is sent, with an entry per argument.
func TestReadRange_InvalidArguments(t *testing.T) {
	store := newFakeS3(t)
	store.put("blob", rangeBlob)

	b, rec := connectS3(t, store, Config{})

	testcases := []struct {
		name   string
		offset int64
		length int64
		paths  [][]any
	}{
		{name: "negative offset", offset: -1, length: 1, paths: [][]any{{"offset"}}},
		{name: "zero length", offset: 0, length: 0, paths: [][]any{{"length"}}},
		{name: "negative length and offset", offset: -1, length: -1, paths: [][]any{{"offset"}, {"length"}}},
		{name: "end overflowing an int64", offset: 2, length: 1<<63 - 2, paths: [][]any{{"length"}}},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			data, err := b.ReadRange(t.Context(), "blob", tc.offset, tc.length)
			assert.Nil(t, data)

			entries := errorstack.EntriesOf(err)
			require.Len(t, entries, len(tc.paths), "err=%v", err)
			for i, entry := range entries {
				assert.Equal(t, tc.paths[i], entry.Path)
				assert.Equal(t, errorstack.CodeValidationFailed, entry.Extensions["code"])
			}
		})
	}

	reads, _ := store.readCounts()
	assert.Zero(t, reads, "an invalid range reached the store")

	for _, span := range rec.Spans() {
		if span.Name() == "Bucket: ReadRange" {
			assert.Equal(t, codes.Error, span.Status().Code)
		}
	}
}

// TestReadRange_ShortRead pins that a blob holding the range, but answering with
// fewer bytes than it asked for, is ErrShortRead: a transfer cut short, a
// provider answering less than the range, and one answering nothing at all.
func TestReadRange_ShortRead(t *testing.T) {
	testcases := []struct {
		name       string
		answer     func(rw http.ResponseWriter)
		text       string
		unexpected bool
	}{
		{
			// The length declared is the range's, and the connection closes after
			// half of it.
			name: "transfer cut short",
			answer: func(rw http.ResponseWriter) {
				rw.Header().Set("Content-Length", "4")
				rw.Header().Set("Content-Range", "bytes 2-5/10")
				rw.WriteHeader(http.StatusPartialContent)
				_, _ = rw.Write([]byte("23"))
			},
			text:       "blob range of 4 bytes at offset 2 read short: 2 bytes arrived",
			unexpected: true,
		},
		{
			name: "fewer bytes than the range",
			answer: func(rw http.ResponseWriter) {
				rw.Header().Set("Content-Length", "3")
				rw.Header().Set("Content-Range", "bytes 2-4/10")
				rw.WriteHeader(http.StatusPartialContent)
				_, _ = rw.Write([]byte("234"))
			},
			text:       "blob range of 4 bytes at offset 2 read short: 3 bytes arrived",
			unexpected: true,
		},
		{
			name: "no byte at all",
			answer: func(rw http.ResponseWriter) {
				rw.Header().Set("Content-Length", "0")
				rw.Header().Set("Content-Range", "bytes 2-5/10")
				rw.WriteHeader(http.StatusPartialContent)
			},
			text: "blob range of 4 bytes at offset 2 read short: 0 bytes arrived",
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeS3(t)
			store.put("blob", rangeBlob)
			store.onRead(func(_ int, rw http.ResponseWriter, _ *http.Request) bool {
				tc.answer(rw)
				return true
			})

			b, rec := connectS3(t, store, Config{})

			data, err := b.ReadRange(t.Context(), "blob", 2, 4)
			assert.Nil(t, data)
			require.ErrorIs(t, err, ErrShortRead)
			assert.NotErrorIs(t, err, ErrOutOfRange)
			assert.EqualError(t, err, tc.text)

			// A range read has no end of stream: io.EOF never reaches the caller,
			// while a transfer cut short still says so.
			assert.NotErrorIs(t, err, io.EOF)
			if tc.unexpected {
				assert.ErrorIs(t, err, io.ErrUnexpectedEOF)
			}

			assert.Equal(t, codes.Error, spanNamed(t, rec, "Bucket: ReadRange").Status().Code)
		})
	}
}

// TestReadRange_RangeIgnored pins that a range starting past the first byte,
// answered with the whole blob — a provider or a proxy that drops the range — is
// an error on every cloud driver, rather than the blob's first bytes returned as
// the range's. From the first byte, the whole blob still holds the range.
func TestReadRange_RangeIgnored(t *testing.T) {
	for _, cloud := range cloudCases() {
		t.Run(cloud.name, func(t *testing.T) {
			store := cloud.fake(t)
			store.put("blob", rangeBlob)
			store.onRead(func(_ int, rw http.ResponseWriter, _ *http.Request) bool {
				rw.Header().Set("Content-Length", strconv.Itoa(len(rangeBlob)))
				rw.Header().Set("Last-Modified", fakeModTime.Format(http.TimeFormat))
				rw.WriteHeader(http.StatusOK)
				_, _ = rw.Write([]byte(rangeBlob))

				return true
			})

			b, rec := connectFake(t, cloud.config(t, store.URL))

			data, err := b.ReadRange(t.Context(), "blob", 2, 3)
			require.Error(t, err)
			assert.Nil(t, data, "the blob's first bytes were returned as the range")
			assert.NotErrorIs(t, err, ErrShortRead)
			assert.NotErrorIs(t, err, ErrOutOfRange)

			data, err = b.ReadRange(t.Context(), "blob", 0, 3)
			require.NoError(t, err)
			assert.Equal(t, "012", string(data))

			assert.Equal(t, []string{"ReadRange=error", "ReadRange=ok"}, outcomes(t, rec))
		})
	}
}

// TestReadRange_Failure pins that a read the store refuses returns the driver's
// error, recorded as a failure, and is neither of the range errors.
func TestReadRange_Failure(t *testing.T) {
	store := newFakeS3(t)
	store.put("blob", rangeBlob)

	b, rec := connectS3(t, store, Config{})
	store.status.Store(http.StatusForbidden)

	_, err := b.ReadRange(t.Context(), "blob", 0, 4)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrShortRead)
	assert.NotErrorIs(t, err, ErrOutOfRange)
	assert.False(t, IsNotFound(err))
	assert.Contains(t, err.Error(), "AccessDenied")

	assert.Equal(t, codes.Error, spanNamed(t, rec, "Bucket: ReadRange").Status().Code)
	assert.Equal(t, []string{"ReadRange=error"}, outcomes(t, rec))
}
