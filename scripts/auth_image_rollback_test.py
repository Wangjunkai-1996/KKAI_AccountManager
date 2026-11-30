#!/usr/bin/env python3
"""Offline tests for the fail-closed legacy rollback barrier."""
import hashlib
import sqlite3
import unittest

import auth_image_rollback as rollback


class ImageRollbackTests(unittest.TestCase):
    def fixture(self):
        db = sqlite3.connect(":memory:")
        self.addCleanup(db.close)
        db.executescript("""
        CREATE TABLE accounts(id INTEGER PRIMARY KEY,email TEXT UNIQUE,password_cipher BLOB NOT NULL,
          status TEXT DEFAULT 'active',created_at INTEGER DEFAULT 0,updated_at INTEGER DEFAULT 0,
          login_credentials_revision INTEGER DEFAULT 0);
        CREATE TABLE login_attempts(id INTEGER PRIMARY KEY,account_id INTEGER,status TEXT);
        CREATE TABLE image_bindings(id INTEGER PRIMARY KEY,source_instance TEXT,target_instance TEXT,auth_account_id INTEGER,
          enrollment_source TEXT,managed_revision INTEGER,accepted_revision INTEGER,active_revision INTEGER,
          desired_state TEXT,state TEXT,updated_at INTEGER);
        CREATE TABLE image_tasks(id INTEGER PRIMARY KEY,binding_id INTEGER,operation_id TEXT,desired_state TEXT,reason TEXT,
          managed_revision INTEGER,source_auth_version INTEGER,enrollment_source TEXT,input_credential_revision INTEGER,
          state TEXT,phase TEXT,sent INTEGER,result_json TEXT DEFAULT '{}',created_at INTEGER,updated_at INTEGER);
        CREATE TABLE account_credential_repairs(account_id INTEGER PRIMARY KEY,continuation_target TEXT,image_task_id INTEGER,state TEXT);
        """)
        fixture = rollback.seed_rehearsal(db)
        db.commit()
        return db, fixture

    def test_freeze_and_explicit_release(self):
        db, fixture = self.fixture()
        binary = hashlib.sha256(b"legacy-fixture").hexdigest()
        before = rollback.install_guard(db, binary)
        aid = fixture["direct_ids"][0]
        bid, tid = db.execute("SELECT b.id,t.id FROM image_bindings b JOIN image_tasks t ON t.binding_id=b.id WHERE auth_account_id=?", (aid,)).fetchone()
        commands = [
            ("UPDATE image_tasks SET state='running' WHERE id=?", (tid,)),
            ("UPDATE image_bindings SET managed_revision=3 WHERE id=?", (bid,)),
            ("DELETE FROM image_bindings WHERE id=?", (bid,)),
            ("INSERT INTO image_tasks(binding_id,operation_id,state) VALUES(?,'legacy-op','queued')", (bid,)),
            ("UPDATE accounts SET password_cipher=X'01' WHERE id=?", (aid,)),
            ("UPDATE accounts SET status='running' WHERE id=?", (aid,)),
            ("DELETE FROM accounts WHERE id=?", (aid,)),
            ("INSERT INTO login_attempts(account_id,status) VALUES(?,'running')", (aid,)),
            ("INSERT INTO account_credential_repairs(account_id,continuation_target,state) VALUES(?,'sub2','queued')", (aid,)),
            ("INSERT INTO account_credential_repairs(account_id,continuation_target,state) VALUES(?,'image','queued')", (fixture["ordinary_id"],)),
        ]
        for statement, args in commands:
            with self.subTest(sql=statement), self.assertRaisesRegex(sqlite3.IntegrityError, "image_rollback_read_only"):
                db.execute(statement, args)
        db.execute("UPDATE accounts SET password_cipher=X'02' WHERE id=?", (fixture["ordinary_id"],))
        self.assertEqual(rollback.verify_guard(db, binary), before)
        with self.assertRaisesRegex(RuntimeError, "does not match"):
            rollback.release_guard(db, "0" * 64)
        self.assertEqual(rollback.verify_guard(db, binary), before)
        rollback.release_guard(db, binary)
        db.execute("UPDATE accounts SET password_cipher=X'03' WHERE id=?", (aid,))
        db.execute("UPDATE image_tasks SET state='running' WHERE id=?", (tid,))

    def test_unresolved_or_running_work_is_never_frozen(self):
        for change in ("UPDATE image_tasks SET state='running' WHERE sent=0",
                       "UPDATE image_bindings SET accepted_revision=1 WHERE auth_account_id=(SELECT MAX(auth_account_id) FROM image_bindings)"):
            db, _ = self.fixture()
            db.execute(change)
            with self.subTest(sql=change), self.assertRaises(RuntimeError):
                rollback.install_guard(db, "1" * 64)
            self.assertEqual(db.execute("SELECT COUNT(*) FROM sqlite_master WHERE type='trigger'").fetchone()[0], 0)

    def test_tampered_guard_is_not_silently_released(self):
        db, _ = self.fixture()
        rollback.install_guard(db, "1" * 64)
        name = next(iter(rollback.guard_definitions()))
        db.execute(f"DROP TRIGGER {name}")
        with self.assertRaisesRegex(RuntimeError, "SQL changed"):
            rollback.release_guard(db, "1" * 64)

    def test_incomplete_schema_fails_closed(self):
        db = sqlite3.connect(":memory:")
        self.addCleanup(db.close)
        with self.assertRaisesRegex(RuntimeError, "complete batch-login schema"):
            rollback.install_guard(db, "1" * 64)


if __name__ == "__main__":
    unittest.main()
