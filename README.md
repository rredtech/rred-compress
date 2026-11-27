# rred-compress

**Make the image cache of [rred](https://github.com/rredtech/rred) take up less disk space.**

rred-compress runs next to rred and converts the images rred has cached into smaller WebP or AVIF files. You don't
need to change rred, and your existing image links keep working.

[Features](#features) · [Quick start](#quick-start) · [Commands](#commands) · [Settings](#settings) ·
[AVIF](#using-avif) · [Monitoring](#monitoring) · [How it works](#how-it-works)

## Features

- **Automatic.** It compresses the images already in your cache, then picks up new ones as they arrive.
- **Only when it pays off.** An image is replaced only if the new version is at least 10% smaller.
- **Preview first.** A dry run shows how much space you would save without changing anything.
- **Links don't break.** Old image URLs keep working and serve the new file.
- **Lightweight.** The image is about 78 MB. When idle, it uses about 9 MB of memory and almost no CPU.

## Quick start

You need Docker with Docker Compose, and a copy of the [rred](https://github.com/rredtech/rred) repository with rred
already set up. **Run these commands from the rred folder**, because that is where the Compose files are.

> [!WARNING]
> rred-compress replaces cached images with resized, lower-quality copies, and **deletes the originals** by default.
> Images larger than 1920 px are scaled down, and image metadata is removed. To keep the originals, set
> `COMPRESS_KEEP_ORIGINALS` to `true` before step 3 (see [Settings](#settings)).

**1. Build the image**

```sh
docker compose -f docker-compose.yml -f docker-compose.compress.yml build rred-compress
```

**2. Preview the savings.** This changes nothing.

```sh
docker compose -f docker-compose.yml -f docker-compose.compress.yml run --rm rred-compress run --once --dry-run
```

**3. Start it** together with rred.

```sh
docker compose -f docker-compose.yml -f docker-compose.compress.yml up -d
```

That's it. rred-compress now works in the background, starting with your newest images.

> [!TIP]
> To type less, tell Compose which files to use once per terminal session:
>
> ```sh
> export COMPOSE_FILE=docker-compose.yml:docker-compose.compress.yml
> ```
>
> The examples below assume you have done this.

## Commands

| What you want to do | Command |
|---------------------|---------|
| Compress everything cached so far, then stop | `docker compose run --rm rred-compress run --once` |
| Preview the savings without changing anything | `docker compose run --rm rred-compress run --once --dry-run` |
| See how much space has been saved | `docker compose run --rm rred-compress stats` |
| Compare size and speed on a sample of your images | `docker compose run --rm rred-compress bench -n 20` |

With no extra arguments, rred-compress uses `run`, which keeps running and checks for new images every 30 seconds.

When you use `run --once`, expect a short pause at the end. By default, originals are removed 5 minutes after they
are replaced, and the command waits for this before it exits.

### Speeding up the first run

The Compose file limits rred-compress to 1 CPU and 256 MB of memory, so it processes one image at a time. To work
through a large cache faster, you can add more workers:

```sh
docker compose run --rm -e COMPRESS_WORKERS=4 rred-compress run --once
```

With 4 workers, memory use stays under about 200 MB. The CPU limit still applies, so for a real speed-up, also raise
`cpus` in `docker-compose.compress.yml`.

## Settings

All settings are environment variables. To change one, add it under `environment:` in
`docker-compose.compress.yml`, then run `docker compose up -d` again:

```yaml
    environment:
      COMPRESS_QUALITY: "80"
      COMPRESS_KEEP_ORIGINALS: "true"
```

### Image quality and size

| Variable | Default | What it does |
|----------|---------|--------------|
| `COMPRESS_FORMAT` | `webp` | Output format: `webp` or `avif`. See [Using AVIF](#using-avif). |
| `COMPRESS_QUALITY` | `75` (WebP), `50` (AVIF) | Quality from 1 to 100. Higher looks better and makes bigger files. |
| `COMPRESS_EFFORT` | `2` (WebP), `4` (AVIF) | Higher is slower and makes smaller files. WebP accepts 0–6, AVIF 0–9. |
| `COMPRESS_MAX_SIDE` | `1920` | Maximum width or height in pixels. Smaller images are never enlarged. |

### Which images get compressed

| Variable | Default | What it does |
|----------|---------|--------------|
| `COMPRESS_MIN_SAVINGS` | `0.10` | Required size reduction. `0.10` means at least 10% smaller. |
| `COMPRESS_MIN_BYTES` | `20000` | Skips files smaller than this, such as icons and small thumbnails. |
| `COMPRESS_SKIP_ANIMATED` | `true` | Leaves animated images as they are. |

### Original files

| Variable | Default | What it does |
|----------|---------|--------------|
| `COMPRESS_KEEP_ORIGINALS` | `false` | Moves originals to `/data/media-originals/` instead of deleting them. |
| `COMPRESS_DELETE_GRACE_S` | `300` | Seconds to wait before an original is deleted or moved. |
| `COMPRESS_DRY_RUN` | `false` | Reports savings without changing anything, like `--dry-run`. |

### Performance and system

| Variable | Default | What it does |
|----------|---------|--------------|
| `COMPRESS_WORKERS` | CPUs − 1 (from 1 to 4) | Number of images processed at the same time. |
| `COMPRESS_POLL_S` | `30` | Seconds between checks for new images when there is nothing to do. |
| `COMPRESS_DATA_DIR` | `/data` | The data folder shared with rred. |
| `COMPRESS_HTTP` | `:18767` | Address for health checks and metrics. Leave empty to turn them off. |

> [!NOTE]
> Each image is processed only once, so new settings don't apply to images that were already handled. To have skipped
> images checked again, stop rred-compress and delete `/data/compress.db`. Images that were already compressed stay
> as they are.

## Using AVIF

AVIF files are smaller than WebP, but they take much longer to create (often several seconds per image on one CPU
core). Some older feed readers also can't display them.

The standard image supports only WebP. To use AVIF:

1. In the **rred-compress** folder, build the AVIF version:

   ```sh
   docker build --build-arg AVIF=true -t ghcr.io/rredtech/rred-compress:latest-avif .
   ```

2. In `docker-compose.compress.yml` in the **rred** folder, change the `image:` tag to `latest-avif` and set
   `COMPRESS_FORMAT: avif`.

3. Start it again with `docker compose up -d`. Don't add `--build`, because that would rebuild the image without
   AVIF support.

If you choose AVIF with an image that doesn't support it, rred-compress stops at startup and tells you why.

## Monitoring

While running in the background, rred-compress serves two endpoints on port `18767`. The default Compose file doesn't
publish this port to your computer.

| Endpoint | What you get |
|----------|--------------|
| `GET /healthz` | Status, queue length and time of the last run. Returns `503` with an error if the last batch failed. |
| `GET /metrics` | Metrics: processed images, bytes saved, queue length and encoding time. |

## How it works

rred and rred-compress share one data folder, and that is their only connection.

1. It finds cached JPEG, PNG and WebP images that it hasn't handled yet, newest first.
2. It creates a smaller copy of each one. Rotation is corrected, colors are converted to sRGB and transparency is
   kept.
3. If the copy is small enough, it saves it and updates rred's database to use the new file.
4. After a short delay, it removes the original, or moves it if you chose to keep originals.

For the technical details, including what rred-compress expects from rred, see [Internals](docs/internals.md).

## Development

To build and test rred-compress, see the [development section](docs/internals.md#development).
