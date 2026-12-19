import copy
import io
import json
import sqlite3
import tempfile
import unittest
from contextlib import redirect_stdout
from pathlib import Path
from archive import archive, archive_historical, historical_rows


class ArchiveTest(unittest.TestCase):
    def test_cycle_and_late_evidence(self):
        with tempfile.TemporaryDirectory() as folder:
            source, target = Path(folder)/'source', Path(folder)/'audit'
            db = sqlite3.connect(source)
            self.addCleanup(db.close)
            db.executescript("""
              CREATE TABLE ledger(singleton,ledger_id);
              INSERT INTO ledger VALUES(1,'test');
              CREATE TABLE accounts(id,payload);
              INSERT INTO accounts VALUES(1,'{"_cgimg_managed":{"quota_checked_at":"1970-01-01T00:00:01Z","quota_reset_at":"1970-01-01T00:00:20Z"}}');
              CREATE TABLE generation_attempts(id,account_id,managed,submit_intent_at,expires_at,outcome,finished_at,refresh_intent_at,refresh_completed_at);
              INSERT INTO generation_attempts VALUES
                ('a',1,1,3,10,NULL,NULL,NULL,NULL),('b',1,1,4,11,NULL,NULL,NULL,NULL),
                ('c',1,1,NULL,10,NULL,NULL,NULL,NULL),('d',1,1,4,11,'used',12,NULL,NULL),
                ('e',1,1,2,12,NULL,NULL,3,NULL),('f',1,1,21,25,NULL,NULL,NULL,NULL);
              CREATE TABLE managed_generation_evidence(attempt_id);
              INSERT INTO managed_generation_evidence VALUES('b');
            """)
            original = source.read_bytes()
            self.assertEqual(archive(source,target,19), (0,0))
            self.assertEqual(archive(source,target,20), (1,1))
            self.assertEqual(archive(source,target,30), (0,1))
            self.assertEqual(source.read_bytes(), original)
            db.execute("INSERT INTO managed_generation_evidence VALUES('a')")
            db.commit()
            self.assertEqual(archive(source,target,31), (0,0))
            audit = sqlite3.connect(target)
            self.addCleanup(audit.close)
            self.assertEqual(audit.execute('SELECT closed,superseded FROM archive').fetchall(), [(20,31)])


