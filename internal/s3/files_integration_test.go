//go:build integration

package s3_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"io/fs"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/baseveo/baseveo-storage/internal/disk"
	"github.com/baseveo/baseveo-storage/internal/s3"
)

// setUp opens the bucket named by the BASEVEO_STORAGE_TEST_S3_ variables, creating it if needed,
// under a prefix of its own that the end of the test empties.
func setUp(t *testing.T) (*s3.Files, *awss3.Client, s3.Settings) {
	t.Helper()
	variable := func(name string) string { return os.Getenv("BASEVEO_STORAGE_TEST_S3_" + name) }
	settings := s3.Settings{
		Endpoint: variable("ENDPOINT"), Region: variable("REGION"), Bucket: variable("BUCKET"), Prefix: "test-" + rand.Text() + "/",
		AccessKeyID: variable("ACCESS_KEY_ID"), SecretAccessKey: variable("SECRET_ACCESS_KEY"),
	}
	if settings.Bucket == "" {
		t.Skip("BASEVEO_STORAGE_TEST_S3_BUCKET is not set")
	}
	options := awss3.Options{
		Region: settings.Region, UsePathStyle: settings.Endpoint != "",
		Credentials:                credentials.NewStaticCredentialsProvider(settings.AccessKeyID, settings.SecretAccessKey, ""),
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
	}
	if settings.Endpoint != "" {
		options.BaseEndpoint = &settings.Endpoint
	}
	client := awss3.New(options)
	files := open(t, settings)
	if files.Check(t.Context()) != nil {
		// Another test may create it at the same time.
		_, _ = client.CreateBucket(t.Context(), &awss3.CreateBucketInput{Bucket: &settings.Bucket})
	}
	require.NoError(t, files.Check(t.Context()))
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		later := time.Now().Add(time.Hour)
		_, err := files.RemoveUnfinished(ctx, later)
		assert.NoError(t, err)
		assert.NoError(t, files.FileIDs(ctx, later, 100, func(fileIDs []string) error {
			for _, id := range fileIDs {
				assert.NoError(t, files.Remove(ctx, id))
			}
			return nil
		}))
	})
	return files, client, settings
}

func open(t *testing.T, settings s3.Settings) *s3.Files {
	t.Helper()
	spool, err := disk.New(t.TempDir())
	require.NoError(t, err)
	return s3.New(settings, spool)
}

func readAll(t *testing.T, files *s3.Files, id string) []byte {
	t.Helper()
	file, err := files.Open(t.Context(), id)
	require.NoError(t, err)
	defer file.Close() //nolint:errcheck // Only read.
	content, err := io.ReadAll(file)
	require.NoError(t, err)
	return content
}

func TestStoreContentsComeBackWhole(t *testing.T) {
	files, _, settings := setUp(t)
	// The second service is another replica on the same bucket.
	replica := open(t, settings)
	const part = 16 << 20
	for name, size := range map[string]int{"empty": 0, "small": 1000, "one part": part, "just over a part": part + 1, "three parts": 2*part + 12345} {
		t.Run(name, func(t *testing.T) {
			content := make([]byte, size)
			_, _ = rand.Read(content)
			id := disk.NewFileID()

			written, err := files.Write(t.Context(), id, bytes.NewReader(content))

			require.NoError(t, err)
			assert.Equal(t, int64(size), written)
			assert.True(t, bytes.Equal(content, readAll(t, replica, id)), "the contents differ")
		})
	}
}

func TestStoreContentsAreReadFromAnyPosition(t *testing.T) {
	files, _, _ := setUp(t)
	id := disk.NewFileID()
	_, err := files.Write(t.Context(), id, strings.NewReader("0123456789"))
	require.NoError(t, err)
	file, err := files.Open(t.Context(), id)
	require.NoError(t, err)
	defer file.Close() //nolint:errcheck // Only read.

	size, err := file.Seek(0, io.SeekEnd)
	require.NoError(t, err)
	_, err = file.Seek(4, io.SeekStart)
	require.NoError(t, err)
	middle := make([]byte, 3)
	_, err = io.ReadFull(file, middle)
	require.NoError(t, err)
	_, err = file.Seek(0, io.SeekStart)
	require.NoError(t, err)
	whole, err := io.ReadAll(file)
	require.NoError(t, err)

	assert.Equal(t, int64(10), size)
	assert.Equal(t, "456", string(middle))
	assert.Equal(t, "0123456789", string(whole))
}

func TestStoreContentsRemovedDoNotExist(t *testing.T) {
	files, _, _ := setUp(t)
	id := disk.NewFileID()
	_, err := files.Write(t.Context(), id, strings.NewReader("x"))
	require.NoError(t, err)

	first, second := files.Remove(t.Context(), id), files.Remove(t.Context(), id)
	_, openErr := files.Open(t.Context(), id)

	require.NoError(t, first)
	if second != nil {
		require.ErrorIs(t, second, fs.ErrNotExist)
	}
	assert.ErrorIs(t, openErr, fs.ErrNotExist)
}

