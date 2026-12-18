"""Offline evidence journal. No service access, task updates, or release decisions.

Usage: python3 -B scripts/receipt_audit.py AUDIT_DIRECTORY < observations.json
Input is a JSON array of redacted comparisons from a trusted read-only reviewer.
The journal records what the evidence supports, not permission to use an account.
"""
import json
import re
import sqlite3
import sys
from contextlib import closing
from pathlib import Path


def classify(row):
    fields = {"case", "observed_ms", "intent", "matches", "same_operation",
              "same_revision", "effect", "quota", "local"}
    if (not isinstance(row, dict) or row.keys() != fields
            or not isinstance(row["case"], str) or not re.fullmatch("[0-9a-f]{64}", row["case"])
            or type(row["observed_ms"]) is not int or not 0 < row["observed_ms"] < 2**63
            or type(row["matches"]) is not int or row["matches"] < 0
            or row["intent"] not in ("enroll", "remove")
            or row["effect"] not in ("applied", "rejected", "pending", "unknown")
            or row["quota"] not in ("unreported", "reported", "uncertain", "unknown", "n/a")
            or row["local"] not in ("pending", "applied", "rejected")
            or any(type(row[k]) is not bool for k in ("same_operation", "same_revision"))):
        raise ValueError("invalid redacted observation")
    if row["matches"] == 0:
        if row["same_operation"] or row["same_revision"] or row["effect"] != "unknown":
            raise ValueError("absent receipt cannot prove an effect")
        return "missing"
    if row["matches"] != 1 or not row["same_operation"] or not row["same_revision"]:
        return "conflict"
    if row["effect"] in ("pending", "unknown"):
        return "unconfirmed"
    return row["effect"]


def record(folder, rows):
    if not isinstance(rows, list) or not rows:
        raise ValueError("expected observations")
    events = [(row, classify(row)) for row in rows]
    folder.mkdir(mode=0o700, parents=True, exist_ok=True)
    path = folder / "receipt-audit.sqlite3"
    if path.is_symlink():
        raise ValueError("invalid journal path")
    reports = []
    with closing(sqlite3.connect(path)) as db, db:
        db.execute("BEGIN IMMEDIATE")
        if db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name!='receipt_events'").fetchone():
            raise ValueError("not a dedicated audit journal")
        db.execute("""CREATE TABLE IF NOT EXISTS receipt_events (
            case_hash TEXT NOT NULL, observed_ms INTEGER NOT NULL, evidence TEXT NOT NULL,
            finding TEXT NOT NULL, PRIMARY KEY (case_hash, observed_ms))""")
        for row, finding in events:
            key = row["case"], row["observed_ms"]
            evidence = json.dumps(row, sort_keys=True, separators=(",", ":"))
            previous = db.execute("SELECT observed_ms, evidence FROM receipt_events WHERE case_hash=? "
                                  "ORDER BY observed_ms DESC LIMIT 1", key[:1]).fetchone()
            if previous and (previous[0] > key[1] or json.loads(previous[1])["intent"] != row["intent"]):
                raise ValueError("stale evidence or intent mismatch")
            if previous and previous[0] == key[1]:
                if previous[1] != evidence:
                    raise ValueError("conflicting evidence at the same time")
            else:
                db.execute("INSERT INTO receipt_events VALUES (?,?,?,?)", (*key, evidence, finding))
            history = list(db.execute("SELECT finding, evidence FROM receipt_events WHERE case_hash=?", key[:1]))
            remote = {v for v, _ in history}
            local = {json.loads(raw)["local"] for _, raw in history} - {"pending"}
            terminal = remote & {"applied", "rejected"}
            if ("conflict" in remote or len(terminal | local) > 1 or (terminal and finding not in terminal)
                    or (local and (row["local"] not in local or finding not in local))):
                status = "review"
            elif not terminal:
                status = "open"
            elif row["local"] == "pending":
                status = "remote_only"
            else:
                status = "matched"
            reports.append(dict(case=key[0], observed_ms=key[1], intent=row["intent"],
                                remote=finding, local=row["local"], quota=row["quota"], audit=status))
    return reports


if __name__ == "__main__":
    if len(sys.argv) != 2:
        sys.exit(__doc__)
    try:
        print(json.dumps(record(Path(sys.argv[1]), json.load(sys.stdin)), indent=2))
    except (OSError, ValueError, sqlite3.Error):
        sys.exit("Receipt audit failed. Check evidence, chronology and journal location.")
