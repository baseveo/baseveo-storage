package objects

import (
	"context"
	"errors"
	"fmt"
	"time"
)

const (
	// alwaysAllowedOrphans is how many orphans a search may always delete: a small store would
	// otherwise keep its only one for ever.
	alwaysAllowedOrphans = 10
	// orphanShare is the share of the contents that may be orphans, one in this many, before
	// their number looks like the restore of an older database.
	orphanShare = 20
	// farFuture is added to now to list every content, those being written included, even when
	// the clock of the store is ahead.
	farFuture = 48 * time.Hour
)

// ErrOrphansKept means that a search deleted nothing, because the store may hold files that this
// database lost or never had. It lasts until someone looks into it.
var ErrOrphansKept = errors.New("no file was deleted")

// MarkedFiles is a store that outlives the server, such as a bucket: the database in front of it
// may be empty, older than the files, or another one. It keeps the mark of the database its files
// belong to.
type MarkedFiles interface {
	Files
	// ReadMark returns the mark of the store, or "" if it has none.
	ReadMark(ctx context.Context) (string, error)
	// WriteMark writes the mark of the store, unless it already has one.
	WriteMark(ctx context.Context, mark string) error
	// MarkName says where the mark is, for the person who has to look at it.
	MarkName() string
}

// OrphanLimit is how many orphans a search may delete from a MarkedFiles: a number of files, or a
// share of those of the store.
type OrphanLimit struct {
	Files   int
	Percent int
}

// allowed applies limit to a store of checked files; nil is the limit of the service.
func (limit *OrphanLimit) allowed(checked int) int {
	if limit == nil {
		return max(alwaysAllowedOrphans, checked/orphanShare)
	}
	return limit.Files + checked*limit.Percent/100
}

// orphanCount is what a store holds before anything is deleted.
type orphanCount struct{ checked, orphans int }

// checkStore returns how many orphans files holds, or an error when none must be deleted: files
// belongs to another database, too many are orphans, or something could not be read.
func (service *Service) checkStore(ctx context.Context, files MarkedFiles, before time.Time) (orphanCount, error) {
	if err := service.checkMark(ctx, files); err != nil {
		return orphanCount{}, err
	}
	count, err := service.countOrphans(ctx, files, before)
	if err != nil {
		return count, err
	}
	limit := service.maxOrphans.allowed(count.checked)
	if count.orphans > limit {
		return count, fmt.Errorf("%w: the database does not know %d of the %d files of the store, over the limit of %d. "+
			"It may come from a backup older than these files. To delete them all the same, start the service once with S3_MAX_ORPHANS=%d",
			ErrOrphansKept, count.orphans, count.checked, limit, count.orphans)
	}
	return count, nil
}

// checkMark returns an error unless files has the mark of this database. It writes the mark when
// there is none and the database knows every file: the store is new, or its first files came
// before the service could write the mark.
func (service *Service) checkMark(ctx context.Context, files MarkedFiles) error {
	own, err := service.metadata.StoreMark(ctx)
	if err != nil {
		return fmt.Errorf("read the mark of the database: %w", err)
	}
	found, err := files.ReadMark(ctx)
	if err != nil {
		return fmt.Errorf("read the mark of the store: %w", err)
	}
	if found == "" {
		// Recent files count: they may be those of another database, which has just started too.
		count, err := service.countOrphans(ctx, files, service.now().Add(farFuture))
		if err != nil {
			return err
		}
		if count.orphans > 0 {
			return fmt.Errorf("%w: the store has no mark, and holds %d files that the database does not know, out of %d. "+
				"If the store belongs to this database, write %s in %s", ErrOrphansKept, count.orphans, count.checked, own, files.MarkName())
		}
		if err := files.WriteMark(ctx, own); err != nil {
			return fmt.Errorf("write the mark of the store: %w", err)
		}
		// Another service may have written its own in the meantime.
		if found, err = files.ReadMark(ctx); err != nil {
			return fmt.Errorf("read the mark of the store: %w", err)
		}
	}
	if found != own {
		return fmt.Errorf("%w: the store belongs to another database, whose mark %q is in %s. This one may be waiting for its backup. "+
			"If the store belongs to this database, write %s there instead", ErrOrphansKept, found, files.MarkName(), own)
	}
	return nil
}

// countOrphans stops at the first failure: the number must be right to decide on it.
func (service *Service) countOrphans(ctx context.Context, files Files, before time.Time) (orphanCount, error) {
	var count orphanCount
	err := files.FileIDs(ctx, before, orphanBatchSize, func(batch []string) error {
		unused, err := service.unusedFileIDs(ctx, batch)
		if err != nil {
			return fmt.Errorf("find orphan files: %w", err)
		}
		count.checked += len(batch)
		count.orphans += len(unused)
		return nil
	})
	if err != nil {
		return count, fmt.Errorf("count the orphan files: %w", err)
	}
	return count, nil
}
