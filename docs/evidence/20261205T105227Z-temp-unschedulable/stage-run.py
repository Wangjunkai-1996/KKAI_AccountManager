import fcntl, hashlib, importlib.util, json, os, shutil, subprocess, sys, tarfile
from pathlib import Path
state = {'root': '/var/folders/tm/gclh_4_j3530jvnqmxrhjv7c0000gn/T/kkai-auth-temp-vqltk92s', 'release_id': '20261205T105227Z-temp-unschedulable', 'source_commit': 'e9f2d271dba3b616b7fdbd050d3f0b73b2b8216f', 'baseline_release': '20261204T172816Z-quota-consistency', 'baseline_source_fingerprint': '343d9c02c787212ccb2af6772079f9cbf5942af65c6481c4df45f6ba09ccbd78', 'source': {'release_id': '20261205T105227Z-temp-unschedulable', 'baseline_release': '20261204T172816Z-quota-consistency', 'baseline_source_fingerprint': '343d9c02c787212ccb2af6772079f9cbf5942af65c6481c4df45f6ba09ccbd78', 'source_commit': 'e9f2d271dba3b616b7fdbd050d3f0b73b2b8216f', 'binary_sha256': '67b10ca5e883380062a74556cd96b0f6da2bbec58243bad8151ad32186307af3', 'smoke_sha256': '4204deb1ccb72ac786a44e8275c44968e7c13d9fccdf7a4b8016e47970a06575', 'source_archive_sha256': '25c6d17fb28193df3ac7f7050a28270003df6dc7d75f31e14599100b389384a1', 'assets': {'/': 'd0b81059a40cb0f5db040b6ee2c447136933969723be55d94769a63288bc2f44', '/api/account-checks.js': 'b5e933edc2ae7606dc79136ba294a88adb4f7d236551c78ee5b7d1484abe139e', '/api/client.js': 'ed06be9c4f2985403e4fe4cc717aa795411f1f3df1702535d9544a20cd8af967', '/api/free-accounts.js': '525f695ef2f05e4e753bd8ebc7fa025a9bcf9a51d4180d867aa18cdfcdee4520', '/api/free-image-supply.js': '6f8163b793abd9c22deb1dd4c1e76286f2982293661ba87394ca00be084c8de9', '/api/image-batch-login.js': 'c327c45bf0863d8c02a260d79d5e249db5e90c2bc938ad5a5cd6b88d96900141', '/api/image-supply-quota.js': 'abf118e7cb3146ca23d2f6393bbccab2b149d5d4a604f4259a0d4ed37a67c53b'}, 'operations': {'auth-deploy-release.py': '2e1d4a60952001b5b2762c12d1c927fab0c4ddeb1bf2f568ef7dff4742e18771', 'auth-free-release-check.py': '5740e5ca40e33415c5de95d086911e7e1bffdfc4d0487e4da274a9c625274456', 'auth-reclassify-workspace-events.py': '357091c073300d57c12725acf9f0bd78863bfd3a9318c72996a502370cef27ac', 'auth-stage-release.py': '7d73a92f23fa0af144b30f27f03ef16bf5fc565b3e6ddd92666d2d99b28c3cb4', 'auth_image_rollback.py': 'c090e899543ad800bc9174cddc19effcfe1db64c514ad3f551bc9a4aef9e6579', 'auth_inspection_gate.py': '707d8397c60288c62b59b5a06d0f38f9a48af9d02a732fee9516d487658e754a', 'auth_ops.py': '87087b0811dfe20761aa96c30b9dc435bec61f2d7fd670d034074a48085f9038', 'final-check.py': '994c239e8f154865e8549399a6f330511df6717d56f74e5abd93311f5bcb157a'}, 'source_fingerprint': 'aa8f3322a4922c59e618bf2ff25cbf5d80bbbffa0feb05c3cd044f53bf0be202'}, 'archive_sha256': '5d68acb570190c66188b36d3629130b15378352027fab8d7055528c3a1575255', 'archive': '/var/folders/tm/gclh_4_j3530jvnqmxrhjv7c0000gn/T/kkai-auth-temp-vqltk92s/kkai-auth-20261205T105227Z-temp-unschedulable.tar.gz'}
root = Path('/opt/openai-login')
current = (root / 'current').resolve()
assert current.name == state['baseline_release'], 'production baseline changed'
assert json.loads((current/'SOURCE.json').read_text())['source_fingerprint'] == state['baseline_source_fingerprint']
lock=(root/'.image-diag-operation.lock').open('a')
fcntl.flock(lock,fcntl.LOCK_EX|fcntl.LOCK_NB)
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
