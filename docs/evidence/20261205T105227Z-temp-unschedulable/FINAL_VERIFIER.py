#!/usr/bin/env python3
"""Check the deployed AUTH release through read-only probes and save evidence."""
import datetime as dt
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import re
import sqlite3
import stat
import subprocess
import sys
import tempfile
from collections import Counter

RID = os.environ.get('AUTH_RELEASE_ID', '')
BASELINE = os.environ.get('AUTH_BASELINE_RELEASE', '')
ROOT = Path("/opt/openai-login")
RELEASE = ROOT / "releases" / RID
ROLLBACK = ROOT / "releases" / BASELINE
OPS = RELEASE / "operations"
SERVICE = "openai-login.service"
ROUTE = "http://unix:/run/tls/auth/login.sock:"
BASE_URL = "http://127.0.0.1:18082"
HISTORY = {
    "accounts": ("id", "status", "plan_type"),
    "login_attempts": ("id", "account_id", "status", "plan_type", "observation_source", "single_attempt"),
    "account_lifecycle_events": ("id", "account_id", "status"),
    "account_checks": ("id", "account_id", "state"),
    "account_check_batches": ("id", "state"),
    "account_deliveries": ("id", "account_id", "state"),
    "sub2_imports": ("id", "account_id", "state"),
    "account_recovery_tasks": ("id", "account_id", "state"),
    "plan_confirmation_batches": ("id", "state"),
    "plan_confirmation_items": ("id", "account_id", "state"),
    "image_bindings": ("id", "auth_account_id", "state"),
    "image_tasks": ("id", "binding_id", "state"),
    "sub2_inspection_inventory": ("destination", "attempt_seq", "complete_seq"),
    "sub2_inspection_findings": ("id", "destination", "remote_id", "current"),
    "sub2_inspection_retirements": ("event_id", "finding_id", "phase"),
}


class GateFailure(RuntimeError):
    pass


def require(test, label):
    if not test:
        raise GateFailure(label)


def read_json(path):
    return json.loads(path.read_text())


def digest(path):
    with path.open("rb") as stream:
        result = hashlib.sha256()
        for block in iter(lambda: stream.read(1 << 20), b""):
            result.update(block)
    return result.hexdigest()


def load(name):
    spec = importlib.util.spec_from_file_location(name, OPS / name)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def command(*argv, timeout=30):
    return subprocess.run(argv, check=True, timeout=timeout, text=True, capture_output=True).stdout


def service_state():
    keys = ("ActiveState", "SubState", "NRestarts", "User", "ControlGroup")
    output = command("systemctl", "show", SERVICE, *("--property=" + key for key in keys))
    values = dict(line.split("=", 1) for line in output.splitlines() if "=" in line)
    require(all(key in values for key in keys), "systemd properties")
    require([values[key] for key in keys[:4]] == ["active", "running", "0", "openai-login"],
            "service must be active/running as openai-login with no restart")
    require(values["ControlGroup"].endswith("/" + SERVICE), "systemd control group")
    return values


def process_config(deploy, pid):
    env = deploy.proc_env(pid)
    proc = Path("/proc") / str(pid)
    args = (proc / "cmdline").read_bytes().split(b"\0")
    values = [os.fsdecode(item) for item in args[1:] if item]
    paths = {}
    for flag, key, default in (
        ("history-db", "OPENAI_LOGIN_DB", "accounts.db"),
        ("history-key", "OPENAI_LOGIN_KEY", "accounts.key"),
    ):
        value = env.get(key) or ("data/" + default)
        for index, arg in enumerate(values):
            if arg in ("-" + flag, "--" + flag):
                value = values[index + 1]
            elif arg.startswith(("-" + flag + "=", "--" + flag + "=")):
                value = arg.split("=", 1)[1]
        value = (proc / "cwd" / value).resolve(strict=True)
        require(value == Path("/var/lib/openai-login/data") / default, "unexpected production database or key path")
        paths[key] = value
    admin = env.get("OPENAI_LOGIN_ADMIN_CONFIG")
    require(bool(admin) and Path(admin).is_absolute(), "missing runtime administrator configuration")
    os.environ["OPENAI_LOGIN_ADMIN_CONFIG"] = admin
    return paths["OPENAI_LOGIN_DB"], paths["OPENAI_LOGIN_KEY"]


