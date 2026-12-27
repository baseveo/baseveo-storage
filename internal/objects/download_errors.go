package objects

import (
	"errors"
	"io"
	"net/http"
	"strings"
)

// downloadErrorWriter gives the errors of http.ServeContent the error format of the API:
// ServeContent writes them itself, as plain text or without a body.
type downloadErrorWriter struct {
	http.ResponseWriter
	handler *Handler
	request *http.Request
	// status is the error already written, 0 as long as the file can be sent.
	status int
}

func (writer *downloadErrorWriter) WriteHeader(status int) {
	var response errorResponse
	switch status {
	case http.StatusPreconditionFailed:
		response = preconditionFailure(writer.request)
	case http.StatusRequestedRangeNotSatisfiable:
		response = rangeFailure(writer.Header())
	case http.StatusInternalServerError:
		response = internalFailure
	default:
		writer.ResponseWriter.WriteHeader(status)
		return
	}
	writer.status = status
	// The error is neither something to keep in a cache nor, with ?download, the file to save.
	writer.Header().Del("Cache-Control")
	writer.Header().Del("Content-Disposition")
	writeError(writer.ResponseWriter, status, response)
}

// Write drops the plain text of an error: its JSON is already written. The text of an internal
// error goes to the log, where nothing else reports it.
func (writer *downloadErrorWriter) Write(content []byte) (int, error) {
	if writer.status == 0 {
		return writer.ResponseWriter.Write(content)
	}
	if writer.status == http.StatusInternalServerError {
		writer.handler.logFailure(writer.request, errors.New(strings.TrimSpace(string(content))))
	}
	return len(content), nil
}

// ReadFrom lets the server keep sending files straight from the disk (sendfile), which it
// only does when it receives the file itself. ServeContent never calls it after an error.
func (writer *downloadErrorWriter) ReadFrom(source io.Reader) (int64, error) {
	return io.Copy(writer.ResponseWriter, source)
}

// preconditionFailure names the header that refused the download. ServeContent ignores
// If-Unmodified-Since when If-Match is there.
func preconditionFailure(request *http.Request) errorResponse {
	if request.Header.Get("If-Match") != "" {
		return errorResponse{Error: "precondition_failed", Parameter: "If-Match", Message: "the file does not have the expected ETag"}
	}
	return errorResponse{Error: "precondition_failed", Parameter: "If-Unmodified-Since", Message: "the file was modified after the given date"}
}

func rangeFailure(headers http.Header) errorResponse {
	message := "the Range header is not valid: expected bytes=first-last, bytes=first- or bytes=-length"
	// ServeContent gives the size of the file only when the range is well formed.
	if headers.Get("Content-Range") != "" {
		message = "the requested range starts after the end of the file"
	}
	return errorResponse{Error: "range_not_satisfiable", Parameter: "Range", Message: message}
}
