#!/usr/bin/env python3
"""Blue/green deployment gates for the standalone AUTH systemd service."""
from __future__ import annotations

import argparse
import datetime as dt
import hashlib
import json
import os
import re
import shutil
import sqlite3
import subprocess
import sys
import time
import urllib.error
import urllib.request
from pathlib import Path
from auth_ops import admin_config, NoRedirect, open_local, release_lock, verify_admin_boundary
from auth_inspection_gate import InventoryDrift, compare_manifest, read_remote_ids, remote_reader, reread_changes

ROOT = Path("/opt/openai-login")
DB = Path("/var/lib/openai-login/data/accounts.db")
SOCKET = "/srv/kkai/secrets/tls/kkrich-ltd/auth/login.sock"
SERVICE = "openai-login.service"


def call(argv, *, timeout=120, check=True, capture=False):
    print("+", " ".join(map(str, argv)), flush=True)
    return subprocess.run(argv, timeout=timeout, check=check, text=True,
                          capture_output=capture)


def sha(path: Path):
    h = hashlib.sha256()
    with path.open("rb") as f:
        for block in iter(lambda: f.read(1024 * 1024), b""):
            h.update(block)
    return h.hexdigest()


def json_get(url: str, *, timeout=8):
    with open_local(url, timeout=timeout) as r:
        return r.status, json.loads(r.read())


def wait_service(active: bool, timeout=60):
    end = time.monotonic() + timeout
    last = ""
    while time.monotonic() < end:
        r = subprocess.run(["systemctl", "is-active", SERVICE], text=True, capture_output=True)
        last = r.stdout.strip()
        if (last == "active") == active:
            return last
        time.sleep(1)
    raise RuntimeError(f"service active wait timed out (want={active}, last={last})")


def wait_http(timeout=90):
    end = time.monotonic() + timeout
    last = "connection refused"
    while time.monotonic() < end:
        try:
            rs, ready = json_get("http://127.0.0.1:18082/ready")
            hs, health = json_get("http://127.0.0.1:18082/health")
            if rs == hs == 200 and ready.get("status") == "ready" and ready.get("database_ready") is True and health.get("status") == "ok":
                return ready, health
            last = f"ready={rs}/{ready}, health={hs}/{health}"
        except (OSError, ValueError, urllib.error.HTTPError) as exc:
            last = str(exc)
        time.sleep(1)
    raise RuntimeError(f"service did not become ready within {timeout}s: {last}")


def integrity(path: Path):
    with sqlite3.connect(f"file:{path}?mode=ro", uri=True) as db:
        return db.execute("PRAGMA integrity_check").fetchone()[0]


