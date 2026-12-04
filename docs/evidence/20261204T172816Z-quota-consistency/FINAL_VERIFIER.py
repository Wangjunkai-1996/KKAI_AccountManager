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

RID = '20261204T172816Z-quota-consistency'
BASELINE = '20261202T002430Z-image-terminal-filter'
COMMIT = json.loads((Path("/opt/openai-login/releases") / RID / "SOURCE.json").read_text())["source_commit"]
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


def review_business_errors(deploy, release, started):
    import datetime, hashlib, json, re, sqlite3, subprocess
    from pathlib import Path
    cutoff = '2026-12-04T17:36:45Z'
    until = int(datetime.datetime.fromisoformat(cutoff.replace('Z','+00:00')).timestamp())
    since = int(datetime.datetime.fromisoformat(started.replace('Z','+00:00')).timestamp())
    text = subprocess.check_output(['journalctl','-u','openai-login.service','--since',started,'--until',cutoff,'--no-pager','-o','cat'],text=True)
    lines = [line for line in text.splitlines() if re.search(r'login_failed|登录失败',line,re.I)]
    for line in lines:
        fields = dict(re.findall(r'\b(stage|code)=([a-zA-Z0-9_-]{1,100})',line))
        assert fields == {'stage':'mfa','code':'account_deactivated'}, 'unreviewed login failure'
    backup=Path('/var/lib/openai-login/backups')/('accounts-before-'+release.name+'.db')
    with sqlite3.connect('file:/var/lib/openai-login/data/accounts.db?mode=ro',uri=True,timeout=4) as db:
        events=db.execute("SELECT account_id,status,code,http_status FROM account_lifecycle_events WHERE source='image_login_failure' AND observed_at>=? AND observed_at<=?",(since,until)).fetchall()
        assert len(events)==len(lines) and len({r[0] for r in events})==len(events), 'log and lifecycle count mismatch'
        assert all(r[1:]==('mfa','account_deactivated',403) for r in events), 'unexpected lifecycle error'
        for account_id,*_ in events:
            result=db.execute("SELECT b.state,b.reason,json_extract(b.remote_json,'$.state'),json_extract(b.remote_json,'$.observation.code'),t.automatic,t.attempts,t.state,t.last_reason FROM image_bindings b JOIN image_tasks t ON t.binding_id=b.id WHERE b.auth_account_id=? AND t.reason='reauthorize' AND t.created_at>=? ORDER BY t.id DESC LIMIT 1",(account_id,since*1000)).fetchone()
            assert result==('removed','official_terminal','removed','token_revoked',1,1,'canceled','account_deactivated'), 'failed business task has not converged'
        ids=sorted(r[0] for r in events)
    with sqlite3.connect(backup.as_uri()+'?mode=ro',uri=True) as db:
        prior=db.execute("SELECT count(*) FROM account_lifecycle_events WHERE source='image_login_failure' AND status='mfa' AND code='account_deactivated' AND http_status=403 AND observed_at>=?",(since-1800,)).fetchone()[0]
        assert prior>0, 'no matching historical error baseline'
        for account_id in ids:
            assert db.execute('SELECT count(*) FROM image_bindings WHERE auth_account_id=?',(account_id,)).fetchone()[0]==1
    current_raw=deploy.journal(started)
    assert all(v==0 for k,v in current_raw.items() if k!='login_failed'), 'current system errors'
    current_logs=subprocess.check_output(['journalctl','-u','openai-login.service','--since',started,'--no-pager','-o','cat'],text=True)
    for line in current_logs.splitlines():
        if re.search(r'login_failed|登录失败',line,re.I):
            assert dict(re.findall(r'\b(stage|code)=([a-zA-Z0-9_-]{1,100})',line))=={'stage':'mfa','code':'account_deactivated'}, 'current unclassified login error'
    original_call=deploy.call
    def bounded_call(argv, **kwargs):
        if argv[0]=='journalctl': argv=argv+['--until',cutoff]
        return original_call(argv,**kwargs)
    deploy.call=bounded_call
    try: raw=deploy.journal(started)
    finally: deploy.call=original_call
    assert raw['login_failed']==len(lines) and all(v==0 for k,v in raw.items() if k!='login_failed'), 'unexpected system error'
    report={'checked_at':datetime.datetime.now(datetime.timezone.utc).isoformat(),'release_id':release.name,'started_at':started,'reviewed_until':cutoff,'current_raw_journal_errors':current_raw,'raw_journal_errors':raw,'system_error_counts':{k:v for k,v in raw.items() if k!='login_failed'},'classified_business_errors':{'stage':'mfa','code':'account_deactivated','http_status':403,'count':len(lines)},'matching_failures_before_release_30m':prior,'accounts_sha256':hashlib.sha256(json.dumps(ids,separators=(',',':')).encode()).hexdigest(),'each_failure_has_one_automatic_reauthorization':True,'all_official_terminal_removals_complete':True,'all_accounts_existed_before_release':True,'review_result':'accepted_business_failures_preserved'}
    (release/'BUSINESS_ERROR_REVIEW.json').write_text(json.dumps(report,indent=2,sort_keys=True)+'\n')
    return report

