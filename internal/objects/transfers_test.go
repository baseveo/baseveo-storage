package objects_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/baseveo/baseveo-storage/internal/objects"
)

func TestMovingAFileKeepsItsContents(t *testing.T) {
	fixture := newServiceFixture()
	uploadText(t, fixture.service, "avatars", "draft.txt", "x")

	moved, err := fixture.service.Move(t.Context(), alice, objects.Location{Bucket: "avatars", Name: "draft.txt"}, objects.Location{Bucket: "logos", Name: "final.txt"})

	require.NoError(t, err)
	assert.Equal(t, "final.txt", moved.Name)
	assert.Equal(t, "file-1", fixture.metadata.objects["logos/final.txt"].FileID)
	assert.NotContains(t, fixture.metadata.objects, "avatars/draft.txt")
	assert.Empty(t, fixture.files.removed)
}

func TestMovingIntoABucketThatRefusesTheTypeFails(t *testing.T) {
	fixture := newServiceFixture()
	uploadText(t, fixture.service, "avatars", "notes.txt", "x")
	fixture.metadata.buckets["logos"] = objects.Bucket{ID: "logos", AllowedMimeTypes: []string{"image/*"}}

	_, err := fixture.service.Move(t.Context(), alice, objects.Location{Bucket: "avatars", Name: "notes.txt"}, objects.Location{Bucket: "logos", Name: "notes.txt"})

	var inputError *objects.InputError
	require.ErrorAs(t, err, &inputError)
	assert.Equal(t, objects.ReasonContentTypeNotAllowed, inputError.Reason)
	assert.Contains(t, fixture.metadata.objects, "avatars/notes.txt")
}

func TestACopyHasContentsOfItsOwn(t *testing.T) {
	fixture := newServiceFixture()
	_, _, err := fixture.service.Upload(t.Context(), alice, objects.UploadRequest{
		Location: objects.Location{Bucket: "avatars", Name: "me.png"}, ContentType: "image/png", UserMetadata: `{"alt":"me"}`, Content: strings.NewReader("png bytes"),
	})
	require.NoError(t, err)

	copied, err := fixture.service.Copy(t.Context(), alice, objects.Location{Bucket: "avatars", Name: "me.png"}, objects.Location{Bucket: "avatars", Name: "copy.png"})
	require.NoError(t, err)
	_, deleteErr := fixture.service.Delete(t.Context(), alice, objects.Location{Bucket: "avatars", Name: "me.png"})

	require.NoError(t, deleteErr)
	assert.Equal(t, "file-2", copied.FileID)
	assert.Equal(t, "image/png", copied.ContentType)
	assert.JSONEq(t, `{"alt":"me"}`, string(copied.UserMetadata))
	assert.Equal(t, []byte("png bytes"), fixture.files.contents["file-2"])
}

func TestACopyOntoAnExistingFileLeavesNoContentsBehind(t *testing.T) {
	fixture := newServiceFixture()
	uploadText(t, fixture.service, "avatars", "a.txt", "a")
	uploadText(t, fixture.service, "avatars", "b.txt", "b")

	_, err := fixture.service.Copy(t.Context(), alice, objects.Location{Bucket: "avatars", Name: "a.txt"}, objects.Location{Bucket: "avatars", Name: "b.txt"})

	require.ErrorIs(t, err, objects.ErrAlreadyExists)
	assert.NotContains(t, fixture.files.contents, "file-3")
	assert.Equal(t, []byte("b"), fixture.files.contents["file-2"])
}

func TestDeletingSeveralFilesSchedulesTheRemovalOfTheirContents(t *testing.T) {
	fixture := newServiceFixture()
	uploadText(t, fixture.service, "avatars", "a.txt", "a")
	uploadText(t, fixture.service, "avatars", "b.txt", "b")

	deleted, err := fixture.service.DeleteMany(t.Context(), alice, "avatars", []string{"a.txt", "b.txt", "missing.txt"})

	require.NoError(t, err)
	assert.Len(t, deleted, 2)
	assert.True(t, contains(deleted, "a.txt"))
	assert.Contains(t, fixture.metadata.removals, "file-1")
	assert.Contains(t, fixture.metadata.removals, "file-2")
}

func TestDeletingSeveralFilesTakesOneToAThousandNames(t *testing.T) {
	for _, names := range [][]string{nil, make([]string, 1001)} {
		service, _, _ := newService()

		_, err := service.DeleteMany(t.Context(), alice, "avatars", names)

		var inputError *objects.InputError
		require.ErrorAs(t, err, &inputError)
		assert.Equal(t, "names", inputError.Parameter)
	}
}
