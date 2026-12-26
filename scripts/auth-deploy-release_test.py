#!/usr/bin/env python3
"""Regressions for AUTH release safety gates and redacted error counting."""
import importlib.util
import io
import json
from pathlib import Path
import sqlite3
import tempfile
from types import SimpleNamespace
from unittest.mock import patch

path = Path(__file__).with_name('auth-deploy-release.py')
spec = importlib.util.spec_from_file_location('auth_deploy_release', path)
deploy = importlib.util.module_from_spec(spec)
spec.loader.exec_module(deploy)
real_call = deploy.call
deploy.call = lambda *args, **kwargs: SimpleNamespace(stdout=(
    'OAuth token: 耗时 574ms\n'
    'OAuth failed HTTP 503\n'
    'OAuth failed status=403\n'
    'OAuth HTTP/1.1 401\n'
))
errors = deploy.journal('unused')
assert errors['oauth_5xx'] == errors['oauth_403'] == errors['oauth_401'] == 1, errors
print('PASS: timing ignored; explicit OAuth HTTP errors counted')

with patch('sys.argv', ['deploy', '--release-id', 'test', '--source-commit', 'test', '--binary-sha256', 'test']), \
        patch.object(deploy.os, 'geteuid', return_value=0), patch.object(deploy, 'admin_config'), \
        patch.object(deploy, 'release_lock'), patch.object(deploy, 'deploy') as launch:
    deploy.main()
    args = launch.call_args.args[0]
    assert args.delay_seconds == 60 and not args.skip_independent_inspection
print('PASS: 60-second default retains independent inspection')

deploy.assert_idle({'login': 0, 'recovery': 0})
for counters in ({'login': None}, {'login': 1}, {'image_writes_unresolved': None}):
    try:
        deploy.assert_idle(counters)
    except RuntimeError:
        pass
    else:
        raise AssertionError(f'unsafe task counts accepted: {counters}')
deploy.assert_idle({'image_tasks_running': 0, 'image_writes_unresolved': 2,
                    'durable_image_work': {'unsent_queue': 4, 'readonly_reconciliation': 1}})


def failed_release(counts, fail_start=False, fail_migration=False):
    with tempfile.TemporaryDirectory() as directory:
        root = Path(directory).resolve()
        old, new = root / 'releases' / 'old', root / 'releases' / 'new'
        old.mkdir(parents=True); new.mkdir()
        (root / 'current').symlink_to(old)
        (new / 'openai-login-web').write_bytes(b'test binary')
        acceptance = {'rollback_release': str(old)}
        if fail_migration:
            migration = new / 'auth-reclassify-workspace-events.py'
            migration.write_text('# local fixture')
            acceptance['workspace_migration'] = {'migration_id': 'workspace-reclassification-v1',
                'mode': 'rehearsed', 'script_sha256': deploy.sha(migration)}
            (root / 'accounts.key').write_bytes(b'local-only-key')
        (new / 'CANDIDATE_ACCEPTANCE.json').write_text(json.dumps(acceptance))
        db = root / 'accounts.db'
        with sqlite3.connect(db) as connection:
            connection.execute('CREATE TABLE test(id INTEGER)')
        commands = []

        def call(argv, **kwargs):
            commands.append(argv)
            if fail_start and argv[:2] == ['systemctl', 'start']:
                raise RuntimeError('simulated new release startup failure')
            if fail_migration and '--preview' in argv:
                raise RuntimeError('simulated migration failure')

        argv = ['deploy', '--release-id', 'new', '--source-commit', 'test',
                '--binary-sha256', deploy.sha(new / 'openai-login-web')]
        real_path = Path

        def local_path(value):
            if value == '/var/lib/openai-login/backups':
                return root / 'backups'
            return real_path(value)

        with patch('sys.argv', argv), patch.object(deploy.os, 'geteuid', return_value=0), patch.object(deploy, 'admin_config'), \
                patch.object(deploy, 'ROOT', root), patch.object(deploy, 'DB', db), \
                patch.object(deploy, 'Path', side_effect=local_path), \
                patch.object(deploy, 'counts', side_effect=counts), \
                patch.object(deploy, 'service_pid', return_value=123), \
                patch.object(deploy, 'require_image_rollback_rehearsal'), \
                patch.object(deploy, 'runtime_smoke'), patch.object(deploy, 'wait_service'), \
                patch.object(deploy, 'wait_http'), patch.object(deploy, 'call', side_effect=call):
            try:
                deploy.main()
            except RuntimeError:
                pass
            else:
                raise AssertionError('unsafe deployment was accepted')
        if fail_migration:
            private = root / 'backups' / 'workspace-new'
            assert json.loads((private / 'deployment-failure.json').read_text())['service'] == 'stopped'
            assert (private / 'accounts.key').stat().st_mode & 0o777 == 0o600
            assert (private / 'accounts.key').read_bytes() == (root / 'accounts.key').read_bytes()
        return commands, (root / 'current').resolve().name