// The listing of a store gives 1000 files a page at most.
func TestStoreListsEveryPageWhileFilesAreRemoved(t *testing.T) {
	files, client, settings := setUp(t)
	const count = 1050
	foreign := settings.Prefix + "readme.txt"
	_, err := client.PutObject(t.Context(), &awss3.PutObjectInput{Bucket: &settings.Bucket, Key: &foreign, Body: strings.NewReader("x")})
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = client.DeleteObject(context.WithoutCancel(t.Context()), &awss3.DeleteObjectInput{Bucket: &settings.Bucket, Key: &foreign})
	})
	var writers sync.WaitGroup
	for range 20 {
		writers.Go(func() {
			for range (count + 19) / 20 {
				_, err := files.Write(t.Context(), disk.NewFileID(), strings.NewReader("x"))
				assert.NoError(t, err)
			}
		})
	}
	writers.Wait()
	const written = (count + 19) / 20 * 20
	nothing := func([]string) error { return errors.New("no file is that old") }

	seen := map[string]bool{}
	err = files.FileIDs(t.Context(), time.Now().Add(time.Hour), 400, func(fileIDs []string) error {
		assert.LessOrEqual(t, len(fileIDs), 400)
		for _, id := range fileIDs {
			seen[id] = true
			if len(seen)%2 == 0 {
				assert.NoError(t, files.Remove(t.Context(), id))
			}
		}
		return nil
	})

	require.NoError(t, err)
	assert.Len(t, seen, written)
	assert.NoError(t, files.FileIDs(t.Context(), time.Now().Add(-time.Hour), 400, nothing))
}

func TestStoreOnlyTouchesItsPrefix(t *testing.T) {
	files, _, settings := setUp(t)
	settings.Prefix += "other/"
	other := open(t, settings)
	id := disk.NewFileID()
	_, err := other.Write(t.Context(), id, strings.NewReader("theirs"))
	require.NoError(t, err)

	err = files.FileIDs(t.Context(), time.Now().Add(time.Hour), 10, func([]string) error { return errors.New("listed a file of another prefix") })
	removeErr := files.Remove(t.Context(), id)

	require.NoError(t, err)
	if removeErr != nil {
		require.ErrorIs(t, removeErr, fs.ErrNotExist)
	}
	assert.Equal(t, "theirs", string(readAll(t, other, id)))
	require.NoError(t, other.Remove(t.Context(), id))
}

func TestStoreAbandonsUnfinishedUploads(t *testing.T) {
	files, client, settings := setUp(t)
	key := settings.Prefix + disk.NewFileID()
	upload, err := client.CreateMultipartUpload(t.Context(), &awss3.CreateMultipartUploadInput{Bucket: &settings.Bucket, Key: &key})
	require.NoError(t, err)
	_, err = client.UploadPart(t.Context(), &awss3.UploadPartInput{
		Bucket: &settings.Bucket, Key: &key, UploadId: upload.UploadId, PartNumber: aws.Int32(1), Body: strings.NewReader("x"),
	})
	require.NoError(t, err)

	recent, recentErr := files.RemoveUnfinished(t.Context(), time.Now().Add(-time.Hour))
	removed, removedErr := files.RemoveUnfinished(t.Context(), time.Now().Add(time.Hour))
	again, againErr := files.RemoveUnfinished(t.Context(), time.Now().Add(time.Hour))

	require.NoError(t, errors.Join(recentErr, removedErr, againErr))
	assert.Equal(t, []int{0, 1, 0}, []int{recent, removed, again})
}

func TestStoreCheckTellsWhatIsWrong(t *testing.T) {
	_, _, settings := setUp(t)
	for name, change := range map[string]func(*s3.Settings){
		"missing bucket": func(settings *s3.Settings) { settings.Bucket += "-missing" },
		"wrong secret":   func(settings *s3.Settings) { settings.SecretAccessKey = "wrong" },
	} {
		t.Run(name, func(t *testing.T) {
			wrong := settings
			change(&wrong)

			assert.ErrorContains(t, open(t, wrong).Check(t.Context()), "remote store")
		})
	}
}

func TestStoreMarkIsWrittenOnce(t *testing.T) {
	files, client, settings := setUp(t)
	t.Cleanup(func() {
		key := settings.Prefix + "baseveo-database"
		_, err := client.DeleteObject(context.WithoutCancel(t.Context()), &awss3.DeleteObjectInput{Bucket: &settings.Bucket, Key: &key})
		assert.NoError(t, err)
	})
	none, err := files.ReadMark(t.Context())
	require.NoError(t, err)
	assert.Empty(t, none)

	// Several services start at the same time.
	var group sync.WaitGroup
	for index := range 8 {
		replica := open(t, settings)
		group.Go(func() { assert.NoError(t, replica.WriteMark(t.Context(), "mark-"+strings.Repeat("x", index))) })
	}
	group.Wait()
	first, err := files.ReadMark(t.Context())
	require.NoError(t, err)
	require.NoError(t, files.WriteMark(t.Context(), "late"))
	second, err := files.ReadMark(t.Context())
	require.NoError(t, err)

	assert.Contains(t, first, "mark-")
	assert.Equal(t, first, second)
	// Never taken for a file.
	assert.NoError(t, files.FileIDs(t.Context(), time.Now().Add(time.Hour), 10, func([]string) error { return errors.New("listed the mark") }))
}
