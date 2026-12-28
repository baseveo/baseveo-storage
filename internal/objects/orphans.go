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
	// orphanAge is how long ago contents must have been written to count as orphans: an upload
	// writes its contents, then records its row, and must not lose its file in between.
	orphanAge = time.Hour
	// orphanBatchSize is how many file IDs one metadata query checks.
	orphanBatchSize = 1000
	// orphanQueryTimeout bounds one of these queries.
	orphanQueryTimeout = 30 * time.Second
	// maximumBatchFailures is how many queries may fail in a row before the search gives up: the
	// database is then down, and the next search will do.
	maximumBatchFailures = 3
)

// OrphanReport tells what a search for orphan files did.
type OrphanReport struct {
	// Checked counts the contents looked up in the metadata.
	Checked int
	// Removed counts the files deleted, leftovers of interrupted uploads included.
	Removed int
	// Skipped counts the contents left alone because the metadata could not tell whether they
	// are used.
	Skipped int
	// Failed counts the orphan contents that could not be deleted.
	Failed int
}

// RemoveOrphanFiles deletes the contents that no object points to, and the leftovers of
// interrupted uploads, when they were written more than an hour ago. A hard stop between
// writing a file and recording it, or a removal that failed, leaves such files behind, where
// nobody can reach them. Those whose removal is scheduled are left to RemoveDeletedFiles.
//
// It goes through the files by batches, and holds one in memory. A file is only deleted once the
// metadata has answered that nothing points to it: when it cannot answer, the whole batch stays.
// A failure on a batch or on a file does not stop the search, except when the metadata seems
// down. The error then sums up the failures, and the next search tries again. The end of ctx
// stops it between two batches; whatever was done is reported.
//
// In a store that outlives the server, it first makes sure that the files belong to this database
// and that the orphans are few: see MarkedFiles. Otherwise it deletes nothing, unfinished uploads
// included, and returns ErrOrphansKept.
func (service *Service) RemoveOrphanFiles(ctx context.Context) (OrphanReport, error) {
	before := service.now().Add(-orphanAge)
	var (
		report       OrphanReport
		firstFailure error
		// failures counts the batches that failed in a row.
		failures int
	)
	search := true
	if files, marked := service.files.(MarkedFiles); marked {
		count, err := service.checkStore(ctx, files, before)
		report.Checked = count.checked
		if err != nil {
			return report, err
		}
		// Nothing to delete spares a second listing.
		search = count.orphans > 0
	}

	unfinished, unfinishedErr := service.files.RemoveUnfinished(ctx, before)
	report.Removed = unfinished
	if unfinishedErr != nil {
		unfinishedErr = fmt.Errorf("remove unfinished uploads: %w", unfinishedErr)
	}

	if !search {
		return report, unfinishedErr
	}
	report.Checked = 0
	listErr := service.files.FileIDs(ctx, before, orphanBatchSize, func(batch []string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		unused, err := service.unusedFileIDs(ctx, batch)
		if err != nil {
			report.Skipped += len(batch)
			failures++
			if failures == maximumBatchFailures {
				return fmt.Errorf("find orphan files, %d batches failed in a row: %w", failures, err)
			}
			firstFailure = cmp.Or(firstFailure, fmt.Errorf("find orphan files: %w", err))
			return nil
		}
		failures = 0
		report.Checked += len(batch)
		for _, fileID := range unused {
			switch err := service.files.Remove(ctx, fileID); {
			case err == nil:
				report.Removed++
			case !errors.Is(err, fs.ErrNotExist):
				report.Failed++
				firstFailure = cmp.Or(firstFailure, fmt.Errorf("remove orphan file %s: %w", fileID, err))
			}
		}
		return nil
	})
	if listErr != nil {
		listErr = fmt.Errorf("go through the contents: %w", listErr)
	}
	return report, errors.Join(unfinishedErr, firstFailure, listErr)
}

// unusedFileIDs asks the metadata within orphanQueryTimeout, so that a query that hangs does not
// hold the search forever.
func (service *Service) unusedFileIDs(ctx context.Context, fileIDs []string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, orphanQueryTimeout)
	defer cancel()
	return service.metadata.UnusedFileIDs(ctx, fileIDs)
}
