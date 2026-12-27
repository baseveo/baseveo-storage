//go:build integration

package disk_test

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/baseveo/baseveo-storage/internal/disk"
)

func TestWriteThenOpenGivesBackTheContents(t *testing.T) {
	files, err := disk.New(t.TempDir())
	require.NoError(t, err)
	fileID := disk.NewFileID()

	size, err := files.Write(t.Context(), fileID, strings.NewReader("hello"))
	require.NoError(t, err)
	file, err := files.Open(t.Context(), fileID)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, file.Close()) })
	content, err := io.ReadAll(file)

	require.NoError(t, err)
	assert.Equal(t, int64(5), size)
	assert.Equal(t, "hello", string(content))
}

func TestAFailedWriteLeavesNoFile(t *testing.T) {
	root := t.TempDir()
	files, err := disk.New(root)
	require.NoError(t, err)
	cause := errors.New("client went away")

	_, err = files.Write(t.Context(), disk.NewFileID(), io.MultiReader(strings.NewReader("part"), failingReader{cause}))

	require.ErrorIs(t, err, cause)
	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestRemoveDeletesTheContents(t *testing.T) {
	files, err := disk.New(t.TempDir())
	require.NoError(t, err)
	fileID := disk.NewFileID()
	_, err = files.Write(t.Context(), fileID, strings.NewReader("x"))
	require.NoError(t, err)

	require.NoError(t, files.Remove(t.Context(), fileID))
	_, err = files.Open(t.Context(), fileID)

	assert.ErrorIs(t, err, fs.ErrNotExist)
}

func TestIdentifiersThatAreNotGeneratedUUIDsAreRefused(t *testing.T) {
	files, err := disk.New(t.TempDir())
	require.NoError(t, err)

	_, err = files.Open(t.Context(), "../../etc/passwd")

	assert.ErrorIs(t, err, disk.ErrInvalidFileID)
}

// writeOld writes a file under root and dates it two hours back.
func writeOld(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte("x"), 0o600))
	twoHoursAgo := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(path, twoHoursAgo, twoHoursAgo))
}

// collect gathers what FileIDs gives about the files older than an hour, and in how many batches.
func collect(ctx context.Context, files *disk.Files, batchSize int) (fileIDs []string, batches int, err error) {
	err = files.FileIDs(ctx, time.Now().Add(-time.Hour), batchSize, func(batch []string) error {
		batches++
		fileIDs = append(fileIDs, batch...)
		return nil
	})
	return fileIDs, batches, err
}

func TestFileIDsListsTheContentsWrittenBefore(t *testing.T) {
	root := t.TempDir()
	files, err := disk.New(root)
	require.NoError(t, err)
	old, recent := disk.NewFileID(), disk.NewFileID()
	writeOld(t, filepath.Join(root, old))
	writeOld(t, filepath.Join(root, "notes.txt"))
	_, err = files.Write(t.Context(), recent, strings.NewReader("x"))
	require.NoError(t, err)

	fileIDs, batches, err := collect(t.Context(), files, 10)

	require.NoError(t, err)
	assert.Equal(t, []string{old}, fileIDs)
	assert.Equal(t, 1, batches)
}

func TestRemoveUnfinishedDeletesOnlyOldTemporaryFiles(t *testing.T) {
	root := t.TempDir()
	files, err := disk.New(root)
	require.NoError(t, err)
	old, recent, contents := filepath.Join(root, ".upload-old"), filepath.Join(root, ".upload-recent"), filepath.Join(root, disk.NewFileID())
	writeOld(t, old)
	writeOld(t, contents)
	require.NoError(t, os.WriteFile(recent, []byte("part"), 0o600))

	removed, err := files.RemoveUnfinished(t.Context(), time.Now().Add(-time.Hour))

	require.NoError(t, err)
	assert.Equal(t, 1, removed)
	assert.NoFileExists(t, old)
	assert.FileExists(t, recent, "an upload may still be writing it")
	assert.FileExists(t, contents)
}

func TestRemovingEachBatchLeavesNoFileBehind(t *testing.T) {
	root := t.TempDir()
	files, err := disk.New(root)
	require.NoError(t, err)
	// More than one read of the directory.
	for range 2500 {
		writeOld(t, filepath.Join(root, disk.NewFileID()))
	}
	largest := 0

	err = files.FileIDs(t.Context(), time.Now().Add(-time.Hour), 100, func(batch []string) error {
		largest = max(largest, len(batch))
		for _, fileID := range batch {
			if err := files.Remove(t.Context(), fileID); err != nil {
				return err
			}
		}
		return nil
	})

	require.NoError(t, err)
	assert.Equal(t, 100, largest)
	left, err := os.ReadDir(root)
	require.NoError(t, err)
	assert.Empty(t, left)
}

func TestListingStopsWithItsContextAndWithItsVisitor(t *testing.T) {
	root := t.TempDir()
	files, err := disk.New(root)
	require.NoError(t, err)
	for range 5 {
		writeOld(t, filepath.Join(root, disk.NewFileID()))
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	errStop := errors.New("stop")
	calls := 0

	_, batches, cancelledErr := collect(cancelled, files, 2)
	stoppedErr := files.FileIDs(t.Context(), time.Now(), 2, func([]string) error {
		calls++
		return errStop
	})

	require.ErrorIs(t, cancelledErr, context.Canceled)
	assert.Zero(t, batches)
	require.ErrorIs(t, stoppedErr, errStop)
	assert.Equal(t, 1, calls)
}

func TestTheStoreIsReadyWhileItsDirectoryCanBeWritten(t *testing.T) {
	root := filepath.Join(t.TempDir(), "contents")
	files, err := disk.New(root)
	require.NoError(t, err)

	readyErr := files.Check(t.Context())
	left, err := os.ReadDir(root)
	require.NoError(t, err)
	require.NoError(t, os.Remove(root))
	goneErr := files.Check(t.Context())

	require.NoError(t, readyErr)
	assert.Empty(t, left, "the check leaves no file")
	require.ErrorIs(t, goneErr, fs.ErrNotExist)
}

type failingReader struct{ err error }

func (reader failingReader) Read([]byte) (int, error) { return 0, reader.err }
