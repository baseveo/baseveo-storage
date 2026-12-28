package objects_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/baseveo/baseveo-storage/internal/objects"
)

var uploadedAt = time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)

// memoryMetadata keeps descriptions in a map. refusal, when set, is returned by every call
// that acts for a caller, the way Postgres refuses a caller its policies do not allow.
type memoryMetadata struct {
	buckets map[string]objects.Bucket
	objects map[string]objects.Object
	refusal error
	calls   int
	// uploadTokens are the saved upload tokens, by hash.
	uploadTokens map[string]objects.UploadToken
	// lastCaller is the caller of the last ListBuckets.
	lastCaller objects.Caller
	// unusedQueries counts the calls to UnusedFileIDs; unusedFails, when set, tells which fail,
	// from 1.
	unusedQueries int
	unusedFails   func(call int) bool
	// lastPutCaller is the caller of the last PutObject.
	lastPutCaller objects.Caller
	// lastSearch is what the last SearchObjects was asked for.
	lastSearch objects.SearchOptions
	// removals are the scheduled removals: when to delete each file. unschedulable, when set,
	// is returned by ScheduleRemovals.
	removals      map[string]time.Time
	unschedulable error
}

func newMemoryMetadata() *memoryMetadata {
	return &memoryMetadata{
		buckets:      map[string]objects.Bucket{"avatars": {ID: "avatars"}, "logos": {ID: "logos", Public: true}},
		objects:      map[string]objects.Object{},
		uploadTokens: map[string]objects.UploadToken{},
		removals:     map[string]time.Time{},
	}
}

func key(bucket, name string) string { return bucket + "/" + name }

func (metadata *memoryMetadata) CreateBucket(_ context.Context, _ objects.Caller, bucket objects.Bucket) (objects.Bucket, error) {
	metadata.calls++
	if metadata.refusal != nil {
		return objects.Bucket{}, metadata.refusal
	}
	if _, found := metadata.buckets[bucket.ID]; found {
		return objects.Bucket{}, objects.ErrAlreadyExists
	}
	bucket.CreatedAt, bucket.UpdatedAt = uploadedAt, uploadedAt
	metadata.buckets[bucket.ID] = bucket
	return bucket, nil
}

func (metadata *memoryMetadata) ListBuckets(_ context.Context, caller objects.Caller) ([]objects.Bucket, error) {
	metadata.calls++
	metadata.lastCaller = caller
	return nil, metadata.refusal
}

func (metadata *memoryMetadata) DeleteBucket(_ context.Context, _ objects.Caller, id string) error {
	metadata.calls++
	if metadata.refusal != nil {
		return metadata.refusal
	}
	delete(metadata.buckets, id)
	return nil
}

func (metadata *memoryMetadata) PutObject(_ context.Context, caller objects.Caller, object objects.Object, replace bool) (objects.Object, string, error) {
	metadata.calls++
	metadata.lastPutCaller = caller
	if metadata.refusal != nil {
		return objects.Object{}, "", metadata.refusal
	}
	if _, found := metadata.buckets[object.Bucket]; !found {
		return objects.Object{}, "", objects.ErrBucketNotFound
	}
	previous, exists := metadata.objects[key(object.Bucket, object.Name)]
	if exists && !replace {
		return objects.Object{}, "", objects.ErrAlreadyExists
	}
	object.CreatedAt, object.UpdatedAt = uploadedAt, uploadedAt
	metadata.objects[key(object.Bucket, object.Name)] = object
	return object, previous.FileID, nil
}

func (metadata *memoryMetadata) GetObject(_ context.Context, _ objects.Caller, bucket, name string) (objects.Object, error) {
	metadata.calls++
	if metadata.refusal != nil {
		return objects.Object{}, metadata.refusal
	}
	object, found := metadata.objects[key(bucket, name)]
	if !found {
		return objects.Object{}, objects.ErrNotFound
	}
	return object, nil
}

func (metadata *memoryMetadata) GetPublicObject(_ context.Context, bucket, name string) (objects.Object, error) {
	metadata.calls++
	object, found := metadata.objects[key(bucket, name)]
	if !found || !metadata.buckets[bucket].Public {
		return objects.Object{}, objects.ErrNotFound
	}
	return object, nil
}

