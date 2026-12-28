package objects

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"time"
)

const maximumListLimit = 1000

// Dependencies are the collaborators and settings of a Service.
type Dependencies struct {
	Metadata Metadata
	Files    Files
	// NewFileID must return a new unique identifier on each call.
	NewFileID func() string
	// NewSecret must return a new random, unguessable string on each call, for upload tokens.
	NewSecret func() string
	// SigningSecret is the service's own secret, from which the key of signed URLs is derived.
	SigningSecret []byte
	// MaxFileSize caps every upload, whatever the bucket allows.
	MaxFileSize int64
	// MaxOrphans is how many orphan files a search may delete from a MarkedFiles; nil for
	// the limit of the service.
	MaxOrphans *OrphanLimit
	Now        func() time.Time
	Logger     *slog.Logger
}

// Service keeps file contents and their metadata consistent: contents are written before the
// metadata that points to them, and removed only some time after that metadata is gone.
type Service struct {
	metadata    Metadata
	files       Files
	newFileID   func() string
	newSecret   func() string
	signer      signer
	maxFileSize int64
	maxOrphans  *OrphanLimit
	now         func() time.Time
	logger      *slog.Logger
}

// NewService returns a service built on dependencies.
func NewService(dependencies Dependencies) *Service {
	return &Service{
		metadata:    dependencies.Metadata,
		files:       dependencies.Files,
		newFileID:   dependencies.NewFileID,
		newSecret:   dependencies.NewSecret,
		signer:      newSigner(dependencies.SigningSecret),
		maxFileSize: dependencies.MaxFileSize,
		maxOrphans:  dependencies.MaxOrphans,
		now:         dependencies.Now,
		logger:      dependencies.Logger,
	}
}

// UploadRequest is a file to store and what describes it.
type UploadRequest struct {
	Location    Location
	ContentType string
	// CacheControl is empty for the default.
	CacheControl string
	// UserMetadata is the raw X-Metadata value, empty for none.
	UserMetadata string
	Content      io.Reader
	// Replace lets the upload overwrite an existing object.
	Replace bool
}

// Upload stores a file. created reports whether the object is new.
func (service *Service) Upload(ctx context.Context, caller Caller, request UploadRequest) (object Object, created bool, err error) {
	if err := checkLocation(request.Location); err != nil {
		return Object{}, false, err
	}
	contentType, err := NormalizeContentType(request.ContentType)
	if err != nil {
		return Object{}, false, err
	}
	cacheControl, err := checkCacheControl(request.CacheControl)
	if err != nil {
		return Object{}, false, err
	}
	userMetadata, err := checkUserMetadata(request.UserMetadata)
	if err != nil {
		return Object{}, false, err
	}
	bucket, err := service.metadata.BucketLimits(ctx, request.Location.Bucket)
	if err != nil {
		return Object{}, false, err
	}
	if err := checkContentTypeAllowed(bucket, contentType); err != nil {
		return Object{}, false, err
	}

	fileID, size, err := service.write(ctx, request.Content, service.sizeLimit(bucket))
	if err != nil {
		return Object{}, false, err
	}
	stored, replacedFileID, err := service.metadata.PutObject(ctx, caller, Object{
		Bucket:       request.Location.Bucket,
		Name:         request.Location.Name,
		Size:         size,
		ContentType:  contentType,
		CacheControl: cacheControl,
		UserMetadata: userMetadata,
		FileID:       fileID,
	}, request.Replace)
	if err != nil {
		// Refused or failed: nothing ever pointed to the new contents.
		service.remove(ctx, fileID)
		return Object{}, false, err
	}
	if replacedFileID != "" {
		service.removeLater(ctx, replacedFileID)
	}
	return stored, replacedFileID == "", nil
}

// Download opens a file if the caller may read it. The caller must close the file.
func (service *Service) Download(ctx context.Context, caller Caller, location Location) (Object, io.ReadSeekCloser, error) {
	if err := checkLocation(location); err != nil {
		return Object{}, nil, err
	}
	object, err := service.metadata.GetObject(ctx, caller, location.Bucket, location.Name)
	if err != nil {
		return Object{}, nil, err
	}
	return service.open(ctx, object)
}

