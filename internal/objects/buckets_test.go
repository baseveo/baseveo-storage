package objects_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/baseveo/baseveo-storage/internal/objects"
)

func pointerTo[T any](value T) *T { return &value }

func uploadText(t *testing.T, service *objects.Service, bucket, name, content string) {
	t.Helper()
	_, _, err := service.Upload(t.Context(), alice, objects.UploadRequest{
		Location: objects.Location{Bucket: bucket, Name: name}, ContentType: "text/plain", Content: strings.NewReader(content),
	})
	require.NoError(t, err)
}

func TestABucketRefusesFilesOverItsOwnSizeLimit(t *testing.T) {
	fixture := newServiceFixture()
	fixture.metadata.buckets["avatars"] = objects.Bucket{ID: "avatars", FileSizeLimit: pointerTo[int64](4)}

	_, _, err := fixture.service.Upload(t.Context(), alice, objects.UploadRequest{
		Location: objects.Location{Bucket: "avatars", Name: "me.png"}, Content: strings.NewReader("12345"),
	})

	var tooLarge *objects.FileTooLargeError
	require.ErrorAs(t, err, &tooLarge)
	assert.Equal(t, int64(4), tooLarge.Limit)
	assert.Empty(t, fixture.files.contents)
}

func TestABucketLimitNeverRaisesTheServicesOwn(t *testing.T) {
	fixture := newServiceFixture()
	fixture.metadata.buckets["avatars"] = objects.Bucket{ID: "avatars", FileSizeLimit: pointerTo[int64](1 << 30)}

	_, _, err := fixture.service.Upload(t.Context(), alice, objects.UploadRequest{
		Location: objects.Location{Bucket: "avatars", Name: "me.png"}, Content: strings.NewReader(strings.Repeat("a", serviceMaxFileSize+1)),
	})

	var tooLarge *objects.FileTooLargeError
	require.ErrorAs(t, err, &tooLarge)
	assert.Equal(t, int64(serviceMaxFileSize), tooLarge.Limit)
}

func TestAFileAtExactlyTheLimitIsAccepted(t *testing.T) {
	fixture := newServiceFixture()
	fixture.metadata.buckets["avatars"] = objects.Bucket{ID: "avatars", FileSizeLimit: pointerTo[int64](4)}

	object, _, err := fixture.service.Upload(t.Context(), alice, objects.UploadRequest{
		Location: objects.Location{Bucket: "avatars", Name: "me.png"}, Content: strings.NewReader("1234"),
	})

	require.NoError(t, err)
	assert.Equal(t, int64(4), object.Size)
}

func TestABucketAcceptsOnlyTheTypesItLists(t *testing.T) {
	tests := []struct {
		contentType string
		accepted    bool
	}{
		{contentType: "image/png", accepted: true},
		{contentType: "image/webp", accepted: true},
		{contentType: "text/plain; charset=utf-8", accepted: true},
		{contentType: "text/html", accepted: false},
		{contentType: "", accepted: false},
	}
	for _, test := range tests {
		t.Run(test.contentType, func(t *testing.T) {
			fixture := newServiceFixture()
			fixture.metadata.buckets["avatars"] = objects.Bucket{ID: "avatars", AllowedMimeTypes: []string{"image/*", "text/plain"}}

			_, _, err := fixture.service.Upload(t.Context(), alice, objects.UploadRequest{
				Location: objects.Location{Bucket: "avatars", Name: "file"}, ContentType: test.contentType, Content: strings.NewReader("x"),
			})

			if test.accepted {
				require.NoError(t, err)
				return
			}
			var inputError *objects.InputError
			require.ErrorAs(t, err, &inputError)
			assert.Equal(t, objects.ReasonContentTypeNotAllowed, inputError.Reason)
			assert.Equal(t, []string{"image/*", "text/plain"}, inputError.Expected)
		})
	}
}

func TestBucketSettingsAreCheckedBeforeBeingStored(t *testing.T) {
	tests := []struct {
		name     string
		bucket   objects.Bucket
		expected string
	}{
		{name: "size limit of zero", bucket: objects.Bucket{ID: "docs", FileSizeLimit: pointerTo[int64](0)}, expected: objects.ReasonOutOfRange},
		{name: "media type with parameters", bucket: objects.Bucket{ID: "docs", AllowedMimeTypes: []string{"text/plain; charset=utf-8"}}, expected: objects.ReasonInvalidMimeType},
		{name: "uppercase media type", bucket: objects.Bucket{ID: "docs", AllowedMimeTypes: []string{"Image/PNG"}}, expected: objects.ReasonInvalidMimeType},
		{name: "not a media type", bucket: objects.Bucket{ID: "docs", AllowedMimeTypes: []string{"png"}}, expected: objects.ReasonInvalidMimeType},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service, metadata, _ := newService()

			_, err := service.CreateBucket(t.Context(), alice, test.bucket)

			var inputError *objects.InputError
			require.ErrorAs(t, err, &inputError)
			assert.Equal(t, test.expected, inputError.Reason)
			assert.NotContains(t, metadata.buckets, "docs")
		})
	}
}

func TestUpdatingABucketChangesOnlyWhatIsSent(t *testing.T) {
	fixture := newServiceFixture()
	fixture.metadata.buckets["avatars"] = objects.Bucket{ID: "avatars", FileSizeLimit: pointerTo[int64](4), AllowedMimeTypes: []string{"image/*"}}

	updated, err := fixture.service.UpdateBucket(t.Context(), alice, "avatars", objects.BucketUpdate{
		Public: pointerTo(true), FileSizeLimit: objects.Optional[int64]{Set: true},
	})

	require.NoError(t, err)
	assert.Equal(t, objects.Bucket{ID: "avatars", Public: true, AllowedMimeTypes: []string{"image/*"}}, updated)
}

func TestEmptyingABucketPassesOverWhatTheCallerMayNotDelete(t *testing.T) {
	fixture := newServiceFixture()
	// Over one batch of objects the caller sees but may not delete, then one it may.
	for index := range 1000 {
		fixture.metadata.objects[key("avatars", fmt.Sprintf("kept/%04d", index))] = objects.Object{Bucket: "avatars", Name: fmt.Sprintf("kept/%04d", index)}
	}
	uploadText(t, fixture.service, "avatars", "zebra.txt", "x")

	deleted, err := fixture.service.EmptyBucket(t.Context(), alice, "avatars")

	require.NoError(t, err)
	assert.Equal(t, 1, deleted)
	assert.NotContains(t, fixture.metadata.objects, "avatars/zebra.txt")
	assert.Contains(t, fixture.metadata.removals, "file-1")
	assert.Len(t, fixture.metadata.objects, 1000)
}

func TestEmptyingAnUnknownBucketSaysSo(t *testing.T) {
	service, _, _ := newService()

	_, err := service.EmptyBucket(t.Context(), alice, "missing")

	require.ErrorIs(t, err, objects.ErrBucketNotFound)
}