func (metadata *memoryMetadata) DeleteObject(_ context.Context, _ objects.Caller, bucket, name string) (objects.Object, error) {
	metadata.calls++
	if metadata.refusal != nil {
		return objects.Object{}, metadata.refusal
	}
	object, found := metadata.objects[key(bucket, name)]
	if !found {
		return objects.Object{}, objects.ErrNotFound
	}
	delete(metadata.objects, key(bucket, name))
	return object, nil
}

func (metadata *memoryMetadata) ListObjects(_ context.Context, _ objects.Caller, _ string, _ objects.ListOptions) ([]objects.Object, error) {
	metadata.calls++
	return nil, metadata.refusal
}

// SearchObjects ignores the search and the order, which Postgres applies: it goes by name.
func (metadata *memoryMetadata) SearchObjects(_ context.Context, _ objects.Caller, bucket string, options objects.SearchOptions) ([]objects.Object, error) {
	metadata.calls++
	metadata.lastSearch = options
	if metadata.refusal != nil {
		return nil, metadata.refusal
	}
	var found []objects.Object
	for _, object := range metadata.objects {
		if object.Bucket == bucket && (options.After == nil || object.Name > options.After.Name) {
			found = append(found, object)
		}
	}
	sort.Slice(found, func(first, second int) bool { return found[first].Name < found[second].Name })
	return found[:min(len(found), options.Limit)], nil
}

func (metadata *memoryMetadata) GetBucket(_ context.Context, _ objects.Caller, id string) (objects.Bucket, error) {
	metadata.calls++
	if metadata.refusal != nil {
		return objects.Bucket{}, metadata.refusal
	}
	return metadata.BucketLimits(context.Background(), id)
}

func (metadata *memoryMetadata) UpdateBucket(_ context.Context, _ objects.Caller, id string, update objects.BucketUpdate) (objects.Bucket, error) {
	metadata.calls++
	if metadata.refusal != nil {
		return objects.Bucket{}, metadata.refusal
	}
	bucket, found := metadata.buckets[id]
	if !found {
		return objects.Bucket{}, objects.ErrBucketNotFound
	}
	if update.Public != nil {
		bucket.Public = *update.Public
	}
	if update.FileSizeLimit.Set {
		bucket.FileSizeLimit = update.FileSizeLimit.Value
	}
	if update.AllowedMimeTypes.Set {
		bucket.AllowedMimeTypes = nil
		if update.AllowedMimeTypes.Value != nil {
			bucket.AllowedMimeTypes = *update.AllowedMimeTypes.Value
		}
	}
	metadata.buckets[id] = bucket
	return bucket, nil
}

func (metadata *memoryMetadata) BucketLimits(_ context.Context, id string) (objects.Bucket, error) {
	bucket, found := metadata.buckets[id]
	if !found {
		return objects.Bucket{}, objects.ErrBucketNotFound
	}
	return bucket, nil
}

func (metadata *memoryMetadata) MoveObject(_ context.Context, _ objects.Caller, from, to objects.Location) (objects.Object, error) {
	metadata.calls++
	if metadata.refusal != nil {
		return objects.Object{}, metadata.refusal
	}
	object, found := metadata.objects[key(from.Bucket, from.Name)]
	if !found {
		return objects.Object{}, objects.ErrNotFound
	}
	if _, taken := metadata.objects[key(to.Bucket, to.Name)]; taken {
		return objects.Object{}, objects.ErrAlreadyExists
	}
	delete(metadata.objects, key(from.Bucket, from.Name))
	object.Bucket, object.Name = to.Bucket, to.Name
	metadata.objects[key(to.Bucket, to.Name)] = object
	return object, nil
}

func (metadata *memoryMetadata) DeleteObjects(_ context.Context, _ objects.Caller, bucket string, names []string) ([]objects.Object, error) {
	metadata.calls++
	if metadata.refusal != nil {
		return nil, metadata.refusal
	}
	var deleted []objects.Object
	for _, name := range names {
		if object, found := metadata.objects[key(bucket, name)]; found {
			deleted = append(deleted, object)
			delete(metadata.objects, key(bucket, name))
		}
	}
	return deleted, nil
}

