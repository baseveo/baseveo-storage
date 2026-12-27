// Package s3 keeps file contents in a bucket of a remote store that speaks the S3 protocol, each
// under the opaque identifier the objects service gives it. Names chosen by clients never reach
// the store.
package s3

import (
	"context"
	"crypto/md5" //nolint:gosec // Content-MD5 finds damaged transfers; it protects nothing against an attacker.
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/baseveo/baseveo-storage/internal/disk"
)

const (
	contentType = "application/octet-stream"
	// partSize is the size of the parts of a large file, and the largest file sent in one request.
	partSize = 16 << 20
	// maximumParts is how many parts S3 and R2 accept: past it, the parts grow.
	maximumParts = 10_000
	// maximumAttempts is how many times a request is sent before its failure is reported.
	maximumAttempts = 3
	// requestTimeout bounds the requests that carry no contents, attempts included.
	requestTimeout = 30 * time.Second
	// partTimeout bounds the sending of a part, attempts included.
	partTimeout = 10 * time.Minute
	// uploadTimeout bounds the sending of a file. It must stay under the hour after which the
	// objects service takes contents without a row for orphans: S3 dates a file sent in parts from
	// the start of its upload.
	uploadTimeout = 50 * time.Minute
	// stallTimeout is how long the store may send nothing in the middle of a file.
	stallTimeout = 30 * time.Second
	// abortTimeout bounds the abandon of an upload, which goes on after the client is gone.
	abortTimeout = 10 * time.Second
	// responseTimeout is how long the store may take to start its answer.
	responseTimeout = 20 * time.Second
	// idleConnections is how many connections to the store are kept open between requests.
	idleConnections = 64
)

// Settings say where the bucket is and who reaches it.
type Settings struct {
	// Endpoint is the URL of the store, or empty for AWS.
	Endpoint string
	Region   string
	Bucket   string
	// Prefix starts the key of every file, so that a bucket can hold something else too.
	Prefix          string
	AccessKeyID     string
	SecretAccessKey string
}

// Files stores contents in a bucket. An upload waits in a local folder until it is whole.
type Files struct {
	client *awss3.Client
	bucket string
	prefix string
	spool  *disk.Files
	// partSize and stallTimeout are the constants above, except in tests.
	partSize     int64
	stallTimeout time.Duration
}

