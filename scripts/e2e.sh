#!/usr/bin/env bash
# End-to-end test against a disposable copy of an rred data volume (the source is only read).
#
#   SRC_VOLUME=rred_rred-data scripts/e2e.sh        copy an existing cache (default)
#   SRC_VOLUME= FETCH_SUB=EarthPorn scripts/e2e.sh  start empty and fetch full-size originals (max_width 0)
#
# Steps: dry-run leaves the volume byte-for-byte unchanged -> bench -> backfill (--once) while
# `rred prune` loops -> URLs, feeds, /stats and files checked -> prune keeps live files ->
# removing a sub + prune deletes its media-compressed files -> idle footprint of the daemon.
# Needs the rred and rred-compress images (and the latest-avif one for AVIF bench numbers).
set -euo pipefail

here=$(cd "$(dirname "$0")/.." && pwd)
repo=$(cd "${RRED_REPO:-$here/../rred}" && pwd) # checkout of the rred repo
SRC_VOLUME=${SRC_VOLUME-rred_rred-data}
VOL=${E2E_VOLUME:-rred-compress-e2e}
RRED=rred-compress-e2e-rred
SIDE=rred-compress-e2e-daemon
IMG=ghcr.io/rredtech/rred-compress:latest
RRED_IMG=ghcr.io/rredtech/rred:latest
BENCH_IMG=ghcr.io/rredtech/rred-compress:latest-avif
WORKERS=${WORKERS:-4}
out=$(mktemp -d)

log() { printf '\n== %s\n' "$*"; }
cleanup() {
  docker rm -f "$RRED" "$SIDE" >/dev/null 2>&1 || true
  [ -n "${KEEP_VOLUME:-}" ] || docker volume rm -f "$VOL" >/dev/null 2>&1 || true
  rm -rf "$out"
}
trap cleanup EXIT

