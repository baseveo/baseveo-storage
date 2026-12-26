package objects

// InputError is a refused part of a request, with the precise reason the API reports for it.
// It unwraps to ErrInvalidInput.
type InputError struct {
	Reason string
	// Parameter names what the client sent wrong: a path segment, a query parameter, a header
	// or a body field.
	Parameter string
	Message   string
	// Expected lists the values that would have been accepted, when there are few.
	Expected []string
}

func (inputError *InputError) Error() string {
	return "invalid input: " + inputError.Message
}

func (inputError *InputError) Unwrap() error {
	return ErrInvalidInput
}

// Reasons of an InputError.
const (
	ReasonInvalidBucketID    = "invalid_bucket_id"
	ReasonInvalidObjectName  = "invalid_object_name"
	ReasonInvalidContentType = "invalid_content_type"
	ReasonOutOfRange         = "out_of_range"
	// ReasonContentTypeNotAllowed is a file type the bucket does not accept.
	ReasonContentTypeNotAllowed = "content_type_not_allowed"
	ReasonInvalidMimeType       = "invalid_mime_type"
	ReasonInvalidMetadata       = "invalid_metadata"
	ReasonMetadataTooLarge      = "metadata_too_large"
	ReasonInvalidCacheControl   = "invalid_cache_control"
	// ReasonInvalidText is a prefix or a searched text that no name could hold.
	ReasonInvalidText      = "invalid_text"
	ReasonUnknownSortField = "unknown_sort_field"
	ReasonUnknownSortOrder = "unknown_sort_order"
	ReasonInvalidCursor    = "invalid_cursor"
	// ReasonUnexpectedParameter is a parameter that does not go with another one.
	ReasonUnexpectedParameter = "unexpected_parameter"
)

// DatabaseError is a refusal from Postgres, with the diagnostics it gave. It unwraps to Kind,
// ErrPermissionDenied or ErrInvalidInput, so callers that only need the broad error keep using
// errors.Is on it.
type DatabaseError struct {
	Kind error
	// Code is the SQLSTATE, such as 42501.
	Code       string
	Message    string
	Hint       string
	Table      string
	Column     string
	Constraint string
}

func (databaseError *DatabaseError) Error() string {
	return databaseError.Kind.Error() + ": " + databaseError.Message
}

func (databaseError *DatabaseError) Unwrap() error {
	return databaseError.Kind
}
