package objects_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/baseveo/baseveo-storage/internal/objects"
)

func withRange(headers map[string]string, value string) map[string]string {
	all := map[string]string{"Range": value}
	maps.Copy(all, headers)
	return all
}

func TestARefusedRangeIsReportedLikeEveryOtherError(t *testing.T) {
	const invalid = "the Range header is not valid: expected bytes=first-last, bytes=first- or bytes=-length"
	tests := []struct {
		name          string
		value         string
		message       string
		expectedRange string
	}{
		{name: "past the end", value: "bytes=10-", message: "the requested range starts after the end of the file", expectedRange: "bytes */10"},
		{name: "several, all past the end", value: "bytes=10-12,20-", message: "the requested range starts after the end of the file", expectedRange: "bytes */10"},
		{name: "reversed", value: "bytes=9-2", message: invalid},
		{name: "malformed", value: "bytes=abc", message: invalid},
		{name: "other unit", value: "lines=1-2", message: invalid},
	}
	targets := []struct {
		name    string
		target  string
		headers map[string]string
	}{
		{name: "private file", target: "/object/avatars/me.txt?download", headers: aliceHeaders},
		{name: "public file", target: "/public/logos/me.txt?download"},
	}

	for _, target := range targets {
		for _, test := range tests {
			t.Run(target.name+", "+test.name, func(t *testing.T) {
				server := newTestServer()
				server.upload(t, "/object/avatars/me.txt", "0123456789")
				server.upload(t, "/object/logos/me.txt", "0123456789")

				recorder := server.send(t, http.MethodGet, target.target, nil, withRange(target.headers, test.value))

				assert.Equal(t, http.StatusRequestedRangeNotSatisfiable, recorder.Code)
				assert.Equal(t, detailedError{Error: "range_not_satisfiable", Parameter: "Range", Message: test.message}, decodeError(t, recorder))
				assert.Equal(t, test.expectedRange, recorder.Header().Get("Content-Range"))
				// The error is neither the file to save nor something to keep in a cache.
				for _, header := range []string{"Content-Disposition", "Cache-Control", "ETag", "Last-Modified"} {
					assert.Empty(t, recorder.Header().Get(header), header)
				}
			})
		}
	}
}

func TestARangeOnAFileTheCallerCannotSeeRevealsNothing(t *testing.T) {
	server := newTestServer()
	server.upload(t, "/object/avatars/me.txt", "0123456789")

	recorder := server.send(t, http.MethodGet, "/public/avatars/me.txt", nil, withRange(nil, "bytes=10-"))

	assert.Equal(t, http.StatusNotFound, recorder.Code)
	assert.Equal(t, "not_found", decodeError(t, recorder).Error)
	assert.Empty(t, recorder.Header().Get("Content-Range"))
}

// Over a real connection, where net/http checks the length and the body of each answer.
func TestRangesOverHTTP(t *testing.T) {
	server := newTestServer()
	server.upload(t, "/object/logos/me.txt", "0123456789")
	listener := httptest.NewServer(server.router)
	defer listener.Close()
	tests := []struct {
		name           string
		method         string
		value          string
		expectedStatus int
		expectedBody   string
	}{
		{name: "whole file", method: http.MethodGet, expectedStatus: http.StatusOK, expectedBody: "0123456789"},
		{name: "range", method: http.MethodGet, value: "bytes=-3", expectedStatus: http.StatusPartialContent, expectedBody: "789"},
		{name: "refused", method: http.MethodGet, value: "bytes=10-", expectedStatus: http.StatusRequestedRangeNotSatisfiable, expectedBody: `{"error":"range_not_satisfiable"`},
		{name: "precondition without a body", method: http.MethodHead, expectedStatus: http.StatusPreconditionFailed},
		{name: "refused without a body", method: http.MethodHead, value: "bytes=10-", expectedStatus: http.StatusRequestedRangeNotSatisfiable},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request, err := http.NewRequestWithContext(t.Context(), test.method, listener.URL+"/public/logos/me.txt", nil)
			require.NoError(t, err)
			if test.value != "" {
				request.Header.Set("Range", test.value)
			}
			if test.expectedStatus == http.StatusPreconditionFailed {
				request.Header.Set("If-Match", `"other"`)
			}

			response, err := listener.Client().Do(request)
			require.NoError(t, err)
			defer func() { _ = response.Body.Close() }()
			body, err := io.ReadAll(response.Body)

			require.NoError(t, err)
			assert.Equal(t, test.expectedStatus, response.StatusCode)
			assert.True(t, strings.HasPrefix(string(body), test.expectedBody), string(body))
			if test.expectedBody == "" {
				assert.Empty(t, string(body))
			}
		})
	}
}

