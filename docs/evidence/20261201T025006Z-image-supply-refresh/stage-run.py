import fcntl, hashlib, importlib.util, json, os, shutil, subprocess, sys, tarfile
from pathlib import Path
state = {'root': '/var/folders/tm/gclh_4_j3530jvnqmxrhjv7c0000gn/T/kkai-auth-refresh-x6vwz2cu', 'release_id': '20261201T025006Z-image-supply-refresh', 'baseline_release': '20261130T143549Z-image-batch-login', 'baseline_source_fingerprint': '5dd21cae7275364ee98550397384823ca3b14c7b7c3fe1a9751d926fdcd4b3ab', 'source_commit': '8b3dcfeeb7bb241b4d3dc51192630c212c5466bb', 'source': {'release_id': '20261201T025006Z-image-supply-refresh', 'baseline_release': '20261130T143549Z-image-batch-login', 'baseline_source_fingerprint': '5dd21cae7275364ee98550397384823ca3b14c7b7c3fe1a9751d926fdcd4b3ab', 'source_commit': '8b3dcfeeb7bb241b4d3dc51192630c212c5466bb', 'binary_sha256': '7195085482d36de8eae23c6d79f0ba19c3ab56d68c41e93a6e4cb5888075cad8', 'smoke_sha256': '4204deb1ccb72ac786a44e8275c44968e7c13d9fccdf7a4b8016e47970a06575', 'source_archive_sha256': 'd952cf6f77036a64700ccfd3a20763af4303112121bb36e284362799a2bd625f', 'assets': {'/': '37b33d9306a612db58eddd9abe59503b84803b34ce274d7da84d46afdf9bbcbc', '/api/account-checks.js': 'b5e933edc2ae7606dc79136ba294a88adb4f7d236551c78ee5b7d1484abe139e', '/api/client.js': 'ed06be9c4f2985403e4fe4cc717aa795411f1f3df1702535d9544a20cd8af967', '/api/free-accounts.js': '525f695ef2f05e4e753bd8ebc7fa025a9bcf9a51d4180d867aa18cdfcdee4520', '/api/free-image-supply.js': 'a9a1069708eccdae5a8ae7846cc1a949a911522b9d21b9747df6017a60e78f96', '/api/image-batch-login.js': 'c327c45bf0863d8c02a260d79d5e249db5e90c2bc938ad5a5cd6b88d96900141', '/api/image-supply-quota.js': '0470191352bfcd501ee125bfd2ff2f55d9a70f18a97aafa712dd036599e83ba4'}, 'operations': {'auth_inspection_gate.py': '707d8397c60288c62b59b5a06d0f38f9a48af9d02a732fee9516d487658e754a', 'auth_image_rollback.py': 'c090e899543ad800bc9174cddc19effcfe1db64c514ad3f551bc9a4aef9e6579', 'auth-deploy-release.py': '2e1d4a60952001b5b2762c12d1c927fab0c4ddeb1bf2f568ef7dff4742e18771', 'auth-reclassify-workspace-events.py': '357091c073300d57c12725acf9f0bd78863bfd3a9318c72996a502370cef27ac', 'auth-stage-release.py': '7d73a92f23fa0af144b30f27f03ef16bf5fc565b3e6ddd92666d2d99b28c3cb4', 'auth-free-release-check.py': '8f3d4aa1bfb57c1a62d60db534350f75feeb4f99e2960142635a2a838043c694', 'auth_ops.py': '87087b0811dfe20761aa96c30b9dc435bec61f2d7fd670d034074a48085f9038', 'final-check.py': 'ffc8a7b0e445f30bcac0dbbd9444cf356b346eda1cbf5e202f88ec699325e5cd'}, 'source_fingerprint': '4d7c13f72546513cd37beab44c87c80a5d9ecad851ea3a1fcf7837e39221836d'}, 'archive_sha256': 'c9072ced9599d2ac09fd1448936202faf3c2377cae6607218b2d5b25eca85c56'}
root = Path('/opt/openai-login')
current = (root / 'current').resolve()
assert current.name == state['baseline_release'], 'production baseline changed'
rid = state['release_id']
archive = Path('/tmp') / ('kkai-auth-' + rid + '.tar.gz')
def digest(path): return hashlib.sha256(path.read_bytes()).hexdigest()
assert digest(archive) == state['archive_sha256']
upload = Path('/tmp') / ('kkai-auth-' + rid)
upload.mkdir(mode=0o700)
with tarfile.open(archive) as tar: tar.extractall(upload, filter='data')
source = json.loads((upload / 'SOURCE.json').read_text())
assert source == state['source']
for filename, key in [('openai-login-web','binary_sha256'),('kkai-auth-login-smoke','smoke_sha256'),('source.tar','source_archive_sha256')]:
 assert digest(upload / filename) == source[key]
assert {p.name: digest(p) for p in (upload / 'operations').iterdir()} == source['operations']
for name in ('openai-login-web','kkai-auth-login-smoke','verify-runtime.sh'): os.chmod(upload / name,0o755)
sys.dont_write_bytecode = True
sys.path.insert(0,str(upload / 'operations'))
p = upload / 'operations/auth-stage-release.py'
spec = importlib.util.spec_from_file_location('stage',p);stage=importlib.util.module_from_spec(spec);spec.loader.exec_module(stage)
_,env=stage.process_for_release(current)
os.environ['OPENAI_LOGIN_ADMIN_CONFIG']=env['OPENAI_LOGIN_ADMIN_CONFIG']
if env.get('OPENAI_LOGIN_CHROME_PATH'): os.environ['OPENAI_LOGIN_CHROME_PATH']=env['OPENAI_LOGIN_CHROME_PATH']
subprocess.run([sys.executable,'-B','-u',str(p),'--release-id',rid,'--binary',str(upload/'openai-login-web'),'--smoke',str(upload/'kkai-auth-login-smoke'),'--verify',str(upload/'verify-runtime.sh')],check=True,timeout=300)
release=root/'releases'/rid
for name in ('SOURCE.json','source.tar','asset-manifest.json'): shutil.copy2(upload/name,release/name)
shutil.copytree(upload/'operations',release/'operations')
acceptance=json.loads((release/'CANDIDATE_ACCEPTANCE.json').read_text())
assert acceptance['rollback_release']==str(current) and acceptance['workspace_migration']['mode']=='already_applied'
assert acceptance['binary_sha256']==source['binary_sha256']
assert all(v['sha256']==source['assets'][k] for k,v in acceptance['static_sha256'].items())
candidate=root/'candidates'/rid
proc,handle=stage.launch(release,candidate/'accounts.db',candidate/'accounts.key',28082,candidate/'free-check.log')
try:
 stage.wait_ready(proc,28082)
 result=subprocess.run([sys.executable,'-B',str(release/'operations/auth-free-release-check.py'),'--port','28082','--asset-manifest',str(release/'asset-manifest.json')],capture_output=True,text=True,timeout=90)
 if result.returncode: print(result.stderr,file=sys.stderr);result.check_returncode()
 (release/'CANDIDATE_FREE_ACCEPTANCE.json').write_text(result.stdout)
 print(result.stdout,flush=True)
finally: stage.stop_group(proc);handle.close()
print('CANDIDATE_MACHINE_ACCEPTED',flush=True)
