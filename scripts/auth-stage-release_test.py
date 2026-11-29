#!/usr/bin/env python3
"""The rollback compatibility copy must include committed WAL transactions."""
import importlib.util
from pathlib import Path
import sqlite3
import tempfile

spec = importlib.util.spec_from_file_location('auth_stage', Path(__file__).with_name('auth-stage-release.py'))
stage = importlib.util.module_from_spec(spec)
spec.loader.exec_module(stage)
with tempfile.TemporaryDirectory() as directory:
    source, target = Path(directory) / 'candidate.db', Path(directory) / 'compat.db'
    writer = sqlite3.connect(source)
    try:
        writer.execute('PRAGMA journal_mode=WAL')
        writer.execute('PRAGMA wal_autocheckpoint=0')
        writer.execute('CREATE TABLE evidence(value TEXT)')
        writer.execute("INSERT INTO evidence VALUES ('committed candidate state')")
        writer.commit()
        assert Path(str(source) + '-wal').stat().st_size > 0
        stage.backup_database(source, target)
        with sqlite3.connect(target) as copied:
            assert copied.execute('SELECT value FROM evidence').fetchone()[0] == 'committed candidate state'
            assert copied.execute('PRAGMA integrity_check').fetchone()[0] == 'ok'
    finally:
        writer.close()
print('PASS: rollback compatibility snapshot includes committed WAL state')

# Exercise the real migration CLI against a complete clone before queue sanitization.
from unittest.mock import patch

migration = Path(__file__).with_name("auth-reclassify-workspace-events.py")
with tempfile.TemporaryDirectory() as directory:
    root = Path(directory)
    source, candidate = root / "original.db", root / "clone.db"
    key, clone_key = root / "test.key", root / "clone.key"
    key.write_bytes(bytes(32))
    with sqlite3.connect(source) as db:
        db.executescript("""
            CREATE TABLE accounts(id INTEGER PRIMARY KEY,status TEXT,sub2_policy TEXT,password_cipher BLOB,access_token_cipher BLOB,refresh_token_cipher BLOB);
            CREATE TABLE account_lifecycle_events(id INTEGER PRIMARY KEY);
            CREATE TABLE recovery_settings(id INTEGER PRIMARY KEY,enabled INTEGER);
            INSERT INTO recovery_settings VALUES(1,1);
            CREATE TABLE plan_confirmation_batches(id INTEGER PRIMARY KEY,state TEXT,finished_at INTEGER);
            INSERT INTO plan_confirmation_batches VALUES (1,'active',NULL),(2,'stopping',NULL),(3,'completed',123);
            CREATE TABLE plan_confirmation_items(id INTEGER PRIMARY KEY,disposition TEXT,state TEXT,reason_code TEXT,
                next_retry_at INTEGER,updated_at INTEGER,finished_at INTEGER);
            INSERT INTO plan_confirmation_items VALUES (1,'accepted','queued',NULL,NULL,0,NULL),
                (2,'accepted','running',NULL,NULL,0,NULL),(3,'accepted','retry_wait',NULL,123,0,NULL),
                (4,'accepted','completed',NULL,NULL,123,123),(5,'already_running','skipped',NULL,NULL,123,123);
        """)
    run = stage.call
    inspected = []
    def inspect_backup(argv):
        result = run(argv)
        if "--backup" in argv:
            path = Path(argv[argv.index("--backup") + 1])
            with sqlite3.connect(f"file:{path}?mode=ro", uri=True) as backup:
                assert backup.execute("SELECT enabled FROM recovery_settings").fetchone() == (1,)
                assert backup.execute("SELECT state FROM plan_confirmation_items WHERE id=1").fetchone() == ("queued",)
            inspected.append(True)
        return result

    with patch.object(stage, "call", side_effect=inspect_backup):
        report = stage.prepare_candidate(source, candidate, key, clone_key, migration)
    assert inspected == [True]
    assert report["mode"] == "rehearsed" and report["script_sha256"] == stage.digest(migration)
    assert report["counts"] == {"correct": 0, "locked": 0, "isolate_bindings": 0}
    assert "items" not in report and "changed" not in report
    with sqlite3.connect(source) as db:
        assert db.execute("SELECT enabled FROM recovery_settings").fetchone() == (1,)
        assert not db.execute("SELECT 1 FROM sqlite_master WHERE name='workspace_reclassification_runs'").fetchone()
    with sqlite3.connect(candidate) as db:
        assert db.execute("SELECT enabled FROM recovery_settings").fetchone() == (0,)
        assert db.execute("SELECT state FROM plan_confirmation_batches ORDER BY id").fetchall() == [
            ("stopped",), ("stopped",), ("completed",)]
        assert db.execute("SELECT state FROM plan_confirmation_items ORDER BY id").fetchall() == [
            ("canceled",), ("canceled",), ("canceled",), ("completed",), ("skipped",)]
    with patch.object(stage, "call", side_effect=AssertionError("replayed a completed migration")):
        replay = stage.rehearse_workspace_migration(candidate, migration)
        assert replay == {**report, "mode": "already_applied"}

with sqlite3.connect(":memory:") as db:
    stage.stop_candidate_plan_confirmations(db, 1)
    db.execute("CREATE TABLE plan_confirmation_items(id INTEGER)")
    try:
        stage.stop_candidate_plan_confirmations(db, 1)
    except RuntimeError as exc:
        assert "incomplete" in str(exc)
    else:
        raise AssertionError("single-table confirmation schema accepted")
    db.execute("CREATE TABLE plan_confirmation_batches(id INTEGER)")
    try:
        stage.stop_candidate_plan_confirmations(db, 1)
    except sqlite3.OperationalError:
        pass
    else:
        raise AssertionError("invalid confirmation schema accepted")
print("PASS: original migration rehearsal and receipt, isolated manual/automatic queues, partial schema rejection")

idle_monitor = dict(auto_recovery_enabled=False, running=False, scanning=False, monitor_instance="fixture",
                    scan_seq=0, last_effective_seq=0, last_effective_at=None, last_scan_at=None, last_scan=None)
stage.require_idle_candidate_monitor(idle_monitor)
for broken in (
    {k: v for k, v in idle_monitor.items() if k != "last_scan"},
    dict(idle_monitor, monitor_instance=""), dict(idle_monitor, scan_seq=False),
    dict(idle_monitor, scan_seq=1), dict(idle_monitor, scanning=True),
    dict(idle_monitor, auto_recovery_enabled=True),
):
    try:
        stage.require_idle_candidate_monitor(broken)
    except RuntimeError:
        pass
    else:
        raise AssertionError("candidate accepted a missing contract or active monitor")
print("PASS: candidate exposes idle monitor contract and has not performed any scans")
