"""Archive billing exceptions separately. Never update the source ledger."""
import hashlib
import json
import sqlite3
import sys
import time
from contextlib import closing
from datetime import datetime
from pathlib import Path


def epoch(value):
    if isinstance(value, str) and value.endswith('Z'):
        try:
            return datetime.fromisoformat(value[:-1] + '+00:00').timestamp()
        except (ValueError, OverflowError):
            pass
    return None


def digest(value):
    canonical = json.dumps(value, sort_keys=True, separators=(',', ':'))
    return hashlib.sha256(canonical.encode()).hexdigest()


def integer(value, minimum=0):
    return type(value) is int and minimum <= value <= 2**53 - 1


def matching_events(events, seq):
    if isinstance(events, list):
        return [e for e in events if isinstance(e, dict) and e.get('seq') == seq]
    return []


def historical_event(event, seq):
    return (isinstance(event, dict) and integer(event.get('seq'), 1) and event['seq'] == seq
            and event.get('charge') == 'unknown' and event.get('outcome') == 'failure'
            and epoch(event.get('at')) is not None)


def historical_rows(db):
    columns = {row[1] for row in db.execute('PRAGMA table_info(reservations)')}
    if not {'account_id', 'lease_id', 'attempt_id', 'historical_seq'} <= columns:
        return []
    return db.execute("""
        SELECT a.id, a.payload->>'$._cgimg_managed.source_instance', r.lease_id, r.historical_seq, r.attempt_id,
               a.payload->>'$._cgimg_managed.account_id', a.payload->'$._cgimg_managed.recent_usage',
               a.payload->>'$._cgimg_managed.quota_reset_at', a.payload->'$._cgimg_historical_quota_reconciliation',
               a.payload->>'$._cgimg_migration_lease.id', a.payload->>'$._cgimg_migration_lease.diagnostic_id'
        FROM accounts a LEFT JOIN reservations r ON r.account_id=a.id
        WHERE r.historical_seq IS NOT NULL OR a.payload->'$._cgimg_historical_quota_reconciliation' IS NOT NULL
    """).fetchall()


def archive_historical(audit, ledger, rows, now):
    audit.execute("""CREATE TABLE IF NOT EXISTS historical_archive(
        ledger TEXT NOT NULL, digest TEXT NOT NULL, account_id INTEGER, seq INTEGER NOT NULL,
        first_seen INTEGER NOT NULL, event_digest TEXT, old_reset REAL, reconciled REAL,
        charge TEXT NOT NULL DEFAULT 'unknown' CHECK(charge='unknown'),
        PRIMARY KEY(ledger,digest))""")
    insert = """INSERT INTO historical_archive
        (ledger,digest,account_id,seq,first_seen,event_digest,old_reset) VALUES(?,?,?,?,?,?,?)
        ON CONFLICT(ledger,digest) DO UPDATE SET
            event_digest=COALESCE(historical_archive.event_digest,excluded.event_digest),
            old_reset=COALESCE(historical_archive.old_reset,excluded.old_reset)
        WHERE historical_archive.reconciled IS NULL
          AND (historical_archive.event_digest IS NULL OR historical_archive.old_reset IS NULL)
          AND (historical_archive.event_digest IS NULL OR excluded.event_digest=historical_archive.event_digest)
          AND (historical_archive.old_reset IS NULL OR excluded.old_reset=historical_archive.old_reset)"""
    for local, source, lease, seq, attempt, account, usage, reset, receipt, imported_lease, diagnostic in rows:
        events = json.loads(usage or 'null')
        if seq is not None:
            if integer(seq, 1) and isinstance(lease, str) and lease.strip() and attempt is None:
                matching = matching_events(events, seq)
                fingerprint = None
                if len(matching) == 1 and historical_event(matching[0], seq):
                    fingerprint = digest(matching[0])
                key = digest([local, source, account, lease, seq])
                audit.execute(insert, (ledger, key, account, seq, now, fingerprint, epoch(reset)))
            continue
        receipt = json.loads(receipt or 'null')
        if not isinstance(receipt, dict) or receipt.get('result') != 'superseded_unconfirmed':
            continue
        seq, old_lease = receipt.get('seq'), receipt.get('lease_id')
        if (not integer(seq, 1) or not isinstance(old_lease, str) or not old_lease.strip() or lease == old_lease
                or not integer(receipt.get('quota_remaining')) or not integer(receipt.get('managed_revision'), 1)
                or not integer(receipt.get('credential_revision'))):
            continue
        event = receipt.get('historical_usage')
        previous, reconciled, following = (epoch(receipt.get(k)) for k in
                                           ('previous_reset_at', 'reconciled_at', 'quota_reset_at'))
        if (not historical_event(event, seq) or None in (previous, reconciled, following)
                or not epoch(event['at']) < previous <= reconciled < following or reconciled > now):
            continue
        key, fingerprint = digest([local, source, account, old_lease, seq]), digest(event)
        retained = matching_events(events, seq)
        if retained and (len(retained) != 1 or digest(retained[0]) != fingerprint):
            continue
        # A first scan after settlement needs the independent imported lease and its original event.
        if (imported_lease == old_lease and isinstance(diagnostic, str) and diagnostic.strip()
                and isinstance(event.get('diagnostic'), dict) and event['diagnostic'].get('id') == diagnostic
                and retained):
            audit.execute(insert, (ledger, key, account, seq, now, fingerprint, previous))
        audit.execute("""UPDATE historical_archive SET reconciled=?
            WHERE ledger=? AND digest=? AND event_digest=? AND old_reset=? AND reconciled IS NULL""",
                      (reconciled, ledger, key, fingerprint, previous))