commands, active = failed_release([{'image_tasks_running': 0}, {'image_tasks_running': 1}])
assert commands == [] and active == 'old', (commands, active)
commands, active = failed_release([{'image_tasks_running': 0}, {'image_tasks_running': 0}, {'image_tasks_running': 1}])
assert commands == [['systemctl', 'stop', 'openai-login-gateway.socket', 'openai-login-gateway.service'], ['systemctl', 'stop', deploy.SERVICE], ['systemctl', 'start', deploy.SERVICE], ['systemctl', 'start', 'openai-login-gateway.socket']], commands
assert active == 'old', active
commands, active = failed_release([{'login': 0, 'image_writes_unresolved': 2}] * 3, fail_start=True)
assert commands == [['systemctl', 'stop', 'openai-login-gateway.socket', 'openai-login-gateway.service'], ['systemctl', 'stop', deploy.SERVICE], ['systemctl', 'start', deploy.SERVICE]], commands
assert active == 'new', active
print('PASS: unknown/busy counters block; fresh work prevents stop; pre-switch failure restarts; no automatic rollback')

commands, active = failed_release([{'login': 0}] * 3, fail_migration=True)
assert active == 'new' and all(argv[:2] != ['systemctl', 'start'] for argv in commands), commands
print('PASS: migration failure preserves stopped service, new release and private verified key backup')


with tempfile.TemporaryDirectory() as directory:
    root = Path(directory)
    db = root / 'fixture.db'
    with sqlite3.connect(db) as conn:
        conn.execute("CREATE TABLE sub2_imports(state TEXT)")
        conn.execute("INSERT INTO sub2_imports VALUES('cleanup_pending')")
    assert deploy.counts(db)['sub2_imports_active'] == 0
    assert deploy.counts(db)['login_requests_running'] == 0
    with sqlite3.connect(db) as conn:
        conn.executescript("CREATE TABLE login_requests(state TEXT); INSERT INTO login_requests VALUES('running'),('failed');")
    assert deploy.counts(db)['login_requests_running'] == 1
    assert deploy.counts(db)['plan_confirmation_items_active'] == 0
    with sqlite3.connect(db) as conn:
        conn.execute("CREATE TABLE plan_confirmation_items(state TEXT)")
    assert deploy.counts(db)['plan_confirmation_batches_active'] is None
    with sqlite3.connect(db) as conn:
        conn.executescript("""CREATE TABLE plan_confirmation_batches(state TEXT);
            INSERT INTO plan_confirmation_batches VALUES('active'),('stopping'),('completed');
            INSERT INTO plan_confirmation_items VALUES('queued'),('running'),('retry_wait'),('completed');""")
    counters = deploy.counts(db)
    assert (counters['plan_confirmation_batches_active'], counters['plan_confirmation_items_active']) == (2, 3)
print('PASS: legacy and partial schemas, pending cleanups, active and waiting confirmations')


with tempfile.TemporaryDirectory() as directory:
    root = Path(directory)
    db = root / 'accounts.db'
    with sqlite3.connect(db) as conn:
        conn.executescript("""CREATE TABLE accounts(id INTEGER PRIMARY KEY, status TEXT, sub2_policy TEXT,
            password_cipher BLOB, access_token_cipher BLOB, refresh_token_cipher BLOB);
            CREATE TABLE account_lifecycle_events(id INTEGER PRIMARY KEY);""")
    script = path.with_name('auth-reclassify-workspace-events.py').resolve()
    staged = {'mode': 'rehearsed', 'script_sha256': deploy.sha(script)}
    with patch.object(deploy, 'DB', db), patch.object(deploy, 'call', real_call):
        summary = deploy.migrate_workspace(script, root, staged)
        assert set(summary) == {'migration_id','counts','preview_sha256','backup_sha256','applied_at'}
        assert summary['counts'] == {'correct': 0, 'locked': 0, 'isolate_bindings': 0}
        replay = dict(staged, mode='already_applied', **summary)
        assert deploy.migrate_workspace(script, root, replay) == summary
        try:
            deploy.migrate_workspace(script, root, dict(replay, backup_sha256='f'*64))
        except RuntimeError:
            pass
        else:
            raise AssertionError('accepted a changed staged receipt')
