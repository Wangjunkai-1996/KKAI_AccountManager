import collections
import datetime as dt
import fcntl
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import sqlite3
import subprocess
import sys
import tarfile
import time

RID = '20261130T092741Z-first-delivery'
BASELINE = '20261130T084500Z-account-cards'
COMMIT = '1ce36d901593fa37059952c10f4cf2481f9483bc'
BINARY_SHA = '7fab8f50364fd949a444c67905071f6a0f804655c55ae04d86db2d623efc4cae'
root = Path('/opt/openai-login')
release = root / 'releases' / RID
operations = release / 'operations'
lock = (root / '.image-diag-operation.lock').open('a')
fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
assert (root / 'current').resolve().name == BASELINE
source = json.loads((release / 'SOURCE.json').read_text())
assert source['source_commit'] == COMMIT and source['binary_sha256'] == BINARY_SHA
assert hashlib.sha256((release / 'openai-login-web').read_bytes()).hexdigest() == BINARY_SHA
for name, expected in source['operations'].items():
    assert hashlib.sha256((operations / name).read_bytes()).hexdigest() == expected, name
candidate = json.loads((release / 'CANDIDATE_ACCEPTANCE.json').read_text())
assert Path(candidate['rollback_release']).name == BASELINE
login = json.loads((release / 'CANDIDATE_LOGIN_ACCEPTANCE.json').read_text())
assert login['phase'] == 'candidate' and login['account_id'] == 2305 and login['auto_deliver'] is False
assert all(login.get(key) is True for key in ('success', 'new_successful_attempt', 'tokens_persisted', 'sub2_import_count_unchanged'))
sys.path.insert(0, str(operations))
spec = importlib.util.spec_from_file_location('release_wrapper', operations / 'deploy-free-auto.py')
wrapper = importlib.util.module_from_spec(spec)
spec.loader.exec_module(wrapper)
deploy = wrapper.deploy
env = {**os.environ, 'PYTHONUNBUFFERED': '1'}
live_env = deploy.proc_env(deploy.service_pid(root / 'releases' / BASELINE))
env['OPENAI_LOGIN_ADMIN_CONFIG'] = live_env['OPENAI_LOGIN_ADMIN_CONFIG']
os.environ['OPENAI_LOGIN_ADMIN_CONFIG'] = env['OPENAI_LOGIN_ADMIN_CONFIG']
os.chdir(operations)

def run(args, timeout):
    subprocess.run([sys.executable, '-u'] + args, check=True, env=env, timeout=timeout)

def read_settings():
    from auth_ops import open_local
    with open_local('http://127.0.0.1:18082/api/image-supply/settings', timeout=10) as response:
        return json.load(response)

