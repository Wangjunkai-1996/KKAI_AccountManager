#!/usr/bin/env python3
"""Check local release assets and read-only Free/confirmation routes. Outputs only hashes and counts."""
import argparse
import hashlib
import json
import re
import sys
import uuid
from datetime import datetime
from pathlib import Path
from urllib.error import HTTPError

from auth_ops import open_local

ASSETS = {'/': 'index.html', '/api/client.js': 'client.js', '/api/plus-cost.js': 'plus-cost.js',
          '/api/account-checks.js': 'account-checks.js',
          '/api/free-image-supply.js': 'free-image-supply.js', '/api/image-supply-quota.js': 'image-supply-quota.js',
          '/api/image-batch-login.js': 'image-batch-login.js'}
IMAGE_LOGIN = '/api/image-supply/login-requests'
ROW = set('account_id email credential_version current_plan plan_observed_at last_free_at source eligibility expires_at '
          'has_login_credentials has_oauth can_confirm active_item_id last_result_code candidate_reasons '
          'image_supply image_actions'.split())
IMAGE = set('revision state reason quota_remaining quota_reset_at checked_at next_retry_at updated_at stale schedulable '
            'quota_total last_used_at usage_revision recent_usage cycle_success_ranges enrollment_source'.split())
IMAGE_TASK = set('operation_id required_action phase state automatic reauthorization blocked_by_settings attempts created_at updated_at'.split())
IMAGE_EVENT = set('seq at outcome charge'.split())
IMAGE_OVERVIEW = set('generated_images free_available free_ready free_ready_auth_free free_ready_direct_image '
                     'free_covered free_covered_auth_free free_covered_direct_image free_bound_other free_unbound '
                     'backfill first_free unknown needs_credentials unconfigured bindings bindings_auth_free '
                     'bindings_direct_image ready quota_remaining quota_unknown quota_total quota_total_unknown quota_max'.split())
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


def metadata(value, required, optional=(), nested=()):
    require(isinstance(value, dict) and required <= set(value) <= required | set(optional), 'metadata field mismatch')
    require(all(v is None or type(v) in (int, str, bool) for k, v in value.items() if k not in nested),
            'unexpected nested account data')


def snapshot_time(stamp):
    require(isinstance(stamp, str) and re.fullmatch(
        r'[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(?:\.[0-9]{1,9})?Z', stamp),
        'invalid image supply timestamp')
    try:
        seconds = datetime.fromisoformat(stamp[:19])
    except ValueError:
        raise CheckFailed('invalid image supply timestamp') from None
    nanos = int(stamp[20:-1].ljust(9, '0'))
    require(seconds != datetime.min or nanos != 0, 'invalid image supply timestamp')
    return seconds, nanos


def validate_image(row, as_of=None):
    actions = row['image_actions']
    require(isinstance(actions, list) and all(a in ('enroll', 'backfill', 'retry', 'pause', 'resume', 'remove')
                                             for a in actions), 'invalid image actions')
    supply = row['image_supply']
    if supply is None:
        return
    metadata(supply, IMAGE, ('successful_images_total', 'next_check_at', 'current_task', 'quota_checked_at', 'quota_mode',
                              'quota_recheck_not_before', 'dispatch_block_reason', 'cooldown_until', 'quota_observation_code'),
             ('recent_usage', 'cycle_success_ranges', 'current_task'))
    require(supply['enrollment_source'] in ('auth_free', 'direct_image'), 'invalid image source')
    require(type(supply['schedulable']) is bool and type(supply['stale']) is bool,
            'invalid image schedulability')
    remaining = supply['quota_remaining']
    require(remaining is None or type(remaining) is int and 0 <= remaining <= 9007199254740991,
            'invalid image quota')
    if 'quota_mode' in supply:
        require(supply['quota_mode'] == 'unreported' and remaining is None, 'invalid unreported quota')
    if supply['schedulable']:
        require(supply['state'] == 'ready' and not supply['stale'] and 'dispatch_block_reason' not in supply
                and ('quota_mode' in supply or remaining is not None and remaining > 0), 'inconsistent image schedulability')
        if 'cooldown_until' in supply:
            require(as_of is not None and snapshot_time(supply['cooldown_until']) <= as_of,
                    'schedulable image supply still cooling down')
        if 'quota_mode' in supply:
            checked = snapshot_time(supply.get('quota_checked_at'))
            require(as_of is not None and checked == snapshot_time(supply['checked_at']) and checked <= as_of,
                    'invalid unreported quota check')
            if supply['quota_reset_at'] is not None:
                reset = snapshot_time(supply['quota_reset_at'])
                require(reset <= checked or reset > as_of, 'expired unreported quota check')
    if 'dispatch_block_reason' in supply:
        require(supply['dispatch_block_reason'] in ('quota_zero', 'quota_unknown', 'quota_stale', 'upstream_rate_limited',
                                                    'maintenance_lease', 'generation_lease', 'image_poll_cooldown',
                                                    'unknown'), 'invalid image quota blocker')
    if 'quota_observation_code' in supply:
        require(supply['quota_observation_code'] in ('quota_unknown', 'quota_exhausted', 'upstream_429', 'upstream_timeout',
                                                   'upstream_5xx'), 'invalid image quota observation')
    require(supply['recent_usage'] is None or isinstance(supply['recent_usage'], list), 'invalid image usage')
    for event in supply['recent_usage'] or ():
        metadata(event, IMAGE_EVENT, ('cycle_reset_at', 'slot', 'stage', 'code', 'http_status', 'diagnostic'),
                 ('diagnostic',))
        if 'diagnostic' in event:
            metadata(event['diagnostic'], {'id', 'stage', 'code'})
    ranges = supply['cycle_success_ranges']
    require(ranges is None or isinstance(ranges, list) and
            all(isinstance(pair, list) and len(pair) == 2 and all(type(n) is int for n in pair) for pair in ranges),
            'invalid image usage ranges')
    if 'current_task' in supply:
        task = supply['current_task']
        metadata(task, IMAGE_TASK, ('next_retry_at', 'trigger', 'stopped'), ('trigger',))
        require(isinstance(task['operation_id'], str) and
                re.fullmatch(r'[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}', task['operation_id']) and
                task['required_action'] in ('none', 'edit_credentials', 'review_identity', 'review_plan', 'view_supply', 'repair_configuration'),
                'invalid image task metadata')
        require(type(task.get('stopped', False)) is bool, 'invalid image stop flag')
        if task.get('stopped'):
            require(task['required_action'] == 'none' and task.get('next_retry_at') is None
                    and supply['next_retry_at'] is None and 'retry' not in actions,
                    'inconsistent stopped image task')
        if 'trigger' in task:
            metadata(task['trigger'], {'stage', 'code', 'http_status', 'checked_at'})