def counts(path: Path):
    queries = {
        "login_attempts_running": "SELECT COUNT(*) FROM login_attempts WHERE status='running'",
        "account_checks_active": "SELECT COUNT(*) FROM account_checks WHERE state IN ('queued','running')",
        "check_batches_active": "SELECT COUNT(*) FROM account_check_batches WHERE state IN ('active','stopping')",
        "sub2_imports_active": "SELECT COUNT(*) FROM sub2_imports WHERE state IN ('queued','sending','confirming')",
        "recovery_active": "SELECT COUNT(*) FROM account_recovery_tasks WHERE state IN ('queued','validating','disabling_schedule','logging_in','login_succeeded','identity_verified','refreshing_credentials','applying_credentials','credentials_applied','enabling_schedule')",
        "deliveries_active": "SELECT COUNT(*) FROM account_deliveries WHERE state IN ('queued','checking','importing')",
        "rechecks_active": "SELECT COUNT(*) FROM account_recovery_rechecks WHERE state='checking'",
        "repairs_active": "SELECT COUNT(*) FROM account_credential_repairs WHERE state='checking'",
    }
    out = {}
    with sqlite3.connect(f"file:{path}?mode=ro", uri=True) as db:
        db.execute("BEGIN")
        if db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='login_requests'").fetchone():
            queries["login_requests_running"] = "SELECT count(*) FROM login_requests WHERE state='running'"
        else:
            out["login_requests_running"] = 0
        inspection_exists = db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='sub2_inspection_findings'").fetchone()
        if inspection_exists:
            # An earlier generation may still own an unresolved write.
            queries["inspection_active"] = """SELECT COUNT(*) FROM sub2_inspection_findings
                WHERE task_state='running' OR operation_state IN ('dispatched','unknown')"""
        else:
            out["inspection_active"] = 0
        retirement_exists = db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='sub2_inspection_retirements'").fetchone()
        if retirement_exists:
            # Pending intentions survive restart. Do not stop while a sent
            # mutation is still inside its bounded reconciliation interval.
            queries["inspection_retirement_inflight"] = """SELECT COUNT(*) FROM sub2_inspection_retirements
                WHERE phase IN ('pause_dispatched','delete_dispatched')
                AND next_at>unixepoch('now')*1000"""
        else:
            out["inspection_retirement_inflight"] = 0
        activation_tables = db.execute("""SELECT count(*) FROM sqlite_master WHERE type='table'
            AND name IN ('plus_activation_settings','plus_activation_targets','plus_activation_cycles','plus_activation_events')""").fetchone()[0]
        if activation_tables == 4:
            queries["plus_activation_enabled"] = "SELECT count(*) FROM plus_activation_settings WHERE enabled<>0"
            queries["plus_activation_inflight"] = "SELECT count(*) FROM plus_activation_targets WHERE lease_until_ms>unixepoch('now')*1000"
        else:
            out["plus_activation_enabled"] = out["plus_activation_inflight"] = 0 if activation_tables == 0 else None
        plan_tables = db.execute("""SELECT count(*) FROM sqlite_master WHERE type='table'
            AND name IN ('plan_confirmation_batches','plan_confirmation_items')""").fetchone()[0]
        if plan_tables == 2:
            queries["plan_confirmation_batches_active"] = "SELECT count(*) FROM plan_confirmation_batches WHERE state IN ('active','stopping')"
            queries["plan_confirmation_items_active"] = "SELECT count(*) FROM plan_confirmation_items WHERE state IN ('queued','running','retry_wait')"
        else:
            out["plan_confirmation_batches_active"] = out["plan_confirmation_items_active"] = 0 if plan_tables == 0 else None
        image_tables = db.execute("""SELECT count(*) FROM sqlite_master WHERE type='table'
            AND name IN ('image_bindings','image_tasks')""").fetchone()[0]
        out["durable_image_work"] = {"unsent_queue": 0, "readonly_reconciliation": 0, "credential_repairs": 0}
        if image_tables == 2:
            # A larger accepted revision on this binding fences off a late PUT
            # from the superseded operation. Without that receipt it can still write.
            superseded_fenced = """EXISTS (SELECT 1 FROM image_bindings b
                WHERE b.id=t.binding_id AND b.accepted_revision>t.managed_revision)"""
            queries["image_tasks_running"] = "SELECT count(*) FROM image_tasks WHERE state='running'"
            queries["image_writes_unresolved"] = f"""SELECT count(*) FROM image_tasks t WHERE sent=1 AND
                (state IN ('queued','retry_wait') OR (state='superseded_pending' AND NOT {superseded_fenced}))"""
            durable = {
                "unsent_queue": "SELECT count(*) FROM image_tasks WHERE sent=0 AND state IN ('queued','retry_wait')",
                "readonly_reconciliation": f"""SELECT count(*) FROM image_tasks t
                    WHERE state='superseded_pending' AND (sent=0 OR {superseded_fenced})""",
                # Image repairs use the same worker task, so running or sent
                # work is already covered by the blocking counts above.
                "credential_repairs": "SELECT count(*) FROM account_credential_repairs WHERE state IN ('image_queued','image_waiting_receipt')",
            }
            for key, query in durable.items():
                try:
                    out["durable_image_work"][key] = db.execute(query).fetchone()[0]
                except sqlite3.OperationalError:
                    out["durable_image_work"][key] = None
        else:
            out["image_tasks_running"] = out["image_writes_unresolved"] = 0 if image_tables == 0 else None
        for key, query in queries.items():
            try:
                out[key] = db.execute(query).fetchone()[0]
            except sqlite3.OperationalError:
                out[key] = None
    return out


def assert_idle(value):
    counters = {k: v for k, v in value.items() if k != "durable_image_work"}
    durable = value.get("durable_image_work", {})
    if any(type(v) is not int or v < 0 for v in (*counters.values(), *durable.values())):
        raise RuntimeError("in-flight task counters are incomplete")
    # Report unresolved writes across the switch for post-start reconciliation.
    active = {k: v for k, v in counters.items() if v and k != "image_writes_unresolved"}
    if active:
        raise RuntimeError(f"in-flight work is not empty: {active}")


def service_pid(release: Path):
    expected = str(release / "openai-login-web")
    for entry in Path("/proc").iterdir():
        if not entry.name.isdigit():
            continue
        try:
            if os.path.realpath(entry / "exe") == expected:
                return int(entry.name)
        except OSError:
            continue
    raise RuntimeError(f"running process does not use {expected}")


def proc_env(pid: int):
    values = {}
    for item in Path(f"/proc/{pid}/environ").read_bytes().split(b"\0"):
        if b"=" in item:
            k, v = item.split(b"=", 1); values[k.decode(errors="replace")] = v.decode(errors="replace")
    return values