func TestAFailedPreconditionIsReportedLikeEveryOtherError(t *testing.T) {
	const longAgo = "Mon, 01 Jan 1990 00:00:00 GMT"
	tests := []struct {
		name     string
		headers  map[string]string
		expected detailedError
	}{
		{
			name: "other contents", headers: map[string]string{"If-Match": `"other"`},
			expected: detailedError{Error: "precondition_failed", Parameter: "If-Match", Message: "the file does not have the expected ETag"},
		},
		{
			name: "modified since", headers: map[string]string{"If-Unmodified-Since": longAgo},
			expected: detailedError{Error: "precondition_failed", Parameter: "If-Unmodified-Since", Message: "the file was modified after the given date"},
		},
		{
			name: "both", headers: map[string]string{"If-Match": `"other"`, "If-Unmodified-Since": longAgo},
			expected: detailedError{Error: "precondition_failed", Parameter: "If-Match", Message: "the file does not have the expected ETag"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := newTestServer()
			server.upload(t, "/object/logos/me.txt", "0123456789")

			recorder := server.send(t, http.MethodGet, "/public/logos/me.txt?download", nil, test.headers)

			assert.Equal(t, http.StatusPreconditionFailed, recorder.Code)
			assert.Equal(t, test.expected, decodeError(t, recorder))
			assert.Equal(t, "application/json", recorder.Header().Get("Content-Type"))
			assert.Empty(t, recorder.Header().Get("Content-Disposition"))
			assert.Empty(t, recorder.Header().Get("Cache-Control"))
			// The client learns which contents are there now.
			assert.NotEmpty(t, recorder.Header().Get("ETag"))
		})
	}
}

func TestAMetPreconditionSendsTheFile(t *testing.T) {
	server := newTestServer()
	server.upload(t, "/object/logos/me.txt", "0123456789")
	etag := server.send(t, http.MethodGet, "/public/logos/me.txt", nil, nil).Header().Get("ETag")

	matching := server.send(t, http.MethodGet, "/public/logos/me.txt", nil, map[string]string{"If-Match": etag})
	unchanged := server.send(t, http.MethodGet, "/public/logos/me.txt", nil, map[string]string{"If-None-Match": etag})

	assert.Equal(t, http.StatusOK, matching.Code)
	assert.Equal(t, "0123456789", matching.Body.String())
	assert.Equal(t, http.StatusNotModified, unchanged.Code)
	assert.Empty(t, unchanged.Body.String())
	assert.NotEmpty(t, unchanged.Header().Get("Cache-Control"))
}

// unreadableFiles opens files whose size cannot be read, like a disk that fails.
type unreadableFiles struct{ *memoryFiles }

type unreadableFile struct{ io.ReadSeekCloser }

func (unreadableFiles) Open(context.Context, string) (io.ReadSeekCloser, error) {
	return unreadableFile{}, nil
}

func (unreadableFile) Seek(int64, int) (int64, error) {
	return 0, errors.New("input/output error")
}

func (unreadableFile) Close() error { return nil }

func TestADiskErrorIsLoggedAndHiddenFromTheClient(t *testing.T) {
	var logs bytes.Buffer
	metadata, files := newMemoryMetadata(), newMemoryFiles()
	service := objects.NewService(objects.Dependencies{
		Metadata: metadata, Files: unreadableFiles{files}, NewFileID: sequentialFileIDs(), NewSecret: sequentialSecrets(),
		SigningSecret: []byte("a gateway secret of at least thirty-two bytes"), MaxFileSize: serviceMaxFileSize,
		Now: (&testClock{now: uploadedAt}).Now, Logger: discarded,
	})
	server := testServer{router: objects.NewHandler(service, maxFileSize, slog.New(slog.NewTextHandler(&logs, nil))).Routes(), metadata: metadata, files: files}
	server.upload(t, "/object/logos/me.txt", "0123456789")

	recorder := server.send(t, http.MethodGet, "/public/logos/me.txt?download", nil, nil)

	assert.Equal(t, http.StatusInternalServerError, recorder.Code)
	assert.Equal(t, detailedError{Error: "internal_error", Message: "internal error"}, decodeError(t, recorder))
	assert.Empty(t, recorder.Header().Get("Content-Disposition"))
	assert.Contains(t, logs.String(), "request failed")
	assert.Contains(t, logs.String(), "path=/public/logos/me.txt")
}