print('PASS: offline SQLite migration, redacted receipt, already-applied stage and mismatched receipt')


def public_probe(statuses=(303, 200, 401), challenge=False):
    replies = []
    for status, body in zip(statuses, (b'', b'autocomplete="current-password"', b'{"code":"admin_auth_required"}')):
        reply = io.BytesIO(body)
        reply.code = status
        reply.headers = {'Location': '/login'}
        if challenge:
            reply.headers['WWW-Authenticate'] = 'Basic realm="legacy"'
        replies.append(reply)
    opener = SimpleNamespace(open=lambda *args, **kwargs: replies.pop(0))
    with patch.object(deploy, 'admin_config', return_value={'origin': 'https://auth.example.com'}), \
            patch.object(deploy.urllib.request, 'build_opener', return_value=opener):
        return deploy.public_session_guard()


assert public_probe() == '401'
for arguments in ({'statuses': (403, 200, 401)}, {'statuses': (303, 200, 200)}, {'challenge': True}):
    try:
        public_probe(**arguments)
    except RuntimeError:
        pass
    else:
        raise AssertionError('invalid public session boundary accepted')
print('PASS: public session gate requires login redirect, native form and protected API without Basic challenge')

stamp = "2026-11-30T02:03:04.123456789Z"
inspection = dict(destination="fixture", attempt_seq=0, complete_seq=0, complete=False, counts=None)
complete_inspection = dict(inspection, attempt_seq=1, complete_seq=1, complete=True,
                           counts=dict(total=2, errors=1, classified=0, unverified=1))
baseline = dict(inspection=inspection, auto_recovery_enabled=True, running=True, blocked_reason="", monitor_instance="fixture",
                scan_seq=0, last_scan=None, last_scan_at=None, last_effective_seq=0, last_effective_at=None)
empty = dict(outcome="empty", targets=0, fresh=0, unknown=0, unattempted=0, changed=0,
             checks_submitted=0, checks_deferred_busy=0)
first = dict(baseline, inspection=complete_inspection, scan_seq=1, last_scan=empty, last_scan_at=stamp, last_effective_seq=1, last_effective_at=stamp)
partial = dict(first, inspection=dict(complete_inspection, attempt_seq=2, complete_seq=2), scan_seq=2, last_effective_seq=2, last_scan=dict(empty, outcome="partial", targets=5, fresh=1,
                                                                     unknown=1, unattempted=1, changed=2))
failed = dict(first, scan_seq=2, last_scan=dict(empty, outcome="failed", targets=2, fresh=2))
unknown = dict(first, scan_seq=2, last_scan=dict(empty, outcome="partial", targets=1, unknown=1))
deploy.check_monitor_snapshot(baseline)
assert deploy.monitor_advanced(first, baseline)
assert deploy.monitor_advanced(partial, first)
assert not deploy.monitor_advanced(first, first)
assert not deploy.monitor_advanced(failed, baseline)
assert not deploy.monitor_advanced(unknown, first)
for invalid in (
    dict(first, monitor_instance="replacement"), dict(first, blocked_reason="storage blocked"),
    {k: v for k, v in first.items() if k != "last_effective_seq"}, dict(first, scan_seq=True),
    dict(first, last_effective_at=None), dict(failed, last_effective_seq=2), dict(unknown, last_effective_seq=2),
    dict(first, last_scan=dict(empty, targets=1)), dict(first, last_scan=dict(empty, outcome="complete")),
):
    try:
        deploy.monitor_advanced(invalid, baseline)
    except RuntimeError:
        pass
    else:
        raise AssertionError(f"invalid snapshot accepted: {invalid}")