def runtime_smoke(release: Path, pid: int, output: Path):
    env = proc_env(pid)
    if not env.get("DISPLAY") or not env.get("XAUTHORITY"):
        raise RuntimeError("service process does not expose DISPLAY/XAUTHORITY")
    smoke = release / "kkai-auth-login-smoke"
    verify = release / "verify-runtime.sh"
    if not smoke.is_file() or not verify.is_file():
        raise RuntimeError(f"runtime artifacts missing from {release}")
    values = {"PATH": "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
              "HOME": "/var/lib/openai-login", "DISPLAY": env["DISPLAY"], "XAUTHORITY": env["XAUTHORITY"],
              "PLAYWRIGHT_NODEJS_PATH": str(release / "node"), "PLAYWRIGHT_DRIVER_PATH": str(release / "driver"),
              "OPENAI_LOGIN_STARTUP_SMOKE": "1"}
    command = ["nsenter", "-t", str(pid), "-m", "-u", "-i", "-n", "-p", "--", "runuser", "-u", "openai-login", "--", "env"]
    command += [f"{k}={v}" for k, v in values.items()] + [str(verify), str(release), str(smoke)]
    result = call(command, timeout=180, check=False, capture=True)
    evidence = result.stdout + result.stderr
    output.write_text(evidence, encoding="utf-8")
    if result.returncode:
        raise RuntimeError(f"runtime smoke failed for {release}: {evidence[-1200:]}")
    return {"pid": pid, "release": str(release), "output": str(output), "returncode": 0}


def static_hashes(routes):
    result = {}
    for route in sorted({"/", "/api/client.js"} | set(routes)):
        if route not in ("/", "/api/client.js", "/api/image-batch-login.js"):
            raise RuntimeError("unexpected staged static route")
        with open_local("http://127.0.0.1:18082" + route, timeout=10) as r:
            body = r.read()
            result[route] = {"status": r.status, "sha256": hashlib.sha256(body).hexdigest()}
    return result


def socket_health():
    result = call(["curl", "--fail", "--silent", "--show-error", "--unix-socket", SOCKET, "http://localhost/health"], timeout=15, capture=True)
    return json.loads(result.stdout)


def public_guard(mode="basic"):
    if mode == "session":
        return public_session_guard()
    result = call(["curl", "--silent", "--show-error", "--max-time", "10", "-o", "/dev/null", "-w", "%{http_code}", "https://auth.kkrich.ltd/"], timeout=15, check=False, capture=True)
    status = result.stdout.strip()
    if status != "401":
        raise RuntimeError(f"public Basic Auth guard failed: HTTP {status}")
    return status


def public_session_guard():
    origin = admin_config()['origin']
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())
    for route, expected in (('/', 303), ('/login', 200), ('/api/history', 401)):
        request = urllib.request.Request(origin + route, headers={'User-Agent': 'KKAI-AUTH-Release-Check/1.0'})
        try:
            response = opener.open(request, timeout=10)
        except urllib.error.HTTPError as error:
            response = error
        with response:
            body = response.read()
            if response.code != expected or response.headers.get('WWW-Authenticate'):
                raise RuntimeError(f'public session guard failed: {route} HTTP {response.code}')
            if route == '/' and response.headers.get('Location') != '/login':
                raise RuntimeError('public login redirect missing')
            if route == '/login' and b'autocomplete="current-password"' not in body:
                raise RuntimeError('public native login form missing')
            if route == '/api/history' and json.loads(body).get('code') != 'admin_auth_required':
                raise RuntimeError('public API is not protected by administrator sessions')
    return '401'


def journal(since):
    result = call(["journalctl", "-u", SERVICE, "--since", since, "--no-pager", "-o", "cat"], timeout=30, capture=True)
    patterns = {
        "panic": r"\bpanic\b", "fatal": r"\bfatal\b", "database_locked": r"database locked",
        "storage_failure": r"storage failure|存储故障", "listen_failure": r"listen.*fail|监听失败",
        "browser_runtime_permission": r"browser_runtime_permission", "login_failed": r"login_failed|登录失败",
        "oauth_401": r"oauth.*(?:HTTP(?:/\d(?:\.\d)?)?\s+|status(?:_code)?[=: ]+|状态码[=:： ]+)401\b",
        "oauth_403": r"oauth.*(?:HTTP(?:/\d(?:\.\d)?)?\s+|status(?:_code)?[=: ]+|状态码[=:： ]+)403\b",
        "oauth_5xx": r"oauth.*(?:HTTP(?:/\d(?:\.\d)?)?\s+|status(?:_code)?[=: ]+|状态码[=:： ]+)5\d\d\b",
    }
    return {name: sum(bool(re.search(expr, line, re.I)) for line in result.stdout.splitlines()) for name, expr in patterns.items()}


def atomic_switch(link: Path, target: Path, name: str):
    temporary = link.parent / f".current-{name}.tmp"
    try:
        temporary.unlink()
    except FileNotFoundError:
        pass
    temporary.symlink_to(target)
    os.replace(temporary, link)


