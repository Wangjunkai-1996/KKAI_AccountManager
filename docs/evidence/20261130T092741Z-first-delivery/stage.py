import pathlib,hashlib,json,tarfile,os,shutil,subprocess,sys,importlib.util
RID='20261130T092741Z-first-delivery'
BASE='20261130T084500Z-account-cards'
SHA='00f00787cef293a9955193cec0ce68dbd339efad03f85ffff476384361c7324e'
root=pathlib.Path('/opt/openai-login');current=(root/'current').resolve()
assert current.name==BASE,'production baseline changed'
archive=pathlib.Path('/tmp/kkai-auth-'+RID+'.tar.gz')
assert hashlib.sha256(archive.read_bytes()).hexdigest()==SHA,'archive hash mismatch'
upload=pathlib.Path('/tmp/kkai-auth-'+RID);upload.mkdir(mode=0o700)
with tarfile.open(archive) as tar:tar.extractall(upload,filter='data')
for name in ('openai-login-web','kkai-auth-login-smoke','verify-runtime.sh'):os.chmod(upload/name,0o755)
sys.path.insert(0,str(upload/'operations'))
spec=importlib.util.spec_from_file_location('stage',upload/'operations/auth-stage-release.py');stage=importlib.util.module_from_spec(spec);spec.loader.exec_module(stage)
_,live_env=stage.process_for_release(current)
env={**os.environ,'PYTHONUNBUFFERED':'1','OPENAI_LOGIN_ADMIN_CONFIG':live_env['OPENAI_LOGIN_ADMIN_CONFIG']}
subprocess.run([sys.executable,'-u',str(upload/'operations/auth-stage-release.py'),'--release-id',RID,'--binary',str(upload/'openai-login-web'),'--smoke',str(upload/'kkai-auth-login-smoke'),'--verify',str(upload/'verify-runtime.sh')],check=True,env=env,timeout=240)
release=root/'releases'/RID
shutil.copy2(upload/'SOURCE.json',release/'SOURCE.json');shutil.copy2(upload/'source.tar',release/'source.tar')
shutil.copytree(upload/'operations',release/'operations',ignore=shutil.ignore_patterns('__pycache__'))
subprocess.run([sys.executable,'-u',str(release/'operations/release-smoke.py'),'--release-id',RID,'--phase','candidate','--account-id','2305','--proxy','direct'],check=True,env=env,timeout=240)
print('CANDIDATE_AND_OAUTH_ACCEPTED',flush=True)
