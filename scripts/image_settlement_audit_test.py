"""Synthetic timeout accounting cases. No service or credentials needed."""
from pathlib import Path
import sqlite3
import unittest


class SettlementAudit(unittest.TestCase):
    def test_overdue_cohort(self):
        db = sqlite3.connect(':memory:')
        self.addCleanup(db.close)
        db.executescript("""
            CREATE TABLE generation_attempts(id,managed,expires_at,finished_at,submit_intent_at,outcome);
            CREATE TABLE managed_generation_evidence(attempt_id,kind,conflicted);
            INSERT INTO generation_attempts VALUES
                (1,1,1,NULL,1,NULL), (2,1,1,NULL,NULL,NULL), (3,1,1,NULL,1,NULL),
                (4,1,1,NULL,1,NULL), (5,1,1,NULL,1,NULL), (6,1,1,12,1,'used'),
                (7,1,1,12,1,'rejected'), (8,1,1,12,NULL,'not_sent'), (9,1,1,12,1,'used'),
                (10,1,1,10,1,'used'), (11,1,10,NULL,1,NULL), (12,0,1,NULL,1,NULL);
            INSERT INTO managed_generation_evidence VALUES
                (3,'used',0), (4,'rejected',0), (5,'used',1), (9,'rejected',0);
            PRAGMA query_only=ON;
        """)
        sql = Path(__file__).with_name('image_settlement_audit.sql').read_text()
        self.assertEqual(dict(db.execute(sql, {'cutoff': 10})), {
            1: '待核对·扣额未知', 2: '待核对·无提交记录', 3: '待入账·已确认扣额',
            4: '待入账·已确认拒绝', 5: '证据冲突', 6: '已结算·已扣额',
            7: '已结算·已拒绝', 8: '已结算·未提交', 9: '证据冲突',
        })


if __name__ == '__main__':
    unittest.main()