def poll_fixture(snapshots, expect_success, deadline=135):
    now = 0
    responses = iter(snapshots)
    def advance(seconds):
        nonlocal now
        now += seconds
    def read(timeout):
        assert 0 < timeout <= min(8, deadline - now)
        advance(timeout / 2)
        return next(responses, baseline)
    with patch.object(deploy.time, "monotonic", side_effect=lambda: now), \
            patch.object(deploy.time, "sleep", side_effect=advance), patch.object(deploy, "read_monitor_settings", side_effect=read):
        try:
            deploy.wait_monitor_progress(baseline)
        except RuntimeError:
            assert not expect_success and now == deadline
        else:
            assert expect_success and now < deadline
    return now


poll_fixture([baseline, first], True)
poll_fixture([baseline], False)
pages = [dict(first, scan_seq=n, last_effective_seq=n,
              inspection=dict(inspection, attempt_seq=n)) for n in range(1, 7)]
finished = dict(first, scan_seq=5, last_effective_seq=5,
                inspection=dict(complete_inspection, attempt_seq=5, complete_seq=5))
assert poll_fixture([p for p in pages[:4] for _ in range(6)] + [finished], True, 270) > 135
poll_fixture([pages[0]] * 30, False, 139)
poll_fixture([p for p in pages for _ in range(6)], False, 270)
print("PASS: fresh progress, valid empty and partial rounds, latest failures, restart, missing fields and polling deadline")


stale = dict(complete_inspection, attempt_seq=2, complete=False, counts=None)
assert not deploy.monitor_advanced(dict(first, inspection=stale), baseline)
for broken in [dict(stale, counts={"errors": 0}), dict(complete_inspection, destination="replacement"),
               dict(complete_inspection, counts={"errors": 0}), dict(complete_inspection, complete_seq=2)]:
    try:
        deploy.monitor_advanced(dict(first, inspection=broken), baseline)
    except RuntimeError:
        pass
    else:
        raise AssertionError("unknown/contradictory inventory passed")
print("PASS: stale, unknown, destination changes and inconsistent counts block inspection acceptance")


manifest = dict(destination="fixture", attempt_seq=1, complete_seq=1, complete=True,
                remote_ids=[1, 2], error_ids=[1], finding_ids=[1])
next_manifest = dict(manifest, attempt_seq=2, complete_seq=2)
with patch.object(deploy, "service_pid", return_value=123), patch.object(deploy, "proc_env", return_value={}), \
        patch.object(deploy, "remote_reader", return_value=("fixture", None)), \
        patch.object(deploy, "read_remote_ids", return_value=({1, 2}, {1})), \
        patch.object(deploy, "json_get", side_effect=[(200, manifest), (200, next_manifest)]), \
        patch.object(deploy, "read_monitor_settings", side_effect=[partial, partial]) as settings_read, \
        patch.object(deploy.time, "sleep"):
    settings, proof = deploy.verify_inventory("fixture-release", baseline)
    assert settings == partial and proof["complete_seq"] == 2 and settings_read.call_count == 2

quick_evidence = {"recovery_settings": dict(first, inspection=stale), "phase": "delayed"}
for journal_errors, nrestarts in (({"oauth_5xx": 0}, "0\n"), ({"oauth_5xx": 1}, "0\n"), ({"oauth_5xx": 0}, "1\n")):
    delayed = quick_evidence.copy()
    with patch.object(deploy, "verify_inventory", return_value=(settings, proof)) as verify, \
            patch.object(deploy, "journal", return_value=journal_errors) as journal_read, \
            patch.object(deploy.subprocess, "check_output", return_value=nrestarts) as service_read:
        if nrestarts.strip() == "0" and not any(journal_errors.values()):
            deploy.finish_delayed_inspection(delayed, "fixture-release", baseline, stamp)
            assert delayed == dict(quick_evidence, recovery_settings=settings, independent_inspection=proof,
                                   journal_errors=journal_errors, nrestarts="0")
        else:
            try:
                deploy.finish_delayed_inspection(delayed, "fixture-release", baseline, stamp)
            except RuntimeError:
                assert delayed == quick_evidence
            else:
                raise AssertionError("delayed evidence accepted a restart or journal error")
        verify.assert_called_once_with("fixture-release", baseline)
        journal_read.assert_called_once_with(stamp)
        service_read.assert_called_once_with(["systemctl", "show", "-p", "NRestarts", "--value", deploy.SERVICE], text=True)
print("PASS: delayed evidence uses the independently matched complete generation and rechecks service errors")