def verify_delivery():
    assert (root / 'current').resolve() == release
    with sqlite3.connect('file:/var/lib/openai-login/data/accounts.db?mode=ro', uri=True) as db:
        db.row_factory = sqlite3.Row
        db.execute('BEGIN')
        pending_imports = db.execute("SELECT count(*) FROM sub2_imports WHERE state IN ('sending','confirming','unknown')").fetchone()[0]
        # Check every delivery, including old revisions and rows without an import.
        pending_deliveries = db.execute("""SELECT count(*) FROM account_deliveries d
            WHERE d.state NOT IN ('completed','canceled')
              AND (d.reconcile_only=1 OR (d.import_credential_version>0 AND d.import_credential_version<>d.credential_version))
              AND NOT EXISTS (SELECT 1 FROM account_recovery_tasks r
                WHERE r.delivery_id=d.id AND r.account_id=d.account_id AND r.destination_key=d.destination_key AND r.state='completed')""").fetchone()[0]
        unresolved = [dict(row) for row in db.execute("""SELECT d.id,d.account_id,d.state,d.error_code,d.reconcile_only
            FROM account_deliveries d
            WHERE d.id=(SELECT max(id) FROM account_deliveries WHERE account_id=d.account_id AND destination_key=d.destination_key)
              AND d.state NOT IN ('completed','canceled')
              AND NOT EXISTS (SELECT 1 FROM account_recovery_tasks r
                WHERE r.delivery_id=d.id AND r.account_id=d.account_id AND r.destination_key=d.destination_key AND r.state='completed')""")]
        original = [dict(row) for row in db.execute("SELECT account_id,state,sub2_account_id FROM sub2_imports WHERE account_id=2502")]
        states = dict(db.execute('SELECT state,count(*) FROM account_deliveries GROUP BY state').fetchall())
        with tarfile.open(release / 'source.tar') as archive:
            sql = archive.extractfile('docs/sub2-delivery-inventory.sql').read().decode()
        inventory = [dict(row) for row in db.execute(sql)]
        (release / 'DELIVERY_INVENTORY.json').write_text(json.dumps(inventory, indent=2) + '\n')
        assert pending_imports == pending_deliveries == 0, 'unresolved delivery operation prevents rollback readiness'
        assert any(row['state'] == 'imported' and row['sub2_account_id'] == 17653 for row in original), 'original account binding changed'
    from auth_ops import open_local
    with open_local('http://127.0.0.1:18082/api/history?page=1&page_size=1', timeout=10) as response:
        history = json.load(response)
    metrics = history.get('delivery_scheduler')
    assert isinstance(metrics, dict) and all(type(metrics.get(key)) is int for key in ('gate_waits', 'gate_wait_ms'))
    result = {'release_id': RID, 'checked_at': dt.datetime.now(dt.timezone.utc).isoformat(),
              'pending_import_operations': pending_imports, 'pending_all_delivery_revisions': pending_deliveries,
              'latest_unresolved_deliveries': unresolved, 'delivery_states': states, 'original_account': original,
              'inventory_next_actions': dict(collections.Counter(row['next_action'] for row in inventory)),
              'scheduler': metrics, 'oldest_due_delivery_wait_ms': history.get('oldest_due_delivery_wait_ms', 0),
              'new_paid_first_creation_production_sample': 'not_executed'}
    (release / 'DELIVERY_ACCEPTANCE.json').write_text(json.dumps(result, indent=2) + '\n')
    print(json.dumps(result), flush=True)

run(['supply-release-pause.py', 'pause'], 30)
deadline = time.monotonic() + 180
while True:
    inflight = wrapper.counts(deploy.DB)
    with sqlite3.connect('file:' + str(deploy.DB) + '?mode=ro', uri=True) as db:
        inflight['unknown_import_operations'] = db.execute("SELECT count(*) FROM sub2_imports WHERE state='unknown'").fetchone()[0]
    assert all(type(value) is int for value in inflight.values()), 'incomplete drain counters'
    if not any(inflight.values()):
        break
    print(json.dumps({'draining': {key: value for key, value in inflight.items() if value}}), flush=True)
    if time.monotonic() >= deadline:
        raise RuntimeError('in-flight work did not drain; production version unchanged')
    time.sleep(5)
run(['deploy-free-auto.py', '--release-id', RID, '--source-commit', COMMIT, '--binary-sha256', BINARY_SHA,
     '--auth-mode', 'session', '--delay-seconds', '60'], 1200)
run(['release-smoke.py', '--release-id', RID, '--phase', 'production', '--account-id', '2305', '--proxy', 'direct'], 240)
run(['post-login-check.py'], 180)
verify_delivery()
run(['final-check.py'], 180)
before_restore = read_settings()
run(['supply-release-pause.py', 'restore'], 30)
receipt = json.loads((operations / 'image-release-pause.json').read_text())
restored_at = dt.datetime.fromisoformat(receipt['restored_at'])
previous_reconciled_at = dt.datetime.fromisoformat(before_restore['last_reconciled_at'].replace('Z', '+00:00'))
deadline = time.monotonic() + 135
while True:
    settings = read_settings()
    assert settings['enabled'] is receipt['prior_enabled'] and settings['revision'] == receipt['restored_revision']
    last = settings['last_reconciled_at']
    reconciled_at = dt.datetime.fromisoformat(last.replace('Z', '+00:00'))
    if reconciled_at > previous_reconciled_at and reconciled_at >= restored_at:
        break
    if time.monotonic() >= deadline:
        raise RuntimeError('no fresh supply reconciliation after restore')
    time.sleep(5)
(release / 'SUPPLY_RESTORED_ACCEPTANCE.json').write_text(json.dumps({
    'release_id': RID, 'enabled': settings['enabled'], 'revision': settings['revision'],
    'restored_at': receipt['restored_at'], 'last_reconciled_at': last,
    'previous_last_reconciled_at': before_restore['last_reconciled_at']}, indent=2) + '\n')
verify_delivery()
run(['final-check.py'], 180)
print('FIRST_DELIVERY_RELEASE_COMPLETE', flush=True)
