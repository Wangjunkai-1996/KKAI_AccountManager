"""Offline protection and isolated rehearsal for a legacy AUTH rollback.

The legacy process must start with image integration disabled. SQL barriers keep
it from changing direct-image intents through ordinary login/repair code. No
barrier is installed in production by staging; removal is always explicit.
"""
from __future__ import annotations

import hashlib
import json
import os
import sqlite3
import time
from contextlib import closing
from pathlib import Path
import urllib.error
import urllib.request

from auth_ops import admin_request, NoRedirect

PREFIX = "auth_image_rollback_v1_"
MARKER = PREFIX + "receipt"
IMAGE_ENV = (
    "OPENAI_LOGIN_IMAGE_URL", "OPENAI_LOGIN_IMAGE_KEY_FILE",
    "OPENAI_LOGIN_IMAGE_SOURCE_INSTANCE", "OPENAI_LOGIN_IMAGE_TARGET_INSTANCE",
    "OPENAI_LOGIN_IMAGE_ALLOWED_HOST",
)
REQUIRED = {
    "accounts": {"id", "email", "password_cipher", "login_credentials_revision"},
    "image_bindings": {"id", "auth_account_id", "enrollment_source", "accepted_revision"},
    "image_tasks": {"binding_id", "operation_id", "sent", "state", "managed_revision", "result_json"},
    "account_credential_repairs": {"account_id", "continuation_target", "image_task_id"},
    "login_attempts": {"account_id"},
}


def file_sha256(path):
    digest = hashlib.sha256()
    with Path(path).open("rb") as source:
        for data in iter(lambda: source.read(1024 * 1024), b""):
            digest.update(data)
    return digest.hexdigest()


def _schema(db):
    for table, names in REQUIRED.items():
        columns = {row[1] for row in db.execute(f"PRAGMA table_info({table})")}
        if not names <= columns:
            raise RuntimeError(f"rollback barrier requires complete batch-login schema: {table}")


def _direct(account):
    return f"EXISTS(SELECT 1 FROM image_bindings b WHERE b.enrollment_source='direct_image' AND b.auth_account_id={account})"


def _binding(binding):
    return f"EXISTS(SELECT 1 FROM image_bindings b WHERE b.enrollment_source='direct_image' AND b.id={binding})"


def guard_definitions():
    conditions = {
        "accounts": lambda ref: _direct(f"{ref}.id"),
        "login_attempts": lambda ref: _direct(f"{ref}.account_id"),
        "image_bindings": lambda ref: f"{ref}.enrollment_source='direct_image' OR " + _direct(f"{ref}.auth_account_id"),
        "image_tasks": lambda ref: _binding(f"{ref}.binding_id"),
        "account_credential_repairs": lambda ref: f"{ref}.continuation_target='image' OR " + _direct(f"{ref}.account_id"),
    }
    result = {}
    for table, condition in conditions.items():
        for event in ("INSERT", "UPDATE", "DELETE"):
            refs = ("OLD", "NEW") if event == "UPDATE" else ("NEW",) if event == "INSERT" else ("OLD",)
            predicate = " OR ".join(f"({condition(ref)})" for ref in refs)
            name = PREFIX + table + "_" + event.lower()
            result[name] = (f"CREATE TRIGGER {name} BEFORE {event} ON {table} WHEN {predicate} "
                            "BEGIN SELECT RAISE(ABORT,'image_rollback_read_only'); END")
    return result


def _assert_image_idle(db):
    if db.execute("SELECT 1 FROM image_tasks WHERE state='running' LIMIT 1").fetchone():
        raise RuntimeError("rollback cannot freeze a running image task")
    if db.execute("""SELECT 1 FROM image_tasks t WHERE t.sent=1 AND
        t.state IN ('queued','retry_wait','superseded_pending') AND NOT EXISTS (
        SELECT 1 FROM image_bindings b WHERE b.id=t.binding_id AND b.accepted_revision>t.managed_revision)
        LIMIT 1""").fetchone():
        raise RuntimeError("rollback has an unresolved dispatched image write")
    if db.execute("""SELECT 1 FROM accounts a WHERE a.status='running' AND """ + _direct("a.id") + " LIMIT 1").fetchone():
        raise RuntimeError("rollback cannot freeze a running ordinary login")
    if db.execute("""SELECT 1 FROM account_credential_repairs WHERE state='checking'
        AND (continuation_target='image' OR """ + _direct("account_credential_repairs.account_id") + ") LIMIT 1").fetchone():
        raise RuntimeError("rollback cannot freeze a running credential repair")


