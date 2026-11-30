"""Read-only supply acceptance. Use the release's regular administrator login."""
import datetime as dt
import hashlib
import importlib.util
import json
from pathlib import Path
import sys
import time
from urllib.error import HTTPError, URLError

RELEASE = Path('/opt/openai-login/releases/20261130T092741Z-first-delivery')
ACCOUNT_PATH = '/api/image-supply/accounts?view=bindings&page=1&page_size=100'

class CheckError(Exception):
    pass

def require(value,label):
    if not value:
        raise CheckError(label)

def stamp(value):
    return dt.datetime.fromisoformat(value.replace('Z','+00:00')).timestamp()

def validate(listing):
    rows=listing['rows']
    overview=listing['overview']
    require(isinstance(rows,list) and len(rows)==min(listing['total'],100) and overview['bindings']==listing['total'], 'supply pagination')
    known_total=unknown_total=remaining_known=unknown_remaining=used=0
    order=[]
    for row in rows:
        supply=row['image_supply']
        qty=supply['quota_remaining']
        total=supply['quota_total']
        require((qty is None or isinstance(qty,int) and qty>=0) and (total is None or isinstance(total,int) and total>=0), 'quota values')
        known_total+=total is not None
        unknown_total+=total is None
        remaining_known+=qty is not None
        unknown_remaining+=qty is None
        used+=bool(supply['last_used_at'])
        ts=supply['last_used_at']
        order.append((ts is None,-stamp(ts) if ts else 0,row['account_id']))
    require(order==sorted(order),'last used order')
    return {'bindings':listing['total'],'sampled':len(rows),'known_totals_on_page':known_total,'unknown_totals_on_page':unknown_total,'known_remaining_on_page':remaining_known,
            'unknown_remaining_on_page':unknown_remaining,'with_last_use_on_page':used,'ready':overview['ready'],'known_remaining_sum':overview['quota_remaining'],
            'ready_unknown_total':overview['quota_total_unknown'],'default_sort_checked':True}
def check(phase):
    import auth_ops
    require(getattr(auth_ops, 'NORMAL_LOGIN_SESSION', False) is True, 'normal administrator login helper required')
    port = 28082 if phase == 'candidate' else 18082
    base = 'http://127.0.0.1:' + str(port)
    proc = handle = None
    try:
        if phase == 'candidate':
            spec = importlib.util.spec_from_file_location('stage', Path(__file__).with_name('auth-stage-release.py'))
            stage = importlib.util.module_from_spec(spec)
            spec.loader.exec_module(stage)
            candidate = Path('/opt/openai-login/candidates') / RELEASE.name
            proc,handle = stage.launch(RELEASE,candidate/'accounts.db',candidate/'accounts.key',port,candidate/'supply-check.log')
            for unused in range(60):
                require(proc.poll() is None, 'isolated candidate exited')
                try:
                    with auth_ops.open_local(base+'/ready', authenticated=False, timeout=2) as r:
                        if r.status == 200 and json.load(r).get('database_ready') is True:
                            break
                except (OSError, URLError, ValueError):
                    pass
                time.sleep(0.5)
            else:
                raise CheckError('isolated candidate unavailable')
        else:
            require(Path('/opt/openai-login/current').resolve() == RELEASE, 'release mismatch')
        def read(path):
            with auth_ops.open_local(base+path, timeout=10) as res:
                require(res.status == 200, 'request unsuccessful')
                return res.read()
        digests=json.loads((RELEASE/'SOURCE.json').read_bytes())['assets']
        for path, expected in digests.items():
            body=read(path)
            require(hashlib.sha256(body).hexdigest()==expected, 'served asset digest '+path)
        baseline=json.loads((RELEASE/'operations/baseline.json').read_text())
        settings=json.loads(read('/api/image-supply/settings'))
        require(settings['enabled'] is baseline['settings']['enabled'], 'supply switch differs from release baseline')
        require(settings['configured'] is (phase != 'candidate'), 'supply integration configuration')
        if phase != 'candidate':
            require(not settings['paused_reason'], 'supply integration is independently paused')
        result=validate(json.loads(read(ACCOUNT_PATH)))
        result['enabled']=settings['enabled']
        result['configured']=settings['configured']
        return {'phase':phase,'release':RELEASE.name,'assets_match':True,'directory':result}
    finally:
        if proc is not None:
            stage.stop_group(proc)
        if handle is not None:
            handle.close()

if __name__ == '__main__':
    if len(sys.argv) != 2 or sys.argv[1] not in ('candidate','production','delayed'):
        raise SystemExit('usage: verify-supply.py {candidate|production|delayed}')
    try:
        print(json.dumps(check(sys.argv[1]),ensure_ascii=False))
    except HTTPError as err:
        raise SystemExit('supply acceptance HTTP ' + str(err.code)) from None
    except CheckError as err:
        raise SystemExit('supply acceptance failed: ' + str(err)) from None
    except Exception as err:
        raise SystemExit('supply acceptance failed: ' + type(err).__name__) from None