delayed = quick_evidence.copy()
with patch.object(deploy, "read_monitor_settings", return_value=first) as settings_read, \
        patch.object(deploy, "monitor_advanced", return_value=True) as progress_check, \
        patch.object(deploy, "verify_inventory") as verify, \
        patch.object(deploy, "journal", return_value={"oauth_5xx": 0}), \
        patch.object(deploy.subprocess, "check_output", return_value="0\n"):
    deploy.finish_delayed_inspection(delayed, "fixture-release", baseline, stamp, skip_independent=True)
    assert delayed["recovery_settings"] == first
    assert delayed["independent_inspection"] == {"skipped": True, "reason": "release_scope"}
    settings_read.assert_called_once_with()
    progress_check.assert_called_once_with(first, baseline)
    verify.assert_not_called()
print("PASS: release-scoped deployment skips unrelated full inventory comparison and keeps monitor checks")


with tempfile.TemporaryDirectory() as directory:
    path = Path(directory) / "inspection.db"
    with sqlite3.connect(path) as conn:
        conn.execute("CREATE TABLE sub2_inspection_findings(current INTEGER, task_state TEXT)")
        assert deploy.counts(path)["inspection_active"] is None
        conn.execute("ALTER TABLE sub2_inspection_findings ADD COLUMN operation_state TEXT")
        conn.executemany("INSERT INTO sub2_inspection_findings VALUES(?,?,?)", [
            (0, "pending", "unknown"), (1, "running", ""), (1, "unverified", ""), (0, "pending", "dispatched")])
        conn.commit()
    assert deploy.counts(path)["inspection_active"] == 3
    assert deploy.counts(path)["inspection_retirement_inflight"] == 0
    with sqlite3.connect(path) as conn:
        conn.execute("CREATE TABLE sub2_inspection_retirements(phase TEXT, next_at INTEGER)")
        conn.executemany("INSERT INTO sub2_inspection_retirements VALUES(?,unixepoch('now')*1000+?)", [
            ("pending", 60000), ("pause_dispatched", 60000), ("delete_dispatched", 60000),
            ("delete_dispatched", -60000), ("review_required", 60000), ("completed", 0)])
    assert deploy.counts(path)["inspection_retirement_inflight"] == 2
print("PASS: retirement dispatch blocks switching; durable idle intentions survive restart")

with tempfile.TemporaryDirectory() as directory:
    path = Path(directory) / "image.db"
    with sqlite3.connect(path) as conn:
        conn.execute("CREATE TABLE account_credential_repairs(state TEXT)")
        conn.commit()
        assert deploy.counts(path)["image_tasks_running"] == 0
        conn.execute("CREATE TABLE image_bindings(id INTEGER, accepted_revision INTEGER)")
        conn.commit()
        assert deploy.counts(path)["image_writes_unresolved"] is None
        conn.executescript("""CREATE TABLE image_tasks(binding_id INTEGER, managed_revision INTEGER, state TEXT, sent INTEGER);
            INSERT INTO account_credential_repairs VALUES('checking'),('retry_wait'),('image_queued'),('image_waiting_receipt');
            INSERT INTO image_bindings VALUES(1,3),(2,0);
            INSERT INTO image_tasks VALUES(1,4,'running',0),(1,3,'retry_wait',1),
                (1,2,'superseded_pending',1),(2,1,'superseded_pending',1),
                (2,2,'superseded_pending',0),(1,1,'queued',0),(2,1,'retry_wait',0),
                (1,2,'done',1),(1,1,'receipt',0);""")
    report = deploy.counts(path)
    assert (report["repairs_active"], report["image_tasks_running"], report["image_writes_unresolved"]) == (1, 1, 2)
    assert report["durable_image_work"] == {"unsent_queue": 2, "readonly_reconciliation": 2, "credential_repairs": 2}
    with sqlite3.connect(path) as conn:
        conn.execute("ALTER TABLE image_bindings RENAME COLUMN accepted_revision TO invalid_column")
    report = deploy.counts(path)
    assert report["image_writes_unresolved"] is None
    assert report["durable_image_work"]["readonly_reconciliation"] is None
print("PASS: image counters, durable work, and SQL failures remain visible")

