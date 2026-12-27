package objects

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"time"
)

const (
	// removalDelay is how long contents stay once nothing points to them: a request that read
	// the metadata just before a replacement or a deletion can still open them, and a download
	// under way can finish.
	removalDelay = time.Hour
	// removalBatchSize is how many contents one query gives.
	removalBatchSize = 1000
	// cleanupTimeout bounds what a request still does with contents after its answer is known,
	// even if the client is gone.
	cleanupTimeout = 10 * time.Second
	// removalQueryTimeout bounds one query of RemoveDeletedFiles, so that one that hangs does
	// not hold it forever.
	removalQueryTimeout = 30 * time.Second
)

// RemovalReport tells what RemoveDeletedFiles did.
type RemovalReport struct {
	// Removed counts the contents deleted, those already gone included.
	Removed int
	// Failed counts the contents that could not be deleted: the next call tries again.
	Failed int
}

// removeLater schedules the deletion of contents that no object points to any more. The request
// succeeds even if this fails: the files are then orphans, which RemoveOrphanFiles deletes.
func (service *Service) removeLater(ctx context.Context, replaced ...string) {
	if len(replaced) == 0 {
		return
	}
	// The metadata has changed: a client that leaves now must not keep the files forever.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	if err := service.metadata.ScheduleRemovals(ctx, replaced, service.now().Add(removalDelay)); err != nil {
		service.logger.ErrorContext(ctx, "removal of files not scheduled, the search for orphan files will delete them",
			"files", len(replaced), "first_file_id", replaced[0], "error", err)
	}
}

// fileIDsOf names the contents of objects.
func fileIDsOf(objects []Object) []string {
	fileIDs := make([]string, 0, len(objects))
	for _, object := range objects {
		fileIDs = append(fileIDs, object.FileID)
	}
	return fileIDs
}

// RemoveDeletedFiles deletes the contents whose objects were replaced or deleted more than
// removalDelay ago. A file that cannot be deleted does not keep the others, and stays scheduled.
// Several instances may run it at once: contents already gone count as deleted.
func (service *Service) RemoveDeletedFiles(ctx context.Context) (RemovalReport, error) {
	var (
		report       RemovalReport
		firstFailure error
		after        string
	)
	now := service.now()
	for {
		due, err := service.dueRemovals(ctx, now, after)
		if err != nil {
			return report, errors.Join(firstFailure, fmt.Errorf("find deleted files: %w", err))
		}
		if len(due) == 0 {
			return report, firstFailure
		}
		removed := make([]string, 0, len(due))
		for _, fileID := range due {
			if ctx.Err() != nil {
				break
			}
			if err := service.files.Remove(ctx, fileID); err != nil && !errors.Is(err, fs.ErrNotExist) {
				report.Failed++
				firstFailure = cmp.Or(firstFailure, fmt.Errorf("remove deleted file %s: %w", fileID, err))
				continue
			}
			removed = append(removed, fileID)
		}
		report.Removed += len(removed)
		if err := service.forgetRemovals(ctx, removed); err != nil {
			return report, errors.Join(firstFailure, fmt.Errorf("record deleted files: %w", err))
		}
		if err := ctx.Err(); err != nil {
			return report, errors.Join(firstFailure, err)
		}
		after = due[len(due)-1]
	}
}

func (service *Service) dueRemovals(ctx context.Context, now time.Time, after string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, removalQueryTimeout)
	defer cancel()
	return service.metadata.DueRemovals(ctx, now, after, removalBatchSize)
}

// forgetRemovals also runs once ctx has ended, for the files already deleted.
func (service *Service) forgetRemovals(ctx context.Context, fileIDs []string) error {
	if len(fileIDs) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	return service.metadata.ForgetRemovals(ctx, fileIDs)
}