def archive(source, destination, now, *, log=False):
    with closing(sqlite3.connect(source.resolve().as_uri() + "?mode=ro", uri=True)) as db:
        db.execute("PRAGMA query_only=ON")
        db.execute("BEGIN")
        ledger, = db.execute("SELECT ledger_id FROM ledger WHERE singleton=1").fetchone()
        historical = historical_rows(db)
        rows = db.execute("""
            SELECT g.id, g.submit_intent_at, g.expires_at,
                   a.payload->>'$._cgimg_managed.quota_checked_at',
                   a.payload->>'$._cgimg_managed.quota_reset_at'
            FROM generation_attempts g JOIN accounts a ON a.id=g.account_id
            WHERE g.managed=1 AND g.outcome IS NULL AND g.finished_at IS NULL
              AND g.submit_intent_at IS NOT NULL AND g.expires_at < ?
              AND (g.refresh_intent_at IS NULL OR g.refresh_completed_at IS NOT NULL)
              AND NOT EXISTS (SELECT 1 FROM managed_generation_evidence e WHERE e.attempt_id=g.id)
        """, (now,)).fetchall()
    eligible = {}
    for attempt, submitted, expires, checked, reset in rows:
        start, end = epoch(checked), epoch(reset)
        if start is not None and end is not None and start <= submitted < expires < end <= now:
            eligible[hashlib.sha256(attempt.encode()).hexdigest()] = (expires, end)
    with closing(sqlite3.connect(destination)) as audit, audit:
        audit.execute("""CREATE TABLE IF NOT EXISTS archive(
            ledger TEXT NOT NULL, digest TEXT NOT NULL, expires REAL NOT NULL,
            reset REAL NOT NULL, closed INTEGER NOT NULL, superseded INTEGER,
            status TEXT NOT NULL DEFAULT '已关闭，扣额未知',
            PRIMARY KEY(ledger,digest,closed))""")
        audit.execute("BEGIN IMMEDIATE")
        archive_historical(audit, ledger, historical, now)
        current = dict(audit.execute(
            "SELECT digest,reset FROM archive WHERE ledger=? AND superseded IS NULL", (ledger,)))
        for key, reset in current.items():
            if key not in eligible or eligible[key][1] != reset:
                audit.execute("""UPDATE archive SET superseded=?,status='归档已撤销，需复核'
                    WHERE ledger=? AND digest=? AND superseded IS NULL""", (now, ledger, key))
        added = [(ledger, key, expires, reset, now) for key, (expires, reset) in eligible.items()
                 if current.get(key) != reset]
        audit.executemany("INSERT INTO archive(ledger,digest,expires,reset,closed) VALUES(?,?,?,?,?)", added)
        if log:
            historical_total, reconciled = audit.execute(
                "SELECT COUNT(*),COUNT(reconciled) FROM historical_archive WHERE ledger=?", (ledger,)).fetchone()
    if log:
        print(f"new={len(added)} archived={len(eligible)} historical_pending={historical_total - reconciled} "
              f"historical_reconciled={reconciled}")
    return len(added), len(eligible)


if __name__ == "__main__":
    archive(Path(sys.argv[1]), Path(sys.argv[2]), int(time.time()), log=True)