def validate_route(config):
    routes = []
    for match in re.finditer(r"(?m)^\s*server\s*\{", config):
        level, cursor = 1, match.end()
        while level and cursor < len(config):
            level += (config[cursor] == "{") - (config[cursor] == "}")
            cursor += 1
        require(level == 0, "Nginx server block syntax")
        block = config[match.start():cursor]
        if any("auth.kkrich.ltd" in names.split() for names in re.findall(r"\bserver_name\s+([^;]+);", block)):
            routes.extend(re.findall(r"\bproxy_pass\s+([^;]+);", block))
    require(bool(routes) and set(routes) == {ROUTE}, "effective AUTH Nginx route")
    return ROUTE


def protected(path, label):
    attrs = path.lstat()
    require(stat.S_ISREG(attrs.st_mode) and stat.S_IMODE(attrs.st_mode) == 0o600 and attrs.st_size > 0, label)


def history_counts(db_path, backup):
    with sqlite3.connect(db_path.as_uri() + "?mode=ro", uri=True, timeout=4) as db:
        db.execute("BEGIN")
        require(db.execute("PRAGMA integrity_check").fetchone()[0] == "ok", "production database integrity")
        tables = {}
        for table, columns in HISTORY.items():
            actual = {row[1] for row in db.execute(f"PRAGMA table_info({table})")}
            require(set(columns) <= actual, "missing history schema for " + table)
            tables[table] = db.execute(f"SELECT count(*) FROM {table}").fetchone()[0]
        duplicate = db.execute("""SELECT count(*) FROM (
            SELECT binding_id FROM image_tasks WHERE state IN ('queued','running','retry_wait')
            GROUP BY binding_id HAVING count(*)>1
        )""").fetchone()[0]
        require(duplicate == 0, "duplicate active image tasks")
    with sqlite3.connect(backup.as_uri() + "?mode=ro", uri=True, timeout=4) as db:
        require(db.execute("PRAGMA integrity_check").fetchone()[0] == "ok", "backup database integrity")
        before = db.execute("SELECT (SELECT count(*) FROM accounts), (SELECT count(*) FROM login_attempts)").fetchone()
    return tables, dict(zip(("accounts", "login_attempts"), before))


def validate_proof(deploy, settings, baseline, proof):
    require(deploy.monitor_advanced(settings, baseline), "no fresh effective inspection after immediate acceptance")
    inspection = settings["inspection"]
    count = inspection["counts"]
    require(proof["complete_seq"] == inspection["complete_seq"] and proof["total"] == count["total"]
            and proof["errors"] == count["errors"], "independent inventory disagrees with inspection")
    for name in ("remote_ids_sha256", "error_ids_sha256"):
        require(isinstance(proof[name], str) and re.fullmatch("[0-9a-f]{64}", proof[name]),
                "missing independent inventory ID digest")


def require_zero_journal(errors, phase):
    require(isinstance(errors, dict) and bool(errors)
            and all(type(value) is int and value >= 0 for value in errors.values()),
            "invalid journal error aggregate for " + phase)
    if any(errors.values()):
        # Fixed pattern names and integer counts only; never print raw journal lines.
        print(json.dumps({"phase": phase, "journal_errors": errors}, sort_keys=True), file=sys.stderr)
        raise GateFailure("release journal has nonzero error counts for " + phase)


