package objects_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/baseveo/baseveo-storage/internal/objects"
)

func replaceText(t *testing.T, service *objects.Service, bucket, name, content string) {
	t.Helper()
	_, _, err := service.Upload(t.Context(), alice, objects.UploadRequest{
		Location: objects.Location{Bucket: bucket, Name: name}, ContentType: "text/plain", Content: strings.NewReader(content), Replace: true,
	})
	require.NoError(t, err)
}

func TestReplacedAndDeletedContentsStayAnHour(t *testing.T) {
	location := objects.Location{Bucket: "avatars", Name: "me.txt"}
	tests := []struct {
		name   string
		change func(t *testing.T, service *objects.Service)
	}{
		{name: "replaced", change: func(t *testing.T, service *objects.Service) {
			t.Helper()
			replaceText(t, service, "avatars", "me.txt", "new")
		}},
		{name: "deleted", change: func(t *testing.T, service *objects.Service) {
			t.Helper()
			_, err := service.Delete(t.Context(), alice, location)
			require.NoError(t, err)
		}},
		{name: "deleted with others", change: func(t *testing.T, service *objects.Service) {
			t.Helper()
			_, err := service.DeleteMany(t.Context(), alice, "avatars", []string{"me.txt"})
			require.NoError(t, err)
		}},
		{name: "bucket emptied", change: func(t *testing.T, service *objects.Service) {
			t.Helper()
			_, err := service.EmptyBucket(t.Context(), alice, "avatars")
			require.NoError(t, err)
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newServiceFixture()
			uploadText(t, fixture.service, "avatars", "me.txt", "old")

			test.change(t, fixture.service)
			fixture.clock.Advance(time.Hour - time.Second)
			early, earlyErr := fixture.service.RemoveDeletedFiles(t.Context())
			kept := string(fixture.files.contents["file-1"])
			fixture.clock.Advance(time.Second)
			due, dueErr := fixture.service.RemoveDeletedFiles(t.Context())

			require.NoError(t, earlyErr)
			assert.Zero(t, early)
			assert.Equal(t, "old", kept)
			require.NoError(t, dueErr)
			assert.Equal(t, objects.RemovalReport{Removed: 1}, due)
			assert.NotContains(t, fixture.files.contents, "file-1")
			assert.Empty(t, fixture.metadata.removals)
		})
	}
}

// readThenReplace replaces the file between the moment a download reads its description and the
// moment it opens its contents.
type readThenReplace struct {
	*memoryMetadata
	replace func()
}

func (metadata *readThenReplace) GetObject(ctx context.Context, caller objects.Caller, bucket, name string) (objects.Object, error) {
	object, err := metadata.memoryMetadata.GetObject(ctx, caller, bucket, name)
	metadata.replace()
	return object, err
}

func TestADownloadThatMeetsAReplacementGetsTheWholeFormerFile(t *testing.T) {
	fixture := newServiceFixture()
	uploadText(t, fixture.service, "avatars", "me.txt", "old")
	downloads := objects.NewService(objects.Dependencies{
		Metadata: &readThenReplace{memoryMetadata: fixture.metadata, replace: func() {
			replaceText(t, fixture.service, "avatars", "me.txt", "new")
		}},
		Files: fixture.files, Now: fixture.clock.Now, Logger: discarded,
	})

	_, file, err := downloads.Download(t.Context(), alice, objects.Location{Bucket: "avatars", Name: "me.txt"})

	require.NoError(t, err)
	content, err := io.ReadAll(file)
	require.NoError(t, err)
	assert.Equal(t, "old", string(content))
}

func TestTheOrphanSearchLeavesScheduledRemovalsAlone(t *testing.T) {
	fixture := newServiceFixture()
	uploadText(t, fixture.service, "avatars", "me.txt", "old")
	replaceText(t, fixture.service, "avatars", "me.txt", "new")

	report, err := fixture.service.RemoveOrphanFiles(t.Context())

	require.NoError(t, err)
	assert.Equal(t, objects.OrphanReport{Checked: 2}, report)
	assert.Contains(t, fixture.files.contents, "file-1")
}

func TestAnUnscheduledRemovalDoesNotFailTheRequestAndLeavesAnOrphan(t *testing.T) {
	fixture := newServiceFixture()
	uploadText(t, fixture.service, "avatars", "me.txt", "old")
	fixture.metadata.unschedulable = errors.New("database unavailable")

	_, err := fixture.service.Delete(t.Context(), alice, objects.Location{Bucket: "avatars", Name: "me.txt"})
	report, orphanErr := fixture.service.RemoveOrphanFiles(t.Context())

	require.NoError(t, err)
	require.NoError(t, orphanErr)
	assert.Equal(t, objects.OrphanReport{Checked: 1, Removed: 1}, report)
}

func TestARemovalIsScheduledEvenIfTheClientLeaves(t *testing.T) {
	fixture := newServiceFixture()
	uploadText(t, fixture.service, "avatars", "me.txt", "old")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	// The fake metadata deletes whatever ctx says, as Postgres does when the client leaves
	// right after the commit.
	_, err := fixture.service.Delete(ctx, alice, objects.Location{Bucket: "avatars", Name: "me.txt"})

	require.NoError(t, err)
	assert.Contains(t, fixture.metadata.removals, "file-1")
}

func TestDeletedFilesAreRemovedBeyondOneBatchAndDespiteFailures(t *testing.T) {
	fixture := newServiceFixture()
	for index := range 2500 {
		fileID := fmt.Sprintf("old-%04d", index)
		fixture.files.contents[fileID] = []byte("x")
		fixture.metadata.removals[fileID] = uploadedAt
	}
	fixture.files.stuck = map[string]bool{"old-0000": true}

	first, firstErr := fixture.service.RemoveDeletedFiles(t.Context())
	left := len(fixture.files.contents)
	fixture.files.stuck = nil
	second, secondErr := fixture.service.RemoveDeletedFiles(t.Context())

	require.ErrorContains(t, firstErr, "remove deleted file old-0000: permission denied")
	assert.Equal(t, objects.RemovalReport{Removed: 2499, Failed: 1}, first)
	assert.Equal(t, 1, left)
	require.NoError(t, secondErr)
	assert.Equal(t, objects.RemovalReport{Removed: 1}, second)
	assert.Empty(t, fixture.metadata.removals)
}

func TestAnInterruptedRemovalResumesLater(t *testing.T) {
	fixture := newServiceFixture()
	fixture.files.contents["old"] = []byte("x")
	fixture.metadata.removals["old"] = uploadedAt
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	interrupted, err := fixture.service.RemoveDeletedFiles(ctx)
	resumed, resumedErr := fixture.service.RemoveDeletedFiles(t.Context())

	require.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, interrupted)
	require.NoError(t, resumedErr)
	assert.Equal(t, objects.RemovalReport{Removed: 1}, resumed)
}