def backup_workspace_key(key, dest):
    with key.open("rb") as source, os.fdopen(os.open(dest, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600), "wb") as out:
        shutil.copyfileobj(source, out)
        out.flush()
        os.fsync(out.fileno())
    if not dest.stat().st_size or dest.stat().st_mode & 0o777 != 0o600 or sha(dest) != sha(key):
        raise RuntimeError("database key backup failed verification")


def stored_workspace_receipt():
    with sqlite3.connect(f"file:{DB}?mode=ro", uri=True) as db:
        return db.execute("""SELECT preview_sha256,backup_sha256,applied_at,receipt_json FROM workspace_reclassification_runs
            WHERE migration_id='workspace-reclassification-v1'""").fetchone()


def workspace_summary(result, saved):
    count_fields = ("correct", "locked", "isolate_bindings")
    if (not saved or result != json.loads(saved[3]) or result.get("format_version") != 1 or
            result.get("migration_id") != "workspace-reclassification-v1" or result.get("preview_sha256") != saved[0] or
            result.get("backup_sha256") != saved[1] or result.get("applied_at") != saved[2] or
            any(not re.fullmatch(r"[0-9a-f]{64}", str(d)) for d in saved[:2]) or
            any(type(result["counts"].get(k)) is not int or result["counts"][k] < 0 for k in count_fields)):
        raise RuntimeError("workspace migration receipt failed verification")
    return {"migration_id": result["migration_id"], "preview_sha256": saved[0], "backup_sha256": saved[1],
            "applied_at": saved[2], "counts": {k: result["counts"][k] for k in count_fields}}


def migrate_workspace(script, folder, staged):
    if sha(script) != staged["script_sha256"]:
        raise RuntimeError("workspace migration script changed after staging")
    if staged["mode"] == "already_applied":
        saved = stored_workspace_receipt()
        if not saved:
            raise RuntimeError("staged workspace migration receipt is missing")
        summary = workspace_summary(json.loads(saved[3]), saved)
        if any(summary[k] != staged.get(k) for k in ("migration_id", "preview_sha256", "backup_sha256", "counts")):
            raise RuntimeError("existing workspace migration differs from staging")
        return summary
    preview = folder / "final-preview.json"
    backup = folder / "before-migration.db"
    receipt = folder / "receipt.json"
    command = [sys.executable, "-B", str(script), "--db", str(DB)]
    call(command + ["--preview", str(preview)], timeout=240)
    call(command + ["--apply", str(preview), "--backup", str(backup), "--receipt", str(receipt)], timeout=240)
    expected = json.loads(preview.read_text())
    result = json.loads(receipt.read_text())
    summary = workspace_summary(result, stored_workspace_receipt())
    digest = expected.pop("preview_sha256")
    computed = hashlib.sha256(json.dumps(expected, sort_keys=True, ensure_ascii=False, separators=(",", ":")).encode()).hexdigest()
    if (computed != digest or summary["preview_sha256"] != digest or summary["backup_sha256"] != sha(backup) or
            integrity(backup) != "ok" or summary["counts"] != expected["counts"]):
        raise RuntimeError("workspace migration receipt failed verification")
    return summary


def evidence(release, args, old, backup, before, started, ready, health, smoke, errors, phase, static):
    settings = {}
    try:
        settings = read_monitor_settings()
    except Exception as exc:
        settings = {"error": type(exc).__name__}
    return {"release_id": args.release_id, "source_commit": args.source_commit, "binary_sha256": sha(release / "openai-login-web"),
            "phase": phase, "started_at": started, "active_release": str(release), "rollback_release": str(old),
            "backup_db": str(backup), "backup_integrity": integrity(backup), "before_counts": before,
            "after_counts": counts(DB), "ready": ready, "health": health, "socket_health": socket_health(),
            "auth_mode": args.auth_mode, "admin_guard": verify_admin_boundary(18082),
            "public_unauthenticated_status": public_guard(args.auth_mode), "static_hashes": static,
            "runtime_smoke": smoke, "recovery_settings": settings, "journal_errors": errors,
            "service_state": subprocess.check_output(["systemctl", "is-active", SERVICE], text=True).strip(),
            "nrestarts": subprocess.check_output(["systemctl", "show", "-p", "NRestarts", "--value", SERVICE], text=True).strip()}


def read_monitor_settings(timeout=8):
    status, settings = json_get("http://127.0.0.1:18082/api/account-recovery/settings", timeout=timeout)
    if status != 200:
        raise RuntimeError(f"recovery settings HTTP {status}")
    return settings


