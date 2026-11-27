# Internals

Technical details for people working on rred-compress. For installation and settings, see the
[README](../README.md).

It is written in Go and uses libvips. It talks to rred **only through the shared `/data` volume**.

## How it works

1. **Select** `image/jpeg|png|webp` rows of rred's `media` table not yet in `media-compressed`, ≥
   `COMPRESS_MIN_BYTES`, newest first, 200 per batch, minus shas the sidecar already skipped / failed 3× /
   found gone in the last 24 h.
2. **Encode** in a worker pool with libvips thumbnail semantics: shrink-on-load, EXIF auto-rotate, fit in
   `COMPRESS_MAX_SIDE` (down only), convert to sRGB (CMYK included), strip metadata, keep alpha. Animated
   images are skipped unless `COMPRESS_SKIP_ANIMATED` is off.
3. **Skip** if the result isn't `COMPRESS_MIN_SAVINGS` smaller. Each file is tried once.
4. **Write** `tmp/` → fsync → rename to `/data/media-compressed/<sha[:2]>/<sha><ext>`.
5. **Repoint** the row in one short `BEGIN IMMEDIATE` transaction, guarded by the old path:
   `UPDATE media SET path, mime, ext, bytes, width, height WHERE sha256=? AND path=?`. If 0 rows match
   (rred pruned it meanwhile) the new file is deleted. `SQLITE_BUSY` is retried 5× with backoff, then the
   item is deferred to the next poll.
6. **Retire** the original after `COMPRESS_DELETE_GRACE_S` (skipped if rred references that path again).

Hourly housekeeping forgets state for rows rred deleted and removes unreferenced `media-compressed` files
and `tmp/` files older than 1 h (crash leftovers).

WebP effort defaults to 2 rather than libwebp's usual 4: on the real cache it encodes a ~11 MP original in
~105 ms instead of ~185 ms for files under 1% bigger. Effort 3 is as slow as 4.

Sidecar files: `/data/compress.db` (its state), `/data/media-compressed/`, and `/data/media-originals/` with
`COMPRESS_KEEP_ORIGINALS`.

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

## Metrics

`GET /healthz` returns `{"ok":true,"queue":N,"last_run":ts}`.

`GET /metrics` exposes `rred_compress_processed_total{status}`, `rred_compress_bytes_saved_total`,
`rred_compress_queue_depth` and `rred_compress_encode_seconds` (histogram).

## Development

The scripts in `scripts/` expect a checkout of the [rred](https://github.com/rredtech/rred) repo at `../rred`, or
at the path in `RRED_REPO`.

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
