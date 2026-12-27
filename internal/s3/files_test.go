package s3_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/baseveo/baseveo-storage/internal/disk"
	"github.com/baseveo/baseveo-storage/internal/s3"
)

const fileID = "30000000-0000-4000-8000-000000000001"

// remote answers the requests of a store with handler and records them.
type remote struct {
	mutex    sync.Mutex
	requests []string
}

func (remote *remote) seen() []string {
	remote.mutex.Lock()
	defer remote.mutex.Unlock()
	return append([]string(nil), remote.requests...)
}

func newFiles(t *testing.T, handler http.HandlerFunc) (*s3.Files, *remote, string) {
	t.Helper()
	remote := &remote{}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		remote.mutex.Lock()
		query := request.URL.Query()
		query.Del("x-id")
		remote.requests = append(remote.requests, strings.TrimSuffix(request.Method+" "+request.URL.Path+"?"+query.Encode(), "?"))
		remote.mutex.Unlock()
		handler(writer, request)
	}))
	t.Cleanup(server.Close)
	folder := t.TempDir()
	spool, err := disk.New(folder)
	require.NoError(t, err)
	files := s3.New(s3.Settings{
		Endpoint: server.URL, Region: "auto", Bucket: "bucket", Prefix: "one/", AccessKeyID: "test-key", SecretAccessKey: "test-value",
	}, spool)
	files.SetLimits(4, 200*time.Millisecond)
	return files, remote, folder
}

func assertEmpty(t *testing.T, folder string) {
	t.Helper()
	left, err := os.ReadDir(folder)
	require.NoError(t, err)
	assert.Empty(t, left)
}

func TestASmallFileIsSentInOneRequestWithItsChecksum(t *testing.T) {
	var body, checksum string
	files, remote, folder := newFiles(t, func(_ http.ResponseWriter, request *http.Request) {
		content, _ := io.ReadAll(request.Body)
		body, checksum = string(content), request.Header.Get("Content-MD5")
	})

	size, err := files.Write(t.Context(), fileID, strings.NewReader("abcd"))

	require.NoError(t, err)
	assert.Equal(t, int64(4), size)
	assert.Equal(t, "abcd", body)
	assert.Equal(t, "4vxxTEcn7pOV8yTNLn8zHw==", checksum)
	assert.Equal(t, []string{"PUT /bucket/one/" + fileID}, remote.seen())
	assertEmpty(t, folder)
}

func TestAnUploadThatIsNotWholeNeverReachesTheStore(t *testing.T) {
	files, remote, folder := newFiles(t, func(http.ResponseWriter, *http.Request) {})
	broken := errors.New("client gone")

	_, err := files.Write(t.Context(), fileID, io.MultiReader(strings.NewReader("abcdefgh"), readerFunc(func([]byte) (int, error) { return 0, broken })))

	require.ErrorIs(t, err, broken)
	assert.Empty(t, remote.seen())
	assertEmpty(t, folder)
}

type readerFunc func([]byte) (int, error)

func (read readerFunc) Read(buffer []byte) (int, error) { return read(buffer) }

// multipart answers an upload in parts whose part failing is refused, and which then holds stored bytes.
func multipart(failing string, stored int) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		query := request.URL.Query()
		switch {
		case request.Method == http.MethodPost && query.Has("uploads"):
			_, _ = io.WriteString(writer, `<InitiateMultipartUploadResult><UploadId>u1</UploadId></InitiateMultipartUploadResult>`)
		case request.Method == http.MethodPut && query.Get("partNumber") == failing:
			writer.WriteHeader(http.StatusForbidden)
		case request.Method == http.MethodPut:
			_, _ = io.Copy(io.Discard, request.Body)
			writer.Header().Set("ETag", `"part"`)
		case request.Method == http.MethodPost:
			_, _ = io.WriteString(writer, `<CompleteMultipartUploadResult><ETag>"whole"</ETag></CompleteMultipartUploadResult>`)
		case request.Method == http.MethodHead:
			writer.Header().Set("Content-Length", fmt.Sprint(stored))
		case request.Method == http.MethodDelete:
			writer.WriteHeader(http.StatusNoContent)
		}
	}
}

