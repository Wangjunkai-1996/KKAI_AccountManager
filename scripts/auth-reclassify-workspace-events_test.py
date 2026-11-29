import importlib.util
import json
from pathlib import Path
import sqlite3
import tempfile
import unittest

module_path = Path(__file__).with_name("auth-reclassify-workspace-events.py")
spec = importlib.util.spec_from_file_location("workspace_migration", module_path)
migration = importlib.util.module_from_spec(spec)
spec.loader.exec_module(migration)


class WorkspaceMigrationTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        folder = Path(self.temp.name)
        self.db, self.preview, self.backup, self.receipt = (
            folder / name for name in ("test.db", "preview.json", "backup.db", "receipt.json"))
        self.connection = sqlite3.connect(self.db)
        self.addCleanup(self.connection.close)
        self.connection.executescript("""
          PRAGMA journal_mode=WAL;
          CREATE TABLE accounts(id INTEGER PRIMARY KEY,email TEXT,status TEXT,sub2_policy TEXT,
            password_cipher BLOB,access_token_cipher BLOB,refresh_token_cipher BLOB,last_error_code TEXT,last_error TEXT,updated_at INTEGER);
          CREATE TABLE login_attempts(id INTEGER PRIMARY KEY,account_id INTEGER,status TEXT,error_code TEXT,
              finished_at INTEGER,stage TEXT,retryable INTEGER,http_status INTEGER,error_message TEXT,chatgpt_account_id TEXT);
          CREATE TABLE account_checks(id INTEGER PRIMARY KEY,account_id INTEGER,state TEXT,request_attempted INTEGER,
              credential_attempt_id INTEGER,finished_at INTEGER,error_code TEXT,stream_error_code TEXT);
          CREATE TABLE account_lifecycle_events(id INTEGER PRIMARY KEY,account_id INTEGER,email TEXT,source TEXT,status TEXT,
              reason TEXT,code TEXT,dedupe_key TEXT UNIQUE,observed_at INTEGER);
          CREATE TABLE sub2_imports(id INTEGER PRIMARY KEY,account_id INTEGER,destination_key TEXT,sub2_account_id INTEGER,
              operation_id TEXT,credential_version INTEGER,create_acknowledged INTEGER,state TEXT,last_error TEXT,updated_at INTEGER);
          INSERT INTO accounts VALUES(1,'fixture@example.test','deactivated','official_unavailable',X'',NULL,NULL,'payment_required','',5);
          INSERT INTO login_attempts VALUES(1,1,'success','',2,'',0,0,'','prior-team');
          INSERT INTO login_attempts VALUES(2,1,'failed','payment_required',5,'callback',0,402,'',NULL);
          INSERT INTO account_lifecycle_events VALUES(1,1,'fixture@example.test','official','deactivated','','payment_required','login_attempt:2',5);
          INSERT INTO sub2_imports VALUES(7,1,'test',22,'first',1,1,'cleanup_pending','',5);
          INSERT INTO account_lifecycle_events VALUES(2,1,'fixture@example.test','cleanup_authorization','deactivated','','payment_required','sub2-official:7:22:1:first',5);
        """)

    def test_correct_backup_retry_and_receipt(self):
        preview = migration.run(self.db, preview_path=self.preview)
        self.assertEqual(preview["counts"], {"correct": 1, "locked": 0, "isolate_bindings": 1})
        report = migration.run(self.db, apply_path=self.preview, backup=self.backup, receipt=self.receipt)
        account = self.connection.execute("SELECT status,sub2_policy,length(password_cipher) FROM accounts").fetchone()
        self.assertEqual(account, ("failed", "unknown", 0))
        self.assertEqual(self.connection.execute("SELECT state FROM sub2_imports").fetchone()[0], "cleanup_quarantined")
        self.assertEqual(len(report["changed"][0]["corrections"]), 2)
        with sqlite3.connect(self.backup) as backup:
            self.assertEqual(backup.execute("SELECT sub2_policy FROM accounts").fetchone()[0], "official_unavailable")
        self.receipt.unlink()
        self.assertEqual(migration.run(self.db, apply_path=self.preview, backup=self.backup, receipt=self.receipt), report)
        self.assertEqual(json.loads(self.receipt.read_text()), report)

    def test_independent_official_keeps_terminal(self):
        self.connection.execute("""INSERT INTO account_lifecycle_events VALUES(3,1,'fixture@example.test','official',
                      'deleted','','account_deleted','login_attempt:3',6)""")
        self.connection.commit()
        item = migration.run(self.db, preview_path=self.preview)["items"][0]
        self.assertEqual((item["decision"], item["reason"]), ("locked","personal_terminal_or_discard"))

    def test_drift_and_tampered_preview(self):
        data = migration.run(self.db, preview_path=self.preview)
        self.connection.execute("UPDATE login_attempts SET error_code='bad' WHERE id=2")
        self.connection.commit()
        with self.assertRaisesRegex(ValueError, "changed"):
            migration.run(self.db, apply_path=self.preview, backup=self.backup, receipt=self.receipt)
        data["items"]=[]
        self.preview.write_text(json.dumps(data))
        with self.assertRaisesRegex(ValueError, "invalid"):
            migration.run(self.db, apply_path=self.preview, backup=self.backup, receipt=self.receipt)
        self.assertFalse(self.backup.exists())

    def test_matching_timestamp_drift_requires_new_preview(self):
        migration.run(self.db, preview_path=self.preview)
        self.connection.execute("UPDATE login_attempts SET finished_at=8 WHERE id=2")
        self.connection.execute("UPDATE account_lifecycle_events SET observed_at=8")
        self.connection.commit()
        with self.assertRaisesRegex(ValueError, "changed"):
            migration.run(self.db, apply_path=self.preview, backup=self.backup, receipt=self.receipt)
        self.assertFalse(self.backup.exists())

    def test_unknown_grant_quarantines_without_unlocking(self):
        self.connection.execute("UPDATE account_lifecycle_events SET code='unknown' WHERE id=2")
        self.connection.commit()
        item = migration.run(self.db, preview_path=self.preview)["items"][0]
        self.assertEqual((item["decision"], item["quarantine"]), ("locked", [7]))
        migration.run(self.db, apply_path=self.preview, backup=self.backup, receipt=self.receipt)
        self.assertEqual(self.connection.execute("SELECT state FROM sub2_imports").fetchone()[0], "cleanup_quarantined")

    def test_verified_correction_cancels_only_pending_work(self):
        self.connection.executescript("""
          CREATE TABLE account_deliveries(id INTEGER PRIMARY KEY, account_id INTEGER,state TEXT,retry_count INTEGER,
                next_retry_at INTEGER,manual_action TEXT,last_error TEXT,updated_at INTEGER);
          INSERT INTO account_deliveries VALUES(1,1,'pending',0,1,'','',1);
          INSERT INTO account_deliveries VALUES(2,1,'completed',0,NULL,'','',1);
        """)
        item = migration.run(self.db, preview_path=self.preview)["items"][0]
        self.assertEqual([w["id"] for w in item["pending_work"]["account_deliveries"]], [1])
        migration.run(self.db, apply_path=self.preview, backup=self.backup, receipt=self.receipt)
        states = list(self.connection.execute("SELECT state,next_retry_at FROM account_deliveries ORDER BY id"))
        self.assertEqual(states, [("canceled",None),("completed",None)])

    def test_discard_requires_matching_stage_and_nontransient_failure(self):
        for code, stage, status, retry, discard in [
            ("email_verification_required", "password", 403, 0, False),
            ("invalid_password", "email", 403, 0, False),
            ("email_verification_needed", "EMAIL", 403, 0, True),
            ("invalid_credentials", "email", 401, 0, True),
            ("wrong_password", "password", 401, 0, True),
            ("invalid_password", "password", 403, 1, False),
            *(("credentials_rejected", "password", status, 0, False) for status in [407,408,425,429,500,503]),
        ]:
            with self.subTest(code=code, stage=stage, status=status, retry=retry):
                self.connection.execute("DELETE FROM login_attempts WHERE id=3")
                self.connection.execute("""INSERT INTO login_attempts VALUES
                  (3,1,'failed',?,7,?,?,?,'',NULL)""", (code,stage,retry,status))
                self.connection.commit()
                with migration.closing(migration.open_db(self.db, "ro")) as db:
                    item = migration.preview(db)["items"][0]
                self.assertEqual(item["decision"], "locked" if discard else "correct")


if __name__ == "__main__":
    unittest.main()
