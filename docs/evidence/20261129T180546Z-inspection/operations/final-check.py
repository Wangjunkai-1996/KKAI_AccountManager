"""Read-only release checks with counts and identifiers only."""
import collections
import datetime as dt
import hashlib
import importlib.util
import json
from pathlib import Path
import re
import sqlite3
import subprocess
from auth_ops import open_local

release=Path('/opt/openai-login/releases/20261129T180546Z-inspection')
assert Path('/opt/openai-login/current').resolve()==release
meta=json.loads((release/'SOURCE.json').read_text())
acceptance=json.loads((release/'DELAYED_ACCEPTANCE.json').read_text())
baseline=json.loads((release/'operations/baseline.json').read_text())

def read(route):
    with open_local('http://127.0.0.1:18082'+route,timeout=15) as response:
        assert response.status==200
        return response.read()

def data(route):
    return json.loads(read(route))

assert '/api/client.js' in meta['assets']
for route, expected in meta['assets'].items():
    body=read(route)
    assert hashlib.sha256(body).hexdigest()==expected, route

settings=data('/api/image-supply/settings')
listing=data('/api/image-supply/accounts?view=bindings&page_size=100')
assert listing['total']>=len(listing['rows'])
assert settings['enabled']==baseline['settings']['enabled']
assert settings['configured']==baseline['settings']['configured'] and not settings['paused_reason']
assert settings['last_reconciled_at']>baseline['settings']['last_reconciled_at']
binding_states=collections.Counter(row['image_supply']['state'] for row in listing['rows'])
issue_reasons=collections.Counter(row['image_supply']['reason'] for row in listing['rows'] if row['image_supply']['state'] in ('review_required','retry_wait','reauth_required'))
assert hashlib.sha256((release/'openai-login-web').read_bytes()).hexdigest()==meta['binary_sha256']
rollback=Path(acceptance['rollback_release'])
assert all((rollback/name).is_file() for name in ('openai-login-web','node','verify-runtime.sh','kkai-auth-login-smoke'))
assert (rollback/'driver/package/cli.js').is_file()
key_backup=Path('/var/lib/openai-login/backups')/('workspace-'+release.name)/'accounts.key'
assert key_backup.is_file() and key_backup.stat().st_mode & 0o777 == 0o600
backup=Path('/var/lib/openai-login/backups/accounts-before-'+release.name+'.db')
assert backup.stat().st_mode & 0o777==0o600
with sqlite3.connect('file:'+str(backup)+'?mode=ro',uri=True) as conn:
    assert conn.execute('pragma integrity_check').fetchone()[0]=='ok'
with sqlite3.connect('file:/var/lib/openai-login/data/accounts.db?mode=ro',uri=True) as conn:
    assert conn.execute('pragma integrity_check').fetchone()[0]=='ok'
    duplicate=conn.execute("SELECT count(*) FROM (SELECT binding_id FROM image_tasks WHERE state IN ('queued','running','retry_wait') GROUP BY binding_id HAVING count(*)>1)").fetchone()[0]
    assert duplicate==0
    task_states=dict(conn.execute('SELECT state,count(*) FROM image_tasks GROUP BY state').fetchall())
config=subprocess.check_output(['docker','exec','kkai-edge','nginx','-T'],stderr=subprocess.DEVNULL,text=True,timeout=20)
routes=[]
for match in re.finditer(r'\bserver\s*\{',config):
    start=match.start()
    depth=1
    pos=match.end()
    while depth and pos<len(config):
        depth+=(config[pos]=='{')-(config[pos]=='}')
        pos+=1
    block=config[start:pos]
    if re.search(r'server_name\s+auth\.kkrich\.ltd\s*;',block):
        routes+=re.findall(r'proxy_pass\s+([^;]+);',block)
expected='http://unix:/run/tls/auth/login.sock:'
assert expected in routes, 'effective AUTH route differs'
spec=importlib.util.spec_from_file_location('deploy',release/'operations/auth-deploy-release.py')
deploy=importlib.util.module_from_spec(spec)
spec.loader.exec_module(deploy)
errors=deploy.journal(acceptance['started_at'])
logs=subprocess.check_output(['journalctl','-u','openai-login.service','--since',acceptance['started_at'],'--no-pager','-o','cat'],text=True,timeout=20)
errors['image_storage_paused']=logs.count('生图供应存储操作未完成')
errors['image_configuration_invalid']=logs.count('生图供应配置无效')
assert not any(errors.values()), 'release window error aggregates are nonzero'
service=subprocess.check_output(['systemctl','show','openai-login.service','-p','ActiveState','-p','SubState','-p','NRestarts'],text=True).splitlines()
assert set(service)=={'ActiveState=active','SubState=running','NRestarts=0'}
result={'checked_at':dt.datetime.now(dt.timezone.utc).isoformat(),'release_id':release.name,'service':service,
        'overview':listing['overview'],'assets_match':True,'read_only_feature_evidence':'PRODUCTION_SUPPLY.json',
        'binding_states':dict(binding_states),'issue_reasons':dict(issue_reasons),'task_states':task_states,
        'duplicate_active_tasks':duplicate,'effective_auth_route':expected,'journal_errors':errors,
        'rollback_ready':True,'backup_integrity':'ok','last_reconciled_at':settings['last_reconciled_at']}
(release/'FINAL_ACCEPTANCE.json').write_text(json.dumps(result,indent=2)+'\n')
print(json.dumps(result))