// DeleteSomeObjects goes by name like Postgres; names starting with "kept/" are seen but not
// deleted, as a policy that allows SELECT but not DELETE would.
func (metadata *memoryMetadata) DeleteSomeObjects(_ context.Context, _ objects.Caller, bucket, after string, limit int) ([]objects.Object, string, error) {
	metadata.calls++
	if metadata.refusal != nil {
		return nil, "", metadata.refusal
	}
	var names []string
	for _, object := range metadata.objects {
		if object.Bucket == bucket && object.Name > after {
			names = append(names, object.Name)
		}
	}
	sort.Strings(names)
	next := ""
	if len(names) > limit {
		names = names[:limit]
	}
	if len(names) == limit {
		next = names[len(names)-1]
	}
	var deleted []objects.Object
	for _, name := range names {
		if len(name) >= 5 && name[:5] == "kept/" {
			continue
		}
		deleted = append(deleted, metadata.objects[key(bucket, name)])
		delete(metadata.objects, key(bucket, name))
	}
	return deleted, next, nil
}

func (metadata *memoryMetadata) GetSignedObject(_ context.Context, location objects.Location, fileID string) (objects.Object, error) {
	object, found := metadata.objects[key(location.Bucket, location.Name)]
	if !found || object.FileID != fileID {
		return objects.Object{}, objects.ErrNotFound
	}
	return object, nil
}

func (metadata *memoryMetadata) SaveUploadToken(_ context.Context, token objects.UploadToken, now time.Time) error {
	if _, found := metadata.buckets[token.Location.Bucket]; !found {
		return objects.ErrBucketNotFound
	}
	for hash, saved := range metadata.uploadTokens {
		if !now.Before(saved.ExpiresAt) {
			delete(metadata.uploadTokens, hash)
		}
	}
	metadata.uploadTokens[string(token.Hash)] = token
	return nil
}

func (metadata *memoryMetadata) UseUploadToken(_ context.Context, hash []byte, now time.Time) (objects.UploadToken, error) {
	token, found := metadata.uploadTokens[string(hash)]
	delete(metadata.uploadTokens, string(hash))
	if !found || !now.Before(token.ExpiresAt) {
		return objects.UploadToken{}, objects.ErrInvalidSignature
	}
	return token, nil
}

func (metadata *memoryMetadata) UnusedFileIDs(_ context.Context, fileIDs []string) ([]string, error) {
	metadata.unusedQueries++
	if metadata.unusedFails != nil && metadata.unusedFails(metadata.unusedQueries) {
		// Some of the answer may have arrived before the failure.
		return fileIDs[:1], errors.New("database unavailable")
	}
	used := map[string]bool{}
	for _, object := range metadata.objects {
		used[object.FileID] = true
	}
	for fileID := range metadata.removals {
		used[fileID] = true
	}
	var unused []string
	for _, fileID := range fileIDs {
		if !used[fileID] {
			unused = append(unused, fileID)
		}
	}
	return unused, nil
}

func (metadata *memoryMetadata) StoreMark(context.Context) (string, error) {
	return "own-mark", nil
}

func (metadata *memoryMetadata) ScheduleRemovals(ctx context.Context, fileIDs []string, removeAfter time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if metadata.unschedulable != nil {
		return metadata.unschedulable
	}
	for _, fileID := range fileIDs {
		metadata.removals[fileID] = removeAfter
	}
	return nil
}

func (metadata *memoryMetadata) DueRemovals(_ context.Context, now time.Time, after string, limit int) ([]string, error) {
	var due []string
	for fileID, removeAfter := range metadata.removals {
		if !now.Before(removeAfter) && fileID > after {
			due = append(due, fileID)
		}
	}
	sort.Strings(due)
	return due[:min(len(due), limit)], nil
}

func (metadata *memoryMetadata) ForgetRemovals(_ context.Context, fileIDs []string) error {
	for _, fileID := range fileIDs {
		delete(metadata.removals, fileID)
	}
	return nil
}

