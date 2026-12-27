package objects

import (
	"context"
	"fmt"
)

// Move renames a file, possibly into another bucket, keeping its contents. The caller needs the
// right to update its row; the destination bucket's limits apply.
func (service *Service) Move(ctx context.Context, caller Caller, from, to Location) (Object, error) {
	if err := checkTransfer(from, to); err != nil {
		return Object{}, err
	}
	if from.Bucket != to.Bucket {
		object, err := service.metadata.GetObject(ctx, caller, from.Bucket, from.Name)
		if err != nil {
			return Object{}, err
		}
		if err := service.checkFits(ctx, object, to.Bucket); err != nil {
			return Object{}, err
		}
	}
	return service.metadata.MoveObject(ctx, caller, from, to)
}

// Copy writes a copy of a file the caller can read under a new name, with its own contents, so
// that deleting either leaves the other whole.
func (service *Service) Copy(ctx context.Context, caller Caller, from, to Location) (Object, error) {
	if err := checkTransfer(from, to); err != nil {
		return Object{}, err
	}
	source, err := service.metadata.GetObject(ctx, caller, from.Bucket, from.Name)
	if err != nil {
		return Object{}, err
	}
	if err := service.checkFits(ctx, source, to.Bucket); err != nil {
		return Object{}, err
	}
	_, contents, err := service.open(ctx, source)
	if err != nil {
		return Object{}, err
	}
	fileID, size, err := service.write(ctx, contents, source.Size)
	closeErr := contents.Close()
	if err != nil {
		return Object{}, err
	}
	if closeErr != nil {
		service.remove(ctx, fileID)
		return Object{}, fmt.Errorf("close contents of %s/%s: %w", from.Bucket, from.Name, closeErr)
	}
	copied, _, err := service.metadata.PutObject(ctx, caller, Object{
		Bucket: to.Bucket, Name: to.Name, Size: size, ContentType: source.ContentType,
		CacheControl: source.CacheControl, UserMetadata: source.UserMetadata, FileID: fileID,
	}, false)
	if err != nil {
		service.remove(ctx, fileID)
		return Object{}, err
	}
	return copied, nil
}

// DeleteMany removes the named files of bucket the caller may delete and returns them.
func (service *Service) DeleteMany(ctx context.Context, caller Caller, bucket string, names []string) ([]Object, error) {
	if err := CheckBucketID(bucket); err != nil {
		return nil, err
	}
	if err := checkBatch(names); err != nil {
		return nil, err
	}
	for _, name := range names {
		if err := CheckObjectName(name); err != nil {
			return nil, err
		}
	}
	deleted, err := service.metadata.DeleteObjects(ctx, caller, bucket, names)
	if err != nil {
		return nil, err
	}
	service.removeLater(ctx, fileIDsOf(deleted)...)
	return deleted, nil
}

// checkFits refuses an object the destination bucket would not accept as an upload.
func (service *Service) checkFits(ctx context.Context, object Object, bucketID string) error {
	bucket, err := service.metadata.BucketLimits(ctx, bucketID)
	if err != nil {
		return err
	}
	if err := checkContentTypeAllowed(bucket, object.ContentType); err != nil {
		return err
	}
	if limit := service.sizeLimit(bucket); object.Size > limit {
		return &FileTooLargeError{Limit: limit}
	}
	return nil
}

func checkTransfer(from, to Location) error {
	if err := checkLocation(from); err != nil {
		return err
	}
	return checkLocation(to)
}