def fetch(port, path, authenticated=True, *, payload=None, expected=None):
    try:
        response = open_local(f'http://127.0.0.1:{port}{path}', authenticated=authenticated, payload=payload)
    except HTTPError as exc:
        response = exc
    with response:
        require(response.status == (expected if expected is not None else (200 if authenticated else 401)),
                'unexpected HTTP status')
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
    as_of = snapshot_time(data['as_of'])
    for row in data['rows']:
        metadata(row, ROW, nested=('candidate_reasons', 'image_supply', 'image_actions'))
        require(type(row['account_id']) is int and row['account_id'] > 0 and isinstance(row['email'], str)
                and all(type(row[key]) is bool for key in ('has_oauth', 'has_login_credentials', 'can_confirm')),
                'invalid account metadata')
        require(row['eligibility'] in STATES and
                row['source'] in ('paid_to_free', 'first_free', 'unknown') and
                isinstance(row['candidate_reasons'], list) and
                all(v in ('historical_paid', 'workspace_issue') for v in row['candidate_reasons']),
                'invalid classification')
        validate_image(row, as_of)
    if view == 'candidates':
        require(counts['available'] == counts['plan_unconfirmed'] == 0, 'candidate count mismatch')
    return counts


def validate_image_supply_page(data):
    fields(data, {'overview', 'overview_stale', 'rows', 'total', 'page', 'page_size', 'as_of'})
    require(type(data['overview_stale']) is bool, 'invalid image overview freshness')
    require(all(type(data[key]) is int and data[key] == 1 for key in ('page', 'page_size')),
            'invalid image supply page')
    total, rows = data['total'], data['rows']
    require(type(total) is int and total >= 0, 'invalid image supply total')
    require(isinstance(rows, list) and len(rows) == min(total, data['page_size']),
            'image supply page count mismatch')
    as_of = snapshot_time(data['as_of'])
    for row in rows:
        fields(row, {'account_id', 'email', 'source_version', 'image_supply', 'image_actions'})
        require(type(row['account_id']) is int and row['account_id'] > 0
                and (row['email'] is None or isinstance(row['email'], str))
                and type(row['source_version']) is int and row['source_version'] >= 0,
                'invalid image supply row')
        validate_image(row, as_of)
        if data['overview_stale'] and row['image_supply'] is not None:
            require(not row['image_supply']['schedulable'], 'stale image overview has schedulable row')
    overview = data['overview']
    count_map(overview, IMAGE_OVERVIEW)
    for count in ('free_ready', 'free_covered', 'bindings'):
        require(overview[count] == overview[count + '_auth_free'] + overview[count + '_direct_image'],
                'invalid image source totals')
    require(overview['free_ready'] <= overview['free_covered'] <= overview['free_available'] and
            overview['free_available'] == overview['free_ready'] + overview['free_bound_other'] + overview['free_unbound'] and
            overview['free_covered'] <= overview['bindings'], 'invalid Free image coverage')
    return overview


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
    for path in ('/api/free-accounts', '/api/plan-confirmations?state=active', *sorted(ASSETS.keys() - {'/'})):
        denied = json.loads(fetch(port, path, False))
        require(denied.get('code') == 'admin_auth_required', 'missing administrator boundary')
    query_path = IMAGE_LOGIN + '/query'
    for path in (IMAGE_LOGIN, query_path):
        denied = json.loads(fetch(port, path, False, payload={}))
        require(denied.get('code') == 'admin_auth_required', 'missing image login administrator boundary')
    request_key = 'image-login-' + str(uuid.uuid4())
    plain = {'request_keys': [request_key]}
    for payload in (plain, {**plain, 'timeline_request_key': request_key}):
        queried = json.loads(fetch(port, query_path, payload=payload))
        fields(queried, {'success', 'as_of', 'items', 'progress_version'})
        require(type(queried['progress_version']) is int and queried['progress_version'] == 1,
                'invalid image login progress version')
        require(queried['success'] is True and isinstance(queried['as_of'], str) and
                queried['items'] == [{'request_key': request_key, 'found': False, 'receipt': None}],
                'invalid image login query result')
    foreign_key = 'image-login-' + str(uuid.uuid4())
    for payload in ({'request_keys': []}, {**plain, 'timeline_request_key': foreign_key}):
        invalid = json.loads(fetch(port, query_path, payload=payload, expected=400))
        require(invalid.get('code') == 'invalid_request', 'invalid image login query accepted')
    supply = json.loads(fetch(port, '/api/image-supply/accounts?view=bindings&page_size=1'))
    overview = validate_image_supply_page(supply)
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
    return {'port': port, 'asset_sha256': hashes, 'counts': views, 'image_pool': overview,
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