// New returns a store in the bucket of settings. It does not reach the store: Check does.
// Nothing is read from the environment or the files that the AWS tools use.
func New(settings Settings, spool *disk.Files) *Files {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	transport.MaxIdleConnsPerHost = idleConnections
	transport.ResponseHeaderTimeout = responseTimeout

	options := awss3.Options{
		Region:           settings.Region,
		Credentials:      credentials.NewStaticCredentialsProvider(settings.AccessKeyID, settings.SecretAccessKey, ""),
		RetryMaxAttempts: maximumAttempts,
		// Content-MD5 checks the contents instead: R2 does not document the headers that the
		// SDK would add.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
		HTTPClient: &http.Client{
			Transport: transport,
			// A signed request is only meant for the store it was signed for.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	if settings.Endpoint != "" {
		options.BaseEndpoint = aws.String(settings.Endpoint)
		// The bucket goes in the path: its name need not exist as a host name of the store.
		options.UsePathStyle = true
	}
	return &Files{
		client: awss3.New(options), bucket: settings.Bucket, prefix: settings.Prefix, spool: spool,
		partSize: partSize, stallTimeout: stallTimeout,
	}
}

// Check returns an error when files cannot be stored: the bucket does not answer or refuses the
// credentials, or the local folder cannot be written.
func (files *Files) Check(ctx context.Context) error {
	if err := files.spool.Check(ctx); err != nil {
		return fmt.Errorf("local folder: %w", err)
	}
	if _, err := files.client.HeadBucket(ctx, &awss3.HeadBucketInput{Bucket: &files.bucket}); err != nil {
		return fmt.Errorf("remote store: %w", err)
	}
	return nil
}

// Write copies content to a temporary local file, then sends it: a client that is slow, leaves
// or sends too much costs the store nothing. The store compares what it receives with a checksum,
// and never shows a file partly sent.
func (files *Files) Write(ctx context.Context, fileID string, content io.Reader) (size int64, err error) {
	key, err := files.key(fileID)
	if err != nil {
		return 0, err
	}
	temporary, err := files.spool.CreateTemporary()
	if err != nil {
		return 0, fmt.Errorf("create temporary file: %w", err)
	}
	// If the removal fails, RemoveUnfinished deletes the file later: the upload itself is done.
	defer os.Remove(temporary.Name()) //nolint:errcheck // See above.
	defer temporary.Close()           //nolint:errcheck // Its contents are not needed any more.

	size, err = io.Copy(temporary, content)
	if err != nil {
		// The copy error stays reachable with errors.As, for example *http.MaxBytesError.
		return 0, fmt.Errorf("receive contents: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, uploadTimeout)
	defer cancel()
	if size <= files.partSize {
		err = files.send(ctx, key, io.NewSectionReader(temporary, 0, size))
	} else {
		err = files.sendInParts(ctx, key, temporary, size)
	}
	if err != nil {
		return 0, fmt.Errorf("store contents: %w", err)
	}
	return size, nil
}

func (files *Files) send(ctx context.Context, key string, content *io.SectionReader) error {
	checksum, err := contentMD5(content)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, partTimeout)
	defer cancel()
	_, err = files.client.PutObject(ctx, &awss3.PutObjectInput{
		Bucket: &files.bucket, Key: &key, Body: content,
		ContentLength: aws.Int64(content.Size()), ContentMD5: &checksum, ContentType: aws.String(contentType),
	})
	return err
}

// sendInParts sends a large file one part after the other, so that a failure only costs a part.
// The file appears once every part is there; after a failure, the parts already sent are deleted.
func (files *Files) sendInParts(ctx context.Context, key string, content io.ReaderAt, size int64) (err error) {
	upload, err := files.client.CreateMultipartUpload(ctx, &awss3.CreateMultipartUploadInput{
		Bucket: &files.bucket, Key: &key, ContentType: aws.String(contentType),
	})
	if err != nil {
		return fmt.Errorf("start the upload: %w", err)
	}
	defer func() {
		if err == nil {
			return
		}
		abortContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), abortTimeout)
		defer cancel()
		// If this fails too, RemoveUnfinished deletes the parts later.
		_ = files.abort(abortContext, key, aws.ToString(upload.UploadId))
	}()

	// R2 wants parts of the same size, except the last.
	length := max(files.partSize, (size+maximumParts-1)/maximumParts)
	var parts []types.CompletedPart
	for offset := int64(0); offset < size; offset += length {
		number := int32(len(parts) + 1) //nolint:gosec // At most maximumParts.
		part := io.NewSectionReader(content, offset, min(length, size-offset))
		tag, err := files.sendPart(ctx, key, upload.UploadId, number, part)
		if err != nil {
			return fmt.Errorf("send part %d: %w", number, err)
		}
		parts = append(parts, types.CompletedPart{ETag: tag, PartNumber: &number})
	}

	completeContext, cancel := context.WithTimeout(ctx, partTimeout)
	defer cancel()
	if _, err := files.client.CompleteMultipartUpload(completeContext, &awss3.CompleteMultipartUploadInput{
		Bucket: &files.bucket, Key: &key, UploadId: upload.UploadId,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
	}); err != nil {
		return fmt.Errorf("complete the upload: %w", err)
	}
	stored, err := files.size(ctx, key)
	if err != nil {
		return fmt.Errorf("check the stored size: %w", err)
	}
	if stored != size {
		return fmt.Errorf("the store holds %d bytes instead of %d", stored, size)
	}
	return nil
}

func (files *Files) sendPart(ctx context.Context, key string, uploadID *string, number int32, content *io.SectionReader) (*string, error) {
	checksum, err := contentMD5(content)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, partTimeout)
	defer cancel()
	part, err := files.client.UploadPart(ctx, &awss3.UploadPartInput{
		Bucket: &files.bucket, Key: &key, UploadId: uploadID, PartNumber: &number, Body: content,
		ContentLength: aws.Int64(content.Size()), ContentMD5: &checksum,
	})
	if err != nil {
		return nil, err
	}
	return part.ETag, nil
}

// Open finds the contents of fileID. They are requested as they are read, from the position
// asked for, until ctx ends.
func (files *Files) Open(ctx context.Context, fileID string) (io.ReadSeekCloser, error) {
	key, err := files.key(fileID)
	if err != nil {
		return nil, err
	}
	size, err := files.size(ctx, key)
	if err != nil {
		return nil, err
	}
	return &contents{ctx: ctx, files: files, key: key, size: size}, nil
}

// Remove deletes the contents of fileID. The store does not say whether there were any.
func (files *Files) Remove(ctx context.Context, fileID string) error {
	key, err := files.key(fileID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	_, err = files.client.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: &files.bucket, Key: &key})
	return notExist(err)
}

