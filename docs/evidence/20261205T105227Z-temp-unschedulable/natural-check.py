#!/usr/bin/env python3
"""Read natural cleanup evidence; never invoke probe, login or mutation APIs."""
from __future__ import annotations

import argparse
from collections import Counter, defaultdict
import datetime as dt
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import re
import sqlite3
import subprocess
import sys
import tempfile
import time
import urllib.error

RID = "20261205T105227Z-temp-unschedulable"
COMMIT = "e9f2d271dba3b616b7fdbd050d3f0b73b2b8216f"
BASELINE = "20261204T172816Z-quota-consistency"
ROOT = Path("/opt/openai-login")
RELEASE = ROOT / "releases" / RID
OPS = RELEASE / "operations"
EVENT = re.compile(r"(?:^|\s)sub2_temp_cleanup account_id=([1-9][0-9]*) sub2_account_id=([1-9][0-9]*) result=([a-z_]{1,64})\s*$")
RESULTS = frozenset("""confirmed inspection_scope_paused account_busy identity_changed
binding_evidence_missing storage_read_deferred manual_pause configuration network_error
timeout interrupted rate_limited upstream_error probe_failed protocol_error credential_invalid
sub2_auth_rejected account_missing sub2_account_missing request_rejected account_unavailable
account_discarded sub2_plan_ineligible plan_unconfirmed workspace_issue temp_cleanup_unsupported
temp_state_changed temp_cleanup_unconfirmed scheduling_unknown scheduling_blocked account_expired
probe_unsupported account_deactivated account_disabled account_deleted deactivated_workspace
workspace_deactivated workspace_disabled subscription_expired subscription_not_found""".split())


class CheckFailure(RuntimeError):
    """Only a fixed label may leave this process."""


def require(value, code):
    if not value:
        raise CheckFailure(code)


def read_json(path):
    return json.loads(path.read_text(encoding="utf-8"))


def sha(path):
    with path.open("rb") as stream:
        digest = hashlib.sha256()
        for block in iter(lambda: stream.read(1 << 20), b""):
            digest.update(block)
    return digest.hexdigest()


def ids_digest(values):
    return hashlib.sha256(json.dumps(sorted(values), separators=(",", ":")).encode()).hexdigest()


def load(name):
    spec = importlib.util.spec_from_file_location(name, OPS / name)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def inspection_snapshot(path, destination, gate):
    # mode=ro rejects DB changes; query_only also fences accidentally added SQL.
    with sqlite3.connect(path.as_uri() + "?mode=ro", uri=True, timeout=4) as db:
        db.execute("PRAGMA query_only=ON")
        db.execute("BEGIN")
        row = db.execute("""SELECT complete,attempt_seq,complete_seq,last_complete_ids,last_complete_error_ids
            FROM sub2_inspection_inventory WHERE destination=?""", (destination,)).fetchone()
    require(row is not None and type(row[2]) is int and row[2] > 0, "inspection_snapshot_unavailable")
    data = {"remote_ids": json.loads(row[3] or "[]"), "error_ids": json.loads(row[4] or "[]")}
    remote_ids = gate.manifest_ids(data, "remote_ids")
    error_ids = gate.manifest_ids(data, "error_ids")
    require(error_ids <= remote_ids, "inspection_snapshot_invalid")
    return {"complete": row[0] == 1, "attempt_seq": row[1], "complete_seq": row[2],
            "remote_ids": remote_ids, "error_ids": error_ids}


def cleanup_events(pid, started, cutoff):
    # journal output stays in memory; raw messages are never printed or written.
    command = ["journalctl", "-u", "openai-login.service", "--since", started, "--until", cutoff,
               "--no-pager", "-o", "cat", "--grep", "sub2_temp_cleanup account_id=", "_PID=" + str(pid)]
    result = subprocess.run(command, capture_output=True, text=True, timeout=25)
    require(result.returncode == 0 or result.returncode == 1 and result.stdout.strip() in ("", "-- No entries --"), "journal_read_failed")
    require(len(result.stdout) <= 8 << 20, "journal_window_too_large")
    totals, accounts = Counter(), defaultdict(Counter)
    unrecognized = 0
    for line in result.stdout.splitlines():
        match = EVENT.search(line)
        if match is None:
            # Never echo an unrecognized line or its text.
            if "sub2_temp_cleanup account_id=" in line:
                unrecognized += 1
            continue
        account_id, remote_id = (int(match[1]), int(match[2]))
        require(account_id <= (1 << 63) - 1 and remote_id <= (1 << 63) - 1, "journal_account_id_invalid")
        code = match[3] if match[3] in RESULTS else "unrecognized_result"
        totals[code] += 1
        accounts[(account_id, remote_id)][code] += 1
    return totals, accounts, unrecognized


