package objects_test

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/baseveo/baseveo-storage/internal/objects"
)

// markedFiles is a store with a mark. rival, when set, is written by another service just before
// the first WriteMark.
type markedFiles struct {
	*memoryFiles
	mark       string
	rival      string
	unreadable error
}

func (files *markedFiles) ReadMark(context.Context) (string, error) {
	return files.mark, files.unreadable
}

func (files *markedFiles) WriteMark(_ context.Context, mark string) error {
	if files.rival != "" {
		files.mark = files.rival
	}
	if files.mark == "" {
		files.mark = mark
	}
	return nil
}

func (files *markedFiles) MarkName() string { return "s3://files/baseveo-database" }

// markedService has a store with mark, known files that the database knows and orphans that it
// does not, and 2 unfinished uploads.
func markedService(t *testing.T, mark string, known, orphans int, maxOrphans *objects.OrphanLimit) (*objects.Service, *memoryMetadata, *markedFiles) {
	t.Helper()
	metadata, files := newMemoryMetadata(), &markedFiles{memoryFiles: newMemoryFiles(), mark: mark}
	files.unfinished = 2
	for index := range known {
		name := strconv.Itoa(index)
		metadata.objects[key("avatars", name)] = objects.Object{Bucket: "avatars", Name: name, FileID: "known-" + name}
		files.contents["known-"+name] = nil
	}
	for index := range orphans {
		files.contents["orphan-"+strconv.Itoa(index)] = nil
	}
	clock := &testClock{now: uploadedAt}
	return objects.NewService(objects.Dependencies{
		Metadata: metadata, Files: files, NewFileID: sequentialFileIDs(), NewSecret: sequentialSecrets(),
		SigningSecret: []byte("a gateway secret of at least thirty-two bytes"), MaxFileSize: serviceMaxFileSize,
		MaxOrphans: maxOrphans, Now: clock.Now, Logger: discarded,
	}), metadata, files
}

func TestOrphansOfAMarkedStore(t *testing.T) {
	tests := []struct {
		name           string
		mark           string
		known, orphans int
		maxOrphans     *objects.OrphanLimit
		wantError      string
		wantMark       string
	}{
		{name: "new store", wantMark: "own-mark"},
		{name: "own store", mark: "own-mark", known: 3, wantMark: "own-mark"},
		{name: "own store with an orphan", mark: "own-mark", orphans: 1, wantMark: "own-mark"},
		{name: "uploads before the first mark", known: 3, wantMark: "own-mark"},
		{name: "store of another database", mark: "other", orphans: 3, wantMark: "other", wantError: `whose mark "other" is in s3://files/baseveo-database`},
		{name: "store of another database, though every file is known", mark: "other", known: 3, wantMark: "other", wantError: "write own-mark there instead"},
		{name: "unknown files and no mark", known: 3, orphans: 1, wantError: "holds 1 files that the database does not know, out of 4"},
		{name: "as many orphans as always allowed", mark: "own-mark", orphans: 10, wantMark: "own-mark"},
		{name: "more orphans than always allowed", mark: "own-mark", known: 20, orphans: 11, wantMark: "own-mark", wantError: "does not know 11 of the 31 files of the store, over the limit of 10"},
		{name: "small share of a large store", mark: "own-mark", known: 1900, orphans: 100, wantMark: "own-mark"},
		{name: "too large a share of a large store", mark: "own-mark", known: 1899, orphans: 101, wantMark: "own-mark", wantError: "S3_MAX_ORPHANS=101"},
		{name: "confirmed", mark: "own-mark", known: 20, orphans: 11, maxOrphans: &objects.OrphanLimit{Files: 11}, wantMark: "own-mark"},
		{name: "never delete, without orphans", mark: "own-mark", known: 3, maxOrphans: &objects.OrphanLimit{}, wantMark: "own-mark"},
		{name: "never delete", mark: "own-mark", known: 99, orphans: 1, maxOrphans: &objects.OrphanLimit{}, wantMark: "own-mark", wantError: "over the limit of 0"},
		{name: "within the chosen share", mark: "own-mark", known: 98, orphans: 2, maxOrphans: &objects.OrphanLimit{Percent: 2}, wantMark: "own-mark"},
		{name: "over the chosen share", mark: "own-mark", known: 97, orphans: 3, maxOrphans: &objects.OrphanLimit{Percent: 2}, wantMark: "own-mark", wantError: "over the limit of 2"},
		{name: "more than confirmed", mark: "own-mark", known: 20, orphans: 12, maxOrphans: &objects.OrphanLimit{Files: 11}, wantMark: "own-mark", wantError: "over the limit of 11"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service, _, files := markedService(t, test.mark, test.known, test.orphans, test.maxOrphans)

			report, err := service.RemoveOrphanFiles(t.Context())

			assert.Equal(t, test.wantMark, files.mark)
			if test.wantError != "" {
				require.ErrorIs(t, err, objects.ErrOrphansKept)
				require.ErrorContains(t, err, test.wantError)
				assert.Zero(t, report.Removed)
				assert.Len(t, files.contents, test.known+test.orphans)
				assert.Equal(t, 2, files.unfinished, "unfinished uploads follow the same rule")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.known+test.orphans, report.Checked)
			assert.Equal(t, test.orphans+2, report.Removed)
			assert.Len(t, files.contents, test.known)
		})
	}
}

func TestAStoreMarkedByAnotherServiceAtTheSameTimeIsTheirs(t *testing.T) {
	service, _, files := markedService(t, "", 0, 0, nil)
	files.rival = "other"

	_, err := service.RemoveOrphanFiles(t.Context())

	require.ErrorIs(t, err, objects.ErrOrphansKept)
	assert.Equal(t, "other", files.mark)
}

func TestNothingIsRemovedFromAMarkedStoreWhenAnAnswerIsMissing(t *testing.T) {
	tests := map[string]func(*memoryMetadata, *markedFiles){
		"mark": func(_ *memoryMetadata, files *markedFiles) { files.unreadable = errors.New("access denied") },
		// The second batch: the first one was counted.
		"count": func(metadata *memoryMetadata, _ *markedFiles) {
			metadata.unusedFails = func(call int) bool { return call == 2 }
		},
	}
	for name, breakIt := range tests {
		t.Run(name, func(t *testing.T) {
			service, metadata, files := markedService(t, "own-mark", 1500, 1, nil)
			breakIt(metadata, files)

			report, err := service.RemoveOrphanFiles(t.Context())

			require.Error(t, err)
			require.NotErrorIs(t, err, objects.ErrOrphansKept, "the next search tries again")
			assert.Zero(t, report.Removed)
			assert.Len(t, files.contents, 1501)
			assert.Equal(t, 2, files.unfinished)
		})
	}
}
