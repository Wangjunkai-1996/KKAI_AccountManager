"""Temporarily pause automatic supply through its normal versioned API.

Persist the previous switch value before dispatch. A missing/ambiguous response
never authorizes a second mutation or an automatic restore.
"""
import datetime as dt
import json
import os
from pathlib import Path
import sys
import urllib.error
import urllib.request
from auth_ops import admin_request, NoRedirect, open_local

RID = '20261130T092741Z-first-delivery'
BASELINE = '20261130T084500Z-account-cards'
ROOT = Path(__file__).resolve().parent
RECEIPT = ROOT / 'image-release-pause.json'
CURRENT = Path('/opt/openai-login/current')
URL = 'http://127.0.0.1:18082/api/image-supply/settings'


def read():
    with open_local(URL, timeout=10) as response:
        result = json.load(response)
    if (type(result.get('enabled')) is not bool or type(result.get('revision')) is not int
            or result['revision'] < 0 or result.get('configured') is not True or result.get('paused_reason')):
        raise RuntimeError('image configuration is unavailable or independently paused')
    return result


def save(receipt):
    temporary = RECEIPT.with_suffix('.tmp')
    temporary.write_text(json.dumps(receipt, indent=2) + '\n')
    os.chmod(temporary, 0o600)
    temporary.replace(RECEIPT)


def write(enabled, revision):
    request = admin_request(URL)
    request.method = 'PUT'
    request.data = json.dumps({'enabled': enabled, 'expected_revision': revision}).encode()
    request.add_header('Content-Type', 'application/json')
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())
    with opener.open(request, timeout=15) as response:
        return json.load(response)


def matches(settings, enabled, revision):
    return settings['enabled'] is enabled and settings['revision'] == revision


def main(mode):
    current = CURRENT.resolve()
    if mode == 'pause':
        if current.name != BASELINE:
            raise RuntimeError('production baseline changed before pause')
        state = read()
        if RECEIPT.exists():
            receipt = json.loads(RECEIPT.read_text())
            if (receipt.get('release_id') != RID or receipt.get('phase') != 'paused'
                    or not matches(state, False, receipt['paused_revision'])):
                raise RuntimeError('existing pause receipt requires reconciliation; no request replayed')
            return receipt
        receipt = {'release_id': RID, 'baseline_release': BASELINE,
                   'prior_enabled': state['enabled'], 'prior_revision': state['revision'],
                   'paused_revision': state['revision'] + int(state['enabled']),
                   'phase': 'pause_dispatched', 'pause_started_at': dt.datetime.now(dt.timezone.utc).isoformat()}
        save(receipt)
        if state['enabled']:
            result = write(False, state['revision'])
            if not matches(result, False, receipt['paused_revision']):
                raise RuntimeError('pause response revision changed; no automatic restore authorized')
        if not matches(read(), False, receipt['paused_revision']):
            raise RuntimeError('pause readback differs; no automatic restore authorized')
        receipt['phase'] = 'paused'
        receipt['paused_at'] = dt.datetime.now(dt.timezone.utc).isoformat()
        save(receipt)
        return receipt
    if current.name != RID:
        raise RuntimeError('restore requires the intended production release')
    final = json.loads((current / 'FINAL_ACCEPTANCE.json').read_text())
    if final.get('release_id') != RID:
        raise RuntimeError('strict release acceptance has not completed')
    receipt = json.loads(RECEIPT.read_text())
    if receipt.get('release_id') != RID:
        raise RuntimeError('pause receipt belongs to another release')
    state = read()
    if receipt.get('phase') == 'restored':
        if not matches(state, receipt['prior_enabled'], receipt['restored_revision']):
            raise RuntimeError('settings changed after restore; left untouched')
        return receipt
    if receipt.get('phase') != 'paused' or not matches(state, False, receipt['paused_revision']):
        raise RuntimeError('settings or receipt changed since pause; left untouched')
    receipt['phase'] = 'restore_dispatched'
    save(receipt)
    revision = receipt['paused_revision'] + int(receipt['prior_enabled'])
    if receipt['prior_enabled']:
        result = write(True, receipt['paused_revision'])
        if not matches(result, True, revision):
            raise RuntimeError('restore response revision differs; no request replayed')
    if not matches(read(), receipt['prior_enabled'], revision):
        raise RuntimeError('restore readback differs; no request replayed')
    receipt.update(phase='restored', restored_revision=revision, restored_at=dt.datetime.now(dt.timezone.utc).isoformat())
    save(receipt)
    return receipt


if __name__ == '__main__':
    if len(sys.argv) != 2 or sys.argv[1] not in ('pause', 'restore'):
        raise SystemExit('usage: supply-release-pause.py {pause|restore}')
    try:
        print(json.dumps(main(sys.argv[1]), ensure_ascii=False))
    except urllib.error.HTTPError as error:
        raise SystemExit('supply release pause/restore HTTP ' + str(error.code) + '; inspect saved receipt before retry') from None
    except Exception as error:
        raise SystemExit('supply release pause/restore failed: ' + str(error) if isinstance(error, RuntimeError) else 'supply release pause/restore failed: ' + type(error).__name__) from None
