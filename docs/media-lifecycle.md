# Media lifecycle and recovery

`GET /api/media/:id` returns existing media while ingestion is still running.
Its `status` is `queued`, `processing`, `retrying`, `ready`, or `failed`;
`error` describes the latest unsuccessful attempt. `retrying` means River has
attempts remaining. `failed` means processing was cancelled or exhausted its
attempts. Lists and searches include only ready media. Pending media has empty
format and zero dimensions until metadata processing completes.

Embedding entries expose the same statuses and an `error`. The detail response's
`embedding_availability` is `available`, `pending`, `unavailable`, or `missing`.
A ready imported vector remains available even when local inference is disabled.
Clients poll active ingestion and embedding jobs, and stop for terminal failure,
unavailable embeddings, or missing embeddings on settled media.

Deletion returns 204 after a deletion marker and durable cleanup job commit
together. Repeated deletes, including missing IDs, also return 204. File removal
happens in the background with up to 25 attempts. Repair never restores a marked
item; it can retry exhausted cleanup jobs and recover ingestion or embedding rows
without an active River job. Uploading the same content explicitly creates a
fresh generation, protected from older cleanup jobs. Deletion markers remain
after cleanup until that explicit upload.

Publication, preview installation, deletion, repair, and cleanup use a PostgreSQL
transaction advisory lock per content ID. Incoming bytes stay in private staging
files outside the served directories until multipart validation completes and
publication holds that lock.
Repair ignores staging files. Worker completions and errors also check the media
generation and reject changes to terminal states.

`internal/db/schema.sql` defines schema version 14. Databases on version 6
(`main`), 12, or 13 upgrade on startup. Interrupted processes can
leave application status behind River's final job state; the repair action
recovers rows once no active River job remains.

`POST /api/admin/regenerate` returns `202 Accepted` and a River job ID. Use
`GET /api/admin/regenerate/:job` or Settings to follow the scan. A completed
scan reports how many ingestion, embedding, and cleanup jobs it queued.
Those jobs run independently after the scan.

The media volume stores originals and previews in two-character shards of the
content ID. Stop older app instances before upgrading a shared volume.
Startup moves flat-layout files into their shards and resumes
after a partial migration. If the same ID exists in both layouts with
different bytes, startup reports both paths and preserves both copies.
To roll back to an older release that expects a flat layout, stop all app
instances and back up the volume before moving each shard's files back to its
`originals` or `previews` directory. Resolve any duplicate paths before
restarting the older release.

`/health` reports HTTP liveness. `/ready` returns 204 once PostgreSQL and any
enabled embedding model are ready, and 503 while they are unavailable.

## Verification

`go test ./cmd/... ./internal/...` runs unit tests. `make integration-test` starts a disposable
pgvector PostgreSQL container with Docker, runs the Go suite, and stops the
container. The suite needs FFmpeg and ffprobe on `PATH`. On systems with
PowerShell 7, use `make integration-test POWERSHELL=pwsh`.
To use an existing test server, set `TEST_DATABASE_DSN` to an isolated PostgreSQL
database with pgvector and run `go test -count=1 -p 1 ./...`. The export/import
test needs permission to create two temporary databases on that server. These
cover retry exhaustion, pending detail responses, terminal-state guards, failed
cleanup, repair, re-upload, and stale cleanup jobs. The media import regression
also needs ffmpeg. Frontend polling tests run with `npm run test` in `web`.