def inspection_contract(settings):
    info = settings.get("inspection")
    if not isinstance(info, dict) or not isinstance(info.get("destination"), str) or not info["destination"]:
        raise RuntimeError("missing configured inspection destination")
    attempt, complete = info.get("attempt_seq"), info.get("complete_seq")
    if (type(attempt) is not int or type(complete) is not int or not 0 <= complete <= attempt or
            type(info.get("complete")) is not bool):
        raise RuntimeError("invalid inspection generation")
    if info["complete"]:
        counts = info.get("counts")
        if (not 0 < attempt == complete or not isinstance(counts, dict) or
                any(type(counts.get(k)) is not int or counts[k] < 0 for k in ("total", "errors", "classified", "unverified")) or
                counts["errors"] > counts["total"] or counts["errors"] != counts["classified"] + counts["unverified"]):
            raise RuntimeError("inspection counts do not describe a complete generation")
    elif info.get("counts", ...) is not None:
        raise RuntimeError("incomplete inspection must report unknown counts")
    return info


def verify_inventory(release, baseline):
    destination, get = remote_reader(proc_env(service_pid(release)))
    original = baseline["inspection"]
    if destination != original["destination"]:
        raise RuntimeError("independent inspection uses another destination")
    deadline = time.monotonic() + 135
    while time.monotonic() < deadline:
        try:
            all_ids, error_ids = read_remote_ids(get, deadline)
            timeout = deadline - time.monotonic()
            if timeout <= 0:
                break
            status, manifest = json_get("http://127.0.0.1:18082/api/account-recovery/inspection?view=manifest", timeout=min(8, timeout))
            if status != 200:
                raise RuntimeError("inspection manifest unavailable")
            proof = compare_manifest(manifest, destination, original["complete_seq"], all_ids, error_ids)
            timeout = deadline - time.monotonic()
            if timeout <= 0:
                break
            current = read_monitor_settings(timeout=min(8, timeout))
            if not monitor_advanced(current, baseline) or current["inspection"]["complete_seq"] != proof["complete_seq"]:
                raise InventoryDrift("inspection moved during reconciliation")
            counts = current["inspection"]["counts"]
            if counts["total"] != proof["total"] or counts["errors"] != proof["errors"]:
                raise RuntimeError("inspection summary and independent inventory differ")
            return current, proof
        except InventoryDrift as drift:
            reread_changes(get, drift.changed_ids, deadline)
            time.sleep(max(0, min(5, deadline - time.monotonic())))
    raise RuntimeError("independent inspection could not confirm matching fresh IDs before the deadline")


def finish_delayed_inspection(delayed, release, baseline, started, *, skip_independent=False):
    if skip_independent:
        settings = read_monitor_settings()
        if not monitor_advanced(settings, baseline):
            raise RuntimeError("recovery monitor did not remain advanced through delayed acceptance")
        proof = {"skipped": True, "reason": "release_scope"}
    else:
        settings, proof = verify_inventory(release, baseline)
    errors = journal(started)
    nrestarts = subprocess.check_output(
        ["systemctl", "show", "-p", "NRestarts", "--value", SERVICE], text=True).strip()
    if nrestarts != "0" or any(errors.values()):
        raise RuntimeError(f"delayed acceptance failed: {errors}, NRestarts={nrestarts}")
    delayed.update(recovery_settings=settings, independent_inspection=proof,
                   journal_errors=errors, nrestarts=nrestarts)


def check_monitor_snapshot(settings):
    if (not isinstance(settings, dict) or settings.get("auto_recovery_enabled") is not True
            or settings.get("running") is not True or settings.get("blocked_reason") != ""):
        raise RuntimeError("automatic recovery is not running")
    inspection_contract(settings)
    instance = settings.get("monitor_instance")
    seq, effective = settings.get("scan_seq"), settings.get("last_effective_seq")
    if (not isinstance(instance, str) or not instance.strip() or type(seq) is not int
            or type(effective) is not int or not 0 <= effective <= seq):
        raise RuntimeError("invalid recovery monitor instance or sequence")
    for field, number in (("last_effective_at", effective), ("last_scan_at", seq)):
        if field not in settings or (number == 0 and settings[field] is not None):
            raise RuntimeError(f"invalid monitor {field}")
        if number:
            try:
                # Go emits RFC3339Nano; older Python versions require microsecond precision.
                raw = re.sub(r"\.(\d{1,9})(?=Z|[+-])", lambda m: "." + m[1][:6].ljust(6, "0"), settings[field])
                stamp = dt.datetime.fromisoformat(raw.replace("Z", "+00:00"))
            except (AttributeError, TypeError, ValueError):
                raise RuntimeError(f"invalid monitor {field}") from None
            if stamp.tzinfo is None:
                raise RuntimeError(f"invalid monitor {field}")
    if "last_scan" not in settings or (seq == 0 and settings["last_scan"] is not None):
        raise RuntimeError("invalid recovery monitor last_scan")
    if seq == 0:
        return
    scan = settings["last_scan"]
    if not isinstance(scan, dict) or scan.get("outcome") not in ("complete", "empty", "partial", "failed", "interrupted"):
        raise RuntimeError("invalid recovery scan outcome")
    coverage = ("fresh", "unknown", "unattempted", "changed")
    for key in ("targets", *coverage, "checks_submitted", "checks_deferred_busy"):
        if key in scan and scan[key] is None and scan["outcome"] in ("failed", "interrupted"):
            continue
        if type(scan.get(key)) is not int or scan[key] < 0:
            raise RuntimeError(f"invalid recovery scan {key}")
    if scan["targets"] is not None and (any(scan[k] is None for k in coverage)
                                         or scan["targets"] != sum(scan[k] for k in coverage)):
        raise RuntimeError("recovery scan totals do not match")
    outcome = scan["outcome"]
    if ((outcome == "empty" and scan["targets"] != 0)
            or (outcome == "complete" and not 0 < scan["fresh"] == scan["targets"])
            or (outcome == "partial" and scan["fresh"] == scan["targets"])):
        raise RuntimeError("recovery scan coverage contradicts outcome")
    if ((outcome in ("complete", "empty") and effective != seq)
            or (effective == seq and (outcome in ("failed", "interrupted") or (outcome == "partial" and not scan["fresh"])))):
        raise RuntimeError("recovery scan effective sequence contradicts outcome")


