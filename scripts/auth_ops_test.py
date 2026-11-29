#!/usr/bin/env python3
"""Offline compatibility checks for authenticated release probes."""
import base64
import hashlib
import hmac
import importlib.util
import json
import os
from pathlib import Path
import tempfile
from unittest.mock import patch
from auth_ops import admin_config, admin_request

with tempfile.TemporaryDirectory() as directory:
    path = Path(directory) / 'admin.json'
    config = dict(username='owner', password_hash='fixture-hash', session_key='01' * 32, origin='https://auth.example.test')
    path.write_text(json.dumps(config)); path.chmod(0o600)
    with patch.dict(os.environ, {'OPENAI_LOGIN_ADMIN_CONFIG': str(path)}):
        with patch('auth_ops.time.time', return_value=1000), patch('auth_ops.secrets.token_hex', return_value='02' * 16):
            request = admin_request('http://127.0.0.1:28082/api/history')
        assert request.get_header('Host') == 'auth.example.test'
        assert request.get_header('Origin') == config['origin']
        ticket = request.get_header('Cookie').split('=', 1)[1]
        body, signature = ticket.rsplit('.', 1)
        assert body == '1060.' + '02' * 16
        key = hmac.new(bytes.fromhex(config['session_key']), b'owner\0fixture-hash', hashlib.sha256).digest()
        expected = hmac.new(key, ('session\0' + body).encode(), hashlib.sha256).digest()
        assert hmac.compare_digest(base64.urlsafe_b64decode(signature + '='), expected)
        assert not admin_request('http://127.0.0.1:28082/api/history', authenticated=False).has_header('Cookie')
        for target in ('https://evil.example/api/history', 'http://localhost/api/history', 'http://127.0.0.1.evil.example/'):
            try: admin_request(target)
            except ValueError: pass
            else: raise AssertionError('non-loopback request accepted')
        path.chmod(0o644)
        try: admin_config()
        except RuntimeError: pass
        else: raise AssertionError('unprotected config accepted')

spec = importlib.util.spec_from_file_location('admin_provision', Path(__file__).with_name('auth-admin-config.py'))
provision = importlib.util.module_from_spec(spec); spec.loader.exec_module(provision)
with tempfile.TemporaryDirectory() as directory:
    output = Path(directory) / 'admin.json'
    argv = ['provision', '--output', str(output), '--origin', 'https://auth.example.test', '--username', 'owner']
    with patch('sys.argv', argv), patch.object(provision.getpass, 'getpass', return_value='fixture-password'):
        provision.main()
        content = output.read_bytes()
        assert output.stat().st_mode & 0o777 == 0o600
        assert b'fixture-password' not in content
        try: provision.main()
        except FileExistsError: pass
        else: raise AssertionError('existing credentials overwritten')
        assert output.read_bytes() == content
print('PASS: signed loopback probes, origin/permissions, provisioning and no overwrite')
