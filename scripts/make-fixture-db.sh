#!/bin/sh
# Builds an empty rred.db with rred's own Store, so tests use the real schema instead of a hand-copied one.
# Usage: scripts/make-fixture-db.sh [output path]   (default: testdata/fixture/rred.db)
# Uses the repo's .venv when present, otherwise the published rred image.
set -eu

here=$(cd "$(dirname "$0")/.." && pwd)
repo=$(cd "${RRED_REPO:-$here/../rred}" && pwd) # checkout of the rred repo
out=${1:-$here/testdata/fixture/rred.db}
mkdir -p "$(dirname "$out")"
out=$(cd "$(dirname "$out")" && pwd)/$(basename "$out")
rm -f "$out" "$out-wal" "$out-shm"

py='
import sqlite3, sys
from rred.store import Store
s = Store(sys.argv[1])
s.close()
# Fold the WAL back so the fixture is a single self-contained file.
c = sqlite3.connect(sys.argv[1])
c.execute("PRAGMA wal_checkpoint(TRUNCATE)")
c.close()
'

if [ -x "$repo/.venv/bin/python" ] && "$repo/.venv/bin/python" -c 'import rred.store' 2>/dev/null; then
  "$repo/.venv/bin/python" -c "$py" "$out"
else
  dir=$(dirname "$out")
  docker run --rm --entrypoint python -u "$(id -u):$(id -g)" -v "$dir:/out" ghcr.io/rredtech/rred:latest \
    -c "$py" "/out/$(basename "$out")"
fi
rm -f "$out-wal" "$out-shm"
echo "fixture: $out"
