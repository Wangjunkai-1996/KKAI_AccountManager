import collections,datetime,hashlib,importlib.util,json,os,sqlite3,sys
from pathlib import Path
rid='20261204T172816Z-quota-consistency'
release=Path('/opt/openai-login/releases')/rid
assert (Path('/opt/openai-login')/'current').resolve()==release
source=json.loads((release/'SOURCE.json').read_text());ops=release/'operations';sys.path.insert(0,str(ops))
def load(name):
 spec=importlib.util.spec_from_file_location(name,ops/name);obj=importlib.util.module_from_spec(spec);spec.loader.exec_module(obj);return obj
d=load('auth-deploy-release.py');f=load('auth-free-release-check.py');pid=d.service_pid(release)
os.environ['OPENAI_LOGIN_ADMIN_CONFIG']=d.proc_env(pid)['OPENAI_LOGIN_ADMIN_CONFIG']
def get(path):return json.loads(f.fetch(18082,path))
after=datetime.datetime.fromisoformat(sys.argv[1].replace('Z','+00:00'))
settings=get('/api/image-supply/settings');reconciled=datetime.datetime.fromisoformat(settings['last_reconciled_at'].replace('Z','+00:00'))
assert reconciled>after and settings['configured'] is True and settings['enabled'] is True and settings['paused_reason']==''
rows=[];page=1
while True:
 data=get('/api/image-supply/accounts?view=bindings&page_size=100&page='+str(page));rows.extend(data['rows'])
 if page*100>=data['total']:break
 page+=1
assert len(rows)==data['total'] and len({r['account_id'] for r in rows})==len(rows)
fields=collections.Counter();blockers=collections.Counter();states=collections.Counter()
for row in rows:
 f.validate_image(row);s=row['image_supply'];states[s['state']]+=1
 for key in ('quota_checked_at','quota_recheck_not_before','dispatch_block_reason','quota_observation_code'):
  fields[key]+=int(key in s)
 blockers[s.get('dispatch_block_reason') or 'none']+=1
 if s.get('dispatch_block_reason') in ('quota_unknown','quota_stale'):assert s['quota_remaining'] is None
with sqlite3.connect('file:/var/lib/openai-login/data/accounts.db?mode=ro',uri=True,timeout=4) as db:
 db.execute('BEGIN');persisted=[json.loads(r[0]) for r in db.execute("SELECT remote_json FROM image_bindings WHERE remote_json<>'{}'")]
 invalid=sum(r.get('quota_remaining') is not None and r.get('dispatch_block_reason') in ('quota_unknown','quota_stale') for r in persisted)
 assert invalid==0
 persisted_fields={key:sum(key in r for r in persisted) for key in ('quota_checked_at','quota_recheck_not_before','dispatch_block_reason')}
assert fields['quota_checked_at']>0 and persisted_fields['quota_checked_at']>0
f.check(18082,source['assets'])
assert data['overview']['generated_images']>=4961
report={'minimum_generated_images_after_smoke':4961,'release_id':rid,'source_commit':source['source_commit'],'checked_at':datetime.datetime.now(datetime.timezone.utc).isoformat(),'after_image_release_at':after.isoformat(),'last_full_reconciliation_at':reconciled.isoformat(),'complete_sync_after_image_release':True,'supply_paused':False,'all_visible_rows_validated':len(rows),'page_count':page,'states':dict(states),'new_field_presence':dict(fields),'blockers':dict(blockers),'persisted_receipts':len(persisted),'persisted_new_field_presence':persisted_fields,'unknown_or_stale_reused_old_balance':invalid,'assets_checked':len(source['assets']),'static_assets_match':True,'overview':data['overview']}
(release/'POST_IMAGE_SMOKE_ACCEPTANCE.json').write_text(json.dumps(report,sort_keys=True,indent=2)+'\n')
print(json.dumps(report,sort_keys=True))
