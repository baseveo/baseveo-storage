//go:build integration

package postgres_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScheduledRemovalsAreGivenOnceDueUntilForgotten(t *testing.T) {
	_, metadata := setUp(t)
	first, second, later := "30000000-0000-4000-8000-000000000001", "30000000-0000-4000-8000-000000000002", "30000000-0000-4000-8000-000000000003"
	now := time.Now()
	require.NoError(t, metadata.ScheduleRemovals(t.Context(), []string{second, first}, now))
	require.NoError(t, metadata.ScheduleRemovals(t.Context(), []string{later}, now.Add(time.Minute)))
	// Scheduled again, a file keeps its time.
	require.NoError(t, metadata.ScheduleRemovals(t.Context(), []string{first}, now.Add(time.Hour)))

	page, err := metadata.DueRemovals(t.Context(), now, "", 1)
	require.NoError(t, err)
	next, err := metadata.DueRemovals(t.Context(), now, first, 10)
	require.NoError(t, err)
	require.NoError(t, metadata.ForgetRemovals(t.Context(), []string{first, second}))
	left, err := metadata.DueRemovals(t.Context(), now.Add(time.Hour), "", 10)
	require.NoError(t, err)

	assert.Equal(t, []string{first}, page)
	assert.Equal(t, []string{second}, next)
	assert.Equal(t, []string{later}, left)
}

func TestContentsInUseAreNeverDueForRemoval(t *testing.T) {
	_, metadata := setUp(t)
	used := "30000000-0000-4000-8000-000000000001"
	_, _, err := metadata.PutObject(t.Context(), service, object("logos", "me.png", used), false)
	require.NoError(t, err)
	require.NoError(t, metadata.ScheduleRemovals(t.Context(), []string{used}, time.Now().Add(-time.Hour)))

	due, err := metadata.DueRemovals(t.Context(), time.Now(), "", 10)

	require.NoError(t, err)
	assert.Empty(t, due)
}

func TestScheduledRemovalsAreNotOrphans(t *testing.T) {
	_, metadata := setUp(t)
	scheduled, orphan := "30000000-0000-4000-8000-000000000001", "30000000-0000-4000-8000-000000000002"
	require.NoError(t, metadata.ScheduleRemovals(t.Context(), []string{scheduled}, time.Now()))

	unused, err := metadata.UnusedFileIDs(t.Context(), []string{scheduled, orphan})

	require.NoError(t, err)
	assert.Equal(t, []string{orphan}, unused)
}

func TestScheduledRemovalsAreHiddenFromTheAPIRoles(t *testing.T) {
	pool, _ := setUp(t)
	for _, role := range []string{"anon", "authenticated", "service_role"} {
		var allowed bool
		err := pool.QueryRow(t.Context(),
			"SELECT has_table_privilege($1, 'storage.file_removals', 'SELECT, INSERT, UPDATE, DELETE')", role).Scan(&allowed)
		require.NoError(t, err)
		assert.False(t, allowed, role)
	}
}
