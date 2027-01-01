//go:build integration

package postgres_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/baseveo/baseveo-storage/internal/objects"
)

func pointerTo[T any](value T) *T { return &value }

func TestBucketLimitsAreStoredChangedAndRemoved(t *testing.T) {
	_, metadata := setUp(t)
	created, err := metadata.CreateBucket(t.Context(), service, objects.Bucket{ID: "photos", FileSizeLimit: pointerTo[int64](1024), AllowedMimeTypes: []string{"image/*"}})
	require.NoError(t, err)

	updated, err := metadata.UpdateBucket(t.Context(), service, "photos", objects.BucketUpdate{
		Public: pointerTo(true), FileSizeLimit: objects.Optional[int64]{Set: true},
	})
	require.NoError(t, err)
	limits, err := metadata.BucketLimits(t.Context(), "photos")

	require.NoError(t, err)
	assert.Equal(t, int64(1024), *created.FileSizeLimit)
	assert.True(t, updated.Public)
	assert.Nil(t, updated.FileSizeLimit)
	assert.Equal(t, []string{"image/*"}, updated.AllowedMimeTypes)
	assert.Equal(t, updated, limits)
}

func TestOnlyTheServiceRoleChangesABucket(t *testing.T) {
	_, metadata := setUp(t)

	_, updateErr := metadata.UpdateBucket(t.Context(), alice, "avatars", objects.BucketUpdate{Public: pointerTo(true)})
	_, missingErr := metadata.UpdateBucket(t.Context(), service, "missing", objects.BucketUpdate{Public: pointerTo(true)})
	_, getErr := metadata.GetBucket(t.Context(), alice, "missing")

	require.ErrorIs(t, updateErr, objects.ErrPermissionDenied)
	require.ErrorIs(t, missingErr, objects.ErrBucketNotFound)
	require.ErrorIs(t, getErr, objects.ErrBucketNotFound)
}

func TestAnObjectKeepsItsMetadataAndCacheControl(t *testing.T) {
	_, metadata := setUp(t)
	stored := object("logos", "me.png", "10000000-0000-4000-8000-000000000001")
	stored.UserMetadata, stored.CacheControl = json.RawMessage(`{"alt":"Me"}`), "max-age=60"

	_, _, err := metadata.PutObject(t.Context(), service, stored, false)
	require.NoError(t, err)
	found, err := metadata.GetObject(t.Context(), service, "logos", "me.png")

	require.NoError(t, err)
	assert.JSONEq(t, `{"alt":"Me"}`, string(found.UserMetadata))
	assert.Equal(t, "max-age=60", found.CacheControl)
}

func TestMovingNeedsTheRightToUpdateAndAFreeDestination(t *testing.T) {
	_, metadata := setUp(t)
	_, _, err := metadata.PutObject(t.Context(), alice, object("avatars", "alice/a.png", "10000000-0000-4000-8000-000000000001"), false)
	require.NoError(t, err)
	_, _, err = metadata.PutObject(t.Context(), alice, object("avatars", "alice/b.png", "10000000-0000-4000-8000-000000000002"), false)
	require.NoError(t, err)
	from := objects.Location{Bucket: "avatars", Name: "alice/a.png"}

	_, bobErr := metadata.MoveObject(t.Context(), bob, from, objects.Location{Bucket: "avatars", Name: "bob/a.png"})
	_, takenErr := metadata.MoveObject(t.Context(), alice, from, objects.Location{Bucket: "avatars", Name: "alice/b.png"})
	_, missingBucketErr := metadata.MoveObject(t.Context(), service, from, objects.Location{Bucket: "missing", Name: "a.png"})
	moved, err := metadata.MoveObject(t.Context(), alice, from, objects.Location{Bucket: "avatars", Name: "alice/c.png"})

	require.ErrorIs(t, bobErr, objects.ErrNotFound)
	require.ErrorIs(t, takenErr, objects.ErrAlreadyExists)
	require.ErrorIs(t, missingBucketErr, objects.ErrBucketNotFound)
	require.NoError(t, err)
	assert.Equal(t, "10000000-0000-4000-8000-000000000001", moved.FileID)
}

