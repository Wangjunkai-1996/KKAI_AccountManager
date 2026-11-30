"""Read-only production baseline with allowlisted fields."""
import json,sqlite3,importlib.util,datetime
from pathlib import Path
from auth_ops import open_local
root=Path(__file__).resolve().parent
assert Path('/opt/openai-login/current').resolve().name=='20261130T092741Z-first-delivery'
with open_local('http://127.0.0.1:18082/api/image-supply/settings') as response:raw=json.load(response)
settings={key:raw[key] for key in ('enabled','configured','last_reconciled_at','paused_reason')}
assert settings['enabled'] is False and settings['configured'] and not settings['paused_reason']
pause=json.loads((root/'image-release-pause.json').read_text())
assert pause['phase']=='paused' and pause['paused_revision']==raw['revision']
assert pause['release_id']=='20261130T092741Z-first-delivery'
assert pause['baseline_release']=='20261130T092741Z-first-delivery'
assert pause['paused_revision']==pause['prior_revision']+int(pause['prior_enabled'])
spec=importlib.util.spec_from_file_location('wrapper',root/'deploy-free-auto.py')
module=importlib.util.module_from_spec(spec);spec.loader.exec_module(module)
counts=module.counts(Path('/var/lib/openai-login/data/accounts.db'))
with sqlite3.connect('file:/var/lib/openai-login/data/accounts.db?mode=ro',uri=True) as db:
    receipt=db.execute("SELECT count(*) FROM workspace_reclassification_runs WHERE migration_id='workspace-reclassification-v1'").fetchone()[0]
assert receipt==1
with open_local('http://127.0.0.1:18082/api/account-recovery/settings') as response:recovery=json.load(response)
scope=recovery['inspection']['scope']
assert scope['mode']=='auto', 'inspection scope changed before release'
result={'captured_at':datetime.datetime.now(datetime.timezone.utc).isoformat(),'baseline_release':'20261130T092741Z-first-delivery','settings':settings,'counts':counts,'existing_workspace_receipt':True,'image_release_pause':pause,'inspection_scope_before':scope}
(root/'baseline.json').write_text(json.dumps(result,indent=2)+'\n')
print(json.dumps(result))
