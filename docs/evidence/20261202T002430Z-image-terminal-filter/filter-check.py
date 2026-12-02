import datetime
import importlib.util
import json
import os
import sqlite3
import sys
from pathlib import Path
from urllib.parse import urlencode

RID = '20261202T002430Z-image-terminal-filter'
release = Path('/opt/openai-login/releases') / RID
assert Path('/opt/openai-login/current').resolve() == release
sys.path.insert(0, str(release / 'operations'))
spec = importlib.util.spec_from_file_location('deploy', release / 'operations/auth-deploy-release.py')
deploy = importlib.util.module_from_spec(spec)
spec.loader.exec_module(deploy)
env = deploy.proc_env(deploy.service_pid(release))
os.environ['OPENAI_LOGIN_ADMIN_CONFIG'] = env['OPENAI_LOGIN_ADMIN_CONFIG']
from auth_ops import open_local

expected_ids = {2501,2502,2497,2303,2363,2325,2307,2305,2428,2444,2221,1834}

def listing(**filters):
    with open_local('http://127.0.0.1:18082/api/image-supply/accounts?' + urlencode({'view': 'bindings', 'page_size': 100, **filters})) as response:
        return json.load(response)

first = listing()
visible_ids = {row['account_id'] for row in first['rows']}
for page in range(2, (first['total'] + 99) // 100 + 1):
    other = listing(page=page)
    assert other['total'] == first['total']
    visible_ids.update(row['account_id'] for row in other['rows'])
assert len(visible_ids) == first['total'] == first['overview']['bindings']
assert first['overview']['bindings_auth_free'] + first['overview']['bindings_direct_image'] == first['total']
assert expected_ids.isdisjoint(visible_ids)
for account_id in sorted(expected_ids):
    result = listing(q=account_id)
    assert result['total'] == 0 and result['rows'] == []
for order in ('last_used_desc', 'quota_asc', 'quota_desc', 'generated_asc', 'generated_desc'):
    result = listing(sort=order)
    assert result['total'] == first['total']
    assert expected_ids.isdisjoint(row['account_id'] for row in result['rows'])

with sqlite3.connect('file:/var/lib/openai-login/data/accounts.db?mode=ro', uri=True, timeout=4) as db:
    db.execute('PRAGMA query_only=ON')
    db.execute('BEGIN')
    rows = db.execute("""SELECT b.auth_account_id,json_extract(b.remote_json,'$.successful_images_total')
      FROM image_bindings b JOIN accounts a ON a.id=b.auth_account_id
      WHERE b.state='removed' AND (a.status IN ('deleted','deactivated','deleted_or_deactivated')
          OR a.sub2_policy='official_unavailable')""").fetchall()
    retired = {row[0]: row[1] for row in rows}
    assert expected_ids <= retired.keys()
    assert all(type(retired[account_id]) is int and retired[account_id] > 0 for account_id in expected_ids)
report = {
    'release_id': RID,
    'checked_at': datetime.datetime.now(datetime.timezone.utc).isoformat(),
    'screenshot_accounts_checked': sorted(expected_ids),
    'screenshot_accounts_absent_from_list_and_search': True,
    'sorting_and_pagination_checked': True,
    'list_total_matches_overview': True,
    'visible_bindings': first['total'],
    'ready': first['overview']['ready'],
    'screenshot_account_history_retained': True,
    'screenshot_accounts_generated_images': sum(retired[account_id] for account_id in expected_ids),
    'lifetime_generated_images': first['overview']['generated_images'],
}
(release / 'TERMINAL_FILTER_ACCEPTANCE.json').write_text(json.dumps(report, indent=2) + '\n')
print(json.dumps(report))
