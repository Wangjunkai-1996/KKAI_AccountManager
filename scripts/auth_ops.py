"""Authenticated loopback release probes. Never log configuration or cookies."""
import base64
import fcntl
import hashlib
import hmac
import json
import os
import secrets
import stat
import time
import urllib.error
import urllib.request
from contextlib import contextmanager
from urllib.parse import urlsplit


@contextmanager
def release_lock(root):
    fd = os.open(root / ".release-operation.lock", os.O_CREAT | os.O_NOFOLLOW | os.O_RDWR, 0o600)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        yield
    finally:
        os.close(fd)


def admin_config():
    path = os.environ.get('OPENAI_LOGIN_ADMIN_CONFIG')
    if not path:
        raise RuntimeError('OPENAI_LOGIN_ADMIN_CONFIG is required for release probes')
    with open(path, 'rb') as source:
        info = os.fstat(source.fileno())
        if not stat.S_ISREG(info.st_mode) or info.st_mode & 0o137 or info.st_size > 8192:
            raise RuntimeError('administrator configuration must be a protected regular file')
        config = json.load(source)
    origin = urlsplit(config['origin'])
    if origin.scheme != 'https' or not origin.netloc or origin.username or origin.path or origin.query or origin.fragment:
        raise RuntimeError('release administrator origin must use HTTPS')
    return config


def admin_request(url, *, authenticated=True, payload=None):
    target = urlsplit(url)
    if target.scheme != 'http' or target.hostname != '127.0.0.1' or target.username:
        raise ValueError('release probes only support explicit IPv4 loopback HTTP')
    config = admin_config()
    headers = {'Host': urlsplit(config['origin']).netloc, 'Origin': config['origin']}
    if authenticated:
        key = hmac.new(bytes.fromhex(config['session_key']),
                       (config['username'] + '\0' + config['password_hash']).encode(), hashlib.sha256).digest()
        body = f'{int(time.time()) + 60}.{secrets.token_hex(16)}'
        signature = base64.urlsafe_b64encode(hmac.new(key, ('session\0' + body).encode(), hashlib.sha256).digest()).decode().rstrip('=')
        headers['Cookie'] = '__Host-kkai_auth=' + body + '.' + signature
    data = None
    if payload is not None:
        data = json.dumps(payload).encode()
        headers['Content-Type'] = 'application/json'
    return urllib.request.Request(url, data=data, headers=headers)


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def open_local(url, *, timeout=8, authenticated=True, payload=None):
    # Ignore proxy environment variables; session material stays on loopback.
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())
    return opener.open(admin_request(url, authenticated=authenticated, payload=payload), timeout=timeout)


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