// FileIDs calls visit with the identifiers of the contents last written before before, at most
// batchSize at a time, page after page of the bucket. Anything else in the bucket is left out.
// visit may remove the files it is given. FileIDs stops at the end of ctx, or at the first error
// of visit, which it returns as is.
func (files *Files) FileIDs(ctx context.Context, before time.Time, batchSize int, visit func(fileIDs []string) error) error {
	batch := make([]string, 0, batchSize)
	pages := awss3.NewListObjectsV2Paginator(files.client, &awss3.ListObjectsV2Input{Bucket: &files.bucket, Prefix: &files.prefix})
	for pages.HasMorePages() {
		page, err := nextPage(ctx, pages)
		if err != nil {
			return fmt.Errorf("list the bucket: %w", err)
		}
		for _, object := range page.Contents {
			fileID, ours := files.fileID(object.Key)
			if !ours || object.LastModified == nil || !object.LastModified.Before(before) {
				continue
			}
			batch = append(batch, fileID)
			if len(batch) < batchSize {
				continue
			}
			if err := visit(batch); err != nil {
				return err
			}
			batch = batch[:0]
		}
	}
	if len(batch) == 0 {
		return nil
	}
	return visit(batch)
}

func nextPage(ctx context.Context, pages *awss3.ListObjectsV2Paginator) (*awss3.ListObjectsV2Output, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	return pages.NextPage(ctx)
}

// RemoveUnfinished deletes what the uploads started before before left behind after a hard stop:
// their temporary local files, and the parts already in the store, which are paid for but do not
// show in the bucket. It returns how many uploads it cleaned. A failure does not keep it from
// deleting the others.
func (files *Files) RemoveUnfinished(ctx context.Context, before time.Time) (int, error) {
	removed, localErr := files.spool.RemoveUnfinished(ctx, before)
	var (
		failures     int
		firstFailure error
	)
	input := &awss3.ListMultipartUploadsInput{Bucket: &files.bucket, Prefix: &files.prefix}
	for {
		page, err := files.unfinishedUploads(ctx, input)
		if err != nil {
			return removed, errors.Join(localErr, firstFailure, fmt.Errorf("list unfinished uploads: %w", err))
		}
		for _, upload := range page.Uploads {
			if _, ours := files.fileID(upload.Key); !ours || upload.Initiated == nil || !upload.Initiated.Before(before) {
				continue
			}
			switch err := files.abort(ctx, *upload.Key, aws.ToString(upload.UploadId)); {
			case err == nil:
				removed++
			case !errors.Is(err, fs.ErrNotExist):
				failures++
				if firstFailure == nil {
					firstFailure = err
				}
			}
		}
		if !aws.ToBool(page.IsTruncated) || page.NextKeyMarker == nil {
			break
		}
		input.KeyMarker, input.UploadIdMarker = page.NextKeyMarker, page.NextUploadIdMarker
	}
	if failures > 0 {
		firstFailure = fmt.Errorf("%d unfinished uploads left, first error: %w", failures, firstFailure)
	}
	return removed, errors.Join(localErr, firstFailure)
}

func (files *Files) unfinishedUploads(ctx context.Context, input *awss3.ListMultipartUploadsInput) (*awss3.ListMultipartUploadsOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	return files.client.ListMultipartUploads(ctx, input)
}

func (files *Files) abort(ctx context.Context, key, uploadID string) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	_, err := files.client.AbortMultipartUpload(ctx, &awss3.AbortMultipartUploadInput{Bucket: &files.bucket, Key: &key, UploadId: &uploadID})
	return notExist(err)
}

func (files *Files) size(ctx context.Context, key string) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	object, err := files.client.HeadObject(ctx, &awss3.HeadObjectInput{Bucket: &files.bucket, Key: &key})
	if err != nil {
		return 0, notExist(err)
	}
	if object.ContentLength == nil {
		return 0, errors.New("the store did not give the size of the file")
	}
	return *object.ContentLength, nil
}

func (files *Files) key(fileID string) (string, error) {
	if !disk.IsFileID(fileID) {
		return "", fmt.Errorf("%w: %q", disk.ErrInvalidFileID, fileID)
	}
	return files.prefix + fileID, nil
}

// fileID gives back the identifier that key was made from, if the service made it.
func (files *Files) fileID(key *string) (string, bool) {
	fileID, found := strings.CutPrefix(aws.ToString(key), files.prefix)
	return fileID, found && disk.IsFileID(fileID)
}

// notExist makes a 404 of the store an fs.ErrNotExist error, as the disk gives.
func notExist(err error) error {
	var response interface{ HTTPStatusCode() int }
	if errors.As(err, &response) && response.HTTPStatusCode() == http.StatusNotFound {
		return fmt.Errorf("%w: %w", fs.ErrNotExist, err)
	}
	return err
}

// contentMD5 gives the Content-MD5 header of content, and goes back to its start.
func contentMD5(content io.ReadSeeker) (string, error) {
	hash := md5.New() //nolint:gosec // See the import.
	if _, err := io.Copy(hash, content); err != nil {
		return "", fmt.Errorf("read temporary file: %w", err)
	}
	if _, err := content.Seek(0, io.SeekStart); err != nil {
		return "", fmt.Errorf("read temporary file: %w", err)
	}
	return base64.StdEncoding.EncodeToString(hash.Sum(nil)), nil
}