def _freeze_digest(db):
    """Hash only; never serialize encrypted material into the evidence."""
    digest = hashlib.sha256()
    scopes = {
        "accounts": _direct("accounts.id"),
        "login_attempts": _direct("login_attempts.account_id"),
        "image_bindings": "enrollment_source='direct_image'",
        "image_tasks": _binding("image_tasks.binding_id"),
        "account_credential_repairs": "continuation_target='image' OR " + _direct("account_credential_repairs.account_id"),
    }
    counts = {}
    for table, predicate in scopes.items():
        rows = db.execute(f"SELECT * FROM {table} WHERE {predicate} ORDER BY rowid").fetchall()
        counts[table] = len(rows)
        digest.update(table.encode())
        for row in rows:
            for value in row:
                data = value if isinstance(value, bytes) else json.dumps(value, separators=(",", ":")).encode()
                digest.update(type(value).__name__.encode() + b":" + str(len(data)).encode() + b":" + data)
    return digest.hexdigest(), counts


def install_guard(db, rollback_sha256):
    """Caller owns the transaction, has stopped AUTH and passed full in-flight gates."""
    _schema(db)
    if len(rollback_sha256) != 64 or any(c not in "0123456789abcdef" for c in rollback_sha256):
        raise ValueError("rollback binary SHA256 is required")
    existing = db.execute("SELECT 1 FROM sqlite_master WHERE name=?", (MARKER,)).fetchone()
    if existing:
        raise RuntimeError("rollback barrier already exists; verify its receipt before continuing")
    _assert_image_idle(db)
    before, counts = _freeze_digest(db)
    for statement in guard_definitions().values():
        db.execute(statement)
    receipt = {"format": 1, "mode": "image_disabled_direct_accounts_read_only",
               "rollback_binary_sha256": rollback_sha256, "frozen_sha256": before,
               "frozen_counts": counts, "installed_at": int(time.time())}
    db.execute(f"CREATE TABLE {MARKER}(id INTEGER PRIMARY KEY CHECK(id=1),receipt_json TEXT NOT NULL)")
    db.execute(f"INSERT INTO {MARKER} VALUES(1,?)", (json.dumps(receipt, sort_keys=True),))
    return receipt


def verify_guard(db, expected_sha256):
    _schema(db)
    row = db.execute(f"SELECT receipt_json FROM {MARKER} WHERE id=1").fetchone()
    if row is None:
        raise RuntimeError("rollback barrier receipt is absent")
    receipt = json.loads(row[0])
    if receipt.get("format") != 1 or receipt.get("rollback_binary_sha256") != expected_sha256:
        raise RuntimeError("rollback binary does not match the barrier")
    actual = dict(db.execute("SELECT name,sql FROM sqlite_master WHERE type='trigger' AND name LIKE ?", (PREFIX + "%",)))
    expected = guard_definitions()
    if actual != expected:
        raise RuntimeError("rollback barrier SQL changed")
    digest, counts = _freeze_digest(db)
    if (digest, counts) != (receipt["frozen_sha256"], receipt["frozen_counts"]):
        raise RuntimeError("protected image state changed")
    return receipt


def release_guard(db, expected_sha256):
    """Explicitly remove only this version's intact barrier before a known capable upgrade."""
    receipt = verify_guard(db, expected_sha256)
    _assert_image_idle(db)
    for name in guard_definitions():
        db.execute(f"DROP TRIGGER {name}")
    db.execute(f"DROP TABLE {MARKER}")
    return receipt


def assert_process_stopped(database):
    """Linux/root operator check. A stopped service is required, not a command-line assertion."""
    if not Path("/proc").is_dir() or os.geteuid() != 0:
        raise RuntimeError("production rollback preparation requires Linux root process verification")
    wanted = str(Path(database).resolve())
    for proc in Path("/proc").iterdir():
        if not proc.name.isdigit():
            continue
        try:
            items = (proc / "environ").read_bytes().split(b"\0")
        except FileNotFoundError:
            continue
        except PermissionError:
            raise RuntimeError("cannot verify that all AUTH processes stopped") from None
        env = dict(item.split(b"=", 1) for item in items if b"=" in item)
        configured = env.get(b"OPENAI_LOGIN_DB", b"").decode(errors="strict")
        if configured and str(Path(configured).resolve()) == wanted:
            raise RuntimeError("an AUTH process still uses the rollback database")


def prepare(database, rollback_binary, full_idle_check):
    assert_process_stopped(database)
    full_idle_check(database)
    with closing(sqlite3.connect(database)) as db, db:
        db.execute("BEGIN IMMEDIATE")
        return install_guard(db, file_sha256(rollback_binary))


def release(database, expected_sha256, full_idle_check):
    assert_process_stopped(database)
    full_idle_check(database)
    with closing(sqlite3.connect(database)) as db, db:
        db.execute("BEGIN IMMEDIATE")
        return release_guard(db, expected_sha256)