with tempfile.TemporaryDirectory() as directory:
    old = Path(directory)
    (old / "openai-login-web").write_bytes(b"actual legacy binary fixture")
    proof = {"behavior": {"mode": "image_disabled_direct_accounts_read_only",
        "binary_sha256": deploy.sha(old / "openai-login-web"), "protected_state_unchanged": True,
        "ordinary_credential_http": 200, "ordinary_credential_revision": 1,
        "direct_credential_http": [503, 503, 503]},
        "process": {"image_integration_disabled": True, "sub2_integration_disabled": True},
        "upgrade_after_explicit_release": {"status": "ready", "database_ready": True}}
    deploy.require_image_rollback_rehearsal({"rollback_compatibility": proof}, old)
    for section, key, value in (("behavior", "binary_sha256", "0" * 64),
            ("behavior", "direct_credential_http", [200, 503, 503]),
            ("behavior", "protected_state_unchanged", False),
            ("process", "image_integration_disabled", False),
            ("upgrade_after_explicit_release", "database_ready", False)):
        changed = json.loads(json.dumps(proof))
        changed[section][key] = value
        try:
            deploy.require_image_rollback_rehearsal({"rollback_compatibility": changed}, old)
        except RuntimeError:
            pass
        else:
            raise AssertionError("unsafe legacy rollback evidence accepted")
print("PASS: rollback proof binds the actual legacy binary, frozen writes and explicit re-upgrade")

with tempfile.TemporaryDirectory() as directory:
    path = Path(directory) / "activation.db"
    with sqlite3.connect(path) as db:
        db.execute("CREATE TABLE plus_activation_settings(enabled INTEGER)")
        assert deploy.counts(path)["plus_activation_enabled"] is None
        db.executescript("""
            CREATE TABLE plus_activation_targets(lease_until_ms INTEGER);
            CREATE TABLE plus_activation_cycles(intent_ms INTEGER);
            CREATE TABLE plus_activation_events(id INTEGER);
            INSERT INTO plus_activation_settings VALUES(1);
            INSERT INTO plus_activation_targets VALUES(1),((unixepoch('now')+60)*1000);
            INSERT INTO plus_activation_cycles VALUES(1);
        """)
        for key in ("plus_activation_enabled", "plus_activation_inflight"):
            assert deploy.counts(path)[key] == 1
            try:
                deploy.assert_idle({key: 1})
            except RuntimeError:
                pass
            else:
                raise AssertionError(key)
        db.executescript("UPDATE plus_activation_settings SET enabled=0; UPDATE plus_activation_targets SET lease_until_ms=0;")
        report = deploy.counts(path)
        assert report["plus_activation_enabled"] == report["plus_activation_inflight"] == 0
print("PASS: activation must be disabled and drained, pending intents are retained")

def page_progress(round_seq, page, total=10):
    attempt = round_seq + page - 1
    return dict(attempt_seq=attempt, round_seq=round_seq, completed_pages=page,
                total_pages=total, completed_rows=page * 100, total_rows=total * 100, last_progress_at=stamp)


def poll_pages(mode):
    now = 0
    def sleep(seconds):
        nonlocal now
        now += seconds
    def read(timeout):
        page = min(10, int(now // 60) + 1)
        if mode == "stalled":
            page = 1
        progress = page_progress(1, page)
        if mode == "restarting":
            progress = page_progress(int(now // 60) + 1, 1)
        complete = mode == "complete" and page == 10
        info = dict(inspection, attempt_seq=progress["attempt_seq"], progress=progress)
        if complete:
            info.update(complete=True, complete_seq=progress["attempt_seq"],
                        counts=dict(total=1000, errors=0, classified=0, unverified=0))
        return dict(first, inspection=info)
    with patch.object(deploy.time, "monotonic", side_effect=lambda: now), \
            patch.object(deploy.time, "sleep", side_effect=sleep), patch.object(deploy, "read_monitor_settings", side_effect=read):
        try:
            deploy.wait_monitor_progress(baseline)
        except RuntimeError:
            assert mode != "complete"
        else:
            assert mode == "complete"
    return now


assert poll_pages("complete") == 540
assert poll_pages("stalled") == 135
assert poll_pages("restarting") == 900
for invalid in (dict(page_progress(1, 1), attempt_seq=2),
                dict(page_progress(1, 1), completed_pages=11),
                dict(page_progress(1, 1), completed_rows=-1),
                dict(page_progress(1, 1), last_progress_at=None)):
    try:
        deploy.inspection_progress(dict(inspection, attempt_seq=1, progress=invalid))
    except RuntimeError:
        pass
    else:
        raise AssertionError("invalid page progress accepted")
print("PASS: long progressing inventory, stalled pages, repeated restarts, hard limit and invalid progress")
