package objects

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"path"
	"strconv"

	"github.com/baseveo/baseveo-go/httperror"
)

// Identity headers set by the gateway, which removes any value a client sends.
const (
	RoleHeader         = "X-Baseveo-Role"
	UserIDHeader       = "X-Baseveo-User-Id"
	UserMetadataHeader = "X-Baseveo-User-Metadata"
	AppMetadataHeader  = "X-Baseveo-App-Metadata"
	// ClaimsHeader carries every claim of the caller's token, for baseveo.jwt().
	ClaimsHeader = "X-Baseveo-Claims"
	// UpsertHeader set to "true" lets an upload replace an existing object.
	UpsertHeader = "X-Upsert"
)

const (
	defaultListLimit    = 100
	privateCacheControl = "private, no-cache"
)

// bodyDecoder reads the JSON bodies of the API, capped at 1 MiB: enough for 1000 names.
var bodyDecoder = httperror.BodyDecoder{ErrorCode: "invalid_input", MaxBytes: 1 << 20}

// Handler serves the storage API.
type Handler struct {
	service     *Service
	maxFileSize int64
	logger      *slog.Logger
}

// NewHandler returns the storage API. Uploads larger than maxFileSize bytes are refused.
func NewHandler(service *Service, maxFileSize int64, logger *slog.Logger) *Handler {
	return &Handler{service: service, maxFileSize: maxFileSize, logger: logger}
}

// Routes returns the API. Its routes have no /storage/v1 prefix: the gateway strips it. Routes
// other than /object take a fixed first segment, so that no bucket ID can shadow them.
// Requests no route serves get a JSON error like every other error of the API.
func (handler *Handler) Routes() http.Handler {
	router := http.NewServeMux()
	router.HandleFunc("POST /bucket", handler.withCaller(handler.createBucket))
	router.HandleFunc("GET /bucket", handler.withCaller(handler.listBuckets))
	router.HandleFunc("GET /bucket/{bucket}", handler.withCaller(handler.getBucket))
	router.HandleFunc("PUT /bucket/{bucket}", handler.withCaller(handler.updateBucket))
	router.HandleFunc("DELETE /bucket/{bucket}", handler.withCaller(handler.deleteBucket))
	router.HandleFunc("POST /bucket/{bucket}/empty", handler.withCaller(handler.emptyBucket))
	router.HandleFunc("POST /object/{bucket}/{name...}", handler.withCaller(handler.upload))
	router.HandleFunc("GET /object/{bucket}/{name...}", handler.withCaller(handler.download))
	router.HandleFunc("DELETE /object/{bucket}/{name...}", handler.withCaller(handler.remove))
	router.HandleFunc("DELETE /object/{bucket}", handler.withCaller(handler.removeMany))
	router.HandleFunc("GET /info/{bucket}/{name...}", handler.withCaller(handler.info))
	router.HandleFunc("GET /list/{bucket}", handler.withCaller(handler.list))
	router.HandleFunc("POST /move", handler.withCaller(handler.move))
	router.HandleFunc("POST /copy", handler.withCaller(handler.copy))
	router.HandleFunc("POST /sign/{bucket}/{name...}", handler.withCaller(handler.signURL))
	router.HandleFunc("POST /sign/{bucket}", handler.withCaller(handler.signURLs))
	router.HandleFunc("POST /upload/sign/{bucket}/{name...}", handler.withCaller(handler.signUpload))
	// No identity needed: the gateway lets these through without an API key. A signed request
	// is allowed by its token, a public download by its bucket.
	router.HandleFunc("GET /sign/{bucket}/{name...}", handler.downloadSigned)
	router.HandleFunc("PUT /upload/sign/{bucket}/{name...}", handler.uploadSigned)
	router.HandleFunc("GET /public/{bucket}/{name...}", handler.downloadPublic)
	return httperror.WithJSONErrors(router)
}

type callerHandler func(writer http.ResponseWriter, request *http.Request, caller Caller)

func (handler *Handler) withCaller(next callerHandler) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		caller, identified := callerFrom(request)
		if !identified {
			writeError(writer, http.StatusUnauthorized, errorResponse{Error: "missing_identity", Message: "requests must come through the gateway"})
			return
		}
		next(writer, request, caller)
	}
}

// callerFrom reads the identity the gateway set. Only the three API roles are accepted, so a
// request can never run as the service's own database user.
func callerFrom(request *http.Request) (Caller, bool) {
	caller := Caller{
		Role:         request.Header.Get(RoleHeader),
		UserID:       request.Header.Get(UserIDHeader),
		UserMetadata: request.Header.Get(UserMetadataHeader),
		AppMetadata:  request.Header.Get(AppMetadataHeader),
		Claims:       request.Header.Get(ClaimsHeader),
	}
	switch caller.Role {
	case RoleAnonymous, RoleService:
		return Caller{Role: caller.Role}, true
	case RoleAuthenticated:
		return caller, caller.UserID != ""
	default:
		return Caller{}, false
	}
}

// pathLocation is the bucket and object name of the request path.
func pathLocation(request *http.Request) Location {
	return Location{Bucket: request.PathValue("bucket"), Name: request.PathValue("name")}
}

