"""Probes using a server-issued administrator session from the native login form."""
import json
import os
import stat
import time
import urllib.error
import urllib.request
from pathlib import Path
from urllib.parse import urlsplit

NORMAL_LOGIN_SESSION = True
ORIGIN = 'https://auth.kkrich.ltd'
SESSION_DIR = Path('/run/kkai-auth-probe-20261129T180546Z-inspection')
COOKIE_NAME = '__Host-kkai_auth'


def admin_config():
    return {'origin': ORIGIN}


def admin_request(url, *, authenticated=True):
    target = urlsplit(url)
    if target.scheme != 'http' or target.netloc not in ('127.0.0.1:18082', '127.0.0.1:28082', '127.0.0.1:28083'):
        raise ValueError('Unexpected probe destination')
    headers = {'Host': urlsplit(ORIGIN).netloc, 'Origin': ORIGIN}
    if authenticated and target.path not in ('/health', '/ready'):
        if target.port not in (18082, 28082):
            raise ValueError('Unexpected protected probe destination')
        path = SESSION_DIR / str(target.port)
        for attempt in range(91):
            try:
                with path.open('r', encoding='ascii') as f:
                    info = os.fstat(f.fileno())
                    if not stat.S_ISREG(info.st_mode) or info.st_uid != 0 or info.st_mode & 0o077 or info.st_size > 2048:
                        raise RuntimeError('Unexpected release session file permissions')
                    token = f.read()
                break
            except FileNotFoundError:
                if attempt == 90:
                    raise RuntimeError('Native login session has not been provisioned') from None
                time.sleep(1)
        if not token or not all(c.isalnum() or c in '._-' for c in token):
            raise RuntimeError('Invalid native login session')
        headers['Cookie'] = COOKIE_NAME + '=' + token
    return urllib.request.Request(url, headers=headers)


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def open_local(url, *, timeout=8, authenticated=True):
    # Ignore proxy environment variables; session material stays on loopback.
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())
    return opener.open(admin_request(url, authenticated=authenticated), timeout=timeout)


def verify_admin_boundary(port):
    checks = {}
    for path, expected in (('/', 303), ('/login', 200), ('/api/history', 401), ('/api/login/stream', 401)):
        try:
            response = open_local(f'http://127.0.0.1:{port}{path}', authenticated=False)
        except urllib.error.HTTPError as error:
            response = error
        with response:
            body = response.read()
            if response.code != expected or response.headers.get('WWW-Authenticate'):
                raise RuntimeError(f'administrator guard failed for {path}: {response.code}')
            if path == '/' and response.headers.get('Location') != '/login':
                raise RuntimeError('administrator login redirect missing')
            if path == '/login' and b'autocomplete="current-password"' not in body:
                raise RuntimeError('native administrator login form missing')
            if path.startswith('/api/') and json.loads(body).get('code') != 'admin_auth_required':
                raise RuntimeError('administrator API rejection missing')
            checks[path] = response.code
    return checks
