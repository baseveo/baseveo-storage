package s3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
)

// contents reads a file of the store from any position. When the connection breaks, it asks for
// the rest: the contents under a key never change, so both halves belong together.
type contents struct {
	// ctx is the one of the request that opened the file: io.Reader has no other way to get it.
	ctx    context.Context
	files  *Files
	key    string
	size   int64
	offset int64
	// body gives the bytes from offset on, or is nil until they are asked for.
	body io.ReadCloser
	// cancel ends the request that body comes from.
	cancel context.CancelFunc
	// failures counts the broken connections since the last byte received.
	failures int
}

func (file *contents) Read(buffer []byte) (int, error) {
	if len(buffer) == 0 {
		return 0, nil
	}
	for file.offset < file.size {
		if file.body == nil {
			if err := file.request(); err != nil {
				return 0, err
			}
		}
		n, err := file.receive(buffer[:min(int64(len(buffer)), file.size-file.offset)])
		file.offset += int64(n)
		if err != nil {
			file.drop()
		}
		if n > 0 {
			file.failures = 0
			return n, nil
		}
		if err == nil {
			continue
		}
		if file.ctx.Err() != nil {
			return 0, file.ctx.Err()
		}
		file.failures++
		if file.failures == maximumAttempts {
			if errors.Is(err, io.EOF) {
				// Never a bare io.EOF: the reader would take a cut file for a whole one.
				err = io.ErrUnexpectedEOF
			}
			return 0, fmt.Errorf("read contents at byte %d of %d: %w", file.offset, file.size, err)
		}
	}
	return 0, io.EOF
}

// request asks for the bytes from offset on.
func (file *contents) request() error {
	ctx, cancel := context.WithCancel(file.ctx)
	object, err := file.files.client.GetObject(ctx, &awss3.GetObjectInput{
		Bucket: &file.files.bucket, Key: &file.key, Range: aws.String(fmt.Sprintf("bytes=%d-", file.offset)),
	})
	if err != nil {
		cancel()
		return fmt.Errorf("request contents: %w", notExist(err))
	}
	// A store that ignored the range would send the start of the file instead.
	expected := fmt.Sprintf("bytes %d-%d/%d", file.offset, file.size-1, file.size)
	if given := strings.TrimSpace(aws.ToString(object.ContentRange)); given != expected {
		cancel()
		return errors.Join(fmt.Errorf("the store answered with the range %q instead of %q", given, expected), object.Body.Close())
	}
	file.body, file.cancel = object.Body, cancel
	return nil
}

// receive reads from body, and ends the request if nothing comes for too long.
func (file *contents) receive(buffer []byte) (int, error) {
	stalled := time.AfterFunc(file.files.stallTimeout, file.cancel)
	defer stalled.Stop()
	return file.body.Read(buffer)
}

func (file *contents) drop() {
	if file.body == nil {
		return
	}
	// The request ends first: Close would otherwise wait for bytes that nobody reads.
	file.cancel()
	_ = file.body.Close()
	file.body = nil
}

// Seek moves the position without asking anything of the store.
func (file *contents) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += file.offset
	case io.SeekEnd:
		offset += file.size
	default:
		return 0, errors.New("seek: invalid whence")
	}
	if offset < 0 {
		return 0, errors.New("seek: negative position")
	}
	if offset != file.offset {
		file.drop()
		file.offset = offset
	}
	return offset, nil
}

func (file *contents) Close() error {
	file.drop()
	return nil
}