// serveFile writes an opened file. cacheControl is what the response may be cached with.
func (handler *Handler) serveFile(writer http.ResponseWriter, request *http.Request, object Object, file io.ReadSeekCloser, err error, cacheControl string) {
	if err != nil {
		handler.writeFailure(writer, request, err)
		return
	}
	defer func() {
		if err := file.Close(); err != nil {
			handler.logger.Warn("file not closed", "bucket", object.Bucket, "name", object.Name, "error", err)
		}
	}()

	headers := writer.Header()
	headers.Set("Content-Type", object.ContentType)
	headers.Set("Cache-Control", cacheControl)
	// The file ID changes with every upload, so it identifies these exact contents.
	headers.Set("ETag", strconv.Quote(object.FileID))
	headers.Set("X-Content-Type-Options", "nosniff")
	// Uploaded HTML or SVG is served from the API's origin: the sandbox keeps its scripts from
	// running there, where they could read the caller's session.
	headers.Set("Content-Security-Policy", "sandbox")
	if query := request.URL.Query(); query.Has("download") {
		filename := query.Get("download")
		if filename == "" {
			filename = path.Base(object.Name)
		}
		headers.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
	}
	// ServeContent answers HEAD, Range, If-None-Match and If-Modified-Since requests too.
	http.ServeContent(&downloadErrorWriter{ResponseWriter: writer, handler: handler, request: request}, request, object.Name, object.UpdatedAt, file)
}

// errorResponse is the error format every service shares: error and message always, the other
// fields when they apply.
type errorResponse struct {
	Error      string   `json:"error"`
	Reason     string   `json:"reason,omitempty"`
	Message    string   `json:"message"`
	Code       string   `json:"code,omitempty"`
	Hint       string   `json:"hint,omitempty"`
	Table      string   `json:"table,omitempty"`
	Column     string   `json:"column,omitempty"`
	Constraint string   `json:"constraint,omitempty"`
	Parameter  string   `json:"parameter,omitempty"`
	Position   int      `json:"position,omitempty"`
	Expected   []string `json:"expected,omitempty"`
}

// Names of Postgres conditions storage reports, by SQLSTATE.
var conditionNames = map[string]string{
	"42501": "insufficient_privilege",
	"23514": "check_violation",
}

func (handler *Handler) writeFailure(writer http.ResponseWriter, request *http.Request, err error) {
	bucket, name := request.PathValue("bucket"), request.PathValue("name")
	var maxBytes *http.MaxBytesError
	var tooLarge *FileTooLargeError
	var inputError *InputError
	var databaseError *DatabaseError
	switch {
	case errors.As(err, &tooLarge):
		writeError(writer, http.StatusRequestEntityTooLarge, errorResponse{
			Error: "file_too_large", Message: "the file is larger than " + strconv.FormatInt(tooLarge.Limit, 10) + " bytes",
		})
	case errors.Is(err, ErrFileTooLarge), errors.As(err, &maxBytes):
		writeError(writer, http.StatusRequestEntityTooLarge, errorResponse{
			Error: "file_too_large", Message: "the file is larger than " + strconv.FormatInt(handler.maxFileSize, 10) + " bytes",
		})
	case errors.As(err, &inputError):
		writeError(writer, http.StatusBadRequest, errorResponse{
			Error: "invalid_input", Reason: inputError.Reason, Message: inputError.Message, Parameter: inputError.Parameter, Expected: inputError.Expected,
		})
	case errors.As(err, &databaseError):
		status, code := http.StatusBadRequest, "invalid_input"
		if errors.Is(err, ErrPermissionDenied) {
			status, code = http.StatusForbidden, "permission_denied"
		}
		writeError(writer, status, errorResponse{
			Error: code, Reason: conditionNames[databaseError.Code], Message: databaseError.Message, Code: databaseError.Code,
			Hint: databaseError.Hint, Table: databaseError.Table, Column: databaseError.Column, Constraint: databaseError.Constraint,
		})
	case errors.Is(err, ErrInvalidSignature):
		// Forged, expired, used up or for other contents: the client needs a new link in every case.
		writeError(writer, http.StatusBadRequest, errorResponse{
			Error: "invalid_signature", Parameter: "token", Message: "the token is invalid, expired, already used or made for another file",
		})
	case errors.Is(err, ErrNotFound):
		writeError(writer, http.StatusNotFound, errorResponse{
			Error: "not_found", Message: fmt.Sprintf("object %q not found in bucket %q", name, bucket),
		})
	case errors.Is(err, ErrBucketNotFound):
		writeError(writer, http.StatusNotFound, errorResponse{
			Error: "bucket_not_found", Message: fmt.Sprintf("bucket %q not found", bucket), Parameter: "bucket",
		})
	case errors.Is(err, ErrBucketNotEmpty):
		writeError(writer, http.StatusConflict, errorResponse{
			Error: "bucket_not_empty", Message: fmt.Sprintf("bucket %q still has objects: empty it first", bucket),
		})
	case errors.Is(err, ErrPermissionDenied):
		writeError(writer, http.StatusForbidden, errorResponse{Error: "permission_denied", Message: err.Error()})
	default:
		handler.logFailure(request, err)
		writeError(writer, http.StatusInternalServerError, internalFailure)
	}
}

// internalFailure tells the client nothing of the cause, which logFailure writes to the log.
var internalFailure = errorResponse{Error: "internal_error", Message: "internal error"}

func (handler *Handler) logFailure(request *http.Request, err error) {
	handler.logger.ErrorContext(request.Context(), "request failed", "method", request.Method, "path", request.URL.Path, "error", err)
}

func writeError(writer http.ResponseWriter, status int, response errorResponse) {
	writeJSON(writer, status, response)
}

func writeJSON(writer http.ResponseWriter, status int, value any) {
	writer.Header().Set("Content-Type", "application/json")
	writer.Header().Set("X-Content-Type-Options", "nosniff")
	writer.WriteHeader(status)
	if err := json.NewEncoder(writer).Encode(value); err != nil {
		slog.Warn("response not written", "error", err)
	}
}