def safe_temp_time(raw):
    if raw is None:
        return None, "clear"
    if not isinstance(raw, str):
        return None, "unknown"
    try:
        stamp = dt.datetime.fromisoformat(raw.replace("Z", "+00:00"))
        if stamp.tzinfo is None:
            return None, "unknown"
        stamp = stamp.astimezone(dt.timezone.utc)
        return stamp.isoformat(), "active" if stamp > dt.datetime.now(dt.timezone.utc) else "expired"
    except (ValueError, OverflowError):
        return None, "unknown"


def account_detail(remote_id, get, deadline):
    try:
        item = get("/" + str(remote_id), deadline)
    except urllib.error.HTTPError as error:
        status = error.code
        error.close()
        return {"detail": "not_found" if status == 404 else "http_error", "http_status": status}
    except Exception:
        return {"detail": "read_unconfirmed"}
    if type(item.get("id")) is not int or item["id"] != remote_id:
        return {"detail": "identity_unconfirmed"}
    status = item.get("status")
    status = status if status in {"active", "error", "disabled"} else "unknown"
    schedulable = item.get("schedulable")
    schedulable = schedulable if type(schedulable) is bool else None
    if "temp_unschedulable_until" in item:
        until, temp_state = safe_temp_time(item["temp_unschedulable_until"])
    else:
        until, temp_state = None, "unknown"
    extra = item.get("extra", ...)
    if extra is None:
        models, known = None, True
    elif isinstance(extra, dict):
        models = extra.get("model_rate_limits")
        known = models is None or isinstance(models, dict)
    else:
        models, known = None, False
    return {"detail": "read", "status": status, "schedulable": schedulable,
            "temp_unschedulable_until": until, "temp_state": temp_state,
            "model_rate_limit_records": len(models) if isinstance(models, dict) else 0 if known else None,
            "model_rate_limits_known": known}


