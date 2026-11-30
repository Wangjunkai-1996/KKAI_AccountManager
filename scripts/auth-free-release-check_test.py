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
        supply = dict.fromkeys(check.IMAGE)
        event = dict(seq=1, at='now', outcome='failure', charge='unknown',
                     diagnostic=dict(id='0' * 32, stage='generate', code='upstream_timeout'))
        supply.update(recent_usage=[event], cycle_success_ranges=[[2, 3]], current_task=dict.fromkeys(check.IMAGE_TASK))
        row['image_supply'] = supply
        batch = dict(id='1' * 32, state='active', trigger='manual', pause_reason=None, created_at='now',
                     finished_at=None, counts=dict.fromkeys(check.TOTALS, 0))
        batch['counts'].update(accepted=1, requested=1)
        item = dict.fromkeys(check.ITEM)
        item.update(id=4, account_id=1, disposition='accepted', state='queued')
        requests = []

        def mock_fetch(port, path, authenticated=True):
            self.assertEqual(port, 28082)
            requests.append(path)
            if not authenticated:
                return b'{"code":"admin_auth_required"}'
            if path in check.ASSETS:
                return path.encode()
            if path.startswith('/api/free-accounts?'):
                result = self.page([] if 'view=candidates' in path else [row])
            elif path.endswith('?state=active'):
                result = {'success': True, 'batches': [batch]}
            else:
                self.assertEqual(path, '/api/plan-confirmations/' + batch['id'])
                result = {'success': True, 'batch': batch | {'items': [item]}}
            return json.dumps(result).encode()

        hashes = {key: hashlib.sha256(key.encode()).hexdigest() for key in check.ASSETS}
        with patch.object(check, 'fetch', mock_fetch):
            result = check.check(28082, hashes)
            self.assertEqual(result['counts']['free']['available'], 1)
            self.assertNotIn('synthetic@example.test', json.dumps(result))
            self.assertNotIn(batch['id'], json.dumps(result))
            with self.assertRaisesRegex(check.CheckFailed, 'static digest mismatch'):
                check.check(28082, hashes | {'/': '0' * 64})
            event['diagnostic']['access_token'] = 'fixture'
            with self.assertRaisesRegex(check.CheckFailed, 'metadata field mismatch'):
                check.check(28082, hashes)
            del event['diagnostic']['access_token']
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
