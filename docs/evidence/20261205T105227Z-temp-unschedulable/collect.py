import json
from pathlib import Path
release=Path('/opt/openai-login/releases')/'20261205T105227Z-temp-unschedulable'
names=['CANDIDATE_ACCEPTANCE.json','CANDIDATE_FREE_ACCEPTANCE.json','ACCEPTANCE.json','DELAYED_ACCEPTANCE.json','FINAL_ACCEPTANCE.json','JOURNAL_ERROR_WINDOW.json','NATURAL_TEMP_CLEANUP.json','CLEANUP.json']
assert (Path('/opt/openai-login/current')).resolve()==release
values={name:json.loads((release/name).read_text()) for name in names}
secret_names={'password','password_hash','access_token','refresh_token','id_token','cookie','session_key','api_key','proxy_url','totp_secret','totp','client_secret'}
def safe(o):
 if isinstance(o,dict):
  for k,v in o.items():
   assert k.lower() not in secret_names, 'unexpected confidential field'
   safe(v)
 elif isinstance(o,list):
  for v in o:safe(v)
safe(values)
print(json.dumps(values,ensure_ascii=False))