func TestDeletingSeveralObjectsSkipsThoseTheCallerMayNotDelete(t *testing.T) {
	_, metadata := setUp(t)
	_, _, err := metadata.PutObject(t.Context(), alice, object("avatars", "alice/a.png", "10000000-0000-4000-8000-000000000001"), false)
	require.NoError(t, err)
	_, _, err = metadata.PutObject(t.Context(), bob, object("avatars", "bob/a.png", "10000000-0000-4000-8000-000000000002"), false)
	require.NoError(t, err)

	deleted, err := metadata.DeleteObjects(t.Context(), alice, "avatars", []string{"alice/a.png", "bob/a.png", "missing.png"})

	require.NoError(t, err)
	require.Len(t, deleted, 1)
	assert.Equal(t, "alice/a.png", deleted[0].Name)
}

func TestDeletingInBatchesGoesOnFromTheLastName(t *testing.T) {
	_, metadata := setUp(t)
	for index, name := range []string{"a", "B", "c"} {
		_, _, err := metadata.PutObject(t.Context(), service, object("logos", name, "10000000-0000-4000-8000-00000000000"+string(rune('1'+index))), false)
		require.NoError(t, err)
	}

	first, next, err := metadata.DeleteSomeObjects(t.Context(), service, "logos", "", 2)
	require.NoError(t, err)
	second, last, err := metadata.DeleteSomeObjects(t.Context(), service, "logos", next, 2)
	require.NoError(t, err)

	// Byte order: uppercase comes before lowercase.
	assert.Equal(t, "a", next)
	assert.Len(t, first, 2)
	assert.Len(t, second, 1)
	assert.Empty(t, last)
}

func TestASignedObjectMustStillHaveTheSignedContents(t *testing.T) {
	_, metadata := setUp(t)
	_, _, err := metadata.PutObject(t.Context(), service, object("avatars", "me.png", "10000000-0000-4000-8000-000000000001"), false)
	require.NoError(t, err)
	location := objects.Location{Bucket: "avatars", Name: "me.png"}

	_, current := metadata.GetSignedObject(t.Context(), location, "10000000-0000-4000-8000-000000000001")
	_, replaced := metadata.GetSignedObject(t.Context(), location, "10000000-0000-4000-8000-000000000002")

	require.NoError(t, current)
	require.ErrorIs(t, replaced, objects.ErrNotFound)
}

func TestAnUploadTokenServesOnceBeforeItExpires(t *testing.T) {
	_, metadata := setUp(t)
	now := time.Now().Truncate(time.Microsecond)
	signer := objects.Caller{Role: objects.RoleAuthenticated, UserID: aliceID, UserMetadata: `{"name":"Alice"}`, AppMetadata: `{}`, Claims: `{"aal":"aal2"}`}
	token := objects.UploadToken{Hash: []byte("hash"), Location: objects.Location{Bucket: "avatars", Name: "me.png"}, Upsert: true, Caller: signer, ExpiresAt: now.Add(time.Hour)}
	require.NoError(t, metadata.SaveUploadToken(t.Context(), token, now))
	require.NoError(t, metadata.SaveUploadToken(t.Context(), objects.UploadToken{Hash: []byte("old"), Location: token.Location, Caller: signer, ExpiresAt: now}, now))

	used, err := metadata.UseUploadToken(t.Context(), []byte("hash"), now)
	_, againErr := metadata.UseUploadToken(t.Context(), []byte("hash"), now)
	_, expiredErr := metadata.UseUploadToken(t.Context(), []byte("old"), now)

	require.NoError(t, err)
	assert.Equal(t, token.Caller, used.Caller)
	assert.True(t, used.Upsert)
	require.ErrorIs(t, againErr, objects.ErrInvalidSignature)
	require.ErrorIs(t, expiredErr, objects.ErrInvalidSignature)
}

