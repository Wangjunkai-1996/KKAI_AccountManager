#!/usr/bin/env python3
"""Stage an isolated AUTH release on sys1.

This script only creates and validates a release/candidate directory.  It does
not stop or restart the production service and never contacts Sub2.
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import pwd
import re
import shutil
import signal
import sqlite3
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request
from contextlib import closing
from pathlib import Path
from auth_ops import admin_config, open_local, release_lock, verify_admin_boundary
from auth_image_rollback import (
    install_guard, release_guard, seed_rehearsal, verify_legacy_http, verify_legacy_process,
)


ROOT = Path("/opt/openai-login")
DB = Path("/var/lib/openai-login/data/accounts.db")
KEY = Path("/var/lib/openai-login/data/accounts.key")
SERVICE = "openai-login"
SYSTEM_PATH = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"


def call(argv, *, timeout=120, check=True, capture=False, env=None):
    print("+", " ".join(map(str, argv)), flush=True)
    return subprocess.run(argv, timeout=timeout, check=check, text=True,
                          capture_output=capture, env=env)


def digest(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        for block in iter(lambda: f.read(1024 * 1024), b""):
            h.update(block)
    return h.hexdigest()


def get_json(url: str, port: int, *, timeout=5):
    with open_local(f"http://127.0.0.1:{port}{url}", timeout=timeout) as r:
        return r.status, json.loads(r.read())


def require_idle_candidate_monitor(settings):
    # Staging always starts a new process with recovery disabled in its private copy.
    if (not isinstance(settings, dict) or settings.get("auto_recovery_enabled") is not False
            or settings.get("running") is not False or settings.get("scanning") is not False
            or not isinstance(settings.get("monitor_instance"), str) or not settings["monitor_instance"].strip()
            or any(type(settings.get(key)) is not int or settings[key] != 0
                   for key in ("scan_seq", "last_effective_seq"))
            or any(key not in settings or settings[key] is not None
                   for key in ("last_scan", "last_scan_at", "last_effective_at"))):
        raise RuntimeError("candidate recovery monitor must expose the new contract and be idle")

    # Inventory generations and rollout scope are durable and can belong to the
    # previous production process. Staging isolates Sub2 and disables dispatch.
    inspection = settings.get("inspection")
    if not isinstance(inspection, dict):
        raise RuntimeError("missing candidate inspection contract")
    attempted, completed = inspection.get("attempt_seq"), inspection.get("complete_seq")
    if (type(attempted) is not int or type(completed) is not int or not 0 <= completed <= attempted or inspection.get("complete") is not False or
            inspection.get("counts", ...) is not None or
            not isinstance(inspection.get("scope"), dict) or
            inspection["scope"].get("mode") not in ("observe", "pilot", "category", "auto")):
        raise RuntimeError("isolated candidate inspection must be idle and report unknown inventory")


def stop_group(proc):
    if proc is None or proc.poll() is not None:
        return
    try:
        os.killpg(proc.pid, signal.SIGTERM)
        proc.wait(15)
    except (ProcessLookupError, subprocess.TimeoutExpired):
        try:
            os.killpg(proc.pid, signal.SIGKILL)
            proc.wait(5)
        except ProcessLookupError:
            pass


def wait_ready(proc, port: int, timeout=75):
    deadline = time.monotonic() + timeout
    last = "connection refused"
    while time.monotonic() < deadline:
        if proc.poll() is not None:
            raise RuntimeError(f"candidate exited with code {proc.returncode}: {last}")
        try:
            status, ready = get_json("/ready", port)
            if status == 200 and ready.get("status") == "ready" and ready.get("database_ready") is True:
                return ready
            last = f"ready={status} {ready}"
        except (OSError, ValueError, urllib.error.HTTPError) as exc:
            last = str(exc)
        time.sleep(1)
    raise RuntimeError(f"candidate did not become ready within {timeout}s: {last}")


def process_for_release(release: Path):
    expected = str(release / "openai-login-web")
    for entry in Path("/proc").iterdir():
        if not entry.name.isdigit():
            continue
        try:
            exe = os.path.realpath(entry / "exe")
            if exe != expected:
                continue
            env = {}
            for item in (entry / "environ").read_bytes().split(b"\0"):
                if b"=" in item:
                    k, v = item.split(b"=", 1)
                    env[k.decode(errors="replace")] = v.decode(errors="replace")
            return int(entry.name), env
        except (OSError, ValueError):
            continue
    raise RuntimeError(f"no process with /proc/<pid>/exe={expected}")


def copy_tree_permissions(path: Path):
    for item in path.rglob("*"):
        mode = item.stat().st_mode
        if item.is_dir():
            os.chmod(item, 0o755)
        elif item.name in {"openai-login-web", "kkai-auth-login-smoke", "node", "verify-runtime.sh"}:
            os.chmod(item, 0o755)
        else:
            os.chmod(item, 0o644 if not mode & 0o111 else 0o755)


def runtime_check(release: Path, smoke: Path, env: dict[str, str], out: Path):
    required = {"DISPLAY": env.get("DISPLAY", ""), "XAUTHORITY": env.get("XAUTHORITY", "")}
    if not all(required.values()):
        raise RuntimeError("candidate did not expose DISPLAY and XAUTHORITY")
    runtime_env = {
        "PATH": SYSTEM_PATH,
        "HOME": "/var/lib/openai-login",
        "DISPLAY": required["DISPLAY"],
        "XAUTHORITY": required["XAUTHORITY"],
        "PLAYWRIGHT_NODEJS_PATH": str(release / "node"),
        "PLAYWRIGHT_DRIVER_PATH": str(release / "driver"),
        "OPENAI_LOGIN_STARTUP_SMOKE": "1",
    }
    if env.get("OPENAI_LOGIN_CHROME_PATH"):
        runtime_env["OPENAI_LOGIN_CHROME_PATH"] = env["OPENAI_LOGIN_CHROME_PATH"]
    cmd = ["runuser", "-u", SERVICE, "--", "/usr/bin/env", "-i"]
    cmd += [f"{k}={v}" for k, v in runtime_env.items()]
    cmd += [str(release / "verify-runtime.sh"), str(release), str(smoke)]
    result = call(cmd, timeout=180, capture=True, check=False, env={"PATH": SYSTEM_PATH})
    evidence = result.stdout + result.stderr
    out.write_text(evidence, encoding="utf-8")
    if result.returncode:
        raise RuntimeError(f"runtime verification failed for {release}: {evidence[-1200:]}")
    return {"release": str(release), "smoke": str(smoke), "output_file": str(out), "returncode": 0}


def launch(release: Path, db: Path, key: Path, port: int, log: Path):
    env = {
        "PATH": SYSTEM_PATH,
        "HOME": "/var/lib/openai-login", "OPENAI_LOGIN_DB": str(db),
        "OPENAI_LOGIN_ADMIN_CONFIG": os.environ["OPENAI_LOGIN_ADMIN_CONFIG"],
        "OPENAI_LOGIN_KEY": str(key), "PLAYWRIGHT_NODEJS_PATH": str(release / "node"),
        "PLAYWRIGHT_DRIVER_PATH": str(release / "driver"), "OPENAI_LOGIN_PROXY": "",
        "OPENAI_LOGIN_BATCH_DISABLED": "1",
        "SUB2API_BASE_URL": "", "SUB2API_ADMIN_API_KEY": "", "AUTH_INSTANCE_ID": "default",
    }
    if os.environ.get("OPENAI_LOGIN_CHROME_PATH"):
        env["OPENAI_LOGIN_CHROME_PATH"] = os.environ["OPENAI_LOGIN_CHROME_PATH"]
    command = ["runuser", "-u", SERVICE, "--", "/usr/bin/env", "-i"] + [f"{k}={v}" for k, v in env.items()]
    command += ["/usr/bin/xvfb-run", "-a", "--server-args=-screen 0 1920x1080x24 -nolisten tcp",
                str(release / "openai-login-web"), "-bind=127.0.0.1", f"-port={port}",
                "-headless=false", "-open-browser=false", "-max-concurrent=1", "-rate-limit=30",
                "-login-timeout=3m", "-browser-compat=false"]
    handle = log.open("w", encoding="utf-8")
    try:
        proc = subprocess.Popen(command, stdout=handle, stderr=subprocess.STDOUT, start_new_session=True,
                                env={"PATH": SYSTEM_PATH})
    except BaseException:
        handle.close()
        raise
    return proc, handle


def integrity(path: Path):
    with sqlite3.connect(f"file:{path}?mode=ro", uri=True) as db:
        return db.execute("PRAGMA integrity_check").fetchone()[0]


def backup_database(source: Path, target: Path):
    source_db = sqlite3.connect(f"file:{source}?mode=ro", uri=True)
    target_db = sqlite3.connect(target)
    try:
        source_db.backup(target_db)
    finally:
        source_db.close(); target_db.close()


def candidate_migration_receipt(target: Path):
    migration_id = "workspace-reclassification-v1"
    with sqlite3.connect(f"file:{target}?mode=ro", uri=True) as db:
        exists = db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='workspace_reclassification_runs'").fetchone()
        if not exists:
            return None
        row = db.execute("""SELECT preview_sha256,backup_sha256,receipt_json FROM workspace_reclassification_runs
                            WHERE migration_id=?""", (migration_id,)).fetchone()
    if not row:
        return None
    report = json.loads(row[2])
    if (report.get("migration_id") != migration_id or report.get("format_version") != 1
            or (report.get("preview_sha256"), report.get("backup_sha256")) != row[:2]
            or not all(isinstance(value, str) and re.fullmatch(r"[0-9a-f]{64}", value) for value in row[:2])):
        raise RuntimeError("candidate database contains an invalid migration receipt")
    counts = report.get("counts", {})
    names = ("correct", "locked", "isolate_bindings")
    if not all(type(counts.get(name)) is int and counts[name] >= 0 for name in names):
        raise RuntimeError("candidate database contains invalid migration counts")
    return {"migration_id": migration_id, "preview_sha256": row[0], "backup_sha256": row[1],
            "counts": {name: counts[name] for name in names}}


def rehearse_workspace_migration(target: Path, script: Path):
    report = candidate_migration_receipt(target)
    mode = "already_applied"
    if report is None:
        mode = "rehearsed"
        with tempfile.TemporaryDirectory(dir=target.parent, prefix="migration-") as folder:
            root = Path(folder)
            preview, backup, receipt = root / "preview.json", root / "before.db", root / "receipt.json"
            cmd = [sys.executable, "-B", str(script), "--db", str(target)]
            call(cmd + ["--preview", str(preview)])
            call(cmd + ["--apply", str(preview), "--backup", str(backup), "--receipt", str(receipt)])
            report = candidate_migration_receipt(target)
            written_receipt = json.loads(receipt.read_text())
            if (report is None or report["backup_sha256"] != digest(backup)
                    or report["preview_sha256"] != json.loads(preview.read_text())["preview_sha256"]
                    or any(written_receipt.get(key) != value for key, value in report.items())):
                raise RuntimeError("candidate migration receipt does not match its preview and backup")
    return {**report, "mode": mode, "script_sha256": digest(script)}


def stop_candidate_plan_confirmations(db, now):
    tables = {row[0] for row in db.execute("""SELECT name FROM sqlite_master WHERE type='table'
              AND name IN ('plan_confirmation_batches','plan_confirmation_items')""")}
    if not tables:
        return
    if len(tables) != 2:
        raise RuntimeError("candidate plan confirmation schema is incomplete")
    db.execute("""UPDATE plan_confirmation_items SET state='canceled',reason_code='candidate_stage',
                  next_retry_at=NULL,updated_at=?,finished_at=? WHERE disposition='accepted'
                  AND state IN ('queued','running','retry_wait')""", (now, now))
    db.execute("""UPDATE plan_confirmation_batches SET state='stopped',finished_at=?
                  WHERE state IN ('active','stopping')""", (now,))


def isolate_candidate_work(db, now):
    tables = {name for name, in db.execute("SELECT name FROM sqlite_master WHERE type='table'")}
    for pair in ({"account_check_batches", "account_checks"}, {"image_bindings", "image_tasks"}):
        if tables & pair and not pair <= tables:
            raise RuntimeError(f"incomplete candidate schema: {sorted(pair)}")

    def stop(table, assignments, predicate, args=()):
        if table in tables:
            db.execute(f"UPDATE {table} SET {assignments} WHERE {predicate}", args)
            if db.execute(f"SELECT 1 FROM {table} WHERE {predicate} LIMIT 1").fetchone():
                raise RuntimeError(f"candidate still has active work in {table}")

    db.execute("""INSERT INTO recovery_settings(id,enabled) VALUES(1,0)
                  ON CONFLICT(id) DO UPDATE SET enabled=0""")
    stop("relogin_batches", "state='canceled',message='candidate_stage'", "state IN ('running','pausing','paused','canceling')")
    stop("relogin_batch_items", "state='canceled'", "state IN ('queued','running','delivering','review','waiting')")
    stop_candidate_plan_confirmations(db, now)
    stop("plus_activation_settings", "enabled=0", "enabled<>0")
    stop("login_attempts", "status='interrupted',finished_at=?", "status='running'", (now // 1000,))
    stop("accounts", "status='interrupted',updated_at=?", "status='running'", (now // 1000,))
    for table, states in (
        ("account_deliveries", "'queued','checking','importing','retry_wait'"),
        ("account_credential_repairs", "'queued','checking','retry_wait','recovery_queued','image_waiting_receipt','image_queued'"),
        ("account_recovery_rechecks", "'pending','checking'"),
        ("account_recovery_tasks", "'queued','validating','disabling_schedule','logging_in','login_succeeded','identity_verified','refreshing_credentials','applying_credentials','credentials_applied','enabling_schedule'"),
    ):
        stop(table, "state='canceled',manual_action='candidate_stage',updated_at=?",
             f"state IN ({states})", (now,))
    stop("account_check_batches", "state='stopped',finished_at=?", "state IN ('active','stopping')", (now,))
    stop("account_checks", "state='canceled',finished_at=?", "state IN ('queued','running')", (now,))
    stop("sub2_imports", "state=CASE WHEN state='queued' THEN 'failed' ELSE 'unknown' END,last_error='candidate staging',updated_at=?",
         "state IN ('queued','sending','confirming')", (now // 1000,))
    stop("image_tasks", "state='canceled',payload_cipher=NULL,next_retry_at=NULL,updated_at=?",
         "state IN ('queued','running','retry_wait','review_required','superseded_pending')", (now,))
    stop("image_tasks", "payload_cipher=NULL", "payload_cipher IS NOT NULL")


def prepare_candidate(source: Path, target: Path, key_source: Path, key_target: Path, workspace_migration: Path):
    backup_database(source, target)
    shutil.copy2(key_source, key_target)
    migration = rehearse_workspace_migration(target, workspace_migration)
    with sqlite3.connect(target) as db:
        isolate_candidate_work(db, int(time.time() * 1000))
    if integrity(target) != "ok":
        raise RuntimeError(f"candidate integrity check failed: {target}")
    return migration


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--release-id", required=True)
    p.add_argument("--binary", required=True)
    p.add_argument("--smoke", required=True)
    p.add_argument("--verify", required=True)
    p.add_argument("--workspace-migration", type=Path, default=Path(__file__).with_name("auth-reclassify-workspace-events.py"))
    args = p.parse_args()
    admin_config()
    if os.geteuid() != 0:
        raise SystemExit("stage must run as root")
    with release_lock(ROOT):
        stage(args)


def stage(args):
    release_id = args.release_id
    if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._-]{0,63}", release_id):
        raise SystemExit("release-id must be a simple directory name")
    release = ROOT / "releases" / release_id
    candidate = ROOT / "candidates" / release_id
    current = Path(os.path.realpath(ROOT / "current"))
    if release.exists() or candidate.exists() or (ROOT / "release-history" / release_id).exists():
        raise SystemExit(f"release already exists: {release_id}")
    if not current.is_dir() or not DB.is_file() or not KEY.is_file():
        raise SystemExit("current release or production database is missing")
    if not args.workspace_migration.is_file():
        raise SystemExit("workspace migration script is missing")
    for supplied in (Path(args.binary), Path(args.smoke), Path(args.verify)):
        if not supplied.is_file() or not os.access(supplied, os.X_OK):
            raise SystemExit(f"executable is missing: {supplied}")

    release.mkdir(mode=0o755, parents=False)
    candidate.mkdir(mode=0o700, parents=True)
    proc = None; log = None; handle = None
    try:
        shutil.copy2(args.binary, release / "openai-login-web")
        shutil.copy2(args.smoke, release / "kkai-auth-login-smoke")
        shutil.copy2(args.verify, release / "verify-runtime.sh")
        migration_script = release / "auth-reclassify-workspace-events.py"
        shutil.copyfile(args.workspace_migration, migration_script)
        shutil.copy2(current / "node", release / "node")
        shutil.copytree(current / "driver", release / "driver")
        account = pwd.getpwnam(SERVICE)
        copy_tree_permissions(release)
        cdb, ckey = candidate / "accounts.db", candidate / "accounts.key"
        workspace_migration = prepare_candidate(DB, cdb, KEY, ckey, migration_script)
        os.chown(candidate, account.pw_uid, account.pw_gid)
        for sidecar in candidate.glob("accounts.db*"):
            os.chown(sidecar, account.pw_uid, account.pw_gid)
            os.chmod(sidecar, 0o600)
        os.chown(ckey, account.pw_uid, account.pw_gid); os.chmod(ckey, 0o600)

        log = candidate / "candidate.log"
        proc, handle = launch(release, cdb, ckey, 28082, log)
        ready = wait_ready(proc, 28082)
        status, health = get_json("/health", 28082)
        if status != 200 or health.get("status") != "ok" or health.get("sub2_configured") is not False:
            raise RuntimeError(f"candidate health mismatch: {health}")
        status, settings = get_json("/api/account-recovery/settings", 28082)
        if status != 200:
            raise RuntimeError(f"candidate recovery settings HTTP {status}")
        require_idle_candidate_monitor(settings)
        status, batch_state = get_json("/api/relogin-batches", 28082)
        if status != 200 or batch_state.get("worker_running") is not False or any(
                count for batch in batch_state.get("batches", []) for state, count in batch.get("counts", {}).items()
                if state in ("queued", "running", "delivering", "review", "waiting")):
            raise RuntimeError("candidate original-account batches must be disabled and inert")
        pid, env = process_for_release(release)
        candidate_runtime = runtime_check(release, release / "kkai-auth-login-smoke", env, release / "CANDIDATE_RUNTIME.txt")
        # Verify the rollback release with the same service identity/display while the
        # candidate X server is alive, before production is ever stopped.
        rollback_smoke = current / "kkai-auth-login-smoke"
        rollback_verify = current / "verify-runtime.sh"
        if not rollback_smoke.is_file() or not rollback_verify.is_file():
            raise RuntimeError("rollback release is missing runtime smoke artifacts")
        old_runtime = runtime_check(current, rollback_smoke, env, release / "ROLLBACK_RUNTIME.txt")

        # Read the migrated candidate with the old binary in another isolated copy.
        compat = candidate / "compat"
        compat.mkdir(mode=0o700)
        compat_db, compat_key = compat / "accounts.db", compat / "accounts.key"
        backup_database(cdb, compat_db); shutil.copy2(ckey, compat_key)
        # Commit and close before handing the SQLite WAL files to the service user.
        with closing(sqlite3.connect(compat_db)) as db, db:
            isolate_candidate_work(db, int(time.time() * 1000))
            rollback_fixture = seed_rehearsal(db)
            rollback_guard = install_guard(db, digest(current / "openai-login-web"))
        os.chown(compat, account.pw_uid, account.pw_gid)
        for path in (*compat.glob("accounts.db*"), compat_key):
            os.chown(path, account.pw_uid, account.pw_gid)
            os.chmod(path, 0o600)
        old_proc, old_handle = launch(current, compat_db, compat_key, 28083, compat / "compat.log")
        try:
            old_ready = wait_ready(old_proc, 28083)
            old_status, old_health = get_json("/health", 28083)
            if old_status != 200 or old_health.get("status") != "ok":
                raise RuntimeError(f"rollback compatibility health mismatch: {old_health}")
            rollback_process = verify_legacy_process(current, compat_db)
            rollback_behavior = verify_legacy_http(compat_db, rollback_guard["rollback_binary_sha256"], rollback_fixture, 28083)
        finally:
            stop_group(old_proc); old_handle.close()

        # This explicit release affects only the stopped rehearsal copy. Neither
        # staging nor application startup removes a production rollback barrier.
        with closing(sqlite3.connect(compat_db)) as db, db:
            release_guard(db, rollback_guard["rollback_binary_sha256"])
        upgrade_proc, upgrade_handle = launch(release, compat_db, compat_key, 28083, compat / "upgrade.log")
        try:
            upgrade_ready = wait_ready(upgrade_proc, 28083)
        finally:
            stop_group(upgrade_proc); upgrade_handle.close()

        static = {}
        for route in ("/", "/api/client.js", "/api/image-batch-login.js", "/api/relogin-batches.js"):
            with open_local(f"http://127.0.0.1:28082{route}", timeout=10) as response:
                static[route] = {"status": response.status, "sha256": hashlib.sha256(response.read()).hexdigest()}
        evidence = {"release_id": release_id, "rollback_release": str(current), "binary_sha256": digest(release / "openai-login-web"),
                    "admin_guard": verify_admin_boundary(28082), "ready": ready, "health": health, "recovery_settings": settings, "candidate_database_integrity": integrity(cdb),
                    "candidate_runtime": candidate_runtime, "rollback_runtime": old_runtime, "workspace_migration": workspace_migration,
                    "rollback_compatibility": {"ready": old_ready, "health": old_health,
                        "process": rollback_process, "behavior": rollback_behavior,
                        "upgrade_after_explicit_release": upgrade_ready}, "static_sha256": static,
                    "candidate_pid": pid, "batch_worker_disabled": True}
        (release / "CANDIDATE_ACCEPTANCE.json").write_text(json.dumps(evidence, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
        os.chown(release / "CANDIDATE_ACCEPTANCE.json", 0, 0); os.chmod(release / "CANDIDATE_ACCEPTANCE.json", 0o644)
        print(json.dumps(evidence, ensure_ascii=False, sort_keys=True))
    except BaseException:
        raise
    finally:
        if proc is not None:
            stop_group(proc)
        if handle is not None:
            try: handle.close()
            except Exception: pass
        if not (release / "CANDIDATE_ACCEPTANCE.json").exists():
            shutil.rmtree(candidate, ignore_errors=True); shutil.rmtree(release, ignore_errors=True)


if __name__ == "__main__":
    main()