def monitor_advanced(settings, baseline):
    check_monitor_snapshot(settings)
    if settings["monitor_instance"] != baseline["monitor_instance"] or settings["scan_seq"] < baseline["scan_seq"]:
        raise RuntimeError("recovery monitor instance or sequence changed unexpectedly")
    current, old = settings["inspection"], baseline["inspection"]
    if current["destination"] != old["destination"] or current["attempt_seq"] < old["attempt_seq"]:
        raise RuntimeError("inspection destination or sequence changed unexpectedly")
    return (settings["last_effective_seq"] == settings["scan_seq"] > baseline["scan_seq"] and
            current["complete"] and current["complete_seq"] > old["attempt_seq"])


def inspection_progress(info):
    progress = info.get("progress")
    if progress is None:
        return None
    fields = ("attempt_seq", "round_seq", "completed_pages", "total_pages", "completed_rows", "total_rows")
    if (not isinstance(progress, dict) or any(type(progress.get(key)) is not int for key in fields)
            or progress["attempt_seq"] != info["attempt_seq"]
            or not 0 < progress["round_seq"] <= progress["attempt_seq"]
            or not 0 <= progress["completed_pages"] <= progress["total_pages"]
            or not 0 <= progress["completed_rows"] <= progress["total_rows"]
            or (progress["total_rows"] > 0 and (progress["completed_pages"] == 0 or progress["completed_rows"] == 0))):
        raise RuntimeError("invalid inspection page progress")
    try:
        raw = re.sub(r"\.(\d{1,9})(?=Z|[+-])", lambda m: "." + m[1][:6].ljust(6, "0"), progress["last_progress_at"])
        stamp = dt.datetime.fromisoformat(raw.replace("Z", "+00:00"))
        if stamp.tzinfo is None:
            raise ValueError()
    except (KeyError, TypeError, AttributeError, ValueError):
        raise RuntimeError("invalid inspection progress timestamp") from None
    return progress


def wait_monitor_progress(baseline):
    started = time.monotonic()
    deadline = started + 135
    # Stop stalled scans after 135 seconds; even repeated pagination restarts
    # cannot extend the release gate beyond 15 minutes.
    absolute_deadline = started + 900
    last_attempt = baseline["inspection"]["attempt_seq"]
    last_progress = inspection_progress(baseline["inspection"])
    while (remaining := min(deadline, absolute_deadline) - time.monotonic()) > 0:
        settings = read_monitor_settings(timeout=min(8, remaining))
        if time.monotonic() >= min(deadline, absolute_deadline):
            break
        advanced = monitor_advanced(settings, baseline)
        inspection = settings["inspection"]
        progress = inspection_progress(inspection)
        if advanced:
            return
        if progress is not None:
            if (progress["attempt_seq"] > last_attempt and
                    (last_progress is None or progress["round_seq"] > last_progress["round_seq"] or
                     (progress["round_seq"] == last_progress["round_seq"] and
                      progress["completed_pages"] > last_progress["completed_pages"] and
                      progress["completed_rows"] > last_progress["completed_rows"]))):
                deadline = min(absolute_deadline, time.monotonic() + 135)
                last_progress = progress
                print(f'Inspection progress: {progress["completed_rows"]}/{progress["total_rows"]} accounts, '
                      f'{progress["completed_pages"]}/{progress["total_pages"]} pages; '
                      f'last advanced {progress["last_progress_at"]}', flush=True)
        elif (last_progress is None and not inspection["complete"] and inspection["attempt_seq"] > last_attempt
                and settings["last_effective_seq"] == settings["scan_seq"] > baseline["scan_seq"]):
            # Compatibility for a previously deployed binary without progress.
            deadline = min(started + 270, time.monotonic() + 135)
        last_attempt = max(last_attempt, inspection["attempt_seq"])
        time.sleep(max(0, min(5, min(deadline, absolute_deadline) - time.monotonic())))
    raise RuntimeError("inspection stalled or exceeded the release acceptance time limit")