class HistoricalArchiveTest(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.source, self.target = Path(folder.name)/'source', Path(folder.name)/'archive'
        self.db = sqlite3.connect(self.source)
        self.audit = sqlite3.connect(self.target)
        self.addCleanup(self.db.close)
        self.addCleanup(self.audit.close)
        self.db.executescript("""
            CREATE TABLE ledger(singleton,ledger_id);
            INSERT INTO ledger VALUES(1,'test');
            CREATE TABLE accounts(id PRIMARY KEY,payload);
            CREATE TABLE reservations(account_id,lease_id,attempt_id,historical_seq);
            INSERT INTO reservations VALUES('local','private-lease',NULL,17);
            CREATE TABLE generation_attempts(id,account_id,managed,submit_intent_at,expires_at,
                outcome,finished_at,refresh_intent_at,refresh_completed_at);
            CREATE TABLE managed_generation_evidence(attempt_id);
        """)
        self.event = {'seq':17, 'outcome':'failure', 'charge':'unknown', 'at':'1970-01-01T00:00:02Z',
                      'diagnostic':{'id':'private-diag'}, 'code':'timeout'}
        self.managed = {'account_id':101, 'source_instance':'source', 'recent_usage':[self.event],
                        'quota_reset_at':'1970-01-01T00:00:20Z'}
        self.payload = {'_cgimg_managed':self.managed, 'access_token':'private-token'}
        self.receipt = {'seq':17, 'lease_id':'private-lease', 'result':'superseded_unconfirmed',
                        'historical_usage':copy.deepcopy(self.event), 'previous_reset_at':self.managed['quota_reset_at'],
                        'reconciled_at':'1970-01-01T00:00:24Z', 'quota_reset_at':'1970-01-01T00:01:00Z',
                        'quota_remaining':0, 'managed_revision':2, 'credential_revision':1}

    def save(self):
        self.db.execute('INSERT OR REPLACE INTO accounts VALUES(?,?)', ('local',json.dumps(self.payload)))
        self.db.commit()

    def scan(self, now):
        original = self.source.read_bytes()
        output = io.StringIO()
        with redirect_stdout(output):
            self.assertEqual(archive(self.source, self.target, now, log=True), (0,0))
        self.assertEqual(self.source.read_bytes(), original)
        return output.getvalue().strip()

    def results(self):
        return self.audit.execute('SELECT first_seen,reconciled,charge FROM historical_archive').fetchall()

    def test_expired_hold_is_pending_until_verified_and_old_snapshot_cannot_undo(self):
        self.save()
        self.scan(10)
        self.payload['_cgimg_historical_quota_reconciliation'] = self.receipt
        self.save()
        self.assertTrue(self.scan(25).endswith('historical_pending=1 historical_reconciled=0'))
        self.assertEqual(self.results(), [(10,None,'unknown')])
        stale = historical_rows(self.db)
        self.db.execute('DELETE FROM reservations')
        self.managed['recent_usage'] = []
        self.managed['quota_reset_at'] = self.receipt['quota_reset_at']
        self.save()
        self.assertTrue(self.scan(26).endswith('historical_pending=0 historical_reconciled=1'))
        with self.audit:
            archive_historical(self.audit, 'test', stale, 25)
        self.scan(70)
        self.assertEqual(self.results(), [(10,24,'unknown')])
        for secret in (b'private-lease', b'private-diag', b'private-token'):
            self.assertNotIn(secret, self.target.read_bytes())

    def test_incomplete_observation_then_matching_or_conflicting_proof(self):
        self.managed['recent_usage'] = []
        self.save()
        self.scan(10)
        self.assertEqual(self.audit.execute('SELECT event_digest FROM historical_archive').fetchone(), (None,))
        self.managed['recent_usage'] = [self.event]
        self.save()
        self.scan(20)
        self.assertIsNotNone(self.audit.execute('SELECT event_digest FROM historical_archive').fetchone()[0])
        self.db.execute('DELETE FROM reservations')
        for patch in ({'lease_id':'other'}, {'seq':18}, {'historical_usage':{**self.event, 'code':'different'}},
                      {'previous_reset_at':'1970-01-01T00:00:21Z'}, {'quota_remaining':True},
                      {'reconciled_at':'1970-01-01T00:00:19Z'}, {'quota_reset_at':'1970-01-01T00:00:24Z'}):
            with self.subTest(patch=patch):
                self.payload['_cgimg_historical_quota_reconciliation'] = {**self.receipt, **patch}
                self.save()
                self.scan(25)
                self.assertEqual(self.results(), [(10,None,'unknown')])
        self.payload['_cgimg_historical_quota_reconciliation'] = self.receipt
        for field, altered in (('source_instance','changed'), ('account_id',102),
                               ('recent_usage',[{**self.event, 'code':'different'}])):
            previous = self.managed[field]
            self.managed[field] = altered
            self.save()
            self.scan(25)
            self.assertEqual(self.results(), [(10,None,'unknown')])
            self.managed[field] = previous
        self.save()
        self.scan(25)
        self.assertEqual(self.results(), [(10,24,'unknown')])

    def test_first_scan_after_settlement_needs_independent_migration_evidence(self):
        self.db.execute('DELETE FROM reservations')
        self.payload['_cgimg_historical_quota_reconciliation'] = self.receipt
        self.save()
        self.scan(25)
        self.assertEqual(self.results(), [])
        self.payload['_cgimg_migration_lease'] = {'id':'private-lease', 'diagnostic_id':'changed'}
        self.save()
        self.scan(26)
        self.assertEqual(self.results(), [])
        self.payload['_cgimg_migration_lease']['diagnostic_id'] = 'private-diag'
        self.save()
        self.scan(27)
        self.assertEqual(self.results(), [(27,24,'unknown')])


if __name__ == '__main__':
    unittest.main()
