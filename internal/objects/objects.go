// Package objects stores files in buckets. File contents live in a Files store; their metadata
// lives in a Metadata store, where Postgres decides through grants and row level security what
// each caller may read, write or delete.
package objects

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"
)

// Errors a caller can act on. Anything else is an internal error.
var (
	ErrNotFound         = errors.New("object not found")
	ErrBucketNotFound   = errors.New("bucket not found")
	ErrBucketNotEmpty   = errors.New("bucket is not empty")
	ErrAlreadyExists    = errors.New("already exists")
	ErrPermissionDenied = errors.New("permission denied")
	ErrInvalidInput     = errors.New("invalid input")
	ErrFileTooLarge     = errors.New("file too large")
	// ErrInvalidSignature reports a signed URL or upload token that is forged, expired, used or
	// made for another file.
	ErrInvalidSignature = errors.New("invalid signature")
)

// Roles a request can run as. The gateway sets the role; anything else is refused.
const (
	RoleAnonymous     = "anon"
	RoleAuthenticated = "authenticated"
	RoleService       = "service_role"
)

// Caller is who sends a request, as the gateway identified them.
type Caller struct {
	Role   string
	UserID string
	// UserMetadata and AppMetadata are the JSON objects of the caller's token, empty without one.
	UserMetadata string
	AppMetadata  string
	// Claims are every claim of the caller's token as a JSON object, empty without one.
	Claims string
}

