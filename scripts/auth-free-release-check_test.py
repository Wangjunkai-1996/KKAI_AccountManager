import hashlib
import importlib.util
import json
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

    def test_release_metadata_no_personal_output(self):
        row = dict.fromkeys(check.ROW)
        row.update(account_id=1, email='synthetic@example.test', has_oauth=True, has_login_credentials=True,
                   can_confirm=True, candidate_reasons=[], image_actions=['pause'], source='first_free', eligibility='available')
        # Mirror a serialized ImageSupplyStatus independently of the validator's
        # allowlist, including null fields whose Go tags do not use omitempty.
        supply = dict(revision=2, state='quota_wait', reason='quota_exhausted', quota_remaining=0,
                      quota_reset_at=None, checked_at='2026-11-30T08:00:00Z', next_retry_at=None,
                      updated_at='2026-11-30T08:00:00Z', stale=False, quota_total=3, last_used_at=None,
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
        overview = dict(generated_images=0, free_available=1, free_ready=0, free_ready_auth_free=0,
                        free_ready_direct_image=0, free_covered=1, free_covered_auth_free=0, free_covered_direct_image=1,
                        free_bound_other=1, free_unbound=0, backfill=0, first_free=0, unknown=0, needs_credentials=0,
                        unconfigured=0, bindings=1, bindings_auth_free=0, bindings_direct_image=1, ready=0,
                        quota_remaining=0, quota_unknown=0, quota_total=0, quota_total_unknown=0, quota_max=0)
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
            elif path.startswith('/api/image-supply/accounts?'):
                result = dict(overview=overview, rows=[], total=1, page=1, page_size=1, as_of='now')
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
            self.assertNotIn(batch['id'], json.dumps(result))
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
        import re
        scripts = set(re.findall(r'mux\.HandleFunc\("(/api/[^"]+\.js)"', server))
        self.assertEqual(set(check.ASSETS), {'/'} | scripts)
        for name in check.ASSETS.values():
            self.assertIn('//go:embed ' + name + '\n', server)
            self.assertTrue((root / name).is_file())


if __name__ == '__main__':
    unittest.main()