def require_image_rollback_rehearsal(acceptance, old):
    proof = acceptance.get("rollback_compatibility", {})
    behavior = proof.get("behavior", {})
    process = proof.get("process", {})
    upgrade = proof.get("upgrade_after_explicit_release", {})
    if (behavior.get("mode") != "image_disabled_direct_accounts_read_only"
            or behavior.get("binary_sha256") != sha(old / "openai-login-web")
            or behavior.get("protected_state_unchanged") is not True
            or behavior.get("ordinary_credential_http") != 200
            or behavior.get("ordinary_credential_revision") != 1
            or len(behavior.get("direct_credential_http", [])) != 3
            or any(code not in (409, 500, 503) for code in behavior.get("direct_credential_http", []))
            or process.get("image_integration_disabled") is not True
            or process.get("sub2_integration_disabled") is not True
            or upgrade.get("status") != "ready" or upgrade.get("database_ready") is not True):
        raise RuntimeError("missing safe legacy rollback and explicit re-upgrade rehearsal")


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--release-id", required=True)
    p.add_argument("--source-commit", required=True)
    p.add_argument("--binary-sha256", required=True)
    p.add_argument("--delay-seconds", type=int, default=60)
    p.add_argument("--workspace-migration", metavar="SCRIPT", help="run the offline workspace correction before starting the new release")
    p.add_argument("--auth-mode", choices=("basic", "session"), default="basic", help="basic during first adoption; session after the gateway switch")
    p.add_argument("--skip-independent-inspection", action="store_true",
                   help="skip the unrelated full account inventory comparison after monitor progress is confirmed")
    args = p.parse_args()
    admin_config()
    if os.geteuid() != 0:
        raise SystemExit("deploy must run as root")
    with release_lock(ROOT):
        deploy(args)


