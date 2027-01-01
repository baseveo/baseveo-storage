# baseveo-storage

File storage in buckets. The content is on disk, or in an S3 bucket; the metadata is in Postgres, where privileges and row level security (RLS) policies decide who reads, writes or deletes each file.

Part of [Baseveo](https://github.com/Baseveo), an open source backend-as-a-service platform.

## API

The gateway publishes the service under `/storage/v1` and removes this prefix. It provides the caller's identity in `X-Baseveo-Role` and `X-Baseveo-User-Id`; without it, the service answers 401, except for public reads.

| Method | Effect | Success |
| --- | --- | --- |
| `POST /bucket` | creates a bucket, body `{"id": "avatars", "public": false, "file_size_limit": null, "allowed_mime_types": null}` | 201 |
| `GET /bucket` | lists buckets | 200 |
| `GET /bucket/{bucket}` | reads a bucket | 200 |
| `PUT /bucket/{bucket}` | changes `public`, `file_size_limit` or `allowed_mime_types`; an absent field stays, `null` removes the limit | 200 |
| `DELETE /bucket/{bucket}` | deletes an empty bucket | 204 |
| `POST /bucket/{bucket}/empty` | deletes the files the caller can delete, in batches of 1000 | 200 and `{"deleted"}` |
| `POST /object/{bucket}/{name}` | uploads a file (raw body, type in `Content-Type`); `X-Upsert: true` to replace; optional `Cache-Control` and `X-Metadata` | 201, 200 if replaced |
| `GET /object/{bucket}/{name}` | downloads a file (accepts `Range`, `If-None-Match`, `HEAD`, `?download`) | 200 |
| `DELETE /object/{bucket}/{name}` | deletes a file | 200 |
| `DELETE /object/{bucket}` | deletes up to 1000 files, body `{"names": [...]}`; returns those deleted | 200 |
| `GET /info/{bucket}/{name}` | describes a file without downloading it | 200 |
| `GET /list/{bucket}?prefix=&limit=&offset=` | lists files by name, as an array; `limit` 100 by default, 1000 at most | 200 |
| `GET /list/{bucket}?prefix=&search=&sort=&order=&limit=&after=` | searches and sorts files, page by page, see "Searching and sorting files" | 200 and `{"objects", "next_after"}` |
| `POST /move` | renames or moves, body `{"bucket", "from", "to", "to_bucket"}` (`to_bucket` defaults to `bucket`) | 200 |
| `POST /copy` | copies, same body; the copy has its own content | 201 |
| `POST /sign/{bucket}/{name}` | creates a signed download URL, body `{"expires_in": 3600}` (seconds, 7 days at most) | 200 and `{"signed_url"}` |
| `POST /sign/{bucket}` | signs up to 1000, body `{"names", "expires_in"}` | 200 and `[{"name", "signed_url"}]`, or `{"name", "error"}` for a refused file |
| `GET /sign/{bucket}/{name}?token=` | downloads through a signed URL, without a key or identity | 200 |
| `POST /upload/sign/{bucket}/{name}` | creates a signed upload URL, optional body `{"upsert": false}` | 200 and `{"signed_url", "token"}` |
| `PUT /upload/sign/{bucket}/{name}?token=` | uploads through a signed URL, without a key or identity | 201, 200 if replaced |
| `GET /public/{bucket}/{name}` | downloads a file from a public bucket, without a key or identity | 200 |

A file is described by `{"bucket", "name", "size", "content_type", "cache_control", "user_metadata", "created_at", "updated_at"}`.

A file name is a path such as `alice/photo.png`: at most 1024 bytes, with no empty, `.` or `..` segment, and no control characters. A bucket ID is 1 to 63 characters among `a-z`, `0-9`, `-` and `_`.

Downloads carry `X-Content-Type-Options: nosniff` and `Content-Security-Policy: sandbox`, so an uploaded HTML or SVG file cannot run a script on the API's origin. Their `ETag` changes with each upload. `?download` adds `Content-Disposition: attachment`, with the given name (`?download=invoice.pdf`) or the last segment of the path.

Public files are served with the `Cache-Control` given at upload, `max-age=3600` by default: a replaced file can stay cached that long. Other downloads, signed ones included, carry `private, no-cache`.

### Searching and sorting files

`GET /list/{bucket}` answers with a page as soon as it has one of these parameters, even empty:

| Parameter | Role |
| --- | --- |
| `search` | keeps the files whose name holds this text, after the `prefix` if there is one |
| `sort` | `name` (default), `size`, `created_at` or `updated_at` |
| `order` | `asc` (default) or `desc` |
| `after` | the `next_after` of the previous page |

```
GET /list/photos?prefix=alice/&search=%C3%A9t%C3%A9&sort=size&order=desc&limit=50
{"objects": [{"bucket": "photos", "name": "alice/2026/Été.jpg", "size": 48213, …}], "next_after": "eyJsIjoi…"}
```

- **Search** is literal: `%`, `_`, `*` and `.` are ordinary characters. Case does not count, in any language; accents do (`ete` does not find `été`). An accented letter is found whether its accent is part of it or apart, as in names from macOS. The text may be in a folder below the prefix, or across one: `search=photos/ch`. An empty search keeps every file.
- **Order**: files with the same size or date go by name, in the same direction, so that the order is always complete. Names are sorted as in the list without these parameters, by the database's collation.
- **Pages**: `next_after` is `null` on the last page. Otherwise, send it back in `after` with the same `prefix`, `search`, `sort` and `order`; only `limit` may change. It has no other meaning, and its content may change from one version to the next. `offset` is refused.
- **Changes between two pages**: a file is neither repeated nor skipped because others come or go, even the last one of the previous page. A file whose own sort value changes, such as `updated_at` when it is replaced, may appear twice or not at all.
- **Rights** are those of the caller at each request. Files they cannot see are left out before the page is cut: nothing, `next_after` included, tells that they exist. There is no total.

Without any of these parameters, the answer stays an array, sorted by name, with `offset`.

**Speed.** Pages by name follow the primary key and stay fast wherever they are. Sorting by size or date reads the whole prefix for each page, and a search reads names until the page is full. On a developer PC, over a bucket of a million files (`go test -tags integration -run '^$' -bench BenchmarkPage ./internal/postgres/`), a page by name took about 15 ms, by size or date up to 0.5 s, and a search that finds little or nothing about 1 s. These are measurements of one machine, not a promise. Policies add their own cost. `STATEMENT_TIMEOUT` (10 s by default) applies.

### File metadata

The `X-Metadata` header of an upload attaches a JSON object to the file, 4 KiB at most (`invalid_metadata`, `metadata_too_large`). Non-ASCII characters are written in it as `\uXXXX`. The object is returned in `user_metadata`, and policies read it in the column of the same name.

### Bucket limits

`file_size_limit` (bytes) and `allowed_mime_types` (`image/png`, or `image/*` for every `image` subtype) apply to direct or signed uploads, moves and copies. The size never exceeds `MAX_FILE_SIZE`. A file that is too large answers 413 `file_too_large` with the bucket's limit; a refused type answers 400 `invalid_input` (`content_type_not_allowed`), with the accepted types in `expected`. Parameters such as `charset` do not count.

### Signed URLs

A signed URL is returned relative to the API root: prefix it with `<project URL>/storage/v1`. The gateway lets `GET` under `/storage/v1/sign` and `PUT` under `/storage/v1/upload/sign` through without a key.

- **Download**: creating the URL requires being able to see the file, with one's role and policies. The URL targets the exact content: it answers 404 as soon as the file is replaced or deleted. It is signed with a key derived from `GATEWAY_SECRET`: changing this secret invalidates every URL, and it is the only way to revoke one before it expires.
- **Upload**: the URL is valid for 2 hours and can be used once, even if the upload is refused. The upload runs with the identity of whoever created it (role, ID, and every claim of their token, so `baseveo.is_anonymous()` and `baseveo.aal()` answer as for a direct upload): policies decide when the file arrives, seeing its size and type. The service keeps this identity in `storage.upload_tokens`, hashed and out of reach of the API roles. Signing an upload deletes the tokens that have expired, so unused ones do not pile up.

A token that is wrong, expired, already used or made for another file answers 400 `invalid_signature`.

### Errors

Error format: `{"error", "message"}`, plus optional fields that only appear when they have a value: `reason` (precise case), `parameter` (path segment, URL parameter, header or body field involved, or `body`), `position` (character of the JSON body where parsing failed, starting at 1), `expected` (accepted values) and, for a refusal from Postgres, `code` (SQLSTATE), `hint`, `table`, `column` and `constraint`. Postgres's `detail` is not returned: it quotes row values that RLS may hide.

| `error` | Status | `reason` |
| --- | --- | --- |
| `missing_identity` | 401 | |
| `invalid_input` | 400 | `invalid_bucket_id`, `invalid_object_name`, `invalid_content_type`, `content_type_not_allowed`, `invalid_mime_type`, `invalid_metadata`, `metadata_too_large`, `invalid_cache_control`, `invalid_integer`, `out_of_range`, `invalid_text`, `unknown_sort_field`, `unknown_sort_order`, `invalid_cursor`, `unexpected_parameter`, `invalid_json`, `unknown_field`, `invalid_field_type`, `check_violation`; `body_too_large` (413) |
| `invalid_signature` | 400 | none; `parameter` is `token` |
| `permission_denied` | 403 | `insufficient_privilege` (privilege or RLS policy) |
| `not_found` | 404 | none (file absent or invisible to the caller), `unknown_route` |
| `bucket_not_found` | 404 | |
| `method_not_allowed` | 405 | `expected` and the `Allow` header give the accepted methods |
| `already_exists` | 409 | `bucket_exists`, `object_exists` (send `X-Upsert: true` to replace) |
| `bucket_not_empty` | 409 | |
| `file_too_large` | 413 | |
| `precondition_failed` | 412 | none; `parameter` is the header that was not met, `If-Match` or `If-Unmodified-Since` |
| `range_not_satisfiable` | 416 | none; `parameter` is `Range`, and `Content-Range` gives the size of the file when the range starts after its end |

## Granting access to files

At startup, the service creates the `storage.buckets` and `storage.objects` tables. Only `service_role` creates and deletes buckets; `anon` and `authenticated` can list them. On `storage.objects`, RLS is enabled without a policy: nobody other than `service_role` accesses files until the project adds one. `CREATE POLICY` needs the table's owner, so the migrations give `storage.objects` to the owner of the database, the user of the project's migrations and Studio; `baseveo-infra` keeps that user from changing the table otherwise.

`owner` is the ID of the user who uploaded the file. One folder per user in the `avatars` bucket:

```sql
CREATE POLICY own_avatars ON storage.objects FOR ALL TO authenticated
    USING (bucket_id = 'avatars' AND owner = baseveo.user_id())
    WITH CHECK (bucket_id = 'avatars' AND owner = baseveo.user_id());
```

Read by every signed-in user, write by their owner only:

```sql
CREATE POLICY read_documents ON storage.objects FOR SELECT TO authenticated USING (bucket_id = 'documents');
CREATE POLICY write_own_documents ON storage.objects FOR INSERT TO authenticated
    WITH CHECK (bucket_id = 'documents' AND owner = baseveo.user_id());
```

Read restricted to subscribers, based on the token's `app_metadata`, which only `service_role` writes (`baseveo.user_metadata()` likewise returns the object the user writes, not to be used for access decisions):

```sql
CREATE POLICY paying_readers ON storage.objects FOR SELECT TO authenticated
    USING (bucket_id = 'reports' AND baseveo.app_metadata()->>'plan' = 'pro');
```

One folder per user, named by their ID, and images only, with the functions `storage.foldername(name)` (the folders, as `text[]`), `storage.filename(name)` (the last segment) and `storage.extension(name)` (after the last dot, `''` without a dot):

```sql
CREATE POLICY own_folder_images ON storage.objects FOR INSERT TO authenticated
    WITH CHECK (bucket_id = 'photos'
        AND (storage.foldername(name))[1] = baseveo.user_id()::text
        AND storage.extension(name) IN ('png', 'jpg', 'webp'));
```

Replacing a file (`X-Upsert: true`) also requires the `UPDATE` privilege on its row. Moving requires `UPDATE`, with a `WITH CHECK` that accepts the destination; copying requires `SELECT` on the source and `INSERT` on the destination. Emptying a bucket and bulk deletes only touch the files the caller can delete.

## SQL interface

From 1.0.0, what this section lists keeps working within a major version: policies and queries may rely on it. Anything else in the `storage` schema is internal and may change. The roles and the `baseveo.*` functions are listed in the README of `baseveo-rest`.

- The columns of `storage.objects` that policies read: `bucket_id`, `name`, `owner`, `size`, `content_type`, `user_metadata`, `cache_control`, `created_at` and `updated_at`. `file_id` is internal.
- The columns of `storage.buckets`: `id`, `public`, `file_size_limit`, `allowed_mime_types`, `created_at` and `updated_at`.
- The functions `storage.foldername(name)`, `storage.filename(name)` and `storage.extension(name)`.

## Configuration

| Variable | Default | Role |
| --- | --- | --- |
| `DATABASE_URL` | required | The login role requests run from: `NOINHERIT`, a member of `anon`, `authenticated` and `service_role` and of nothing else, owning nothing (checked at start-up). A `RESET ROLE` in a project's policy then stops at this role. `baseveo-infra` creates it as `baseveo_authenticator`; the `baseveo-rest` README shows the two statements |
| `OWNER_DATABASE_URL` | required | The owner of the `storage` schema (`baseveo_platform` in `baseveo-infra`): runs the migrations, and the service's own queries that run no project SQL (signed links, upload tokens, public files, orphan files). On first start it needs the right to create the request roles. When it is not the owner of the database, it must be a member of it: the migrations hand `storage.objects` to the database owner, who writes the project's policies |
| `GATEWAY_SECRET` | required | The service's own secret, which the gateway sends in `X-Baseveo-Gateway-Secret`; at least 32 bytes. Without it, every route except `/healthz` and `/readyz` answers 401 |
| `STORAGE_BACKEND` | `disk` | Where file contents are kept: `disk`, or `s3` for a [remote store](#remote-store) |
| `STORAGE_PATH` | `/data` | Folder for file contents, or with `s3` for the uploads on their way to the bucket |
| `MAX_FILE_SIZE` | `52428800` (50 MiB) | Maximum file size, in bytes |
| `STATEMENT_TIMEOUT` | `10s` | Maximum duration of an SQL query |
| `PORT` | `8004` | Listening port |

### Remote store

With `STORAGE_BACKEND=s3`, contents are kept in a bucket that speaks the S3 protocol, and the API answers the same. The service refuses to start when a required variable is missing or badly written.

| Variable | Default | Role |
| --- | --- | --- |
| `S3_ENDPOINT` | AWS | URL of the store, without the bucket. `https://<account>.r2.cloudflarestorage.com` for Cloudflare R2 |
| `S3_REGION` | required | Region of the bucket; `auto` for R2 |
| `S3_BUCKET` | required | The bucket, which must exist and stay private |
| `S3_PREFIX` | none | Folder for the files in the bucket, such as `baseveo/` |
| `S3_ACCESS_KEY_ID`, `S3_SECRET_ACCESS_KEY` | required | Credentials limited to this bucket: list it and its unfinished uploads, read, write and delete its files |
| `S3_MAX_ORPHANS` | 5%, or 10 files when that is more | How many orphan files one search may delete from the bucket: a number such as `50`, a share of the files such as `2%`, or `0` for none. See [below](#files-that-the-database-does-not-know) |

- **One database per bucket and prefix.** The service deletes the files that its database does not know, and recognizes its own bucket by a [mark](#files-that-the-database-does-not-know). Two Baseveo cannot share a bucket and a prefix: only the first one would clean its files. A copy of a database has the same mark, so never start one, for a test for example, with the bucket of the original.
- **Changing the store moves nothing.** The files already sent stay where they are, and answer 404 until they are copied. There is no copy command yet.
- **Tested with** [Versity S3 Gateway](https://github.com/versity/versitygw) only. AWS S3 and Cloudflare R2 are the targets, but have not been tested yet.
- An upload is first received whole in `STORAGE_PATH`, which needs room for the uploads in progress, then sent with a checksum. Over 16 MiB, it goes in parts, one after the other. Sending it may take 50 minutes at most, and the answer only comes then: the gateway waits an hour (`STORAGE_UPSTREAM_TIMEOUT`), and a reverse proxy in front of it must wait as long.
- A download reads the bucket through the service, which checks the policies. If the connection to the bucket breaks, it goes on from the same byte.
- In a bucket with versions, a deleted file stays as an old version, and is paid for, until a lifecycle rule of the bucket deletes it.
- Backups of the database do not hold the files of the bucket.

#### Files that the database does not know

A bucket outlives the server: the database in front of it may be empty, or restored from a backup older than the files. The search for [orphan files](#deleted-and-orphan-files) would then delete files that are still needed, so it first compares the two. The database holds a random identifier, which its backups keep, and the service writes it in the bucket too, in the object `baseveo-database` under `S3_PREFIX`.

| The bucket has | The search |
| --- | --- |
| the mark of this database | deletes the orphans, up to `S3_MAX_ORPHANS` |
| no mark, and no file that the database does not know | writes the mark, then goes on |
| no mark, and files that the database does not know | deletes nothing |
| the mark of another database | deletes nothing |
| more orphans than the limit | deletes nothing |

When it deletes nothing, unfinished uploads stay too. The service goes on answering, and logs the error `orphan files kept, the files of the store do not match the database` at each search, with what to do. When the bucket or the database does not answer, it deletes nothing either and tries again at the next search.

**Choosing the limit.** `S3_MAX_ORPHANS` is yours to set:

- A low one protects better after the restore of an older backup, but stops the cleaning more often, when many files are really orphans.
- With `0`, no file is ever deleted as an orphan without you: the log gives their number, and they take up space until you start the service once with a higher limit. Files deleted through the API still go, an hour later.
- With `100%`, there is no limit: only the mark protects the files.

**Restoring the database**, in this order:

1. Stop the service. When the backup is older than some files of the bucket, delete the object `baseveo-database`: files sent since the backup would otherwise pass for orphans, and be deleted when they are under the limit. With `S3_MAX_ORPHANS=0`, you can skip this.
2. Restore the database, then start the service. A server started before the restore deletes nothing, and cleans again by itself once its database is back.
3. If you deleted the mark, the log says how many files the database does not know. Copy those you need elsewhere, then write the identifier that the log gives in `baseveo-database`. The next search deletes the unknown files; over the limit, it also needs a higher `S3_MAX_ORPHANS`, for one start.

```bash
printf %s "<identifier>" | aws s3 cp - "s3://<bucket>/<prefix>baseveo-database"
```

### Deleted and orphan files

Below, the store is `STORAGE_PATH`, or the bucket.

When a file is replaced or deleted, nobody can reach its former contents any more, but they stay in the store for an hour, so that a download under way ends whole. The service looks every 5 minutes for those to delete, listed in the internal table `storage.file_removals`. Their space is therefore free a little over an hour later, or at the next start if the service is stopped meanwhile. A file that cannot be deleted stays listed, is tried again each time, and logs `deleted files not all removed`.

At start, then once a day, the service also deletes the orphan files of the store written more than an hour ago: contents no object points to, left by a hard stop between writing a file and recording it or by a removal that could not be listed, and the temporary files, or the parts already in the bucket, of interrupted uploads. The hour spares an upload in progress, which writes its file before recording its row. In a bucket, the search first makes sure that the files [belong to this database](#files-that-the-database-does-not-know).

The search lists the store progressively and asks the database about 1000 files at a time, so its memory does not grow with the number of files. A file is only deleted once the database has answered that nothing points to it: when a query fails or takes more than 30 seconds, its 1000 files stay, and the search goes on with the next ones, or gives up after 3 failures in a row. In a bucket, it counts the orphans before it deletes any, and one failure while counting puts it off to the next search. A file that cannot be deleted does not keep the others from being so. A stop of the service interrupts the search between two batches; the one at the next start goes through all the files again.

Each search that removed files, failed or was interrupted logs a line:

| Field | Meaning |
| --- | --- |
| `checked` | contents looked up in the database |
| `removed` | files deleted, temporary ones included |
| `skipped` | contents left alone because the database did not answer |
| `failed` | orphans the service could not delete: check the owner and the permissions of the files in `STORAGE_PATH`, or the permissions of the credentials on the bucket |
| `duration` | time taken |
| `error` | the first failure, with `orphan files not all removed`, or why the files were left, with `orphan files kept` |

`skipped` and `failed` files only take up space: the next search tries again. `go test -tags integration -run '^$' -bench FileIDs ./internal/disk` measures the time and memory on directories of 10,000 and 100,000 files.

### Health

`GET /healthz` answers without the gateway secret: `{"service":"storage","status":"ok","version"}`, the version being the release tag, or `dev` for a local build. Through the gateway: `GET /storage/v1/healthz` with an API key.

`GET /readyz` says whether the service can serve requests now, where `/healthz` only says that its process runs. It answers 200, or 503 when the database does not answer, `STORAGE_PATH` cannot be written, or the bucket does not answer or refuses the credentials: `{"service":"storage","status":"unavailable","version":"v1.2.3","checks":{"database":"ready","files":"unavailable"}}`. The reason is in the service's log (`not ready`, then `ready again`), never in the answer. The service recovers by itself: restarting it would not help. The checks last 2 seconds at most, and nothing listens before the migrations are applied. In the image, `/storage healthcheck` asks for it and exits with 1 when the service is not ready.

Postgres 18 at minimum: replacing a file reads the old ID with `RETURNING old.file_id`.

## Checking

The `e2e` workflow tests the proposed merge on internal pull requests (except Dependabot) and can also run manually. It builds this checkout with the other stack components and runs the [SDK end-to-end suite](https://github.com/Baseveo/baseveo-js#end-to-end-tests-from-source). The job summary lists the exact revisions.

```bash
make check
```

Runs golangci-lint, the unit tests (with the race detector) then the build.

Integration tests: metadata on a throwaway Postgres as a superuser (they create roles, among them the `storage_tests_login` login role requests run from, and drop the `storage` schema), disk in temporary folders, remote store on a throwaway S3 server. Without its variables, a part is skipped:

```bash
docker run -d --rm --name baseveo-storage-test-db -e POSTGRES_PASSWORD=test -p 127.0.0.1:55464:5432 postgres:18
docker run -d --rm --name baseveo-storage-test-s3 -e ROOT_ACCESS_KEY=test-key -e ROOT_SECRET_KEY=test-value -p 127.0.0.1:55470:7070 --tmpfs /data versity/versitygw:v1.12.0 posix /data
export BASEVEO_STORAGE_TEST_DATABASE_URL='postgres://postgres:test@127.0.0.1:55464/postgres?sslmode=disable'
export BASEVEO_STORAGE_TEST_S3_ENDPOINT=http://127.0.0.1:55470 BASEVEO_STORAGE_TEST_S3_REGION=us-east-1 BASEVEO_STORAGE_TEST_S3_BUCKET=baseveo-tests
export BASEVEO_STORAGE_TEST_S3_ACCESS_KEY_ID=test-key BASEVEO_STORAGE_TEST_S3_SECRET_ACCESS_KEY=test-value
make test-integration
docker stop baseveo-storage-test-db baseveo-storage-test-s3
```

Large files and restores, with the real service behind the real gateway:

```bash
python3 scripts/check-stores.py
```

It builds this checkout and the gateway next to it (`--gateway` for another folder), and starts its own Postgres and S3 server in Docker. In a bucket, it checks a client that leaves in the middle of an upload, a hard stop, a server started before its database is restored, a backup older than the files, and an upload of more than 3 minutes over a slow link. On the local disk, it checks the same interruptions and restores. The slow upload takes about 4 minutes; without it, `--only disk --only s3` takes a few seconds. The `e2e` workflow runs it all.

## Planned work

What is planned, and the known gaps, are described in the [issues of this repository](https://github.com/Baseveo/baseveo-storage/issues). This README describes only what exists.

## License

Apache-2.0, see `LICENSE`. The image holds the licenses of its dependencies in `/licenses`. Contributions are signed off with `git commit -s` (DCO), see [CONTRIBUTING.md](https://github.com/Baseveo/.github/blob/main/CONTRIBUTING.md).
