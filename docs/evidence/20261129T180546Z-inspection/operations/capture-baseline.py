"""Read-only production baseline with allowlisted fields."""
import json,sqlite3,importlib.util,datetime
from pathlib import Path
from auth_ops import open_local
root=Path(__file__).resolve().parent
assert Path('/opt/openai-login/current').resolve().name=='20261129T155617Z-quota-history'
with open_local('http://127.0.0.1:18082/api/image-supply/settings') as response:raw=json.load(response)
settings={key:raw[key] for key in ('enabled','configured','last_reconciled_at','paused_reason')}
assert settings['enabled'] and settings['configured'] and not settings['paused_reason']
spec=importlib.util.spec_from_file_location('wrapper',root/'deploy-free-auto.py')
module=importlib.util.module_from_spec(spec);spec.loader.exec_module(module)
counts=module.counts(Path('/var/lib/openai-login/data/accounts.db'))
with sqlite3.connect('file:/var/lib/openai-login/data/accounts.db?mode=ro',uri=True) as db:
    receipt=db.execute("SELECT count(*) FROM workspace_reclassification_runs WHERE migration_id='workspace-reclassification-v1'").fetchone()[0]
assert receipt==1
result={'captured_at':datetime.datetime.now(datetime.timezone.utc).isoformat(),'baseline_release':'20261129T155617Z-quota-history','settings':settings,'counts':counts,'existing_workspace_receipt':True}
(root/'baseline.json').write_text(json.dumps(result,indent=2)+'\n')
print(json.dumps(result))