rred_env=(-e RRED_MEDIA__MAX_WIDTH=0 -e RRED_ON_DEMAND__ENABLED=false -e RRED_PUBLIC_BASE_URL=http://127.0.0.1:18765)
rred_run() { docker run --rm -v "$VOL:/data" -v "$repo/config:/config:ro" "${rred_env[@]}" "$RRED_IMG" "$@"; }
check() { docker exec "$RRED" python /check/e2e_check.py "$@"; }
volume_hash() {
  docker run --rm -v "$VOL:/data:ro" alpine:3.24 sh -c \
    'cd /data && find . -type f | grep -v "^./profiles" | sort | xargs sha256sum | sha256sum'
}
start_rred() {
  docker run -d --name "$RRED" -v "$VOL:/data" -v "$repo/config:/config:ro" -v "$here/scripts:/check:ro" \
    "${rred_env[@]}" "$RRED_IMG" serve --no-scheduler >/dev/null
  for _ in $(seq 60); do
    docker exec "$RRED" python -c "import httpx; httpx.get('http://127.0.0.1:18765/healthz').raise_for_status()" \
      2>/dev/null && return
    sleep 1
  done
  docker logs "$RRED"; exit 1
}

log "preparing volume $VOL"
docker rm -f "$RRED" "$SIDE" >/dev/null 2>&1 || true
docker volume rm -f "$VOL" >/dev/null 2>&1 || true
docker volume create "$VOL" >/dev/null
if [ -n "$SRC_VOLUME" ]; then
  # SQLite backup API gives a consistent copy even while the source rred is writing.
  docker run --rm --user 0 --entrypoint sh -v "$SRC_VOLUME:/src" -v "$VOL:/data" "$RRED_IMG" -c '
    python -c "import sqlite3; s = sqlite3.connect(\"file:/src/rred.db?mode=ro\", uri=True); d = sqlite3.connect(\"/data/rred.db\"); s.backup(d); d.close()"
    cp -a /src/media /data/ && chown -R 1000:1000 /data'
else
  docker run --rm --user 0 --entrypoint chown -v "$VOL:/data" "$RRED_IMG" 1000:1000 /data
  rred_run fetch "${FETCH_SUB:?set FETCH_SUB when SRC_VOLUME is empty}" --sort hot
fi
# Settle rred's own retention first so later prunes only reflect the sidecar's effect.
rred_run prune >/dev/null

log "dry-run must not change anything (rred stopped)"
h0=$(volume_hash)
docker run --rm -v "$VOL:/data" "$IMG" run --once --dry-run 2>&1 | grep -E "once: finished|ERROR" || true
h1=$(volume_hash)
[ "$h0" = "$h1" ] || { echo "FAIL: dry-run changed the volume"; exit 1; }
echo "dry-run: volume unchanged"

log "bench (20 per group)"
if docker image inspect "$BENCH_IMG" >/dev/null 2>&1; then
  docker run --rm -v "$VOL:/data" "$BENCH_IMG" bench -n 20
else
  docker run --rm -v "$VOL:/data" "$IMG" bench -n 20
fi

log "snapshot before backfill"
start_rred
check snapshot /tmp/before.json
docker exec "$RRED" python -c "import httpx,json; print(json.dumps(httpx.get('http://127.0.0.1:18765/stats').json()))" \
  > "$out/stats-before.json"

log "backfill with $WORKERS workers while rred prune loops"
docker exec -d "$RRED" sh -c 'while [ ! -f /tmp/stop ]; do rred prune >>/tmp/prune.log 2>&1; sleep 0.5; done'
start=$(date +%s.%N)
docker run --rm -v "$VOL:/data" -e COMPRESS_WORKERS="$WORKERS" -e COMPRESS_DELETE_GRACE_S=0 "$IMG" run --once \
  2>&1 | tee "$out/once.log" | grep -vE " INFO batch " || true
end=$(date +%s.%N)
docker exec "$RRED" touch /tmp/stop
sleep 2
grep -q "once: finished" "$out/once.log" || { echo "FAIL: backfill did not finish"; exit 1; }
if docker exec "$RRED" grep -i "locked" /tmp/prune.log; then echo "FAIL: rred saw lock errors"; exit 1; fi
if docker logs "$RRED" 2>&1 | grep -i "database is locked"; then echo "FAIL: rred saw lock errors"; exit 1; fi
echo "prune loop ran $(docker exec "$RRED" grep -c '"dry_run": 0' /tmp/prune.log) times, no lock errors"
awk -v s="$start" -v e="$end" 'BEGIN { printf "backfill wall time: %.1f s\n", e - s }'

log "verify after backfill"
check verify /tmp/before.json

log "rred prune keeps everything still referenced"
docker exec "$RRED" rred prune | tr -d '\n '; echo
check files
orphans=$(docker run --rm -v "$VOL:/data:ro" alpine:3.24 sh -c 'find /data/media-compressed -type f ! -path "*/tmp/*" | wc -l')
echo "media-compressed files on disk: $orphans"

log "removing a subreddit deletes its media-compressed files on prune"
sub=$(docker exec "$RRED" python -c "
import sqlite3; c = sqlite3.connect('file:/data/rred.db?mode=ro', uri=True)
print(c.execute('''SELECT fi.sub FROM feed_items fi JOIN post_media pm ON pm.post_id = fi.post_id
  JOIN media m ON m.sha256 = pm.sha256 WHERE m.path LIKE '../media-compressed/%'
  GROUP BY fi.sub ORDER BY COUNT(*) DESC LIMIT 1''').fetchone()[0])")
mapfile -t files < <(check sub-files "$sub")
echo "r/$sub owns ${#files[@]} media-compressed files"
docker exec "$RRED" rred subs remove "$sub" 2>&1 | tail -1
docker exec "$RRED" rred prune | tr -d '\n '; echo
check gone "${files[@]}"
check files

log "daemon idle footprint"
docker run -d --name "$SIDE" -v "$VOL:/data" -e COMPRESS_WORKERS="$WORKERS" -e COMPRESS_POLL_S=5 "$IMG" >/dev/null
sleep 20
docker exec "$SIDE" wget -qO- http://127.0.0.1:18767/healthz; echo
docker exec "$SIDE" wget -qO- http://127.0.0.1:18767/metrics | grep -E "^rred_compress_(processed|queue|bytes)"
docker stats --no-stream --format 'idle: cpu {{.CPUPerc}}  mem {{.MemUsage}}' "$SIDE"
docker image ls --format 'image {{.Repository}}:{{.Tag}} {{.Size}}' "$IMG"

log "rred test suite"
(cd "$repo" && .venv/bin/pytest -q 2>&1 | tail -2)

log "summary"
grep "once: finished" "$out/once.log"
echo "PASS"
