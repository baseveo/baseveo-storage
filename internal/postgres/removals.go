package postgres

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// ScheduleRemovals records contents to delete from removeAfter on, as the service's own user:
// callers reach neither the table nor the file IDs. A file already scheduled keeps its time.
func (metadata *Metadata) ScheduleRemovals(ctx context.Context, fileIDs []string, removeAfter time.Time) error {
	_, err := metadata.service.Exec(ctx, `
		INSERT INTO storage.file_removals (file_id, remove_after)
		SELECT id::uuid, $2 FROM unnest($1::text[]) AS id
		ON CONFLICT (file_id) DO NOTHING`,
		fileIDs, removeAfter,
	)
	return err
}

// DueRemovals returns the next limit contents to delete by now, by file ID after after ("" for
// the first ones). It never gives contents that an object points to.
func (metadata *Metadata) DueRemovals(ctx context.Context, now time.Time, after string, limit int) ([]string, error) {
	rows, err := metadata.service.Query(ctx, `
		SELECT file_id::text FROM storage.file_removals AS removal
		WHERE remove_after <= $1
		  AND ($2 = '' OR file_id > nullif($2, '')::uuid)
		  AND NOT EXISTS (SELECT 1 FROM storage.objects AS object WHERE object.file_id = removal.file_id)
		ORDER BY file_id
		LIMIT $3`,
		now, after, limit,
	)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// ForgetRemovals drops contents from the schedule, once they are deleted.
func (metadata *Metadata) ForgetRemovals(ctx context.Context, fileIDs []string) error {
	_, err := metadata.service.Exec(ctx,
		"DELETE FROM storage.file_removals WHERE file_id = ANY($1::text[]::uuid[])", fileIDs)
	return err
}
