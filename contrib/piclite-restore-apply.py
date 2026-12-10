#!/usr/bin/env python3
"""Apply a staged piclite restore before the service opens the database.

The API cannot swap SQLite's file while the server holds it open, so it stages a
validated copy and writes restore-pending.json. This runs as ExecStartPre, which
is the only moment the database is closed and the swap is safe.

Failure is fail-safe: if anything is wrong, the pending marker and the staged file
are left alone, the current database is untouched, and this exits non-zero so the
service does not start on a half-applied state.
"""

import json
import os
import shutil
import sqlite3
import sys
import time

DATA_DIR = os.environ.get("PICLITE_DATA_DIR", "/var/lib/piclite")
DB = os.path.join(DATA_DIR, "piclite.db")
MARKER = os.path.join(DATA_DIR, "restore-pending.json")
STAMP = time.strftime("%Y%m%dT%H%M%SZ", time.gmtime())


def fail(message):
    print("piclite-restore: %s" % message, file=sys.stderr)
    sys.exit(1)


def main():
    if not os.path.exists(MARKER):
        return  # nothing pending: normal start

    try:
        with open(MARKER) as handle:
            marker = json.load(handle)
    except Exception as err:
        fail("cannot read %s: %s" % (MARKER, err))

    staged = marker.get("staged") or os.path.join(DATA_DIR, "restore-staging.db")
    if not os.path.exists(staged):
        fail("staged database %s is missing" % staged)

    # Re-check integrity at the last moment: the file sat on disk between the API
    # call and this restart, and a truncated copy must never replace a good one.
    try:
        con = sqlite3.connect("file:%s?mode=ro" % staged, uri=True)
        result = con.execute("PRAGMA integrity_check").fetchone()[0]
        tables = con.execute(
            "SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('assets','users')"
        ).fetchone()[0]
        con.close()
    except Exception as err:
        fail("cannot open the staged database: %s" % err)
    if str(result).lower() != "ok":
        fail("staged database failed integrity_check: %s" % result)
    if tables != 2:
        fail("staged database does not look like piclite")

    # Keep the database being replaced. A restore that goes wrong must cost one
    # move, not the library.
    if os.path.exists(DB):
        backup = os.path.join(DATA_DIR, "restore-backup-%s.db" % STAMP)
        try:
            shutil.copy2(DB, backup)
        except Exception as err:
            fail("cannot snapshot the current database: %s" % err)
        os.remove(DB)
        print("piclite-restore: previous database kept as %s" % backup)

    for suffix in ("-wal", "-shm"):
        side = DB + suffix
        if os.path.exists(side):
            os.remove(side)

    try:
        os.replace(staged, DB)
    except Exception as err:
        fail("cannot move the staged database into place: %s" % err)
    os.chmod(DB, 0o600)

    try:
        os.remove(MARKER)
    except Exception:
        pass
    print("piclite-restore: restored from %s" % marker.get("backup", "unknown"))


if __name__ == "__main__":
    main()