def final_check():
    require(all(re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._-]{0,63}", value)
                for value in (RID, BASELINE)) and RID != BASELINE,
            "AUTH_RELEASE_ID and AUTH_BASELINE_RELEASE must name distinct releases")
    require(os.geteuid() == 0 and (ROOT / "current").resolve(strict=True) == RELEASE,
            "expected release must be current and check run as root")
    source = read_json(RELEASE / "SOURCE.json")
    commit = source.get("source_commit", "")
    require(isinstance(commit, str) and re.fullmatch(r"[0-9a-f]{40}", commit), "source commit identity")
    require((source["release_id"], source["source_commit"], source["baseline_release"]) == (RID, commit, BASELINE),
            "SOURCE.json identity")
    for name in ("auth-deploy-release.py", "auth-free-release-check.py", "auth_inspection_gate.py", "auth_ops.py", "final-check.py"):
        require(digest(OPS / name) == source["operations"][name], "operation digest " + name)
    require(digest(Path(__file__)) == source["operations"]["final-check.py"], "executed final verifier digest")
    sys.dont_write_bytecode = True
    sys.path.insert(0, str(OPS))
    deploy = load("auth-deploy-release.py")
    free = load("auth-free-release-check.py")

    candidate = read_json(RELEASE / "CANDIDATE_ACCEPTANCE.json")
    deploy.require_image_rollback_rehearsal(candidate, ROLLBACK)
    immediate = read_json(RELEASE / "ACCEPTANCE.json")
    delayed_path = RELEASE / "DELAYED_ACCEPTANCE.json"
    delayed = read_json(delayed_path)
    for receipt, phase in ((immediate, "immediate"), (delayed, "delayed")):
        require_zero_journal(receipt["journal_errors"], phase)
    require(all(item["release_id"] == RID and item["rollback_release"] == str(ROLLBACK)
                and item["binary_sha256"] == source["binary_sha256"] for item in (candidate, immediate, delayed)),
            "acceptance receipt identity")
    require(immediate["phase"] == "immediate" and delayed["phase"] == "delayed"
            and immediate["started_at"] == delayed["started_at"]
            and all(item["source_commit"] == commit and item["auth_mode"] == "session"
                    and item["active_release"] == str(RELEASE) and item["nrestarts"] == "0"
                    for item in (immediate, delayed)),
            "production acceptance receipts")
    require(candidate["candidate_database_integrity"] == "ok" and candidate["health"]["sub2_configured"] is False
            and candidate["recovery_settings"]["auto_recovery_enabled"] is False
            and candidate["rollback_compatibility"]["ready"]["database_ready"] is True,
            "candidate isolation or rollback compatibility")
    for report, target in ((candidate["candidate_runtime"], RELEASE), (candidate["rollback_runtime"], ROLLBACK)):
        require(report["returncode"] == 0 and report["release"] == str(target)
                and Path(report["output_file"]).is_file(), "candidate/rollback browser runtime evidence")

    service = service_state()
    pid = deploy.service_pid(RELEASE)
    proc = Path("/proc") / str(pid)
    cgroups = {line.rsplit(":", 1)[-1] for line in (proc / "cgroup").read_text().splitlines()}
    require(service["ControlGroup"] in cgroups, "production process outside service control group")
    runtime = delayed["runtime_smoke"]
    require(runtime == immediate["runtime_smoke"] and runtime["pid"] == pid and runtime["returncode"] == 0
            and runtime["release"] == str(RELEASE) and Path(runtime["output"]).is_file()
            and (RELEASE / "ROLLBACK_PRODUCTION_RUNTIME.txt").is_file(), "production browser runtime receipt")
    require(digest(proc / "exe") == digest(RELEASE / "openai-login-web") == source["binary_sha256"]
            and digest(RELEASE / "kkai-auth-login-smoke") == source["smoke_sha256"], "release binary/smoke digest")
    db_path, key = process_config(deploy, pid)

    rollback_source = read_json(ROLLBACK / "SOURCE.json")
    require(rollback_source["release_id"] == BASELINE
            and rollback_source["source_fingerprint"] == source["baseline_source_fingerprint"]
            and digest(ROLLBACK / "openai-login-web") == rollback_source["binary_sha256"]
            and digest(ROLLBACK / "kkai-auth-login-smoke") == rollback_source["smoke_sha256"],
            "rollback source or binary digest")
    for target in (RELEASE, ROLLBACK):
        require(all(os.access(target / artifact, os.X_OK) for artifact in
                    ("openai-login-web", "kkai-auth-login-smoke", "node", "verify-runtime.sh"))
                and (target / "driver/package/cli.js").is_file(), "missing runtime artifact")
    backup = Path("/var/lib/openai-login/backups") / ("accounts-before-" + RID + ".db")
    key_backup = backup.parent / ("workspace-" + RID) / "accounts.key"
    require(str(backup) == immediate["backup_db"] == delayed["backup_db"], "backup receipt path")
    for path, label in ((backup, "0600 production backup"), (key, "0600 production key"),
                        (key_backup, "0600 key backup")):
        protected(path, label)
    require(key_backup.stat().st_size == key.stat().st_size == 32 and digest(key_backup) == digest(key),
            "key backup digest")
    history, backup_history = history_counts(db_path, backup)
    inflight = deploy.counts(db_path)
    deploy.assert_idle(inflight)
    with sqlite3.connect(db_path.as_uri() + "?mode=ro", uri=True, timeout=4) as db:
        db.execute("BEGIN")
        require([row[2] for row in db.execute("PRAGMA index_info('sub2_imports_destination_remote')")] ==
                ["destination_key", "sub2_account_id"], "binding lookup index")
        unresolved_imports = db.execute("SELECT count(*) FROM sub2_imports WHERE state='unknown'").fetchone()[0]
        unresolved_deliveries = db.execute("""SELECT count(*) FROM account_deliveries d
            WHERE d.state NOT IN ('completed','canceled')
              AND (d.reconcile_only=1 OR (d.import_credential_version>0 AND d.import_credential_version<>d.credential_version))
              AND NOT EXISTS (SELECT 1 FROM account_recovery_tasks r
                WHERE r.delivery_id=d.id AND r.account_id=d.account_id AND r.destination_key=d.destination_key AND r.state='completed')""").fetchone()[0]
        require(unresolved_imports == unresolved_deliveries == 0, "unresolved delivery operations")
        require({"last_reason", "result_json"} <= {row[1] for row in db.execute("PRAGMA table_info('image_tasks')")},
                "image operation history columns")

    route = validate_route(command("docker", "exec", "kkai-edge", "nginx", "-T"))
    health = deploy.json_get(BASE_URL + "/health")[1]
    ready = deploy.json_get(BASE_URL + "/ready")[1]
    sock = deploy.socket_health()
    require(health["status"] == sock["status"] == "ok" and ready["status"] == "ready"
            and ready["database_ready"] is True and all(row["sub2_configured"] is True for row in (health, ready, sock)),
            "loopback health, readiness or socket health")
    require(deploy.public_guard("session") == "401", "public native administrator boundary")
    deploy.verify_admin_boundary(18082)
    features = free.check(18082, source["assets"])
    img = json.loads(free.fetch(18082, "/api/image-supply/settings"))
    listing = json.loads(free.fetch(18082, "/api/image-supply/accounts?view=bindings&page=1&page_size=100"))
    reconciled = dt.datetime.fromisoformat(img["last_reconciled_at"].replace("Z", "+00:00"))
    started = dt.datetime.fromisoformat(delayed["started_at"].replace("Z", "+00:00"))
    require(img["configured"] is True and type(img["enabled"]) is bool and type(img["revision"]) is int
            and img["revision"] >= 0 and img["paused_reason"] == "" and reconciled >= started,
            "image supply settings or reconciliation")
    overview = listing["overview"]
    free.fields(overview, set("generated_images free_available free_ready free_bound_other free_unbound backfill "
                              "first_free unknown needs_credentials unconfigured bindings ready quota_remaining "
                              "quota_unknown quota_total quota_total_unknown quota_max free_ready_auth_free free_ready_direct_image "
                              "free_covered free_covered_auth_free free_covered_direct_image bindings_auth_free bindings_direct_image".split()))
    require(type(listing["total"]) is int and listing["total"] >= 0 and listing["page"] == 1
            and listing["page_size"] == 100 and overview["bindings"] == listing["total"]
            and len(listing["rows"]) == min(listing["total"], 100)
            and all(type(v) is int and v >= 0 for v in overview.values()), "image supply summary")
    binding_states = Counter()
    for row in listing["rows"]:
        free.validate_image(row)
        state = row["image_supply"]["state"]
        require(isinstance(state, str) and re.fullmatch("[a-z_]{1,32}", state), "image binding state")
        binding_states[state] += 1

    baseline = immediate["recovery_settings"]
    proof = delayed["independent_inspection"]
    validate_proof(deploy, delayed["recovery_settings"], baseline, proof)
    current = deploy.read_monitor_settings()
    if not deploy.monitor_advanced(current, baseline) or current["inspection"]["complete_seq"] != proof["complete_seq"]:
        current, proof = deploy.verify_inventory(RELEASE, baseline)
    validate_proof(deploy, current, baseline, proof)

    errors = deploy.journal(delayed["started_at"])
    logs = command("journalctl", "-u", SERVICE, "--since", delayed["started_at"], "--no-pager", "-o", "cat")
    errors["image_storage_paused"] = logs.count("生图供应存储操作未完成")
    errors["image_configuration_invalid"] = logs.count("生图供应配置无效")
    journal_window = {
        "release_id": RID, "started_at": delayed["started_at"],
        "checked_at": dt.datetime.now(dt.timezone.utc).isoformat(),
        "journal_errors": errors, "business_error_exemptions": [],
    }
    # Save the unmodified aggregates even when the strict gate rejects this run.
    (RELEASE / "JOURNAL_ERROR_WINDOW.json").write_text(
        json.dumps(journal_window, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    require_zero_journal(errors, "final")
    require(service_state() == service and deploy.service_pid(RELEASE) == pid
            and (ROOT / "current").resolve(strict=True) == RELEASE, "service changed during final checks")

    return {
        "checked_at": dt.datetime.now(dt.timezone.utc).isoformat(),
        "release_id": RID, "source_commit": commit, "binary_sha256": source["binary_sha256"],
        "service": {key: service[key] for key in ("ActiveState", "SubState", "NRestarts")},
        "production_pid": pid, "runtime_smoke_passed": True,
        "effective_auth_route": route, "health": "ok", "ready": "ready", "socket_health": "ok",
        "public_unauthenticated_status": 401, "assets_match": True, "assets_checked": len(source["assets"]),
        "rollback_release": BASELINE, "rollback_ready": True,
        "rollback_rehearsal_mode": "image_disabled_direct_accounts_read_only", "backup_integrity": "ok",
        "backup_mode": "0600", "key_backup_matches": True, "history_rows": history,
        "pre_rollback_counts": inflight, "unresolved_imports": unresolved_imports,
        "unresolved_delivery_writes": unresolved_deliveries, "binding_lookup_index": True,
        "image_operation_history_columns": True, "backup_history_rows": backup_history, "free_and_plan": {
            key: features[key] for key in ("counts", "active_batches", "sampled_batch_details")
        },
        "image_supply": {"enabled": img["enabled"], "revision": img["revision"], "configured": True,
                         "last_reconciled_at": reconciled.isoformat(), "overview": overview,
                         "sampled_binding_states": dict(binding_states), "duplicate_active_tasks": 0},
        "delayed_acceptance_sha256": digest(delayed_path), "inspection": {
            "scan_seq": current["scan_seq"], "last_effective_seq": current["last_effective_seq"],
            "counts": current["inspection"]["counts"], "independent": proof,
        },
        "journal_errors": errors, "journal_error_window": journal_window,
        "business_error_exemptions": [], "system_error_counts": errors,
        "oauth_acceptance": {"candidate": "controlled_tests_and_runtime_only",
                             "production": "controlled_tests_and_runtime_only",
                             "real_oauth_initiated_by_verifier": False},
        "image_batch_business_acceptance": "controlled_tests_and_runtime_only",
        "temp_cleanup_acceptance": {
            "natural_samples": "separate_verification_required",
            "artificial_failures_or_login_triggered": False,
            "in_memory_queue_included_in_durable_inflight_counts": False,
            "cleared_limits_restored_by_version_rollback": False,
        },
    }


def main():
    try:
        report = final_check()
        with tempfile.NamedTemporaryFile(mode="w", encoding="utf-8", dir=RELEASE, delete=False) as out:
            temporary = Path(out.name)
            try:
                json.dump(report, out, indent=2, sort_keys=True)
                out.write("\n")
                out.flush()
                os.fsync(out.fileno())
                temporary.replace(RELEASE / "FINAL_ACCEPTANCE.json")
            finally:
                temporary.unlink(missing_ok=True)
        print(json.dumps(report, separators=(",", ":"), sort_keys=True))
    except Exception as exc:
        # Discard HTTP, SQLite, subprocess and parser details that can contain business data.
        reason = str(exc) if isinstance(exc, GateFailure) else type(exc).__name__
        print(json.dumps({"release_id": RID, "final_check": "failed", "reason": reason}), file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