// DownloadPublic opens a file of a public bucket, for anyone.
func (service *Service) DownloadPublic(ctx context.Context, location Location) (Object, io.ReadSeekCloser, error) {
	if err := checkLocation(location); err != nil {
		return Object{}, nil, err
	}
	object, err := service.metadata.GetPublicObject(ctx, location.Bucket, location.Name)
	if err != nil {
		return Object{}, nil, err
	}
	return service.open(ctx, object)
}

// Info describes a file the caller may read, without opening it.
func (service *Service) Info(ctx context.Context, caller Caller, location Location) (Object, error) {
	if err := checkLocation(location); err != nil {
		return Object{}, err
	}
	return service.metadata.GetObject(ctx, caller, location.Bucket, location.Name)
}

// Delete removes a file if the caller may delete it.
func (service *Service) Delete(ctx context.Context, caller Caller, location Location) (Object, error) {
	if err := checkLocation(location); err != nil {
		return Object{}, err
	}
	object, err := service.metadata.DeleteObject(ctx, caller, location.Bucket, location.Name)
	if err != nil {
		return Object{}, err
	}
	service.removeLater(ctx, object.FileID)
	return object, nil
}

// List returns the objects of bucket the caller can see, ordered by name.
func (service *Service) List(ctx context.Context, caller Caller, bucket string, options ListOptions) ([]Object, error) {
	if err := CheckBucketID(bucket); err != nil {
		return nil, err
	}
	if err := checkListLimit(options.Limit); err != nil {
		return nil, err
	}
	if options.Offset < 0 {
		return nil, &InputError{Reason: ReasonOutOfRange, Parameter: "offset", Message: "offset must not be negative"}
	}
	return service.metadata.ListObjects(ctx, caller, bucket, options)
}

// sizeLimit is the largest file bucket takes: its own limit, never above the service's.
func (service *Service) sizeLimit(bucket Bucket) int64 {
	if bucket.FileSizeLimit != nil && *bucket.FileSizeLimit < service.maxFileSize {
		return *bucket.FileSizeLimit
	}
	return service.maxFileSize
}

// write stores content under a new file ID, refusing it once it passes limit bytes.
func (service *Service) write(ctx context.Context, content io.Reader, limit int64) (string, int64, error) {
	fileID := service.newFileID()
	size, err := service.files.Write(ctx, fileID, &limitedContent{content: content, limit: limit})
	if err != nil {
		return "", 0, err
	}
	return fileID, size, nil
}

// limitedContent fails with a FileTooLargeError past limit bytes, so that the store drops the file
// before it keeps it.
type limitedContent struct {
	content io.Reader
	limit   int64
	read    int64
}

func (limited *limitedContent) Read(buffer []byte) (int, error) {
	n, err := limited.content.Read(buffer)
	limited.read += int64(n)
	if limited.read > limited.limit {
		return 0, &FileTooLargeError{Limit: limited.limit}
	}
	return n, err
}

func (service *Service) open(ctx context.Context, object Object) (Object, io.ReadSeekCloser, error) {
	file, err := service.files.Open(ctx, object.FileID)
	if errors.Is(err, fs.ErrNotExist) {
		// Deleted between reading the metadata and opening the contents.
		return Object{}, nil, ErrNotFound
	}
	if err != nil {
		return Object{}, nil, fmt.Errorf("open contents of %s/%s: %w", object.Bucket, object.Name, err)
	}
	return object, file, nil
}

// remove deletes contents nothing ever pointed to, even if the client is gone. A failure leaves an orphan file, which
// wastes space but cannot be reached, so the request still succeeds.
func (service *Service) remove(ctx context.Context, fileID string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	if err := service.files.Remove(ctx, fileID); err != nil && !errors.Is(err, fs.ErrNotExist) {
		service.logger.ErrorContext(ctx, "orphan file left", "file_id", fileID, "error", err)
	}
}

func checkLocation(location Location) error {
	if err := CheckBucketID(location.Bucket); err != nil {
		return err
	}
	return CheckObjectName(location.Name)
}

// emptyMetadata is what an object without user metadata carries.
var emptyMetadata = json.RawMessage(`{}`)
