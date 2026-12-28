package s3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
)

const (
	// markName is the key of the mark, after the prefix. It is no file identifier, so the mark
	// is never listed among the contents.
	markName = "baseveo-database"
	// maximumMarkBytes is more than a mark takes, even one written by hand.
	maximumMarkBytes = 256
)

// MarkName says where the mark is, as the tools for S3 write it.
func (files *Files) MarkName() string {
	return "s3://" + files.bucket + "/" + files.prefix + markName
}

// ReadMark returns the text of the mark, or "" if there is none.
func (files *Files) ReadMark(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	object, err := files.client.GetObject(ctx, &awss3.GetObjectInput{Bucket: &files.bucket, Key: files.markKey()})
	if err = notExist(err); errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer object.Body.Close() //nolint:errcheck // Only read.
	content, err := io.ReadAll(io.LimitReader(object.Body, maximumMarkBytes))
	if err != nil {
		return "", err
	}
	// A mark written by hand often ends with a new line.
	mark := strings.TrimSpace(string(content))
	if mark == "" {
		return "", fmt.Errorf("%s is empty", files.MarkName())
	}
	return mark, nil
}

// WriteMark writes the mark, unless there is one: of two services that start together, only the
// first writes it.
func (files *Files) WriteMark(ctx context.Context, mark string) error {
	content := strings.NewReader(mark)
	checksum, err := contentMD5(content)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	_, err = files.client.PutObject(ctx, &awss3.PutObjectInput{
		Bucket: &files.bucket, Key: files.markKey(), Body: content, IfNoneMatch: aws.String("*"),
		ContentLength: aws.Int64(int64(len(mark))), ContentMD5: &checksum, ContentType: aws.String("text/plain"),
	})
	var response interface{ HTTPStatusCode() int }
	if errors.As(err, &response) && response.HTTPStatusCode() == http.StatusPreconditionFailed {
		return nil
	}
	return err
}

func (files *Files) markKey() *string { return aws.String(files.prefix + markName) }
