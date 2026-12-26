package objects

import (
	"io"
	"net/http"
)

// rangeErrorWriter gives a range that http.ServeContent refuses the error format of the API:
// ServeContent writes that refusal itself, as plain text.
type rangeErrorWriter struct {
	http.ResponseWriter
	refused bool
}

func (writer *rangeErrorWriter) WriteHeader(status int) {
	if status != http.StatusRequestedRangeNotSatisfiable {
		writer.ResponseWriter.WriteHeader(status)
		return
	}
	writer.refused = true
	message := "the Range header is not valid: expected bytes=first-last, bytes=first- or bytes=-length"
	// ServeContent gives the size of the file only when the range is well formed.
	if writer.Header().Get("Content-Range") != "" {
		message = "the requested range starts after the end of the file"
	}
	// With ?download, a browser would save the error under the name of the file.
	writer.Header().Del("Content-Disposition")
	writeError(writer.ResponseWriter, status, errorResponse{Error: "range_not_satisfiable", Parameter: "Range", Message: message})
}

// Write drops the plain text of a refusal: its JSON is already written.
func (writer *rangeErrorWriter) Write(content []byte) (int, error) {
	if writer.refused {
		return len(content), nil
	}
	return writer.ResponseWriter.Write(content)
}

// ReadFrom lets the server keep sending files straight from the disk (sendfile), which it
// only does when it receives the file itself. ServeContent never calls it after a refusal.
func (writer *rangeErrorWriter) ReadFrom(source io.Reader) (int64, error) {
	return io.Copy(writer.ResponseWriter, source)
}
