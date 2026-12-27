package objects_test

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/baseveo/baseveo-storage/internal/objects"
)

func TestUploadStoresContentsThenTheirDescription(t *testing.T) {
	service, metadata, files := newService()

	object, created, err := service.Upload(t.Context(), alice, objects.UploadRequest{Location: objects.Location{Bucket: "avatars", Name: "alice/me.png"}, ContentType: "image/png", Content: strings.NewReader("png bytes"), Replace: false})

	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, objects.Object{
		Bucket: "avatars", Name: "alice/me.png", Size: 9, ContentType: "image/png", CacheControl: "max-age=3600",
		UserMetadata: json.RawMessage(`{}`), CreatedAt: uploadedAt, UpdatedAt: uploadedAt, FileID: "file-1",
	}, object)
	assert.Equal(t, []byte("png bytes"), files.contents["file-1"])
	assert.Equal(t, "file-1", metadata.objects["avatars/alice/me.png"].FileID)
}

func TestUploadDefaultsToBinaryContent(t *testing.T) {
	service, _, _ := newService()

	object, _, err := service.Upload(t.Context(), alice, objects.UploadRequest{Location: objects.Location{Bucket: "avatars", Name: "notes"}, ContentType: "", Content: strings.NewReader("x"), Replace: false})

	require.NoError(t, err)
	assert.Equal(t, "application/octet-stream", object.ContentType)
}

func TestReplacingAnObjectSchedulesTheRemovalOfTheOldContents(t *testing.T) {
	service, metadata, files := newService()
	_, _, err := service.Upload(t.Context(), alice, objects.UploadRequest{Location: objects.Location{Bucket: "avatars", Name: "me.png"}, ContentType: "image/png", Content: strings.NewReader("old"), Replace: false})
	require.NoError(t, err)

	_, created, err := service.Upload(t.Context(), alice, objects.UploadRequest{Location: objects.Location{Bucket: "avatars", Name: "me.png"}, ContentType: "image/png", Content: strings.NewReader("new"), Replace: true})

	require.NoError(t, err)
	assert.False(t, created)
	assert.Contains(t, metadata.removals, "file-1")
	assert.NotContains(t, metadata.removals, "file-2")
	assert.Equal(t, []byte("new"), files.contents["file-2"])
}

func TestARefusedUploadLeavesNoContents(t *testing.T) {
	tests := []struct {
		name          string
		refusal       error
		bucket        string
		existing      bool
		refusedFileID string
		expectedError error
	}{
		{name: "policy refuses", refusal: objects.ErrPermissionDenied, bucket: "avatars", refusedFileID: "file-1", expectedError: objects.ErrPermissionDenied},
		{name: "existing object without replace", bucket: "avatars", existing: true, refusedFileID: "file-2", expectedError: objects.ErrAlreadyExists},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service, metadata, files := newService()
			if test.existing {
				_, _, err := service.Upload(t.Context(), alice, objects.UploadRequest{Location: objects.Location{Bucket: test.bucket, Name: "me.png"}, ContentType: "", Content: strings.NewReader("first"), Replace: false})
				require.NoError(t, err)
			}
			metadata.refusal = test.refusal

			_, _, err := service.Upload(t.Context(), alice, objects.UploadRequest{Location: objects.Location{Bucket: test.bucket, Name: "me.png"}, ContentType: "", Content: strings.NewReader("second"), Replace: false})

			require.ErrorIs(t, err, test.expectedError)
			assert.NotContains(t, files.contents, test.refusedFileID)
			assert.Contains(t, files.removed, test.refusedFileID)
		})
	}
}

func TestUploadChecksTheLocationBeforeStoringAnything(t *testing.T) {
	tests := []struct {
		name   string
		bucket string
		object string
	}{
		{name: "uppercase bucket", bucket: "Avatars", object: "me.png"},
		{name: "parent segment", bucket: "avatars", object: "../auth/users"},
		{name: "empty segment", bucket: "avatars", object: "alice//me.png"},
		{name: "leading slash", bucket: "avatars", object: "/me.png"},
		{name: "control character", bucket: "avatars", object: "me\n.png"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service, metadata, files := newService()

			_, _, err := service.Upload(t.Context(), alice, objects.UploadRequest{Location: objects.Location{Bucket: test.bucket, Name: test.object}, ContentType: "", Content: strings.NewReader("x"), Replace: false})

			require.ErrorIs(t, err, objects.ErrInvalidInput)
			assert.Empty(t, files.contents)
			assert.Zero(t, metadata.calls)
		})
	}
}