def check():
    require(os.geteuid() == 0, "root_required_for_proc_environment")
    require((ROOT / "current").resolve(strict=True) == RELEASE, "expected_release_not_current")
    source = read_json(RELEASE / "SOURCE.json")
    acceptance = read_json(RELEASE / "ACCEPTANCE.json")
    require(source.get("release_id") == acceptance.get("release_id") == RID
            and source.get("source_commit") == acceptance.get("source_commit") == COMMIT
            and source.get("baseline_release") == BASELINE
            and acceptance.get("rollback_release") == str(ROOT / "releases" / BASELINE), "release_identity_mismatch")
    started = acceptance["started_at"]
    started_time = dt.datetime.fromisoformat(started.replace("Z", "+00:00"))
    require(started_time.tzinfo is not None and started_time <= dt.datetime.now(dt.timezone.utc), "acceptance_start_invalid")
    for name in ("auth-deploy-release.py", "auth_inspection_gate.py", "auth_ops.py"):
        require(sha(OPS / name) == source["operations"][name], "operations_digest_mismatch")
    sys.dont_write_bytecode = True
    sys.path.insert(0, str(OPS))
    deploy = load("auth-deploy-release.py")
    gate = load("auth_inspection_gate.py")
    pid = deploy.service_pid(RELEASE)
    env = deploy.proc_env(pid)
    require(sha(Path("/proc") / str(pid) / "exe") == source["binary_sha256"], "process_binary_mismatch")
    require(bool(env.get("OPENAI_LOGIN_ADMIN_CONFIG")) and Path(env["OPENAI_LOGIN_ADMIN_CONFIG"]).is_absolute(), "admin_config_unavailable")
    os.environ["OPENAI_LOGIN_ADMIN_CONFIG"] = env["OPENAI_LOGIN_ADMIN_CONFIG"]
    destination, get = gate.remote_reader(env)
    db_path = env.get("OPENAI_LOGIN_DB") or "data/accounts.db"
    arguments = [os.fsdecode(value) for value in (Path("/proc") / str(pid) / "cmdline").read_bytes().split(b"\0")[1:] if value]
    for index, value in enumerate(arguments):
        if value in ("-history-db", "--history-db"):
            db_path = arguments[index + 1]
        elif value.startswith(("-history-db=", "--history-db=")):
            db_path = value.split("=", 1)[1]
    current_db = (Path("/proc") / str(pid) / "cwd" / db_path).resolve(strict=True)
    require(current_db == Path("/var/lib/openai-login/data/accounts.db"), "unexpected_database_path")
    backup = Path(acceptance["backup_db"])
    require(backup == Path("/var/lib/openai-login/backups") / ("accounts-before-" + RID + ".db"), "unexpected_backup_path")
    before = inspection_snapshot(backup, destination, gate)
    current = inspection_snapshot(current_db, destination, gate)
    http_status, manifest = deploy.json_get("http://127.0.0.1:18082/api/account-recovery/inspection?view=manifest")
    require(http_status == 200 and manifest.get("destination") == destination, "inspection_manifest_unavailable")
    manifest_errors = gate.manifest_ids(manifest, "error_ids")
    manifest_matches = False
    try:
        proof = gate.compare_manifest(manifest, destination, 0, current["remote_ids"], current["error_ids"])
        manifest_matches = current["complete"] and current["attempt_seq"] == current["complete_seq"] == proof["complete_seq"]
    except gate.InventoryDrift:
        pass
    cutoff = dt.datetime.now(dt.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    totals, accounts, unrecognized = cleanup_events(pid, started, cutoff)
    # Only IDs appearing in fixed terminal events are queried. Each request is GET.
    deadline = time.monotonic() + 90
    rows = []
    details = {}
    for (account_id, remote_id), counts in sorted(accounts.items()):
        if remote_id not in details:
            details[remote_id] = account_detail(remote_id, get, deadline)
        rows.append({"account_id": account_id, "sub2_account_id": remote_id,
                     "result_counts": dict(sorted(counts.items())), "current": details[remote_id]})
    require(deploy.service_pid(RELEASE) == pid and (ROOT / "current").resolve(strict=True) == RELEASE, "process_changed_during_check")
    same = before["error_ids"] == current["error_ids"]
    return {"release_id": RID, "source_commit": COMMIT, "baseline_release": BASELINE,
            "checked_at": dt.datetime.now(dt.timezone.utc).isoformat(), "production_pid": pid,
            "started_at": started, "logs_until": cutoff,
            "natural_sample": "observed" if totals else "not_observed", "event_count": sum(totals.values()),
            "result_counts": dict(sorted(totals.items())), "unrecognized_event_count": unrecognized,
            "accounts": rows,
            "inspection_baseline": {"before_error_count": len(before["error_ids"]),
                "before_error_ids_sha256": ids_digest(before["error_ids"]),
                "current_error_count": len(current["error_ids"]),
                "current_error_ids_sha256": ids_digest(current["error_ids"]),
                "current_manifest_error_count": len(manifest_errors),
                "current_manifest_error_ids_sha256": ids_digest(manifest_errors),
                "same_error_ids": same, "manifest_matches_current_database": manifest_matches,
                "before_complete_seq": before["complete_seq"], "current_complete_seq": current["complete_seq"],
                "current_snapshot_complete": current["complete"],
                "result": "current_snapshot_unconfirmed" if not manifest_matches else "unchanged" if same else "changed"},
            "business_mutations": False, "probe_oauth_delete_invoked": False,
            "evidence_scope": "Natural terminal logs and current observable fields; no synthetic business test."}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--write-evidence", action="store_true", help="write only this release's NATURAL_TEMP_CLEANUP.json")
    args = parser.parse_args()
    try:
        report = check()
        if args.write_evidence:
            temporary = None
            try:
                with tempfile.NamedTemporaryFile(mode="w", encoding="utf-8", dir=RELEASE, delete=False) as out:
                    temporary = Path(out.name)
                    json.dump(report, out, ensure_ascii=False, indent=2, sort_keys=True)
                    out.write("\n")
                    out.flush()
                    os.fsync(out.fileno())
                os.chmod(temporary, 0o644)
                temporary.replace(RELEASE / "NATURAL_TEMP_CLEANUP.json")
            finally:
                if temporary is not None:
                    temporary.unlink(missing_ok=True)
        print(json.dumps(report, ensure_ascii=False, separators=(",", ":"), sort_keys=True))
        return 0
    except Exception as error:
        # Never print raw HTTP bodies, process environments or SQLite diagnostics.
        code = str(error) if isinstance(error, CheckFailure) else type(error).__name__
        print(json.dumps({"release_id": RID, "check": "failed", "code": code}), file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
