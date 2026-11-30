expected = {'release_id': '20261130T143549Z-image-batch-login', 'baseline_release': '20261130T142244Z-inspection-hardening', 'baseline_source_fingerprint': '21f874e9587b9ced61248e173c59c93c10a597ec44bafd1ec90dc1ba395f6155', 'source_commit': 'd5ed1a966baf8a3a2391e304ab77fa4baff90c14', 'binary_sha256': 'e7e794545fc0001be9e14fad90cc9f3c58c0b00273e733e316bbac3f103b0bf4', 'smoke_sha256': '4204deb1ccb72ac786a44e8275c44968e7c13d9fccdf7a4b8016e47970a06575', 'source_archive_sha256': 'b35bbd123dec0e295e994af38695989844366d6a2ba1a095ed990f5620ccf71a', 'assets': {'/': 'e46b1f86b6f2aa047ef9d8434ffbebcfcafc7eb63c85c4ce6576206ee0cda40c', '/api/account-checks.js': 'b5e933edc2ae7606dc79136ba294a88adb4f7d236551c78ee5b7d1484abe139e', '/api/client.js': 'ed06be9c4f2985403e4fe4cc717aa795411f1f3df1702535d9544a20cd8af967', '/api/free-accounts.js': '525f695ef2f05e4e753bd8ebc7fa025a9bcf9a51d4180d867aa18cdfcdee4520', '/api/free-image-supply.js': '3fbd27b8f958204fa06d6ff53d97e643402470b25c439ebdab1dca0a8c58b66e', '/api/image-batch-login.js': 'c327c45bf0863d8c02a260d79d5e249db5e90c2bc938ad5a5cd6b88d96900141', '/api/image-supply-quota.js': '0470191352bfcd501ee125bfd2ff2f55d9a70f18a97aafa712dd036599e83ba4'}, 'operations': {'auth_inspection_gate.py': '707d8397c60288c62b59b5a06d0f38f9a48af9d02a732fee9516d487658e754a', 'auth_image_rollback.py': 'c090e899543ad800bc9174cddc19effcfe1db64c514ad3f551bc9a4aef9e6579', 'auth-deploy-release.py': '2e1d4a60952001b5b2762c12d1c927fab0c4ddeb1bf2f568ef7dff4742e18771', 'auth-reclassify-workspace-events.py': '357091c073300d57c12725acf9f0bd78863bfd3a9318c72996a502370cef27ac', 'auth-stage-release.py': '7d73a92f23fa0af144b30f27f03ef16bf5fc565b3e6ddd92666d2d99b28c3cb4', 'auth-free-release-check.py': '8f3d4aa1bfb57c1a62d60db534350f75feeb4f99e2960142635a2a838043c694', 'auth_ops.py': '87087b0811dfe20761aa96c30b9dc435bec61f2d7fd670d034074a48085f9038', 'final-check.py': 'f258ecfd01173f10637baf0212e4c50dd5546f4f17c8d0be7899bb4543ff44e1'}, 'source_fingerprint': '5dd21cae7275364ee98550397384823ca3b14c7b7c3fe1a9751d926fdcd4b3ab'}
import fcntl
import hashlib
import importlib.util
import json
import os
import sqlite3
import sys
import time
from pathlib import Path

root = Path('/opt/openai-login')
release = root / 'releases' / expected['release_id']
base = root / 'releases' / expected['baseline_release']
ops = release / 'operations'
lock = (root / '.image-diag-operation.lock').open('a')
fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
assert (root / 'current').resolve() == base
def read_json(path):
    return json.loads(path.read_text())
def digest(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()
assert read_json(release / 'SOURCE.json') == expected
assert digest(release / 'openai-login-web') == expected['binary_sha256']
assert digest(release / 'source.tar') == expected['source_archive_sha256']
assert {p.name: digest(p) for p in ops.glob('*.py')} == expected['operations']
candidate = read_json(release / 'CANDIDATE_ACCEPTANCE.json')
assert candidate['rollback_release'] == str(base)
assert candidate['workspace_migration']['mode'] == 'already_applied'
assert read_json(release / 'CANDIDATE_FREE_ACCEPTANCE.json')['asset_sha256'] == expected['assets']
sys.dont_write_bytecode = True
sys.path.insert(0, str(ops))
path = ops / 'auth-deploy-release.py'
spec = importlib.util.spec_from_file_location('deploy', path)
deploy = importlib.util.module_from_spec(spec)
spec.loader.exec_module(deploy)
live_env = deploy.proc_env(deploy.service_pid(base))
os.environ['OPENAI_LOGIN_ADMIN_CONFIG'] = live_env['OPENAI_LOGIN_ADMIN_CONFIG']

base_counts = deploy.counts
def guard_counts(p):
    counts = base_counts(p)
    with sqlite3.connect(p.as_uri() + '?mode=ro', uri=True, timeout=4) as db:
        db.execute('BEGIN')
        counts['unknown_import_operations'] = db.execute(
            "SELECT count(*) FROM sub2_imports WHERE state='unknown'").fetchone()[0]
        counts['unresolved_delivery_writes'] = db.execute("""SELECT count(*) FROM account_deliveries d
            WHERE d.state NOT IN ('completed','canceled')
              AND (d.reconcile_only=1 OR (d.import_credential_version>0 AND d.import_credential_version<>d.credential_version))
              AND NOT EXISTS (SELECT 1 FROM account_recovery_tasks r
                WHERE r.delivery_id=d.id AND r.account_id=d.account_id AND r.destination_key=d.destination_key AND r.state='completed')""").fetchone()[0]
    return counts
deploy.counts = guard_counts
deadline = time.monotonic() + 90
while True:
    counts = deploy.counts(deploy.DB)
    try:
        deploy.assert_idle(counts)
        print(json.dumps({'pre_switch': counts}), flush=True)
        break
    except RuntimeError as err:
        print(str(err), flush=True)
        if time.monotonic() >= deadline:
            raise
        time.sleep(5)
sys.argv = [str(path), '--release-id', expected['release_id'], '--source-commit', expected['source_commit'],
            '--binary-sha256', expected['binary_sha256'], '--delay-seconds', '60', '--auth-mode', 'session']
deploy.main()
