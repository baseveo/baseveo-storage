//go:build integration

package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"io"
	"log/slog"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/baseveo/baseveo-storage/internal/disk"
	"github.com/baseveo/baseveo-storage/internal/objects"
	"github.com/baseveo/baseveo-storage/internal/postgres"
	"github.com/baseveo/baseveo-storage/internal/s3"
)

// restoreTest has one bucket prefix and several databases on the test server.
type restoreTest struct {
	t        *testing.T
	server   *pgxpool.Pool
	client   *awss3.Client
	settings s3.Settings
}

var admin = objects.Caller{Role: objects.RoleService}

func newRestoreTest(t *testing.T) *restoreTest {
	t.Helper()
	variable := func(name string) string { return os.Getenv("BASEVEO_STORAGE_TEST_" + name) }
	if variable("DATABASE_URL") == "" || variable("S3_BUCKET") == "" {
		t.Skip("BASEVEO_STORAGE_TEST_DATABASE_URL or BASEVEO_STORAGE_TEST_S3_BUCKET is not set")
	}
	test := &restoreTest{t: t, settings: s3.Settings{
		Endpoint: variable("S3_ENDPOINT"), Region: variable("S3_REGION"), Bucket: variable("S3_BUCKET"), Prefix: "restore-" + rand.Text() + "/",
		AccessKeyID: variable("S3_ACCESS_KEY_ID"), SecretAccessKey: variable("S3_SECRET_ACCESS_KEY"),
	}}
	options := awss3.Options{
		Region: test.settings.Region, UsePathStyle: test.settings.Endpoint != "",
		Credentials: credentials.NewStaticCredentialsProvider(test.settings.AccessKeyID, test.settings.SecretAccessKey, ""),
	}
	if test.settings.Endpoint != "" {
		options.BaseEndpoint = &test.settings.Endpoint
	}
	test.client = awss3.New(options)
	// The tests of internal/s3 may have created it.
	_, _ = test.client.CreateBucket(t.Context(), &awss3.CreateBucketInput{Bucket: &test.settings.Bucket})
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		for _, key := range test.keys(ctx) {
			_, err := test.client.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: &test.settings.Bucket, Key: &key})
			assert.NoError(t, err)
		}
	})
	var err error
	test.server, err = pgxpool.New(t.Context(), variable("DATABASE_URL"))
	require.NoError(t, err)
	t.Cleanup(test.server.Close)
	return test
}

func (test *restoreTest) keys(ctx context.Context) []string {
	test.t.Helper()
	page, err := test.client.ListObjectsV2(ctx, &awss3.ListObjectsV2Input{Bucket: &test.settings.Bucket, Prefix: &test.settings.Prefix})
	require.NoError(test.t, err)
	var keys []string
	for _, object := range page.Contents {
		keys = append(keys, *object.Key)
	}
	return keys
}

// database creates a database, a copy of template unless it is empty: what a backup restores.
func (test *restoreTest) database(template string) string {
	test.t.Helper()
	name := "storage_restore_" + strings.ToLower(rand.Text())
	statement := "CREATE DATABASE " + pgx.Identifier{name}.Sanitize()
	if template != "" {
		statement += " TEMPLATE " + pgx.Identifier{template}.Sanitize()
	}
	_, err := test.server.Exec(test.t.Context(), statement)
	require.NoError(test.t, err)
	test.t.Cleanup(func() {
		_, err := test.server.Exec(context.WithoutCancel(test.t.Context()), "DROP DATABASE "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)")
		assert.NoError(test.t, err)
	})
	return name
}

// with runs use on a service that starts on database. Its clock is two hours ahead, so that the
// files just written are old enough to be orphans.
func (test *restoreTest) with(database string, use func(*objects.Service)) {
	test.t.Helper()
	address, err := url.Parse(os.Getenv("BASEVEO_STORAGE_TEST_DATABASE_URL"))
	require.NoError(test.t, err)
	address.Path = "/" + database
	pool, err := pgxpool.New(test.t.Context(), address.String())
	require.NoError(test.t, err)
	// Closed at once: a database in use cannot be copied.
	defer pool.Close()
	require.NoError(test.t, postgres.Migrate(test.t.Context(), pool))
	spool, err := disk.New(test.t.TempDir())
	require.NoError(test.t, err)
	use(objects.NewService(objects.Dependencies{
		Metadata: postgres.NewMetadata(pool, pool, 10*time.Second), Files: s3.New(test.settings, spool),
		NewFileID: disk.NewFileID, NewSecret: newSecret, SigningSecret: []byte(strings.Repeat("s", 32)), MaxFileSize: 1 << 20,
		Now: func() time.Time { return time.Now().Add(2 * time.Hour) }, Logger: slog.New(slog.DiscardHandler),
	}))
}

