import hashlib
import importlib.util
import json
import re
import unittest
from pathlib import Path
from unittest.mock import patch

spec = importlib.util.spec_from_file_location('release_check', Path(__file__).with_name('auth-free-release-check.py'))
check = importlib.util.module_from_spec(spec)
spec.loader.exec_module(check)


class FreeReleaseCheckTests(unittest.TestCase):
    def counts(self, total):
        return dict.fromkeys(check.STATES, 0) | {'total': total, 'available': total}

    def page(self, rows):
        return {'success': True, 'as_of': '2026-11-28T00:00:00Z', 'page': 1, 'page_size': 5,
                'matched_total': len(rows), 'counts': self.counts(len(rows)), 'rows': rows}

    def image_supply_page(self, total, rows):
        # Mirror the Go JSON DTO independently of the validator's field set.
        overview = dict(generated_images=0, free_available=total, free_ready=0, free_ready_auth_free=0,
                        free_ready_direct_image=0, free_covered=total, free_covered_auth_free=0,
                        free_covered_direct_image=total, free_bound_other=total, free_unbound=0, backfill=0,
                        first_free=0, unknown=0, needs_credentials=0, unconfigured=0, bindings=total,
                        bindings_auth_free=0, bindings_direct_image=total, ready=0, quota_remaining=0,
                        quota_unknown=0, quota_total=0, quota_total_unknown=0, quota_max=0)
        return dict(overview=overview, overview_stale=False, rows=rows, total=total, page=1, page_size=1,
                    as_of='2026-11-30T08:00:00Z')

    def image_supply_row(self):
        return dict(account_id=981234567654321, email=None, source_version=0, image_supply=None, image_actions=[])

    def test_image_supply_page_accepts_valid_responses(self):
        empty = self.image_supply_page(0, [])
        partial = self.image_supply_page(2, [self.image_supply_row()])
        partial['as_of'] = '2026-11-30T08:00:00.123456789Z'
        filtered = empty | {'overview': partial['overview']}
        for page in (empty, partial, filtered, empty | {'overview_stale': True}):
            with self.subTest(total=page['total']):
                self.assertEqual(check.validate_image_supply_page(page), page['overview'])

    def test_image_supply_page_rejects_invalid_pagination(self):
        row = self.image_supply_row()
        page = self.image_supply_page(1, [row])
        for field, value in (('rows', []), ('rows', [row, row]), ('rows', None), ('page', 2), ('page', True),
                             ('page_size', 2), ('page_size', True), ('total', True), ('total', -1), ('total', 1.0),
                             ('as_of', '2026-02-30T08:00:00Z'), ('as_of', '2026-11-30T08:00:00+00:00'),
                             ('as_of', 'malformed-timestamp'), ('as_of', None),
                             ('overview_stale', 1), ('overview_stale', 'false'), ('overview_stale', None)):
            with self.subTest(field=field, value=value):
                with self.assertRaises(check.CheckFailed):
                    check.validate_image_supply_page(page | {field: value})
        for key in ('total', 'overview_stale'):
            with self.assertRaisesRegex(check.CheckFailed, 'metadata field mismatch'):
                check.validate_image_supply_page({k: v for k, v in page.items() if k != key})

    def test_image_supply_scheduling_and_stopped_tasks(self):
        stamp = '2026-11-30T08:00:00Z'
        ready = dict(revision=2, state='ready', reason=None, quota_remaining=2, quota_reset_at=None,
                     checked_at=stamp, next_retry_at=None, updated_at=stamp, stale=False, schedulable=True,
                     quota_total=3, last_used_at=None, usage_revision=0, recent_usage=[],
                     cycle_success_ranges=[], enrollment_source='direct_image')
        task = dict(operation_id='91928c61-021c-45c4-94f1-f8e350df12a6', required_action='none', stopped=True,
                    phase='login', state='review_required', automatic=False, reauthorization=False,
                    blocked_by_settings=False, attempts=1, created_at=stamp, updated_at=stamp)
        stopped = ready | dict(state='review_required', schedulable=False, current_task=task)
        unreported = ready | dict(quota_mode='unreported', quota_remaining=None, schedulable=False)

        def verify(supply, actions=None, stale=False):
            row = self.image_supply_row() | dict(image_supply=supply, image_actions=actions or [])
            page = self.image_supply_page(1, [row]) | dict(overview_stale=stale)
            check.validate_image_supply_page(page)

        verify(ready)
        verify(unreported)
        checked = '2026-11-30T07:59:59.999999999Z'
        confirmed = unreported | dict(schedulable=True, checked_at=checked, quota_checked_at=checked)
        verify(confirmed)
        verify(confirmed | dict(quota_reset_at=checked))
        verify(confirmed | dict(quota_reset_at='2026-11-30T08:00:00.000000001Z'))
        verify(confirmed | dict(checked_at=stamp, quota_checked_at='2026-11-30T08:00:00.000Z'))
        for sample in (ready, confirmed):
            verify(sample | dict(cooldown_until=stamp))
            cooling = sample | dict(cooldown_until='2026-11-30T08:00:00.000000001Z')
            verify(cooling | dict(schedulable=False, dispatch_block_reason='image_poll_cooldown'))
            with self.assertRaisesRegex(check.CheckFailed, 'still cooling down'):
                verify(cooling)
            with self.assertRaisesRegex(check.CheckFailed, 'invalid image supply timestamp'):
                verify(sample | dict(cooldown_until='invalid'))
        with self.assertRaises(check.CheckFailed):
            check.validate_image(dict(image_supply=confirmed, image_actions=[]))
        verify(stopped, ['pause'])
        verify(ready | dict(stale=True, schedulable=False), stale=True)
        for invalid in (
            {k: v for k, v in ready.items() if k != 'schedulable'},
            ready | dict(schedulable=1), ready | dict(schedulable='true'), ready | dict(stale=0),
            ready | dict(stale=True), ready | dict(state='quota_wait'), ready | dict(quota_remaining=True),
            ready | dict(quota_remaining=0), ready | dict(quota_remaining=None), ready | dict(quota_remaining=-1),
            ready | dict(dispatch_block_reason='generation_lease'), ready | dict(quota_mode='unreported'),
            unreported | dict(quota_mode='unknown'), unreported | dict(schedulable=True),
            *({k: v for k, v in confirmed.items() if k != key} for key in
              ('quota_mode', 'quota_remaining', 'quota_reset_at', 'checked_at', 'quota_checked_at', 'schedulable')),
            confirmed | dict(quota_checked_at='2026-11-30T07:59:59.999999998Z'),
            confirmed | dict(checked_at='2026-11-30T08:00:01Z', quota_checked_at='2026-11-30T08:00:01Z'),
            confirmed | dict(checked_at='0001-01-01T00:00:00Z', quota_checked_at='0001-01-01T00:00:00Z'),
            confirmed | dict(quota_reset_at=stamp), confirmed | dict(quota_reset_at='2026-02-30T08:00:00Z'),
            confirmed | dict(stale=True), confirmed | dict(dispatch_block_reason='generation_lease'),
            stopped | dict(current_task=task | dict(stopped=1)),
            stopped | dict(current_task=task | dict(required_action='edit_credentials')),
            stopped | dict(current_task=task | dict(next_retry_at=stamp)),
            stopped | dict(next_retry_at=stamp),
            stopped | dict(current_task=task | dict(extra={'private': 'synthetic-marker'})),
        ):
            with self.assertRaises(check.CheckFailed) as caught:
                verify(invalid)
            self.assertNotIn('synthetic-marker', str(caught.exception))
        with self.assertRaisesRegex(check.CheckFailed, 'inconsistent stopped image task'):
            verify(stopped, ['retry'])
        with self.assertRaisesRegex(check.CheckFailed, 'stale image overview'):
            verify(ready, stale=True)

    def test_image_supply_page_rejects_invalid_row_metadata(self):
        row = self.image_supply_row()
        fixture_secret = 'sensitive-synthetic-marker'
        invalid_rows = (
            None,
            {},
            row | {'account_id': True},
            row | {'account_id': 0},
            row | {'email': 42},
            row | {'source_version': True},
            row | {'source_version': -1},
            row | {'image_supply': {'access_token': fixture_secret}},
            row | {'image_actions': None},
            row | {'image_actions': ['unsupported']},
            row | {'access_token': fixture_secret},
        )
        for invalid_row in invalid_rows:
            with self.subTest(row=invalid_row):
                with self.assertRaises(check.CheckFailed) as caught:
                    check.validate_image_supply_page(self.image_supply_page(1, [invalid_row]))
                self.assertNotIn(fixture_secret, str(caught.exception))

    def test_release_metadata_no_personal_output(self):
        row = dict.fromkeys(check.ROW)
        row.update(account_id=1, email='synthetic@example.test', has_oauth=True, has_login_credentials=True,
                   can_confirm=True, candidate_reasons=[], image_actions=['pause'], source='first_free', eligibility='available')
        # Mirror a serialized ImageSupplyStatus independently of the validator's
        # allowlist, including null fields whose Go tags do not use omitempty.
        supply = dict(revision=2, state='quota_wait', reason='quota_exhausted', quota_remaining=0,
                      quota_reset_at=None, checked_at='2026-11-30T08:00:00Z', next_retry_at=None,
                      updated_at='2026-11-30T08:00:00Z', stale=False, schedulable=False, quota_total=3, last_used_at=None,
                      usage_revision=0, recent_usage=[], cycle_success_ranges=[], enrollment_source='direct_image')
        event = dict(seq=1, at='now', outcome='failure', charge='unknown',
                     diagnostic=dict(id='0' * 32, stage='generate', code='upstream_timeout'))
        supply.update(recent_usage=[event], cycle_success_ranges=[[2, 3]], enrollment_source='direct_image',
                      quota_checked_at='2026-11-30T08:00:00Z', quota_recheck_not_before='2026-11-30T08:05:00Z',
                      dispatch_block_reason='quota_zero', quota_observation_code='quota_exhausted',
                      current_task=dict(operation_id='91928c61-021c-45c4-94f1-f8e350df12a6', required_action='none',
                                        phase='login', state='retry_wait', automatic=False, reauthorization=False,
                                        blocked_by_settings=False, attempts=1, created_at='2026-11-30T07:00:00Z',
                                        updated_at='2026-11-30T08:00:00Z', next_retry_at='2026-11-30T08:05:00Z'))
        binding = self.image_supply_row() | {'email': 'binding-fixture@example.test', 'source_version': 3,
                                             'image_supply': supply, 'image_actions': ['pause']}
        supply_page = self.image_supply_page(1, [binding])
        row['image_supply'] = supply
        batch = dict(id='1' * 32, state='active', trigger='manual', pause_reason=None, created_at='now',
                     finished_at=None, counts=dict.fromkeys(check.TOTALS, 0))
        batch['counts'].update(accepted=1, requested=1)
        item = dict.fromkeys(check.ITEM)
        item.update(id=4, account_id=1, disposition='accepted', state='queued')
        requests = []
        progress_version = 1
        queries = []

        def mock_fetch(port, path, authenticated=True, *, payload=None, expected=None):
            self.assertEqual(port, 28082)
            requests.append(path)
            if not authenticated:
                if path.startswith(check.IMAGE_LOGIN):
                    self.assertEqual(payload, {})
                return b'{"code":"admin_auth_required"}'
            if path in check.ASSETS:
                return path.encode()
            if path == check.IMAGE_LOGIN + '/query':
                keys = payload['request_keys']
                detail = payload.get('timeline_request_key')
                if keys and (detail is None or detail in keys):
                    self.assertIsNone(expected)
                    self.assertRegex(keys[0], r'^image-login-[0-9a-f-]{36}$')
                    queries.append('plain' if detail is None else 'detail')
                    result = {'success': True, 'as_of': 'now', 'progress_version': progress_version,
                              'items': [dict(request_key=keys[0], found=False, receipt=None)]}
                else:
                    self.assertEqual(expected, 400)
                    queries.append('empty' if not keys else 'foreign')
                    result = {'code': 'invalid_request'}
            elif path.startswith('/api/free-accounts?'):
                result = self.page([] if 'view=candidates' in path else [row])
            elif path == '/api/image-supply/accounts?view=bindings&page_size=1':
                result = supply_page
            elif path.endswith('?state=active'):
                result = {'success': True, 'batches': [batch]}
            else:
                self.assertEqual(path, '/api/plan-confirmations/' + batch['id'])
                result = {'success': True, 'batch': batch | {'items': [item]}}
            return json.dumps(result).encode()

        hashes = {key: hashlib.sha256(key.encode()).hexdigest() for key in check.ASSETS}
        with patch.object(check, 'fetch', mock_fetch):
            result = check.check(28082, hashes)
            self.assertEqual(queries, ['plain', 'detail', 'empty', 'foreign'])
            self.assertEqual(result['counts']['free']['available'], 1)
            self.assertEqual(result['image_pool']['free_covered_direct_image'], 1)
            self.assertNotIn('synthetic@example.test', json.dumps(result))
            self.assertNotIn(binding['email'], json.dumps(result))
            self.assertNotIn(str(binding['account_id']), json.dumps(result))
            self.assertNotIn(batch['id'], json.dumps(result))
            supply_page['rows'] = []
            with self.assertRaisesRegex(check.CheckFailed, '^image supply page count mismatch$'):
                check.check(28082, hashes)
            supply_page['rows'] = [binding]
            for progress_version in (True, 2):
                with self.assertRaisesRegex(check.CheckFailed, 'invalid image login progress version'):
                    check.check(28082, hashes)
            progress_version = 1
            with self.assertRaisesRegex(check.CheckFailed, 'static digest mismatch'):
                check.check(28082, hashes | {'/': '0' * 64})
            event['diagnostic']['access_token'] = 'fixture'
            with self.assertRaisesRegex(check.CheckFailed, 'metadata field mismatch'):
                check.check(28082, hashes)
            del event['diagnostic']['access_token']
            del supply['next_retry_at']
            with self.assertRaisesRegex(check.CheckFailed, 'metadata field mismatch'):
                check.check(28082, hashes)
            supply['next_retry_at'] = '2026-11-30T08:05:00Z'
            check.check(28082, hashes)
            for source in ('auth_free', 'direct_image'):
                supply['enrollment_source'] = source
                check.validate_image(row)
            supply['enrollment_source'] = 'unknown_source'
            with self.assertRaisesRegex(check.CheckFailed, 'invalid image source'):
                check.validate_image(row)
            supply['enrollment_source'] = 'direct_image'
            supply['dispatch_block_reason'] = 'raw_provider_value'
            with self.assertRaisesRegex(check.CheckFailed, 'invalid image quota blocker'):
                check.validate_image(row)
            supply['dispatch_block_reason'] = 'unknown'
            check.validate_image(row)
            supply['dispatch_block_reason'] = 'image_poll_cooldown'
            check.validate_image(row)
            supply['cooldown_until'] = '2026-11-30T08:05:00Z'
            check.validate_image(row)
            supply['cooldown_until'] = {'access_token': 'fixture-secret'}
            with self.assertRaisesRegex(check.CheckFailed, 'unexpected nested account data'):
                check.validate_image(row)
            del supply['cooldown_until']
            supply['current_task']['password'] = 'fixture-secret'
            with self.assertRaisesRegex(check.CheckFailed, 'metadata field mismatch'):
                check.validate_image(row)
            del supply['current_task']['password']
            row['image_supply'] = None
            check.list_counts(self.page([row]), 'free')
            row['access_token'] = 'synthetic-secret-value'
            with self.assertRaisesRegex(check.CheckFailed, 'metadata field mismatch'):
                check.check(28082, hashes)
        self.assertNotIn('/api/history', requests)

    def test_static_manifest_matches_registered_scripts(self):
        root = Path(__file__).resolve().parents[1] / 'cmd/server'
        server = (root / 'main.go').read_text()
        index = (root / 'index.html').read_text()
        scripts = set(re.findall(r'mux\.HandleFunc\("(/api/[^"]+\.js)"', server))
        page_scripts = set(re.findall(r'<script\b[^>]*\bsrc=["\'](/[^"\']+\.js)["\']', index))
        self.assertEqual(scripts, page_scripts)
        self.assertNotIn('/api/free-accounts.js', scripts)
        self.assertEqual(check.ASSETS.get('/'), 'index.html')
        self.assertEqual(set(check.ASSETS), {'/'} | scripts)
        for name in check.ASSETS.values():
            self.assertIn('//go:embed ' + name + '\n', server)
            self.assertTrue((root / name).is_file())


if __name__ == '__main__':
    unittest.main()
