#!/usr/bin/env python3
"""Provision a single administrator; never overwrites an existing config."""
import argparse
import getpass
import hashlib
import json
import os
import secrets
from urllib.parse import urlsplit


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--output', required=True)
    parser.add_argument('--origin', required=True, help='Exact external origin, e.g. https://auth.kkrich.ltd')
    parser.add_argument('--username', required=True)
    args = parser.parse_args()
    origin = urlsplit(args.origin)
    local = origin.hostname in ('localhost', '127.0.0.1', '::1')
    if (not origin.netloc or origin.username is not None or origin.path or origin.query or origin.fragment
            or not (origin.scheme == 'https' or origin.scheme == 'http' and local)):
        parser.error('origin must be an HTTPS origin (HTTP allowed only for local development)')
    if not args.username or args.username != args.username.strip() or len(args.username.encode()) > 128 or any(ord(c) < 32 or 127 <= ord(c) < 160 for c in args.username):
        parser.error('invalid username')
    password = getpass.getpass('管理员密码（至少 12 位）: ')
    if len(password) < 12 or len(password.encode()) > 1024:
        parser.error('password must contain at least 12 characters and at most 1024 bytes')
    if password != getpass.getpass('再次输入密码: '):
        parser.error('passwords do not match')
    salt = secrets.token_bytes(16)
    digest = hashlib.pbkdf2_hmac('sha256', password.encode(), salt, 600000).hex()
    config = dict(username=args.username, origin=args.origin,
                  password_hash=f'pbkdf2-sha256$600000${salt.hex()}${digest}', session_key=secrets.token_hex(32))
    with os.fdopen(os.open(args.output, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600), 'w') as f:
        json.dump(config, f, indent=2)
        f.write('\n')
    print('Administrator configuration created with mode 0600. Set OPENAI_LOGIN_ADMIN_CONFIG to its path.')


if __name__ == '__main__':
    main()