def deploy(args):
    if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._-]{0,63}", args.release_id):
        raise SystemExit("release-id must be a simple directory name")
    release = ROOT / "releases" / args.release_id
    link = ROOT / "current"
    old = Path(os.path.realpath(link))
    if not release.is_dir() or old == release:
        raise SystemExit("staged release is missing or already active")
    if sha(release / "openai-login-web") != args.binary_sha256:
        raise SystemExit("staged binary hash does not match local build")
    acceptance = json.loads((release / "CANDIDATE_ACCEPTANCE.json").read_text(encoding="utf-8"))
    staged = acceptance.get("workspace_migration")
    script = None
    if args.workspace_migration or staged:
        script = Path(args.workspace_migration).resolve() if args.workspace_migration else release / "auth-reclassify-workspace-events.py"
        if (not isinstance(staged, dict) or staged.get("migration_id") != "workspace-reclassification-v1" or
                staged.get("mode") not in ("rehearsed", "already_applied") or not script.is_file() or sha(script) != staged.get("script_sha256")):
            raise SystemExit("workspace migration script is missing or differs from staged acceptance")
    if Path(acceptance.get("rollback_release", "")) != old:
        raise SystemExit(f"rollback target changed since staging: {old}")
    require_image_rollback_rehearsal(acceptance, old)
    before = counts(DB); assert_idle(before)
    old_pid = service_pid(old)
    # Rollback runtime is a gate before stopping the only production service.
    rollback_runtime = runtime_smoke(old, old_pid, release / "ROLLBACK_PRODUCTION_RUNTIME.txt")
    started = dt.datetime.now(dt.timezone.utc).replace(microsecond=0).isoformat().replace("+00:00", "Z")
    switched = False
    stopped = False
    gateway_paused = False
    service_ready = True
    migration = None
    try:
        before_stop = counts(DB); assert_idle(before_stop)
        # Socket traffic can otherwise start the old binary during the backup.
        gateway_paused = True
        call(["systemctl", "stop", "openai-login-gateway.socket", "openai-login-gateway.service"], timeout=30)
        call(["systemctl", "stop", SERVICE], timeout=45); wait_service(False, 45)
        stopped = True
        service_ready = False
        after_stop = counts(DB); assert_idle(after_stop)
        backup = Path("/var/lib/openai-login/backups") / f"accounts-before-{args.release_id}.db"
        backup.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
        if backup.exists():
            raise RuntimeError(f"backup already exists: {backup}")
        source = sqlite3.connect(f"file:{DB}?mode=ro", uri=True); target = sqlite3.connect(backup)
        try: source.backup(target)
        finally: source.close(); target.close()
        os.chmod(backup, 0o600)
        if integrity(backup) != "ok": raise RuntimeError("production backup integrity failed")
        if script:
            private = backup.parent / f"workspace-{args.release_id}"
            private.mkdir(mode=0o700)
            backup_workspace_key(DB.with_suffix(".key"), private / "accounts.key")
        atomic_switch(link, release, args.release_id); switched = True
        if script:
            try:
                migration = migrate_workspace(script, private, staged)
            except BaseException as exc:
                (private / "deployment-failure.json").write_text(json.dumps({
                    "phase": "workspace_migration", "service": "stopped", "release_id": args.release_id,
                    "failure_type": type(exc).__name__}) + "\n")
                raise
        call(["systemctl", "start", SERVICE], timeout=45); wait_service(True, 60)
        ready, health = wait_http(90)
        if Path(os.path.realpath(link)) != release: raise RuntimeError("current symlink changed unexpectedly")
        if health.get("sub2_configured") is not True: raise RuntimeError(f"production Sub2 configuration disappeared: {health}")
        pid = service_pid(release)
        service_ready = True
        call(["systemctl", "start", "openai-login-gateway.socket"], timeout=30)
        gateway_paused = False
        smoke = runtime_smoke(release, pid, release / "PRODUCTION_RUNTIME.txt")
        expected = acceptance.get("static_sha256", {})
        static = static_hashes(expected)
        if expected and any(static.get(k, {}).get("sha256") != v.get("sha256") for k, v in expected.items()):
            raise RuntimeError(f"static resources differ from staged candidate: {static} != {expected}")
        errors = journal(started)
        if any(errors.values()): raise RuntimeError(f"startup journal errors: {errors}")
        verify_admin_boundary(18082)
        if public_guard(args.auth_mode) != "401": raise RuntimeError("public unauthenticated guard failed")
        immediate = evidence(release, args, old, backup, before, started, ready, health, smoke, errors, "immediate", static)
        immediate.update(before_stop_counts=before_stop, after_stop_counts=after_stop)
        if migration is not None:
            immediate["workspace_migration"] = migration
        baseline = immediate["recovery_settings"]
        check_monitor_snapshot(baseline)
        if immediate["nrestarts"] != "0": raise RuntimeError(f"service restarted during deployment: {immediate['nrestarts']}")
        (release / "ACCEPTANCE.json").write_text(json.dumps(immediate, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")

        print("Immediate acceptance passed; waiting for delayed checks.", flush=True)
        if args.delay_seconds > 0:
            time.sleep(args.delay_seconds)
        wait_monitor_progress(baseline)
        delayed_ready, delayed_health = wait_http(45)
        delayed_errors = journal(started)
        delayed = evidence(release, args, old, backup, before, started, delayed_ready, delayed_health, smoke, delayed_errors, "delayed", static_hashes(expected))
        delayed.update(before_stop_counts=before_stop, after_stop_counts=after_stop)
        if migration is not None:
            delayed["workspace_migration"] = migration
        delayed["delay_seconds"] = args.delay_seconds
        # Capture and check one matching complete generation even if the
        # earlier evidence read landed while the next round was in progress.
        if delayed["nrestarts"] != "0" or any(delayed_errors.values()): raise RuntimeError(f"delayed acceptance failed: {delayed_errors}")
        finish_delayed_inspection(delayed, release, baseline, started,
                                  skip_independent=args.skip_independent_inspection)
        (release / "DELAYED_ACCEPTANCE.json").write_text(json.dumps(delayed, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
        for path in (release / "ACCEPTANCE.json", release / "DELAYED_ACCEPTANCE.json"):
            os.chown(path, 0, 0); os.chmod(path, 0o644)
        shutil.rmtree(ROOT / "candidates" / args.release_id, ignore_errors=True)
        print(json.dumps(delayed, ensure_ascii=False, sort_keys=True))
    except BaseException:
        if switched:
            print("Automatic rollback disabled by user instruction; keep the new release for diagnosis.", flush=True)
        elif stopped:
            try:
                call(["systemctl", "start", SERVICE], timeout=45)
                wait_service(True, 60); wait_http(90)
                service_ready = True
            except BaseException as restart_error:
                print(f"service restart after pre-switch failure failed: {restart_error}", flush=True)
        raise
    finally:
        # Never let socket activation restart a service held for diagnosis.
        if gateway_paused and service_ready:
            call(["systemctl", "start", "openai-login-gateway.socket"], timeout=30)


if __name__ == "__main__":
    main()
