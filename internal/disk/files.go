// Package disk keeps file contents in one directory, each under the opaque identifier the
// objects service gives it. Names chosen by clients never reach the file system.
package disk

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// temporaryPrefix starts the name of a file being uploaded, before it is renamed into place.
const temporaryPrefix = ".upload-"

// directoryBatchSize is how many entries walk reads from the directory at a time.
const directoryBatchSize = 1024

// fileIDPattern accepts the lowercase UUIDs the service generates and nothing that could
// leave the directory.
var fileIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// ErrInvalidFileID reports an identifier that is not one the service generates.
var ErrInvalidFileID = errors.New("invalid file ID")

// Files stores contents under a root directory.
type Files struct {
	root string
	// checking holds one token while Check uses the disk.
	checking chan struct{}
}

// New returns a store in root, creating the directory if needed.
func New(root string) (*Files, error) {
	if err := os.MkdirAll(root, 0o750); err != nil {
		return nil, fmt.Errorf("create storage directory: %w", err)
	}
	return &Files{root: root, checking: make(chan struct{}, 1)}, nil
}

// Check returns an error when a file cannot be written: directory gone or read-only, disk full.
// It returns at the end of ctx even if the disk hangs, as a network disk can; nothing can stop
// such an attempt, so no other one starts before it ends.
func (files *Files) Check(ctx context.Context) error {
	select {
	case files.checking <- struct{}{}:
	default:
		return errors.New("the disk has not answered the previous check")
	}
	done := make(chan error, 1)
	go func() {
		defer func() { <-files.checking }()
		done <- files.tryWriting()
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// tryWriting writes a byte to a temporary file and removes it. If a hard stop leaves the file
// behind, RemoveUnfinished deletes it.
func (files *Files) tryWriting() error {
	file, err := files.CreateTemporary()
	if err != nil {
		return fmt.Errorf("create a file: %w", err)
	}
	_, err = file.Write([]byte{0})
	return errors.Join(err, file.Close(), os.Remove(file.Name()))
}

// CreateTemporary creates an empty file for an upload in progress. The caller closes and removes
// it; RemoveUnfinished deletes the ones left behind.
func (files *Files) CreateTemporary() (*os.File, error) {
	return os.CreateTemp(files.root, temporaryPrefix+"*")
}

// Write copies content to a temporary file, then renames it into place, so a reader never sees
// a partly written file and a failed upload leaves nothing behind.
func (files *Files) Write(_ context.Context, fileID string, content io.Reader) (int64, error) {
	target, err := files.path(fileID)
	if err != nil {
		return 0, err
	}
	temporary, err := files.CreateTemporary()
	if err != nil {
		return 0, fmt.Errorf("create temporary file: %w", err)
	}

	size, err := io.Copy(temporary, content)
	if err == nil {
		err = temporary.Sync()
	}
	err = errors.Join(err, temporary.Close())
	if err == nil {
		err = os.Rename(temporary.Name(), target)
	}
	if err != nil {
		// The copy error stays reachable with errors.As, for example *http.MaxBytesError.
		return 0, errors.Join(fmt.Errorf("store contents: %w", err), os.Remove(temporary.Name()))
	}
	return size, nil
}

// Open opens the contents of fileID for reading.
func (files *Files) Open(_ context.Context, fileID string) (io.ReadSeekCloser, error) {
	target, err := files.path(fileID)
	if err != nil {
		return nil, err
	}
	return os.Open(target) //nolint:gosec // target is root joined with a checked UUID.
}

// Remove deletes the contents of fileID.
func (files *Files) Remove(_ context.Context, fileID string) error {
	target, err := files.path(fileID)
	if err != nil {
		return err
	}
	return os.Remove(target)
}

// FileIDs calls visit with the identifiers of the contents last written before before, at most
// batchSize at a time, as it reads the directory: memory does not grow with the number of files.
// Contents written since may belong to an upload whose row is not recorded yet. visit may remove
// the files it is given. FileIDs stops at the end of ctx, or at the first error of visit, which
// it returns as is; a file it cannot examine is left out, and reported once the others are done.
func (files *Files) FileIDs(ctx context.Context, before time.Time, batchSize int, visit func(fileIDs []string) error) error {
	batch := make([]string, 0, batchSize)
	unread, err := files.walk(ctx, before, IsFileID, func(name string) error {
		batch = append(batch, name)
		if len(batch) < batchSize {
			return nil
		}
		err := visit(batch)
		batch = batch[:0]
		return err
	})
	if err == nil && len(batch) > 0 {
		err = visit(batch)
	}
	return errors.Join(err, unread.err())
}

// RemoveUnfinished deletes the temporary files of uploads last written before before: a hard
// stop during an upload leaves its temporary file behind. It returns how many it deleted. A file
// it cannot delete does not keep it from deleting the others.
func (files *Files) RemoveUnfinished(ctx context.Context, before time.Time) (int, error) {
	removed := 0
	var kept partialFailure
	unread, err := files.walk(ctx, before, isTemporary, func(name string) error {
		switch err := os.Remove(filepath.Join(files.root, name)); {
		case err == nil:
			removed++
		case !errors.Is(err, fs.ErrNotExist):
			kept.add(err)
		}
		return nil
	})
	return removed, errors.Join(err, unread.err(), kept.err())
}

func isTemporary(name string) bool { return strings.HasPrefix(name, temporaryPrefix) }

// partialFailure counts failures on single files and keeps the first one: a damaged disk could
// otherwise fill the memory, and the logs, with one error per file.
type partialFailure struct {
	count int
	first error
}

func (failure *partialFailure) add(err error) {
	if failure.count == 0 {
		failure.first = err
	}
	failure.count++
}

func (failure *partialFailure) err() error {
	if failure.count == 0 {
		return nil
	}
	return fmt.Errorf("%d files left, first error: %w", failure.count, failure.first)
}

// walk calls visit with the name of each regular file of the root that wanted accepts and that
// was last written before before. It reads the directory progressively, and checks ctx each time. A
// file added or removed meanwhile may be missed: the next walk sees it.
func (files *Files) walk(ctx context.Context, before time.Time, wanted func(name string) bool, visit func(name string) error) (partialFailure, error) {
	var unread partialFailure
	directory, err := os.Open(files.root)
	if err != nil {
		return unread, fmt.Errorf("open storage directory: %w", err)
	}
	defer directory.Close() //nolint:errcheck // Nothing was written: there is nothing to lose.

	for {
		if err := ctx.Err(); err != nil {
			return unread, err
		}
		entries, readErr := directory.ReadDir(directoryBatchSize)
		for _, entry := range entries {
			if !wanted(entry.Name()) || !entry.Type().IsRegular() {
				continue
			}
			info, err := entry.Info()
			switch {
			case errors.Is(err, fs.ErrNotExist):
				// Removed since the directory was read.
			case err != nil:
				unread.add(err)
			case info.ModTime().Before(before):
				if err := visit(entry.Name()); err != nil {
					return unread, err
				}
			}
		}
		if errors.Is(readErr, io.EOF) {
			return unread, nil
		}
		if readErr != nil {
			return unread, fmt.Errorf("read storage directory: %w", readErr)
		}
	}
}

// IsFileID tells whether fileID has the form of the identifiers NewFileID returns.
func IsFileID(fileID string) bool { return fileIDPattern.MatchString(fileID) }

func (files *Files) path(fileID string) (string, error) {
	if !IsFileID(fileID) {
		return "", fmt.Errorf("%w: %q", ErrInvalidFileID, fileID)
	}
	return filepath.Join(files.root, fileID), nil
}

// NewFileID returns a random version 4 UUID, the form Write, Open and Remove accept.
func NewFileID() string {
	var bytes [16]byte
	// crypto/rand.Read never returns an error: it crashes the program instead.
	_, _ = rand.Read(bytes[:])
	bytes[6] = bytes[6]&0x0f | 0x40 // version 4
	bytes[8] = bytes[8]&0x3f | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", bytes[0:4], bytes[4:6], bytes[6:8], bytes[8:10], bytes[10:16])
}
