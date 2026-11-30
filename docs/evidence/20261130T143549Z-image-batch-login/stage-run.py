import fcntl, hashlib, importlib.util, json, os, shutil, subprocess, sys, tarfile
from pathlib import Path
state = {'root': '/var/folders/tm/gclh_4_j3530jvnqmxrhjv7c0000gn/T/kkai-auth-image-batch-_qj0o9si', 'release_id': '20261130T143549Z-image-batch-login', 'baseline_release': '20261130T142244Z-inspection-hardening', 'baseline_source_fingerprint': '21f874e9587b9ced61248e173c59c93c10a597ec44bafd1ec90dc1ba395f6155', 'source': {'release_id': '20261130T143549Z-image-batch-login', 'baseline_release': '20261130T142244Z-inspection-hardening', 'baseline_source_fingerprint': '21f874e9587b9ced61248e173c59c93c10a597ec44bafd1ec90dc1ba395f6155', 'source_commit': 'd5ed1a966baf8a3a2391e304ab77fa4baff90c14', 'binary_sha256': 'e7e794545fc0001be9e14fad90cc9f3c58c0b00273e733e316bbac3f103b0bf4', 'smoke_sha256': '4204deb1ccb72ac786a44e8275c44968e7c13d9fccdf7a4b8016e47970a06575', 'source_archive_sha256': 'b35bbd123dec0e295e994af38695989844366d6a2ba1a095ed990f5620ccf71a', 'assets': {'/': 'e46b1f86b6f2aa047ef9d8434ffbebcfcafc7eb63c85c4ce6576206ee0cda40c', '/api/account-checks.js': 'b5e933edc2ae7606dc79136ba294a88adb4f7d236551c78ee5b7d1484abe139e', '/api/client.js': 'ed06be9c4f2985403e4fe4cc717aa795411f1f3df1702535d9544a20cd8af967', '/api/free-accounts.js': '525f695ef2f05e4e753bd8ebc7fa025a9bcf9a51d4180d867aa18cdfcdee4520', '/api/free-image-supply.js': '3fbd27b8f958204fa06d6ff53d97e643402470b25c439ebdab1dca0a8c58b66e', '/api/image-batch-login.js': 'c327c45bf0863d8c02a260d79d5e249db5e90c2bc938ad5a5cd6b88d96900141', '/api/image-supply-quota.js': '0470191352bfcd501ee125bfd2ff2f55d9a70f18a97aafa712dd036599e83ba4'}, 'operations': {'auth_inspection_gate.py': '707d8397c60288c62b59b5a06d0f38f9a48af9d02a732fee9516d487658e754a', 'auth_image_rollback.py': 'c090e899543ad800bc9174cddc19effcfe1db64c514ad3f551bc9a4aef9e6579', 'auth-deploy-release.py': '2e1d4a60952001b5b2762c12d1c927fab0c4ddeb1bf2f568ef7dff4742e18771', 'auth-reclassify-workspace-events.py': '357091c073300d57c12725acf9f0bd78863bfd3a9318c72996a502370cef27ac', 'auth-stage-release.py': '7d73a92f23fa0af144b30f27f03ef16bf5fc565b3e6ddd92666d2d99b28c3cb4', 'auth-free-release-check.py': '8f3d4aa1bfb57c1a62d60db534350f75feeb4f99e2960142635a2a838043c694', 'auth_ops.py': '87087b0811dfe20761aa96c30b9dc435bec61f2d7fd670d034074a48085f9038', 'final-check.py': 'f258ecfd01173f10637baf0212e4c50dd5546f4f17c8d0be7899bb4543ff44e1'}, 'source_fingerprint': '5dd21cae7275364ee98550397384823ca3b14c7b7c3fe1a9751d926fdcd4b3ab'}, 'archive_sha256': '75d8c88e28b7afb09fd08ff5d03a90573e7573341cbc36ef350d3b1ac8c61ff3'}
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
