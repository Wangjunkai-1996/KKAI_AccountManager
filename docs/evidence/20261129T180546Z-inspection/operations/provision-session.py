"""Provision a native, server-issued session without logging credential material."""
import json,os,sys,urllib.request,urllib.error
from http.cookies import SimpleCookie
from urllib.parse import urlencode
from auth_ops import ORIGIN,SESSION_DIR,COOKIE_NAME,NoRedirect,open_local

def main():
    assert os.geteuid()==0
    credentials=json.load(sys.stdin)
    opener=urllib.request.build_opener(urllib.request.ProxyHandler({}),NoRedirect())
    headers={'Host':'auth.kkrich.ltd','Origin':ORIGIN}
    req=urllib.request.Request('http://127.0.0.1:18082/login',headers=headers)
    with opener.open(req,timeout=10) as response:
        cookies=SimpleCookie()
        for value in response.headers.get_all('Set-Cookie',[]):cookies.load(value)
        assert response.status==200
        csrf=cookies[COOKIE_NAME+'_csrf'].value
    form={key:credentials[key] for key in ('username','password')};form['csrf']=csrf
    headers.update({'Cookie':COOKIE_NAME+'_csrf='+csrf,'Content-Type':'application/x-www-form-urlencoded'})
    req=urllib.request.Request(req.full_url,data=urlencode(form).encode(),headers=headers,method='POST')
    try:response=opener.open(req,timeout=20)
    except urllib.error.HTTPError as error:response=error
    with response:
        assert response.status==303 and response.headers.get('Location')=='/', 'native login failed'
        cookies=SimpleCookie()
        for value in response.headers.get_all('Set-Cookie',[]):cookies.load(value)
        token=cookies[COOKIE_NAME].value
    assert token and all(c.isalnum() or c in '._-' for c in token)
    SESSION_DIR.mkdir(mode=0o700)
    for port in (18082,28082):
        with os.fdopen(os.open(SESSION_DIR/str(port),os.O_WRONLY|os.O_CREAT|os.O_EXCL,0o600),'w') as target:target.write(token)
    with open_local('http://127.0.0.1:18082/api/account-recovery/settings') as response:assert response.status==200
    print(json.dumps({'native_login_session':True,'protected_probe':True,'session_files_mode':'0600'}))

if __name__=='__main__':
    try:main()
    except Exception as error:raise SystemExit('session provisioning failed: '+type(error).__name__) from None
