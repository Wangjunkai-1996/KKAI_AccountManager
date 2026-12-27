#!/usr/bin/env python3
"""Offline regressions for candidate and rollback isolation."""
import importlib.util
import os
from pathlib import Path
import sqlite3
import tempfile
from unittest.mock import patch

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
migration = Path(__file__).with_name("auth-reclassify-workspace-events.py")
with tempfile.TemporaryDirectory() as directory:
    root = Path(directory)
    source, candidate = root / "original.db", root / "clone.db"
    key, clone_key = root / "test.key", root / "clone.key"
    key.write_bytes(bytes(32))
    with sqlite3.connect(source) as db:
        db.executescript("""
            CREATE TABLE accounts(id INTEGER PRIMARY KEY,status TEXT,sub2_policy TEXT,password_cipher BLOB,access_token_cipher BLOB,refresh_token_cipher BLOB,updated_at INTEGER);
            CREATE TABLE account_lifecycle_events(id INTEGER PRIMARY KEY);
            CREATE TABLE recovery_settings(id INTEGER PRIMARY KEY,enabled INTEGER);
            INSERT INTO recovery_settings VALUES(1,1);
            CREATE TABLE plus_activation_settings(enabled INTEGER);
            INSERT INTO plus_activation_settings VALUES(1),(0);
            CREATE TABLE plus_activation_cycles(intent_ms INTEGER);
            INSERT INTO plus_activation_cycles VALUES(123);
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
        assert db.execute("SELECT enabled FROM plus_activation_settings").fetchall() == [(1,), (0,)]
        assert db.execute("SELECT enabled FROM recovery_settings").fetchone() == (1,)
        assert not db.execute("SELECT 1 FROM sqlite_master WHERE name='workspace_reclassification_runs'").fetchone()
    with sqlite3.connect(candidate) as db:
        assert db.execute("SELECT enabled FROM plus_activation_settings").fetchall() == [(0,), (0,)]
        assert db.execute("SELECT intent_ms FROM plus_activation_cycles").fetchall() == [(123,)]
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

with sqlite3.connect(":memory:") as db:
    db.executescript("""
        CREATE TABLE recovery_settings(id INTEGER PRIMARY KEY, enabled INTEGER);
        INSERT INTO recovery_settings VALUES(1,1);
        CREATE TABLE plus_activation_settings(enabled INTEGER);
        INSERT INTO plus_activation_settings VALUES(1),(0);
        CREATE TABLE relogin_batches(id INTEGER PRIMARY KEY,state TEXT,message TEXT);
        INSERT INTO relogin_batches VALUES(1,'running',''),(2,'paused','');
        CREATE TABLE relogin_batch_items(id INTEGER PRIMARY KEY,state TEXT);
        INSERT INTO relogin_batch_items VALUES(1,'queued'),(2,'running'),(3,'delivering'),(4,'review'),(5,'success'),(6,'waiting');
        CREATE TABLE image_bindings(id INTEGER PRIMARY KEY);
        CREATE TABLE image_tasks(id INTEGER PRIMARY KEY,state TEXT,sent INTEGER,payload_cipher BLOB,next_retry_at INTEGER,updated_at INTEGER);
        INSERT INTO image_tasks VALUES (1,'queued',0,x'01',NULL,0),
            (2,'running',0,x'01',NULL,0),(3,'retry_wait',1,x'01',100,0),
            (4,'superseded_pending',1,x'01',100,0),(5,'review_required',0,x'01',NULL,0),
            (6,'done',1,NULL,NULL,0),(7,'receipt',0,NULL,NULL,0);
        CREATE TABLE account_credential_repairs(id INTEGER PRIMARY KEY,state TEXT,manual_action TEXT,updated_at INTEGER);
        INSERT INTO account_credential_repairs VALUES(1,'retry_wait','',0),(2,'completed','',0);
    """)
    stage.isolate_candidate_work(db, 1000)
    assert db.execute("SELECT state FROM relogin_batches").fetchall() == [('canceled',),('canceled',)]
    assert db.execute("SELECT state FROM relogin_batch_items").fetchall() == [('canceled',)]*4+[('success',),('canceled',)]
    assert db.execute("SELECT enabled FROM plus_activation_settings").fetchall() == [(0,), (0,)]
    assert db.execute("SELECT state,sent,payload_cipher,next_retry_at FROM image_tasks ORDER BY id").fetchall() == [
        ('canceled', 0, None, None), ('canceled', 0, None, None), ('canceled', 1, None, None),
        ('canceled', 1, None, None), ('canceled', 0, None, None), ('done', 1, None, None),
        ('receipt', 0, None, None)]
    assert db.execute("SELECT state,manual_action FROM account_credential_repairs ORDER BY id").fetchall() == [
        ('canceled', 'candidate_stage'), ('completed', '')]
    db.execute("ALTER TABLE image_tasks RENAME COLUMN payload_cipher TO invalid_column")
    try:
        stage.isolate_candidate_work(db, 1000)
    except sqlite3.OperationalError:
        pass
    else:
        raise AssertionError("invalid image task schema accepted")
print("PASS: candidate work is inert and SQL failure prevents staging")

with tempfile.TemporaryDirectory() as directory:
    root = Path(directory)
    fake_parent = {
        "OPENAI_LOGIN_ADMIN_CONFIG": str(root / "admin.json"),
        "OPENAI_LOGIN_CHROME_PATH": "/test/chrome",
        "OPENAI_LOGIN_IMAGE_URL": "http://127.0.0.1:1",
        "OPENAI_LOGIN_IMAGE_KEY_FILE": "/test/production-key",
        "OPENAI_LOGIN_IMAGE_SOURCE_INSTANCE": "production",
        "OPENAI_LOGIN_IMAGE_TARGET_INSTANCE": "production",
        "SUB2API_BASE_URL": "https://production.example.test",
        "SUB2API_ADMIN_API_KEY": "fixture-secret",
        "AUTH_INSTANCE_ID": "production",
        "HTTP_PROXY": "http://proxy.example.test",
    }
    with patch.dict(os.environ, fake_parent), patch.object(stage.subprocess, "Popen") as popen:
        for port in (28082, 28083):
            release = root / str(port)
            db_path, key_path = release / "accounts.db", release / "accounts.key"
            _, log = stage.launch(release, db_path, key_path, port, root / f"{port}.log")
            log.close()
            args, options = popen.call_args
            command = args[0]
            assert options["env"] == {"PATH": stage.SYSTEM_PATH}
            assert command[:6] == ["runuser", "-u", stage.SERVICE, "--", "/usr/bin/env", "-i"]
            passed = dict(arg.split("=", 1) for arg in command[6:command.index("/usr/bin/xvfb-run")])
            assert passed["OPENAI_LOGIN_DB"] == str(db_path) and passed["OPENAI_LOGIN_KEY"] == str(key_path)
            assert passed["OPENAI_LOGIN_ADMIN_CONFIG"] == fake_parent["OPENAI_LOGIN_ADMIN_CONFIG"]
            assert passed["OPENAI_LOGIN_CHROME_PATH"] == "/test/chrome"
            assert passed["SUB2API_BASE_URL"] == passed["SUB2API_ADMIN_API_KEY"] == ""
            assert passed["AUTH_INSTANCE_ID"] == "default"
            assert passed["OPENAI_LOGIN_BATCH_DISABLED"] == "1"
            assert not set(passed) & {"OPENAI_LOGIN_IMAGE_URL", "OPENAI_LOGIN_IMAGE_KEY_FILE",
                                      "OPENAI_LOGIN_IMAGE_SOURCE_INSTANCE", "OPENAI_LOGIN_IMAGE_TARGET_INSTANCE",
                                      "HTTP_PROXY"}
print("PASS: candidate and rollback compatibility launches isolate parent configuration")

idle_monitor = dict(inspection=dict(complete=False, counts=None, attempt_seq=0, complete_seq=0, scope={"mode":"observe"}),
                    auto_recovery_enabled=False, running=False, scanning=False, monitor_instance="fixture",
                    scan_seq=0, last_effective_seq=0, last_effective_at=None, last_scan_at=None, last_scan=None)
stage.require_idle_candidate_monitor(idle_monitor)
for broken in (
    {k: v for k, v in idle_monitor.items() if k != "last_scan"},
    dict(idle_monitor, monitor_instance=""), dict(idle_monitor, scan_seq=False),
    dict(idle_monitor, inspection=dict(idle_monitor["inspection"], counts={"total":0})),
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


# On later releases the private DB may retain previously approved production
# scopes and complete generations. They cannot attest an isolated candidate.
for mode in ("pilot", "category", "auto"):
    previous = dict(attempt_seq=42, complete_seq=41, complete=False, counts=None,
                    scope=dict(mode=mode, category="plus", remote_id=9 if mode == "pilot" else 0))
    stage.require_idle_candidate_monitor(dict(idle_monitor, inspection=previous))
    for invalid in (dict(previous, complete=True), dict(previous, counts={}), dict(previous, complete_seq=43)):
        try:
            stage.require_idle_candidate_monitor(dict(idle_monitor, inspection=invalid))
        except RuntimeError:
            continue
        raise AssertionError("isolated candidate treated previous inventory as current")
print("PASS: a second upgrade can retain production scope and generations in the isolated database")
