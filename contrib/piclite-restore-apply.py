#!/usr/bin/env python3
"""Apply a staged piclite restore before the service opens the database.

The API cannot swap SQLite's file while the server holds it open, so it stages a
validated copy and writes restore-pending.json. This runs as ExecStartPre, which
is the only moment the database is closed and the swap is safe.

Failure is fail-safe: if anything is wrong, the pending marker and the staged file
are left alone, the current database is untouched, and this exits non-zero so the
service does not start on a half-applied state.

Two things this gets right and an earlier version did not:
  * the rollback snapshot is produced with VACUUM INTO, not a file copy. A plain
    copy of piclite.db without its -wal can be missing whole tables, because the
    schema itself may still live in the write-ahead log.
  * a marker older than its expiry is discarded instead of applied, so a staged
    restore cannot silently swap a database days after somebody asked for it.
"""

import json
import os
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


def discard(staged):
    for path in (MARKER, staged):
        try:
            os.remove(path)
        except OSError:
            pass


def main():
    if not os.path.exists(MARKER):
        return  # nothing pending: normal start

    try:
        with open(MARKER) as handle:
            marker = json.load(handle)
    except Exception as err:
        fail("cannot read %s: %s" % (MARKER, err))

    staged = marker.get("staged") or os.path.join(DATA_DIR, "restore-staging.db")

    expires_at = marker.get("expiresAt") or ""
    if expires_at:
        try:
            deadline = time.mktime(time.strptime(expires_at, "%Y-%m-%dT%H:%M:%SZ"))
        except ValueError:
            deadline = None
        if deadline is not None and time.time() > deadline:
            discard(staged)
            print("piclite-restore: pending restore expired at %s; starting on the current database"
                  % expires_at)
            return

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

    # Keep the database being replaced. VACUUM INTO writes one consistent file
    # from a live read of the database *and its WAL*; a byte copy would silently
    # drop whatever was still in the log.
    if os.path.exists(DB):
        backup = os.path.join(DATA_DIR, "restore-backup-%s.db" % STAMP)
        try:
            source = sqlite3.connect(DB)
            source.execute("VACUUM INTO ?", (backup,))
            source.close()
        except Exception as err:
            fail("cannot snapshot the current database: %s" % err)
        print("piclite-restore: previous database kept as %s" % backup)

    for suffix in ("-wal", "-shm"):
        side = DB + suffix
        try:
            os.remove(side)
        except OSError:
            pass

    try:
        os.replace(staged, DB)
    except Exception as err:
        fail("cannot move the staged database into place: %s" % err)
    os.chmod(DB, 0o600)

    # The flag lives inside the database, so a restored dump brings its own copy.
    # Leaving maintenance on would come back to a server that refuses everything;
    # clearing it is the difference between "restored" and "usable".
    try:
        con = sqlite3.connect(DB)
        con.execute("UPDATE meta SET value = '0' WHERE key = 'server.maintenance'")
        con.commit()
        con.close()
        print("piclite-restore: maintenance mode cleared in the restored database")
    except Exception as err:
        print("piclite-restore: could not clear maintenance mode: %s" % err, file=sys.stderr)

    try:
        os.remove(MARKER)
    except OSError:
        pass
    print("piclite-restore: restored from %s" % marker.get("backup", "unknown"))


if __name__ == "__main__":
    main()