func (test *restoreTest) upload(service *objects.Service, names ...string) {
	test.t.Helper()
	for _, name := range names {
		_, _, err := service.Upload(test.t.Context(), admin, objects.UploadRequest{
			Location: objects.Location{Bucket: "files", Name: name}, ContentType: "text/plain", Content: strings.NewReader("contents of " + name),
		})
		require.NoError(test.t, err)
	}
}

// interrupt leaves an upload in parts unfinished, and an orphan file.
func (test *restoreTest) interrupt() {
	test.t.Helper()
	key, orphan := test.settings.Prefix+disk.NewFileID(), test.settings.Prefix+disk.NewFileID()
	_, err := test.client.CreateMultipartUpload(test.t.Context(), &awss3.CreateMultipartUploadInput{Bucket: &test.settings.Bucket, Key: &key})
	require.NoError(test.t, err)
	_, err = test.client.PutObject(test.t.Context(), &awss3.PutObjectInput{Bucket: &test.settings.Bucket, Key: &orphan, Body: strings.NewReader("lost")})
	require.NoError(test.t, err)
}

func (test *restoreTest) unfinished() int {
	test.t.Helper()
	page, err := test.client.ListMultipartUploads(test.t.Context(), &awss3.ListMultipartUploadsInput{Bucket: &test.settings.Bucket, Prefix: &test.settings.Prefix})
	require.NoError(test.t, err)
	return len(page.Uploads)
}

func (test *restoreTest) createBucket(service *objects.Service) {
	test.t.Helper()
	_, err := service.CreateBucket(test.t.Context(), admin, objects.Bucket{ID: "files"})
	require.NoError(test.t, err)
}

func TestARestoreKeepsTheFilesOfTheBucket(t *testing.T) {
	test := newRestoreTest(t)
	original := test.database("")
	names := []string{"a.txt", "b.txt", "c.txt"}
	test.with(original, func(service *objects.Service) {
		_, err := service.RemoveOrphanFiles(t.Context())
		require.NoError(t, err)
		test.createBucket(service)
		test.upload(service, names...)
	})
	test.interrupt()
	before := test.keys(t.Context())

	// The new server starts before its database is restored.
	test.with(test.database(""), func(service *objects.Service) {
		report, err := service.RemoveOrphanFiles(t.Context())
		require.ErrorIs(t, err, objects.ErrOrphansKept)
		assert.Zero(t, report.Removed)
	})
	assert.Equal(t, before, test.keys(t.Context()))
	assert.Equal(t, 1, test.unfinished())

	// Once it is, the search works again by itself: it deletes the orphan and the upload.
	test.with(test.database(original), func(service *objects.Service) {
		report, err := service.RemoveOrphanFiles(t.Context())
		require.NoError(t, err)
		assert.Equal(t, 2, report.Removed)
		for _, name := range names {
			_, contents, err := service.Download(t.Context(), admin, objects.Location{Bucket: "files", Name: name})
			require.NoError(t, err)
			content, err := io.ReadAll(contents)
			require.NoError(t, errors.Join(err, contents.Close()))
			assert.Equal(t, sha256.Sum256([]byte("contents of "+name)), sha256.Sum256(content))
		}
	})
	assert.Len(t, test.keys(t.Context()), len(names)+1, "the files and the mark")
	assert.Zero(t, test.unfinished())
}

func TestAnOlderBackupKeepsTheFilesSentSince(t *testing.T) {
	for name, scenario := range map[string]struct {
		sent int
		// unmark follows the README: the mark goes before an older backup is restored.
		unmark bool
	}{
		"many": {sent: 11},
		"few":  {sent: 1, unmark: true},
	} {
		t.Run(name, func(t *testing.T) {
			test := newRestoreTest(t)
			original := test.database("")
			test.with(original, func(service *objects.Service) {
				test.createBucket(service)
				test.upload(service, "old.txt")
				_, err := service.RemoveOrphanFiles(t.Context())
				require.NoError(t, err)
			})
			backup := test.database(original)
			test.with(original, func(service *objects.Service) {
				for index := range scenario.sent {
					test.upload(service, "new-"+strconv.Itoa(index)+".txt")
				}
			})
			if scenario.unmark {
				_, err := test.client.DeleteObject(t.Context(), &awss3.DeleteObjectInput{Bucket: &test.settings.Bucket, Key: aws.String(test.settings.Prefix + "baseveo-database")})
				require.NoError(t, err)
			}
			before := test.keys(t.Context())

			test.with(backup, func(service *objects.Service) {
				_, err := service.RemoveOrphanFiles(t.Context())
				require.ErrorIs(t, err, objects.ErrOrphansKept)
			})

			assert.Equal(t, before, test.keys(t.Context()))
		})
	}
}
