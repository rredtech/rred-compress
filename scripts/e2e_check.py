"""End-to-end checks run inside the rred container (needs its Python, httpx and /data).

  e2e_check.py snapshot OUT.json   record rows, /stats and which /media URLs work
  e2e_check.py verify BEFORE.json  check the backfill against the snapshot
  e2e_check.py files               every media row's file exists
  e2e_check.py sub-files SUB       media-compressed files only reachable through SUB's posts
  e2e_check.py gone FILE...        the given files no longer exist
"""
import json
import os
import sqlite3
import sys

import httpx

BASE = os.environ.get("RRED_URL", "http://127.0.0.1:18765")
DATA = "/data"
MEDIA = f"{DATA}/media"


def db():
    c = sqlite3.connect(f"file:{DATA}/rred.db?mode=ro", uri=True)
    c.row_factory = sqlite3.Row
    return c


def rows():
    return {r["sha256"]: dict(r) for r in db().execute("SELECT * FROM media")}


def fail(msg):
    print(f"FAIL: {msg}")
    sys.exit(1)


def snapshot(out):
    media = rows()
    ok = []
    with httpx.Client(base_url=BASE, timeout=30) as c:
        for sha, r in media.items():
            if c.get(f"/media/{sha}{r['ext'] or ''}").status_code == 200:
                ok.append(sha)
        stats = c.get("/stats").json()
    json.dump({"rows": media, "ok": ok, "stats": stats}, open(out, "w"))
    print(f"snapshot: {len(media)} rows, {len(ok)} servable, media_bytes={stats['media_bytes']}")


def files():
    missing = [r["path"] for r in rows().values() if not os.path.exists(os.path.join(MEDIA, r["path"]))]
    if missing:
        fail(f"{len(missing)} rows point at missing files, e.g. {missing[:3]}")
    print("files: every media row's file exists")


def verify(before_path):
    before = json.load(open(before_path))
    now = rows()
    files()
    compressed = {s: r for s, r in now.items() if r["path"].startswith("../media-compressed/")}
    if not compressed:
        fail("no rows were compressed")
    errors = []
    with httpx.Client(base_url=BASE, timeout=30) as c:
        for sha in before["ok"]:
            old, new = before["rows"][sha], now.get(sha)
            if new is None:
                continue  # pruned by rred meanwhile
            for name in (sha, f"{sha}{old['ext'] or ''}", f"{sha}{new['ext'] or ''}"):
                r = c.get(f"/media/{name}")
                if r.status_code != 200:
                    errors.append(f"GET /media/{name} -> {r.status_code}")
                elif r.headers["content-type"] != new["mime"]:
                    errors.append(f"GET /media/{name} content-type {r.headers['content-type']} != {new['mime']}")
                elif int(r.headers["content-length"]) != new["bytes"]:
                    errors.append(f"GET /media/{name} length {r.headers['content-length']} != {new['bytes']}")
        stats = c.get("/stats").json()

        # Reddit-compatible feeds: preview URLs must use the new extension and dimensions.
        subs = [r["name"] for r in db().execute("SELECT name FROM subs")]
        checked = 0
        for sub in subs:
            r = c.get(f"/r/{sub}/.json", params={"raw_json": 1, "limit": 100})
            if r.status_code != 200:
                continue
            for child in r.json()["data"]["children"]:
                for img in child["data"].get("preview", {}).get("images", []):
                    src = img["source"]
                    name = src["url"].rsplit("/media/", 1)[-1]
                    sha = name[:64]
                    if sha in compressed:
                        m = compressed[sha]
                        if name != sha + m["ext"] or src["width"] != m["width"] or src["height"] != m["height"]:
                            errors.append(f"r/{sub} preview {name} {src['width']}x{src['height']} != "
                                          f"{m['ext']} {m['width']}x{m['height']}")
                        checked += 1
    if checked == 0:
        errors.append("no compressed image found in any Reddit-compatible feed preview")
    if errors:
        fail(f"{len(errors)} problems, e.g.\n  " + "\n  ".join(errors[:10]))
    b0, b1 = before["stats"]["media_bytes"], stats["media_bytes"]
    if b1 >= b0:
        fail(f"media_bytes did not drop: {b0} -> {b1}")
    print(f"verify: {len(before['ok'])} URLs still served with new type, {checked} feed previews use new "
          f"ext/dims, {len(compressed)} rows compressed")
    print(f"media_bytes: {b0} -> {b1} ({100 * (1 - b1 / b0):.1f}% smaller)")


def sub_files(sub):
    """Compressed files whose only references come from posts of this sub."""
    c = db()
    q = """SELECT DISTINCT m.path FROM media m JOIN post_media pm ON pm.sha256 = m.sha256
           JOIN feed_items fi ON fi.post_id = pm.post_id
           WHERE fi.sub = ? AND m.path LIKE '../media-compressed/%'
             AND m.sha256 NOT IN (SELECT pm2.sha256 FROM post_media pm2 JOIN feed_items f2 ON f2.post_id = pm2.post_id
                                  WHERE f2.sub != ? AND pm2.sha256 IS NOT NULL)
             AND m.sha256 NOT IN (SELECT icon_sha FROM sub_info WHERE name != ? AND icon_sha IS NOT NULL)"""
    for r in c.execute(q, (sub, sub, sub)):
        print(os.path.normpath(os.path.join(MEDIA, r["path"])))


def gone(paths):
    left = [p for p in paths if os.path.exists(p)]
    if left:
        fail(f"{len(left)} media-compressed files survived removing the sub, e.g. {left[:3]}")
    print(f"gone: all {len(paths)} media-compressed files of the removed sub were deleted by rred prune")


if __name__ == "__main__":
    cmd, args = sys.argv[1], sys.argv[2:]
    {"snapshot": lambda: snapshot(args[0]), "verify": lambda: verify(args[0]), "files": files,
     "sub-files": lambda: sub_files(args[0]), "gone": lambda: gone(args)}[cmd]()