// Bucket groups objects. Objects of a public bucket can be read by anyone with their URL.
type Bucket struct {
	ID     string `json:"id"`
	Public bool   `json:"public"`
	// FileSizeLimit is the largest file the bucket accepts, in bytes, or nil for the service's
	// own limit.
	FileSizeLimit *int64 `json:"file_size_limit"`
	// AllowedMimeTypes lists the media types the bucket accepts, such as image/png or image/*,
	// or is nil to accept any.
	AllowedMimeTypes []string  `json:"allowed_mime_types"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// BucketUpdate holds the bucket settings to change; a nil field stays as it is.
type BucketUpdate struct {
	Public *bool
	// FileSizeLimit and AllowedMimeTypes are set when Set is true, nil then removing the limit.
	FileSizeLimit    Optional[int64]
	AllowedMimeTypes Optional[[]string]
}

// Optional is a value a request may set to a value, set to null, or leave out.
type Optional[T any] struct {
	Set bool
	// Value is nil when set to null.
	Value *T
}

// Object describes a stored file.
type Object struct {
	Bucket      string `json:"bucket"`
	Name        string `json:"name"`
	Size        int64  `json:"size"`
	ContentType string `json:"content_type"`
	// CacheControl is served with the file from public buckets.
	CacheControl string `json:"cache_control"`
	// UserMetadata is the JSON object the uploader attached to the file.
	UserMetadata json.RawMessage `json:"user_metadata"`
	CreatedAt    time.Time       `json:"created_at"`
	UpdatedAt    time.Time       `json:"updated_at"`
	// FileID names the contents in the Files store. It changes on every upload, so a
	// replaced file stays whole for the downloads under way, and it is the ETag.
	FileID string `json:"-"`
}

// Location names one object.
type Location struct {
	Bucket string
	Name   string
}

// UploadToken lets whoever holds it upload one file, once, with the identity of the caller
// who asked for it. Only the hash of the token is kept.
type UploadToken struct {
	Hash      []byte
	Location  Location
	Upsert    bool
	Caller    Caller
	ExpiresAt time.Time
}

// ListOptions selects a page of objects.
type ListOptions struct {
	// Prefix keeps the objects whose name starts with it, such as "avatars/".
	Prefix string
	Limit  int
	Offset int
}

// Metadata keeps buckets and object descriptions. Every method runs as caller, so row level
// security decides what it sees; a row the caller may not see is reported as not found.
type Metadata interface {
	CreateBucket(ctx context.Context, caller Caller, bucket Bucket) (Bucket, error)
	ListBuckets(ctx context.Context, caller Caller) ([]Bucket, error)
	DeleteBucket(ctx context.Context, caller Caller, id string) error
	// PutObject records object and returns the FileID it replaced, or "" for a new object.
	// Without replace, an existing object gives ErrAlreadyExists.
	PutObject(ctx context.Context, caller Caller, object Object, replace bool) (Object, string, error)
	GetObject(ctx context.Context, caller Caller, bucket, name string) (Object, error)
	// GetPublicObject finds an object of a public bucket, whoever asks.
	GetPublicObject(ctx context.Context, bucket, name string) (Object, error)
	// DeleteObject removes the description and returns it, with the FileID to remove.
	DeleteObject(ctx context.Context, caller Caller, bucket, name string) (Object, error)
	ListObjects(ctx context.Context, caller Caller, bucket string, options ListOptions) ([]Object, error)
	// SearchObjects lists the objects options selects, in the order it gives.
	SearchObjects(ctx context.Context, caller Caller, bucket string, options SearchOptions) ([]Object, error)

	GetBucket(ctx context.Context, caller Caller, id string) (Bucket, error)
	UpdateBucket(ctx context.Context, caller Caller, id string, update BucketUpdate) (Bucket, error)
	// BucketLimits reads a bucket whoever asks: its limits apply to every caller.
	BucketLimits(ctx context.Context, id string) (Bucket, error)
	// MoveObject renames from to to, keeping the contents; ErrAlreadyExists if to is taken.
	MoveObject(ctx context.Context, caller Caller, from, to Location) (Object, error)
	// DeleteObjects removes the named objects the caller may delete and returns them.
	DeleteObjects(ctx context.Context, caller Caller, bucket string, names []string) ([]Object, error)
	// DeleteSomeObjects looks at the next limit objects of bucket the caller can see, by name
	// after after, and deletes those the caller may delete. next is the name to continue
	// after, or "" once the bucket has been gone through.
	DeleteSomeObjects(ctx context.Context, caller Caller, bucket, after string, limit int) (deleted []Object, next string, err error)
	// GetSignedObject finds the object whose contents are fileID, whoever asks: a valid
	// signature is the permission.
	GetSignedObject(ctx context.Context, location Location, fileID string) (Object, error)
	// SaveUploadToken keeps token until it is used, and deletes the tokens that expired before
	// now, so unused ones do not pile up.
	SaveUploadToken(ctx context.Context, token UploadToken, now time.Time) error
	// UseUploadToken deletes the token with hash and returns it; ErrInvalidSignature if there is
	// none or it expired before now.
	UseUploadToken(ctx context.Context, hash []byte, now time.Time) (UploadToken, error)
	// UnusedFileIDs returns those of fileIDs that no object points to and whose removal is not
	// scheduled, whoever asks.
	UnusedFileIDs(ctx context.Context, fileIDs []string) ([]string, error)
	// StoreMark returns the identifier of the database, which a backup keeps.
	StoreMark(ctx context.Context) (string, error)
	// ScheduleRemovals records contents that no object points to any more, to delete from
	// removeAfter on.
	ScheduleRemovals(ctx context.Context, fileIDs []string, removeAfter time.Time) error
	// DueRemovals returns the next limit contents to delete by now, in order after after ("" for
	// the first ones), without any that an object points to.
	DueRemovals(ctx context.Context, now time.Time, after string, limit int) ([]string, error)
	// ForgetRemovals drops contents from the schedule, once they are deleted.
	ForgetRemovals(ctx context.Context, fileIDs []string) error
}

// Files keeps file contents under opaque identifiers.
type Files interface {
	// Write stores content under fileID and returns its size. It stores nothing if content
	// fails to read, for example because it is larger than allowed.
	Write(ctx context.Context, fileID string, content io.Reader) (int64, error)
	// Open gives the contents of fileID, or an fs.ErrNotExist error. ctx must last until they
	// are read: its end may interrupt the reads.
	Open(ctx context.Context, fileID string) (io.ReadSeekCloser, error)
	// Remove deletes the contents of fileID. If there are none, it returns an fs.ErrNotExist
	// error, or nil when the store cannot tell.
	Remove(ctx context.Context, fileID string) error
	// FileIDs calls visit with the identifiers of the contents last written before before, at
	// most batchSize at a time, until ctx ends or visit fails. visit may remove these contents,
	// but must not keep the slice.
	FileIDs(ctx context.Context, before time.Time, batchSize int, visit func(fileIDs []string) error) error
	// RemoveUnfinished deletes the leftovers of uploads interrupted before before, and returns
	// how many it deleted, even with an error.
	RemoveUnfinished(ctx context.Context, before time.Time) (int, error)
}

// FileTooLargeError reports a file over Limit bytes. It unwraps to ErrFileTooLarge.
type FileTooLargeError struct {
	Limit int64
}

func (tooLarge *FileTooLargeError) Error() string {
	return "file too large"
}

func (tooLarge *FileTooLargeError) Unwrap() error {
	return ErrFileTooLarge
}