func TestALargeFileIsSentInPartsThenItsSizeIsChecked(t *testing.T) {
	files, remote, _ := newFiles(t, multipart("", 10))
	path := "/bucket/one/" + fileID

	size, err := files.Write(t.Context(), fileID, strings.NewReader("abcdefghij"))

	require.NoError(t, err)
	assert.Equal(t, int64(10), size)
	assert.Equal(t, []string{
		"POST " + path + "?uploads=",
		"PUT " + path + "?partNumber=1&uploadId=u1", "PUT " + path + "?partNumber=2&uploadId=u1", "PUT " + path + "?partNumber=3&uploadId=u1",
		"POST " + path + "?uploadId=u1", "HEAD " + path,
	}, remote.seen())
}

func TestAFailedUploadInPartsIsAbandoned(t *testing.T) {
	tests := []struct {
		name    string
		handler http.HandlerFunc
		message string
	}{
		{name: "a part is refused", handler: multipart("2", 10), message: "send part 2"},
		{name: "the store holds less", handler: multipart("", 9), message: "the store holds 9 bytes instead of 10"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			files, remote, folder := newFiles(t, test.handler)

			_, err := files.Write(t.Context(), fileID, strings.NewReader("abcdefghij"))

			require.ErrorContains(t, err, test.message)
			assert.Contains(t, remote.seen(), "DELETE /bucket/one/"+fileID+"?uploadId=u1")
			assertEmpty(t, folder)
		})
	}
}

func TestAnUploadInPartsIsAbandonedEvenIfTheClientLeaves(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	answer := multipart("", 10)
	files, remote, _ := newFiles(t, func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Query().Get("partNumber") == "2" {
			cancel()
		}
		answer(writer, request)
	})

	_, err := files.Write(ctx, fileID, strings.NewReader("abcdefghij"))

	require.ErrorIs(t, err, context.Canceled)
	assert.Contains(t, remote.seen(), "DELETE /bucket/one/"+fileID+"?uploadId=u1")
}

func TestABusyStoreIsTriedAgainAFewTimes(t *testing.T) {
	files, remote, _ := newFiles(t, func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusServiceUnavailable)
	})

	_, err := files.Write(t.Context(), fileID, strings.NewReader("abcd"))

	require.Error(t, err)
	assert.Len(t, remote.seen(), 3)
	assert.NotContains(t, err.Error(), "test-value")
	assert.NotContains(t, err.Error(), "test-key")
}

// serve sends content as a store does, cutting or holding the first cuts answers after 3 bytes.
func serve(content string, cuts int, hold bool) http.HandlerFunc {
	var mutex sync.Mutex
	return func(writer http.ResponseWriter, request *http.Request) {
		if request.Method == http.MethodHead {
			writer.Header().Set("Content-Length", fmt.Sprint(len(content)))
			return
		}
		mutex.Lock()
		cut := cuts > 0
		cuts--
		mutex.Unlock()
		if !cut {
			http.ServeContent(writer, request, "", time.Time{}, strings.NewReader(content))
			return
		}
		var first int
		_, _ = fmt.Sscanf(request.Header.Get("Range"), "bytes=%d-", &first)
		writer.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", first, len(content)-1, len(content)))
		writer.Header().Set("Content-Length", fmt.Sprint(len(content)-first))
		writer.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(writer, content[first:min(first+3, len(content))])
		_ = http.NewResponseController(writer).Flush()
		if hold {
			<-request.Context().Done()
			return
		}
		panic(http.ErrAbortHandler)
	}
}

