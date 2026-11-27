# rred-compress

A small sidecar that re-encodes images rred has already cached into smaller WebP (or AVIF) files. It talks
to rred **only through the shared `/data` volume**; rred itself is unchanged. Go + libvips, one static
binary in a ~78 MB Alpine image, ~9 MB RSS and ~0% CPU when idle.

## Run

Run the `docker compose` commands below from a checkout of the [rred](https://github.com/rredtech/rred) repo, which
holds `docker-compose.compress.yml`. The scripts in `scripts/` expect that checkout at `../rred`, or at the path in
`RRED_REPO`.

```sh
# daemon next to rred
docker compose -f docker-compose.yml -f docker-compose.compress.yml up -d --build

# one-off backfill of everything already cached, then exit
docker compose -f docker-compose.yml -f docker-compose.compress.yml run --rm rred-compress run --once

# what would change, touching nothing
docker compose -f docker-compose.yml -f docker-compose.compress.yml run --rm rred-compress run --once --dry-run

# numbers before rolling out (AVIF rows need the AVIF build, see below)
docker compose -f docker-compose.yml -f docker-compose.compress.yml run --rm rred-compress bench -n 20
docker compose -f docker-compose.yml -f docker-compose.compress.yml run --rm rred-compress stats
```

The compose override limits the sidecar to 1 CPU and 256 MB, which gives one worker. For a faster
backfill, pass `-e COMPRESS_WORKERS=4` (peak RSS stays under ~200 MB at 4 workers).

### Commands

| Command | |
|---------|--|
| `run` | Daemon (default). Polls every `COMPRESS_POLL_S`, drains the backlog without waiting between batches. |
| `run --once` | Drain the backlog, wait out the delete grace, retire the originals and exit. |
| `run --dry-run` | Encode and report savings; opens `rred.db` read-only and keeps state in memory. |
| `stats` | Rows/bytes in rred, compressed share, `media-compressed` size, counts by status. |
| `bench [-n 20] [-formats webp,avif]` | Encode a sample of originals (JPEG/PNG) and previews (WebP) per format on one core; no writes. |

### HTTP (`COMPRESS_HTTP`, daemon only)

- `GET /healthz` → `{"ok":true,"queue":N,"last_run":ts}` (503 with `error` if the last batch failed)
- `GET /metrics` → `rred_compress_processed_total{status}`, `rred_compress_bytes_saved_total`,
  `rred_compress_queue_depth`, `rred_compress_encode_seconds` (histogram)

## Configuration

| Variable | Default | Meaning |
|----------|---------|---------|
| `COMPRESS_DATA_DIR` | `/data` | Shared rred volume |
| `COMPRESS_FORMAT` | `webp` | `webp` or `avif` (smaller, much slower, some older feed readers can't show it) |
| `COMPRESS_QUALITY` | `75` webp / `50` avif | Encoder quality |
| `COMPRESS_EFFORT` | `2` webp / `4` avif | libwebp method 0–6 / libvips AVIF effort 0–9 (higher = slower, smaller) |
| `COMPRESS_MAX_SIDE` | `1920` | Longest side after resize; never upscales |
| `COMPRESS_MIN_SAVINGS` | `0.10` | Keep the cached file unless the result is at least 10% smaller |
| `COMPRESS_MIN_BYTES` | `20000` | Ignore small files (icons, link thumbnails) |
| `COMPRESS_SKIP_ANIMATED` | `true` | Leave multi-frame images alone |
| `COMPRESS_WORKERS` | `min(4, CPUs−1)` | Parallel encodes; CPUs honours the container's CPU limit |
| `COMPRESS_POLL_S` | `30` | Idle poll interval |
| `COMPRESS_DELETE_GRACE_S` | `300` | Delay before deleting a retired original |
| `COMPRESS_KEEP_ORIGINALS` | `false` | Move originals to `/data/media-originals/` instead of deleting |
| `COMPRESS_HTTP` | `:18767` | Health/metrics listener (empty = off) |
| `COMPRESS_DRY_RUN` | `false` | Same as `--dry-run` |

WebP effort defaults to 2 rather than libwebp's usual 4: on the real cache it encodes a ~11 MP original in
~105 ms instead of ~185 ms for files under 1% bigger. Effort 3 is as slow as 4.

### AVIF

The default image is WebP-only. Build with AVIF support (adds libheif + the AOM encoder, ~+11 MB):

```sh
docker build --build-arg AVIF=true -t ghcr.io/rredtech/rred-compress:latest-avif .
```

If `COMPRESS_FORMAT=avif` is set on an image without an AV1 encoder, the sidecar exits at startup with a
clear message. AOM is slow: expect seconds per image on one core.

## How it works

1. **Select** `image/jpeg|png|webp` rows of rred's `media` table not yet in `media-compressed`, ≥
   `COMPRESS_MIN_BYTES`, newest first, 200 per batch, minus shas the sidecar already skipped / failed 3× /
   found gone in the last 24 h.
2. **Encode** in a worker pool with libvips thumbnail semantics: shrink-on-load, EXIF auto-rotate, fit in
   `COMPRESS_MAX_SIDE` (down only), convert to sRGB (CMYK included), strip metadata, keep alpha. Animated
   images are skipped.
3. **Skip** if the result isn't `COMPRESS_MIN_SAVINGS` smaller. Each file is tried once.
4. **Write** `tmp/` → fsync → rename to `/data/media-compressed/<sha[:2]>/<sha><ext>`.
5. **Repoint** the row in one short `BEGIN IMMEDIATE` transaction, guarded by the old path:
   `UPDATE media SET path, mime, ext, bytes, width, height WHERE sha256=? AND path=?`. If 0 rows match
   (rred pruned it meanwhile) the new file is deleted. `SQLITE_BUSY` is retried 5× with backoff, then the
   item is deferred to the next poll.
6. **Retire** the original after `COMPRESS_DELETE_GRACE_S` (skipped if rred references that path again).

Hourly housekeeping forgets state for rows rred deleted and removes unreferenced `media-compressed` files
and `tmp/` files older than 1 h (crash leftovers).

## Contract with rred

The sidecar relies on these rred behaviours (checked by `scripts/e2e.sh`). Do not change them in rred
without updating the sidecar:

- `media(sha256, path, mime, ext, bytes, created, width, height)`. The sidecar checks these exact columns at
  startup and **exits non-zero** on any difference. It only ever runs the guarded `UPDATE` above; it never
  inserts or deletes rows or touches other tables.
- `media.path` is relative to `/data/media`; the sidecar stores `../media-compressed/<sha[:2]>/<sha><ext>`.
  rred's stray-file sweep walks only `/data/media`, so files in `media-compressed` are never swept, and
  rred's prune unlinks `media_dir / path`, so it deletes compressed files when their rows go.
- `/media/<sha>[.<any ext>]` is resolved by sha only, so old URLs keep working and serve the new type.
- Feeds take extension and image dimensions from the `media` row.
- rred uses WAL and a 10 s `busy_timeout`; the sidecar matches it and keeps transactions to one `UPDATE`.

Sidecar files: `/data/compress.db` (its state), `/data/media-compressed/`, and `/data/media-originals/` with
`COMPRESS_KEEP_ORIGINALS`. To start over with different settings: stop the sidecar and delete
`compress.db`; already-compressed rows stay as they are.

## Development

```sh
scripts/make-fixture-db.sh                      # testdata/fixture/rred.db from rred's real Store
go test ./internal/config ./internal/store ./internal/httpx   # no libvips needed
docker build --target test .                    # all tests, against Alpine's libvips (with AVIF)
scripts/e2e.sh                                  # end-to-end on a copy of the rred_rred-data volume
```

`scripts/e2e.sh` copies the live volume into a disposable one (the source is only read), then checks:
dry-run leaves it byte-for-byte unchanged; bench; backfill while `rred prune` loops (no lock errors); every
row's file exists; every previously working `/media/` URL (with and without the old extension) returns 200
with the new type; Reddit-compatible feed previews use the new extension and dimensions; `/stats`
`media_bytes` dropped; prune keeps live files; removing a subreddit and pruning deletes its compressed
files; the daemon's idle footprint; rred's own test suite. With `SRC_VOLUME= FETCH_SUB=<sub>` it starts
from an empty volume and fetches full-size originals instead.
