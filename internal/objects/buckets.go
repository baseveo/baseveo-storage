package objects

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"slices"
	"strings"
)

const (
	maximumAllowedMimeTypes = 100
	emptyBatchSize          = 1000
)

// CreateBucket creates a bucket. Only callers with the right to insert into storage.buckets
// may, which by default means the service role.
func (service *Service) CreateBucket(ctx context.Context, caller Caller, bucket Bucket) (Bucket, error) {
	if err := CheckBucketID(bucket.ID); err != nil {
		var inputError *InputError
		if errors.As(err, &inputError) {
			// Here the ID comes from the "id" field of the body, not from the path.
			inputError.Parameter = "id"
		}
		return Bucket{}, err
	}
	if err := checkLimits(bucket.FileSizeLimit, bucket.AllowedMimeTypes); err != nil {
		return Bucket{}, err
	}
	return service.metadata.CreateBucket(ctx, caller, bucket)
}

// ListBuckets lists the buckets the caller can see.
func (service *Service) ListBuckets(ctx context.Context, caller Caller) ([]Bucket, error) {
	return service.metadata.ListBuckets(ctx, caller)
}

// GetBucket reads one bucket the caller can see.
func (service *Service) GetBucket(ctx context.Context, caller Caller, id string) (Bucket, error) {
	if err := CheckBucketID(id); err != nil {
		return Bucket{}, err
	}
	return service.metadata.GetBucket(ctx, caller, id)
}

// UpdateBucket changes the settings sent and keeps the others.
func (service *Service) UpdateBucket(ctx context.Context, caller Caller, id string, update BucketUpdate) (Bucket, error) {
	if err := CheckBucketID(id); err != nil {
		return Bucket{}, err
	}
	var types []string
	if update.AllowedMimeTypes.Value != nil {
		types = *update.AllowedMimeTypes.Value
	}
	if err := checkLimits(update.FileSizeLimit.Value, types); err != nil {
		return Bucket{}, err
	}
	return service.metadata.UpdateBucket(ctx, caller, id, update)
}

// DeleteBucket deletes an empty bucket.
func (service *Service) DeleteBucket(ctx context.Context, caller Caller, id string) error {
	if err := CheckBucketID(id); err != nil {
		return err
	}
	return service.metadata.DeleteBucket(ctx, caller, id)
}

// EmptyBucket deletes every object of bucket the caller may delete, in batches so that no
// transaction grows with the bucket. It returns how many it deleted, even when a later batch
// fails: the batches before it are committed.
func (service *Service) EmptyBucket(ctx context.Context, caller Caller, id string) (int, error) {
	if err := CheckBucketID(id); err != nil {
		return 0, err
	}
	if _, err := service.metadata.GetBucket(ctx, caller, id); err != nil {
		return 0, err
	}
	// Going by name, objects the caller sees but may not delete are passed over, not met again.
	deleted, after := 0, ""
	for {
		batch, next, err := service.metadata.DeleteSomeObjects(ctx, caller, id, after, emptyBatchSize)
		if err != nil {
			return deleted, err
		}
		service.removeLater(ctx, fileIDsOf(batch)...)
		deleted += len(batch)
		if next == "" {
			return deleted, nil
		}
		after = next
	}
}

// checkLimits reports why a size limit or a list of media types cannot apply to a bucket.
func checkLimits(fileSizeLimit *int64, allowedMimeTypes []string) error {
	if fileSizeLimit != nil && *fileSizeLimit <= 0 {
		return &InputError{Reason: ReasonOutOfRange, Parameter: "file_size_limit", Message: "file_size_limit must be a positive number of bytes, or null"}
	}
	if len(allowedMimeTypes) > maximumAllowedMimeTypes {
		return &InputError{Reason: ReasonOutOfRange, Parameter: "allowed_mime_types", Message: fmt.Sprintf("allowed_mime_types holds at most %d types", maximumAllowedMimeTypes)}
	}
	for _, allowed := range allowedMimeTypes {
		mediaType, parameters, err := mime.ParseMediaType(allowed)
		if err != nil || len(parameters) > 0 || mediaType != allowed || !strings.Contains(mediaType, "/") {
			return &InputError{
				Reason: ReasonInvalidMimeType, Parameter: "allowed_mime_types",
				Message: fmt.Sprintf("%q is not a lowercase media type such as image/png or image/*", allowed),
			}
		}
	}
	return nil
}

// checkContentTypeAllowed refuses a content type the bucket does not list. A listed type/*
// accepts every subtype of type; parameters such as charset are not compared.
func checkContentTypeAllowed(bucket Bucket, contentType string) error {
	if bucket.AllowedMimeTypes == nil {
		return nil
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return invalidContentType(fmt.Sprintf("content type %q is not a media type such as image/png", contentType))
	}
	mainType, _, _ := strings.Cut(mediaType, "/")
	if slices.Contains(bucket.AllowedMimeTypes, mediaType) || slices.Contains(bucket.AllowedMimeTypes, mainType+"/*") {
		return nil
	}
	return &InputError{
		Reason: ReasonContentTypeNotAllowed, Parameter: "Content-Type", Expected: bucket.AllowedMimeTypes,
		Message: fmt.Sprintf("bucket %q does not accept %s files", bucket.ID, mediaType),
	}
}