def seed_rehearsal(db):
    """Only an already isolated copy: queued, installed, and superseded rows with no secrets."""
    _schema(db)
    if db.execute("SELECT 1 FROM accounts WHERE email LIKE 'rollback-fixture-%@example.test'").fetchone():
        raise RuntimeError("rollback fixture already exists")
    now = int(time.time() * 1000)
    ids = []
    for n in range(3):
        aid = db.execute("""INSERT INTO accounts(email,password_cipher,status,created_at,updated_at,login_credentials_revision)
            VALUES(?,X'','active',?,?,1) RETURNING id""", (f"rollback-fixture-{n}@example.test", now // 1000, now // 1000)).fetchone()[0]
        ids.append(aid)
        bid = db.execute("""INSERT INTO image_bindings(source_instance,target_instance,auth_account_id,enrollment_source,
            managed_revision,accepted_revision,active_revision,desired_state,state,updated_at)
            VALUES('rollback-fixture','rollback-fixture',?,'direct_image',2,?,?, 'active',?,?) RETURNING id""",
            (aid, 0 if n == 0 else 2, 0 if n == 0 else 2, "queued" if n == 0 else "ready", now)).fetchone()[0]
        db.execute("""INSERT INTO image_tasks(binding_id,operation_id,desired_state,reason,managed_revision,source_auth_version,
            enrollment_source,input_credential_revision,state,phase,sent,result_json,created_at,updated_at)
            VALUES(?,?,'active','enroll',2,0,'direct_image',1,?,?,?, ?,?,?)""",
            (bid, f"236b8842-b909-437a-9674-{n:012x}", "queued" if n == 0 else "done", "login" if n == 0 else "verify",
             n != 0, "{}" if n == 0 else '{"outcome":"installed"}', now, now))
        if n == 2:
            db.execute("""INSERT INTO image_tasks(binding_id,operation_id,desired_state,reason,managed_revision,
                enrollment_source,input_credential_revision,state,phase,sent,created_at,updated_at)
                VALUES(?,'446b8842-b909-437a-9674-000000000001','active','enroll',1,
                'direct_image',1,'superseded_pending','verify',1,?,?)""", (bid, now, now))
    ordinary = db.execute("""INSERT INTO accounts(email,password_cipher,status,created_at,updated_at)
        VALUES('rollback-fixture-ordinary@example.test',X'','active',?,?) RETURNING id""", (now // 1000, now // 1000)).fetchone()[0]
    return {"direct_ids": ids, "ordinary_id": ordinary}


def verify_legacy_process(release, database):
    """Select the isolated legacy PID by BOTH binary and DB, never the production PID."""
    expected_binary, expected_db = str(Path(release, "openai-login-web").resolve()), str(Path(database).resolve())
    for proc in Path("/proc").iterdir():
        if not proc.name.isdigit():
            continue
        try:
            if str((proc / "exe").resolve()) != expected_binary:
                continue
            raw = (proc / "environ").read_bytes().split(b"\0")
            env = dict(item.split(b"=", 1) for item in raw if b"=" in item)
            if env.get(b"OPENAI_LOGIN_DB", b"").decode() != expected_db:
                continue
            if any(env.get(name.encode(), b"") for name in (*IMAGE_ENV, "SUB2API_BASE_URL", "SUB2API_ADMIN_API_KEY")):
                raise RuntimeError("rollback rehearsal inherited a live integration")
            return {"pid": int(proc.name), "image_integration_disabled": True, "sub2_integration_disabled": True}
        except (FileNotFoundError, ProcessLookupError):
            continue
    raise RuntimeError("isolated legacy process was not found")


def _patch(port, account_id):
    payload = {"password": "isolated-rollback-fixture", "auto_continue": False}
    request = admin_request(f"http://127.0.0.1:{port}/api/history/{account_id}/credentials", payload=payload)
    request.method = "PATCH"
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())
    try:
        response = opener.open(request, timeout=10)
    except urllib.error.HTTPError as error:
        response = error
    with response:
        response.read()
        return response.status


def verify_legacy_http(database, rollback_sha256, fixture, port):
    with closing(sqlite3.connect(f"file:{database}?mode=ro", uri=True)) as db:
        verify_guard(db, rollback_sha256)
    statuses = [_patch(port, aid) for aid in fixture["direct_ids"]]
    # A broken/missing endpoint isn't evidence of a working barrier.
    ordinary = _patch(port, fixture["ordinary_id"])
    if ordinary != 200 or any(status not in (409, 500, 503) for status in statuses):
        raise RuntimeError(f"legacy repair barrier probe failed: ordinary={ordinary}, direct={statuses}")
    with closing(sqlite3.connect(f"file:{database}?mode=ro", uri=True)) as db:
        receipt = verify_guard(db, rollback_sha256)
        revision = db.execute("SELECT login_credentials_revision FROM accounts WHERE id=?", (fixture["ordinary_id"],)).fetchone()[0]
        if revision != 1:
            raise RuntimeError("legacy input writer did not preserve the revision contract")
    return {"mode": receipt["mode"], "binary_sha256": rollback_sha256,
            "protected_sha256": receipt["frozen_sha256"], "protected_counts": receipt["frozen_counts"],
            "direct_credential_http": statuses, "ordinary_credential_http": ordinary,
            "ordinary_credential_revision": revision, "protected_state_unchanged": True}