func TestADownloadGoesOnAfterTheConnectionBreaks(t *testing.T) {
	for _, hold := range []bool{false, true} {
		t.Run(fmt.Sprintf("store silent %t", hold), func(t *testing.T) {
			files, _, _ := newFiles(t, serve("0123456789", 3, hold))
			file, err := files.Open(t.Context(), fileID)
			require.NoError(t, err)

			content, err := io.ReadAll(file)

			require.NoError(t, err)
			assert.Equal(t, "0123456789", string(content))
			assert.NoError(t, file.Close())
		})
	}
}

func TestAFileCutForGoodIsNeverTakenForAWholeOne(t *testing.T) {
	files, remote, _ := newFiles(t, func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Length", "10")
		if request.Method == http.MethodGet {
			writer.Header().Set("Content-Range", "bytes 0-9/10")
			writer.WriteHeader(http.StatusPartialContent)
			_ = http.NewResponseController(writer).Flush()
			panic(http.ErrAbortHandler)
		}
	})
	file, err := files.Open(t.Context(), fileID)
	require.NoError(t, err)

	content, err := io.ReadAll(file)

	require.ErrorContains(t, err, "read contents at byte 0 of 10")
	assert.Empty(t, content)
	assert.Len(t, remote.seen(), 4)
}

func TestAStoreThatIgnoresTheRangeIsRefused(t *testing.T) {
	files, _, _ := newFiles(t, func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Length", "10")
		_, _ = io.WriteString(writer, "0123456789")
	})
	file, err := files.Open(t.Context(), fileID)
	require.NoError(t, err)
	_, err = file.Seek(4, io.SeekStart)
	require.NoError(t, err)

	_, err = io.ReadAll(file)

	require.ErrorContains(t, err, `instead of "bytes 4-9/10"`)
}

func TestSeekingAsksForNothing(t *testing.T) {
	files, remote, _ := newFiles(t, serve("0123456789", 0, false))
	file, err := files.Open(t.Context(), fileID)
	require.NoError(t, err)

	size, err := file.Seek(0, io.SeekEnd)
	require.NoError(t, err)
	_, err = file.Seek(-3, io.SeekCurrent)
	require.NoError(t, err)
	before := len(remote.seen())
	end, err := io.ReadAll(file)
	require.NoError(t, err)
	_, negative := file.Seek(-1, io.SeekStart)

	assert.Equal(t, int64(10), size)
	assert.Equal(t, 1, before)
	assert.Equal(t, "789", string(end))
	assert.Error(t, negative)
}

func TestAMissingFileDoesNotExist(t *testing.T) {
	files, _, _ := newFiles(t, func(writer http.ResponseWriter, _ *http.Request) { writer.WriteHeader(http.StatusNotFound) })

	_, err := files.Open(t.Context(), fileID)

	assert.ErrorIs(t, err, fs.ErrNotExist)
}

func TestARefusalIsNotAMissingFile(t *testing.T) {
	files, _, _ := newFiles(t, func(writer http.ResponseWriter, _ *http.Request) { writer.WriteHeader(http.StatusForbidden) })

	_, err := files.Open(t.Context(), fileID)

	require.Error(t, err)
	assert.NotErrorIs(t, err, fs.ErrNotExist)
}

func TestNamesChosenByClientsNeverReachTheStore(t *testing.T) {
	files, remote, _ := newFiles(t, func(http.ResponseWriter, *http.Request) {})

	_, writeErr := files.Write(t.Context(), "../me.png", strings.NewReader("x"))
	_, openErr := files.Open(t.Context(), "../me.png")
	removeErr := files.Remove(t.Context(), "../me.png")

	for _, err := range []error{writeErr, openErr, removeErr} {
		require.ErrorIs(t, err, disk.ErrInvalidFileID)
	}
	assert.Empty(t, remote.seen())
}

func TestARedirectionIsNotFollowed(t *testing.T) {
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("the signed request went elsewhere") }))
	defer elsewhere.Close()
	files, _, _ := newFiles(t, func(writer http.ResponseWriter, request *http.Request) {
		http.Redirect(writer, request, elsewhere.URL, http.StatusTemporaryRedirect)
	})

	assert.Error(t, files.Check(t.Context()))
}