func TestUploadRejectsAMalformedContentType(t *testing.T) {
	service, _, files := newService()

	_, _, err := service.Upload(t.Context(), alice, objects.UploadRequest{Location: objects.Location{Bucket: "avatars", Name: "me.png"}, ContentType: "image/png; =broken", Content: strings.NewReader("x"), Replace: false})

	require.ErrorIs(t, err, objects.ErrInvalidInput)
	assert.Empty(t, files.contents)
}

func TestAFailedWriteRecordsNothing(t *testing.T) {
	service, metadata, _ := newService()
	failing := io.MultiReader(strings.NewReader("part"), errorReader{errors.New("connection reset")})

	_, _, err := service.Upload(t.Context(), alice, objects.UploadRequest{Location: objects.Location{Bucket: "avatars", Name: "me.png"}, ContentType: "", Content: failing, Replace: false})

	require.Error(t, err)
	assert.Zero(t, metadata.calls)
}

type errorReader struct{ err error }

func (reader errorReader) Read([]byte) (int, error) { return 0, reader.err }

func TestDownloadOpensTheContents(t *testing.T) {
	service, _, _ := newService()
	_, _, err := service.Upload(t.Context(), alice, objects.UploadRequest{Location: objects.Location{Bucket: "avatars", Name: "me.png"}, ContentType: "image/png", Content: strings.NewReader("png bytes"), Replace: false})
	require.NoError(t, err)

	object, file, err := service.Download(t.Context(), alice, objects.Location{Bucket: "avatars", Name: "me.png"})

	require.NoError(t, err)
	content, err := io.ReadAll(file)
	require.NoError(t, err)
	assert.Equal(t, "png bytes", string(content))
	assert.Equal(t, "image/png", object.ContentType)
}

func TestDownloadReportsContentsDeletedInTheMeantimeAsNotFound(t *testing.T) {
	service, _, files := newService()
	_, _, err := service.Upload(t.Context(), alice, objects.UploadRequest{Location: objects.Location{Bucket: "avatars", Name: "me.png"}, ContentType: "", Content: strings.NewReader("x"), Replace: false})
	require.NoError(t, err)
	delete(files.contents, "file-1")

	_, _, err = service.Download(t.Context(), alice, objects.Location{Bucket: "avatars", Name: "me.png"})

	require.ErrorIs(t, err, objects.ErrNotFound)
}

func TestDeleteRemovesTheDescriptionAndSchedulesTheRemovalOfTheContents(t *testing.T) {
	service, metadata, _ := newService()
	_, _, err := service.Upload(t.Context(), alice, objects.UploadRequest{Location: objects.Location{Bucket: "avatars", Name: "me.png"}, ContentType: "", Content: strings.NewReader("x"), Replace: false})
	require.NoError(t, err)

	_, err = service.Delete(t.Context(), alice, objects.Location{Bucket: "avatars", Name: "me.png"})

	require.NoError(t, err)
	assert.Empty(t, metadata.objects)
	assert.Contains(t, metadata.removals, "file-1")
}

func TestARefusedDeleteKeepsTheContents(t *testing.T) {
	service, metadata, files := newService()
	_, _, err := service.Upload(t.Context(), alice, objects.UploadRequest{Location: objects.Location{Bucket: "avatars", Name: "me.png"}, ContentType: "", Content: strings.NewReader("x"), Replace: false})
	require.NoError(t, err)
	metadata.refusal = objects.ErrPermissionDenied

	_, err = service.Delete(t.Context(), alice, objects.Location{Bucket: "avatars", Name: "me.png"})

	require.ErrorIs(t, err, objects.ErrPermissionDenied)
	assert.Empty(t, files.removed)
}

func TestListChecksThePage(t *testing.T) {
	tests := []struct {
		name    string
		options objects.ListOptions
	}{
		{name: "zero limit", options: objects.ListOptions{Limit: 0}},
		{name: "limit over 1000", options: objects.ListOptions{Limit: 1001}},
		{name: "negative offset", options: objects.ListOptions{Limit: 10, Offset: -1}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service, metadata, _ := newService()

			_, err := service.List(t.Context(), alice, "avatars", test.options)

			require.ErrorIs(t, err, objects.ErrInvalidInput)
			assert.Zero(t, metadata.calls)
		})
	}
}

func TestAnUploadToAnUnknownBucketWritesNothing(t *testing.T) {
	service, _, files := newService()

	_, _, err := service.Upload(t.Context(), alice, objects.UploadRequest{Location: objects.Location{Bucket: "missing", Name: "me.png"}, Content: strings.NewReader("x")})

	require.ErrorIs(t, err, objects.ErrBucketNotFound)
	assert.Empty(t, files.contents)
}