func TestASignedUploadFollowsThePoliciesThatReadTheClaims(t *testing.T) {
	tests := []struct {
		name    string
		policy  string
		claims  string
		refused bool
	}{
		{name: "an anonymous user", policy: "NOT baseveo.is_anonymous()", claims: `{"is_anonymous":true}`, refused: true},
		{name: "a permanent user", policy: "NOT baseveo.is_anonymous()", claims: `{"is_anonymous":false}`},
		{name: "a session without second factor", policy: "baseveo.aal() = 'aal2'", claims: `{"aal":"aal1"}`, refused: true},
		{name: "a session with a second factor", policy: "baseveo.aal() = 'aal2'", claims: `{"aal":"aal2"}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			pool, metadata := setUp(t)
			_, err := pool.Exec(t.Context(), "CREATE POLICY claims ON storage.objects AS RESTRICTIVE FOR INSERT WITH CHECK ("+test.policy+")")
			require.NoError(t, err)
			now := time.Now()
			signer := objects.Caller{Role: objects.RoleAuthenticated, UserID: aliceID, UserMetadata: `{}`, AppMetadata: `{}`, Claims: test.claims}
			upload := object("avatars", "alice/a.png", "10000000-0000-4000-8000-000000000001")
			location := objects.Location{Bucket: upload.Bucket, Name: upload.Name}
			require.NoError(t, metadata.SaveUploadToken(t.Context(), objects.UploadToken{Hash: []byte("hash"), Location: location, Caller: signer, ExpiresAt: now.Add(time.Hour)}, now))
			used, err := metadata.UseUploadToken(t.Context(), []byte("hash"), now)
			require.NoError(t, err)

			_, _, err = metadata.PutObject(t.Context(), used.Caller, upload, false)

			if test.refused {
				require.ErrorIs(t, err, objects.ErrPermissionDenied)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestSavingAnUploadTokenDeletesExpiredOnes(t *testing.T) {
	pool, metadata := setUp(t)
	now := time.Now().Truncate(time.Microsecond)
	signer := objects.Caller{Role: objects.RoleAuthenticated, UserID: aliceID, UserMetadata: `{}`, AppMetadata: `{}`}
	location := objects.Location{Bucket: "avatars", Name: "me.png"}
	for hash, expiresAt := range map[string]time.Time{"expired": now, "valid": now.Add(time.Second)} {
		token := objects.UploadToken{Hash: []byte(hash), Location: location, Caller: signer, ExpiresAt: expiresAt}
		require.NoError(t, metadata.SaveUploadToken(t.Context(), token, now.Add(-time.Hour)))
	}

	err := metadata.SaveUploadToken(t.Context(), objects.UploadToken{Hash: []byte("new"), Location: location, Caller: signer, ExpiresAt: now.Add(time.Hour)}, now)

	require.NoError(t, err)
	var hashes []string
	require.NoError(t, pool.QueryRow(t.Context(),
		"SELECT array_agg(convert_from(token_hash, 'UTF8') ORDER BY token_hash) FROM storage.upload_tokens").Scan(&hashes))
	assert.Equal(t, []string{"new", "valid"}, hashes)
}

func TestUnusedFileIDsAreThoseNoObjectPointsTo(t *testing.T) {
	_, metadata := setUp(t)
	used, unused := "20000000-0000-4000-8000-000000000001", "20000000-0000-4000-8000-000000000002"
	_, _, err := metadata.PutObject(t.Context(), service, object("logos", "me.png", used), false)
	require.NoError(t, err)

	found, err := metadata.UnusedFileIDs(t.Context(), []string{used, unused})

	require.NoError(t, err)
	assert.Equal(t, []string{unused}, found)
}

func TestUploadTokensAreHiddenFromTheAPIRoles(t *testing.T) {
	pool, _ := setUp(t)
	transaction, err := pool.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = transaction.Rollback(t.Context()) })
	_, err = transaction.Exec(t.Context(), "SET LOCAL ROLE service_role")
	require.NoError(t, err)

	_, err = transaction.Exec(t.Context(), "SELECT * FROM storage.upload_tokens")

	require.ErrorContains(t, err, "permission denied")
}

func TestPolicyHelpersSplitTheName(t *testing.T) {
	pool, _ := setUp(t)
	tests := []struct {
		name      string
		folders   []string
		filename  string
		extension string
	}{
		{name: "alice/photos/cat.png", folders: []string{"alice", "photos"}, filename: "cat.png", extension: "png"},
		{name: "notes", folders: []string{}, filename: "notes", extension: ""},
		{name: "a/archive.tar.gz", folders: []string{"a"}, filename: "archive.tar.gz", extension: "gz"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var (
				folders             []string
				filename, extension string
			)
			err := pool.QueryRow(t.Context(), "SELECT storage.foldername($1), storage.filename($1), storage.extension($1)", test.name).
				Scan(&folders, &filename, &extension)

			require.NoError(t, err)
			assert.Equal(t, test.folders, folders)
			assert.Equal(t, test.filename, filename)
			assert.Equal(t, test.extension, extension)
		})
	}
}
