"""Require a fresh effective scan after production OAuth acceptance."""
import importlib.util,json,datetime
from pathlib import Path
release=Path('/opt/openai-login/releases/20261130T092741Z-first-delivery')
assert Path('/opt/openai-login/current').resolve()==release
spec=importlib.util.spec_from_file_location('deploy',release/'operations/auth-deploy-release.py')
deploy=importlib.util.module_from_spec(spec);spec.loader.exec_module(deploy)
baseline=deploy.read_monitor_settings()
deploy.check_monitor_snapshot(baseline)
deploy.wait_monitor_progress(baseline)
latest=deploy.read_monitor_settings()
assert deploy.monitor_advanced(latest,baseline)
result={'checked_at':datetime.datetime.now(datetime.timezone.utc).isoformat(),'release_id':release.name,'monitor_instance':latest['monitor_instance'],'baseline_scan_seq':baseline['scan_seq'],'latest_scan_seq':latest['scan_seq'],'last_effective_seq':latest['last_effective_seq'],'recovery_settings':latest}
(release/'POST_LOGIN_ACCEPTANCE.json').write_text(json.dumps(result,indent=2)+'\n')
print(json.dumps({key:result[key] for key in ('release_id','baseline_scan_seq','latest_scan_seq','last_effective_seq')}))
