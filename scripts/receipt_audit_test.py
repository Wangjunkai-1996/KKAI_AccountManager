import sqlite3
import tempfile
import unittest
from contextlib import closing
from pathlib import Path

from receipt_audit import record


class ReceiptAudit(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.folder = Path(folder.name)
        self.row = dict(case="a"*64, observed_ms=1, intent="enroll", matches=1,
                        same_operation=True, same_revision=True, effect="applied",
                        quota="unreported", local="pending")

    def audit(self, **changes):
        return record(self.folder, [dict(self.row, **changes)])[0]

    def test_write_evidence_separate_from_acceptance(self):
        result = self.audit()
        self.assertEqual((result["remote"], result["quota"], result["audit"]),
                         ("applied", "unreported", "remote_only"))
        self.assertEqual(self.audit(observed_ms=2, quota="uncertain")["audit"], "remote_only")
        self.assertEqual(self.audit(observed_ms=3, local="applied", quota="reported")["audit"], "matched")

    def test_missing_never_proves_removal(self):
        self.row.update(intent="remove", quota="n/a", matches=0, same_operation=False,
                        same_revision=False, effect="unknown")
        for t in (1, 2, 3):
            self.assertEqual(self.audit(observed_ms=t)["audit"], "open")
        with self.assertRaises(ValueError):
            self.audit(observed_ms=4, effect="applied")
        self.assertEqual(self.audit(observed_ms=5, matches=1, same_operation=True,
                                    same_revision=True, effect="rejected", local="rejected")["audit"], "matched")

    def test_conflicts(self):
        for i, changes in enumerate([dict(matches=2), dict(same_operation=False),
                                     dict(same_revision=False), dict(local="rejected")]):
            self.assertEqual(self.audit(case=str(i)*64, **changes)["audit"], "review")
        self.audit()
        self.assertEqual(self.audit(observed_ms=2, effect="rejected")["audit"], "review")
        self.assertEqual(self.audit(observed_ms=3, local="applied")["audit"], "review")

    def test_previous_local_outcome_cannot_disappear(self):
        self.assertEqual(self.audit(local="rejected")["audit"], "review")
        self.assertEqual(self.audit(observed_ms=2, local="applied")["audit"], "review")

    def test_replay_atomicity_and_order(self):
        self.assertEqual(self.audit(), self.audit())
        self.audit(observed_ms=2)
        with self.assertRaises(ValueError):
            self.audit()
        with self.assertRaises(ValueError):
            record(self.folder, [dict(self.row, case="b"*64), dict(self.row, observed_ms=2, effect="pending")])
        with closing(sqlite3.connect(self.folder/"receipt-audit.sqlite3")) as db:
            self.assertEqual(db.execute("SELECT count(*) FROM receipt_events").fetchone(), (2,))

    def test_rejects_unsafe_input(self):
        for change in (dict(extra="private"), dict(matches=True), dict(same_operation=1), dict(case="raw")):
            with self.assertRaises(ValueError):
                self.audit(**change)
        with closing(sqlite3.connect(self.folder/"receipt-audit.sqlite3")) as db:
            db.execute("CREATE TABLE unrelated(id)")
            with self.assertRaises(ValueError):
                self.audit()
            self.assertEqual(db.execute("SELECT name FROM sqlite_master").fetchall(), [("unrelated",)])


if __name__ == "__main__":
    unittest.main()
