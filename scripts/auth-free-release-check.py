#!/usr/bin/env python3
"""Check local release assets and read-only Free/confirmation routes. Outputs only hashes and counts."""
import argparse
import hashlib
import json
import re
import sys
from pathlib import Path
from urllib.error import HTTPError

from auth_ops import open_local

ASSETS = {'/': 'index.html', '/api/client.js': 'client.js',
          '/api/account-checks.js': 'account-checks.js', '/api/free-accounts.js': 'free-accounts.js'}
ROW = set('account_id email credential_version current_plan plan_observed_at last_free_at source eligibility expires_at '
          'has_login_credentials has_oauth can_confirm active_item_id last_result_code candidate_reasons'.split())
STATES = set('available needs_reconfirmation plan_unconfirmed needs_credentials'.split())
BATCH = set('id state trigger pause_reason created_at finished_at counts'.split())
TOTALS = set('requested accepted already_running skipped finished free paid plan_unconfirmed failed '
             'requires_action canceled superseded'.split())
ITEM = set('id account_id disposition state outcome reason_code owner_batch_id next_retry_at'.split())


class CheckFailed(ValueError):
    pass


def require(condition, reason):
    if not condition:
        raise CheckFailed(reason)


def fields(value, expected):
    require(isinstance(value, dict) and set(value) == expected, 'metadata field mismatch')


def count_map(value, expected):
    fields(value, expected)
    require(all(type(num) is int and num >= 0 for num in value.values()), 'invalid count')


def fetch(port, path, authenticated=True):
    try:
        response = open_local(f'http://127.0.0.1:{port}{path}', authenticated=authenticated)
    except HTTPError as exc:
        response = exc
    with response:
        require(response.status == (200 if authenticated else 401), 'unexpected HTTP status')
        data = response.read((4 << 20) + 1)
        require(len(data) <= 4 << 20, 'response size limit')
        return data


def list_counts(data, view):
    fields(data, {'success', 'page', 'page_size', 'matched_total', 'as_of', 'counts', 'rows'})
    counts = data['counts']
    count_map(counts, STATES | {'total'})
    require(data['success'] is True and data['page'] == 1 and data['page_size'] == 5, 'invalid list')
    require(counts['total'] == sum(counts[key] for key in STATES), 'list count mismatch')
    require(data['matched_total'] == counts['total'], 'all-status count mismatch')
    require(isinstance(data['rows'], list) and len(data['rows']) == min(counts['total'], 5), 'list page mismatch')
    for row in data['rows']:
        fields(row, ROW)
        require(type(row['account_id']) is int and row['account_id'] > 0 and isinstance(row['email'], str)
                and all(type(row[key]) is bool for key in ('has_oauth', 'has_login_credentials', 'can_confirm')),
                'invalid account metadata')
        require(row['eligibility'] in STATES and
                row['source'] in ('paid_to_free', 'first_free', 'unknown') and
                isinstance(row['candidate_reasons'], list) and
                all(v in ('historical_paid', 'workspace_issue') for v in row['candidate_reasons']),
                'invalid classification')
        require(all(v is None or type(v) in (int, str, bool) for k, v in row.items()
                    if k != 'candidate_reasons'), 'unexpected nested account data')
    if view == 'candidates':
        require(counts['available'] == counts['plan_unconfirmed'] == 0, 'candidate count mismatch')
    return counts


def validate_batch(batch, detail=False):
    fields(batch, BATCH | ({'items'} if detail else set()))
    require(re.fullmatch('[0-9a-f]{32}', batch['id']) and batch['trigger'] in ('manual', 'workspace')
            and batch['state'] in ('active', 'stopping', 'completed', 'stopped'), 'invalid batch')
    require(batch['pause_reason'] in (None, 'auto_recovery_disabled'), 'invalid pause reason')
    count = batch['counts']
    count_map(count, TOTALS)
    require(count['requested'] == count['accepted'] + count['already_running'] + count['skipped']
            and count['finished'] == sum(count[key] for key in TOTALS - {
                'requested', 'accepted', 'already_running', 'skipped', 'finished'}), 'batch count mismatch')
    if detail:
        require(isinstance(batch['items'], list) and len(batch['items']) == count['requested'], 'item count mismatch')
        for item in batch['items']:
            fields(item, ITEM)
            require(all(v is None or type(v) in (int, str) for v in item.values()), 'unexpected nested item data')


def check(port, hashes):
    fields(hashes, set(ASSETS))
    for path, expected in hashes.items():
        require(isinstance(expected, str) and re.fullmatch('[0-9a-f]{64}', expected), 'invalid expected SHA-256')
        require(hashlib.sha256(fetch(port, path)).hexdigest() == expected, 'static digest mismatch for ' + path)
    for path in ('/api/free-accounts', '/api/plan-confirmations?state=active', '/api/free-accounts.js'):
        denied = json.loads(fetch(port, path, False))
        require(denied.get('code') == 'admin_auth_required', 'missing administrator boundary')
    views = {}
    for view in ('free', 'candidates'):
        data = json.loads(fetch(port, '/api/free-accounts?view=' + view + '&status=all&page_size=5'))
        views[view] = list_counts(data, view)
    data = json.loads(fetch(port, '/api/plan-confirmations?state=active'))
    fields(data, {'success', 'batches'})
    require(data['success'] is True and isinstance(data['batches'], list), 'invalid active batches')
    for batch in data['batches']:
        validate_batch(batch)
        require(batch['state'] in ('active', 'stopping'), 'inactive batch in active list')
    if data['batches']:
        first = data['batches'][0]['id']
        detail = json.loads(fetch(port, '/api/plan-confirmations/' + first))
        fields(detail, {'success', 'batch'})
        require(detail['success'] is True and detail['batch']['id'] == first, 'batch detail mismatch')
        validate_batch(detail['batch'], detail=True)
    return {'port': port, 'asset_sha256': hashes, 'counts': views,
            'active_batches': len(data['batches']), 'sampled_batch_details': int(bool(data['batches']))}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--port', type=int, choices=(18082, 28082))
    group = parser.add_mutually_exclusive_group(required=True)
    group.add_argument('--asset-manifest', type=Path, help='JSON route-to-SHA256 file from the build checkout')
    group.add_argument('--print-asset-manifest', action='store_true', help='emit expected hashes from the local checkout')
    args = parser.parse_args()
    if args.asset_manifest and not args.port:
        parser.error('--port is required with --asset-manifest')
    try:
        if args.print_asset_manifest:
            assets = Path(__file__).resolve().parents[1] / 'cmd/server'
            result = {path: hashlib.sha256((assets / name).read_bytes()).hexdigest() for path, name in ASSETS.items()}
        else:
            result = check(args.port, json.loads(args.asset_manifest.read_bytes()))
        print(json.dumps(result, sort_keys=True))
        return 0
    except (OSError, ValueError, TypeError, KeyError, RuntimeError) as exc:
        # HTTP responses, parser errors and administrator configuration may contain secrets.
        reason = str(exc) if isinstance(exc, CheckFailed) else type(exc).__name__
        print(json.dumps({'status': 'failed', 'reason': reason}), file=sys.stderr)
        return 1


if __name__ == '__main__':
    sys.exit(main())