// memoryFiles keeps contents in a map and records what was removed. Every content counts as
// written long ago; unfinished counts the leftovers RemoveUnfinished deletes.
type memoryFiles struct {
	contents   map[string][]byte
	removed    []string
	unfinished int
	// stuck contents cannot be removed.
	stuck map[string]bool
	// largestBatch is the most identifiers FileIDs gave at once.
	largestBatch int
}

func newMemoryFiles() *memoryFiles {
	return &memoryFiles{contents: map[string][]byte{}}
}

func (files *memoryFiles) Write(_ context.Context, fileID string, content io.Reader) (int64, error) {
	data, err := io.ReadAll(content)
	if err != nil {
		return 0, err
	}
	files.contents[fileID] = data
	return int64(len(data)), nil
}

func (files *memoryFiles) Open(_ context.Context, fileID string) (io.ReadSeekCloser, error) {
	data, found := files.contents[fileID]
	if !found {
		return nil, fs.ErrNotExist
	}
	return readSeekNopCloser{bytes.NewReader(data)}, nil
}

func (files *memoryFiles) Remove(_ context.Context, fileID string) error {
	if files.stuck[fileID] {
		return errors.New("permission denied")
	}
	files.removed = append(files.removed, fileID)
	delete(files.contents, fileID)
	return nil
}

func (files *memoryFiles) FileIDs(_ context.Context, _ time.Time, batchSize int, visit func([]string) error) error {
	fileIDs := make([]string, 0, len(files.contents))
	for fileID := range files.contents {
		fileIDs = append(fileIDs, fileID)
	}
	sort.Strings(fileIDs)
	for batch := range slices.Chunk(fileIDs, batchSize) {
		files.largestBatch = max(files.largestBatch, len(batch))
		if err := visit(batch); err != nil {
			return err
		}
	}
	return nil
}

func (files *memoryFiles) RemoveUnfinished(context.Context, time.Time) (int, error) {
	removed := files.unfinished
	files.unfinished = 0
	return removed, nil
}

type readSeekNopCloser struct{ *bytes.Reader }

func (readSeekNopCloser) Close() error { return nil }

// sequentialFileIDs returns file-1, file-2... so tests know which ID each upload gets.
func sequentialFileIDs() func() string {
	next := 0
	return func() string {
		next++
		return "file-" + strconv.Itoa(next)
	}
}

// sequentialSecrets returns secret-1, secret-2... as upload tokens.
func sequentialSecrets() func() string {
	next := 0
	return func() string {
		next++
		return "secret-" + strconv.Itoa(next)
	}
}

// testClock is a settable time for signed URLs and upload tokens.
type testClock struct{ now time.Time }

func (clock *testClock) Now() time.Time { return clock.now }

func (clock *testClock) Advance(duration time.Duration) { clock.now = clock.now.Add(duration) }

var (
	alice     = objects.Caller{Role: objects.RoleAuthenticated, UserID: "alice-id"}
	discarded = slog.New(slog.DiscardHandler)
)

// serviceMaxFileSize is the service's own cap in tests.
const serviceMaxFileSize = 16

type serviceFixture struct {
	service  *objects.Service
	metadata *memoryMetadata
	files    *memoryFiles
	clock    *testClock
}

func newServiceFixture() serviceFixture {
	metadata, files, clock := newMemoryMetadata(), newMemoryFiles(), &testClock{now: uploadedAt}
	service := objects.NewService(objects.Dependencies{
		Metadata: metadata, Files: files, NewFileID: sequentialFileIDs(), NewSecret: sequentialSecrets(),
		SigningSecret: []byte("a gateway secret of at least thirty-two bytes"), MaxFileSize: serviceMaxFileSize,
		Now: clock.Now, Logger: discarded,
	})
	return serviceFixture{service: service, metadata: metadata, files: files, clock: clock}
}

func newService() (*objects.Service, *memoryMetadata, *memoryFiles) {
	fixture := newServiceFixture()
	return fixture.service, fixture.metadata, fixture.files
}

// contains reports whether objects holds one named name.
func contains(found []objects.Object, name string) bool {
	return slices.ContainsFunc(found, func(object objects.Object) bool { return object.Name == name })
}