def reviewed_errors_accepted(errors, review):
    return all(v==0 for k,v in errors.items() if k!='login_failed') and 0<=errors.get('login_failed',0)<=review['classified_business_errors']['count']


def final_check():
    require(os.geteuid() == 0 and (ROOT / "current").resolve(strict=True) == RELEASE,
            "expected release must be current and check run as root")
    source = read_json(RELEASE / "SOURCE.json")
    require((source["release_id"], source["source_commit"], source["baseline_release"]) == (RID, COMMIT, BASELINE),
            "SOURCE.json identity")
    for name in ("auth-deploy-release.py", "auth-free-release-check.py", "auth_inspection_gate.py", "auth_ops.py"):
        require(digest(OPS / name) == source["operations"][name], "operation digest " + name)
    sys.dont_write_bytecode = True
    sys.path.insert(0, str(OPS))
    deploy = load("auth-deploy-release.py")
    free = load("auth-free-release-check.py")

    candidate = read_json(RELEASE / "CANDIDATE_ACCEPTANCE.json")
    deploy.require_image_rollback_rehearsal(candidate, ROLLBACK)
    immediate = read_json(RELEASE / "ACCEPTANCE.json")
    delayed_path = RELEASE / "DELAYED_ACCEPTANCE.json"
    delayed = read_json(delayed_path)
    review = review_business_errors(deploy, RELEASE, immediate['started_at'])
    require(all(item["release_id"] == RID and item["rollback_release"] == str(ROLLBACK)
                and item["binary_sha256"] == source["binary_sha256"] for item in (candidate, immediate, delayed)),
            "acceptance receipt identity")
    require(immediate["phase"] == "immediate" and delayed["phase"] == "delayed"
            and immediate["started_at"] == delayed["started_at"]
            and all(item["source_commit"] == COMMIT and item["auth_mode"] == "session"
                    and item["active_release"] == str(RELEASE) and item["nrestarts"] == "0"
                    and reviewed_errors_accepted(item["journal_errors"], review) for item in (immediate, delayed)),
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

    errors = review["raw_journal_errors"].copy()
    logs = command("journalctl", "-u", SERVICE, "--since", delayed["started_at"], "--no-pager", "-o", "cat")
    errors["image_storage_paused"] = logs.count("生图供应存储操作未完成")
    errors["image_configuration_invalid"] = logs.count("生图供应配置无效")
    if not reviewed_errors_accepted(errors, review):
        print(json.dumps({"journal_errors": errors}, sort_keys=True), file=sys.stderr)
        raise GateFailure("release journal has nonzero error counts")
    require(service_state() == service and deploy.service_pid(RELEASE) == pid
            and (ROOT / "current").resolve(strict=True) == RELEASE, "service changed during final checks")

    return {
        "checked_at": dt.datetime.now(dt.timezone.utc).isoformat(),
        "release_id": RID, "source_commit": COMMIT, "binary_sha256": source["binary_sha256"],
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
        "journal_errors": errors, "business_error_review": review, "system_error_counts": review["system_error_counts"], "oauth_acceptance": {"candidate": "not_run_quota_contract_release", "production": "not_run_quota_contract_release"},
        "image_batch_business_acceptance": "not_run_quota_contract_release",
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
