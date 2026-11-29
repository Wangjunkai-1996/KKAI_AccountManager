"""Local CLI fixture for read-only recovery and downgrade diagnostics."""
import json
from pathlib import Path
import sqlite3
import subprocess
import sys
import tempfile


tool = Path(__file__).with_name("auth-review-recovery.py")
with tempfile.TemporaryDirectory() as directory:
    db = Path(directory) / "fixture.db"
    conn = sqlite3.connect(db)
    conn.executescript("""
        CREATE TABLE account_recovery_tasks(id INTEGER PRIMARY KEY,account_id,state,failure_stage,error_code,
            retry_action,source_credential_attempt_id,result_credential_attempt_id,updated_at,binding_snapshot);
        INSERT INTO account_recovery_tasks VALUES (7,11,'failed','validating','old_error','resume',5,0,100,NULL);
        CREATE TABLE account_recovery_rechecks(task_id,state);
        INSERT INTO account_recovery_rechecks VALUES (9,'pending');
        CREATE TABLE account_deliveries(id,state);
        CREATE TABLE account_credential_repairs(account_id,state);
    """)

    def run(*args, code=0):
        result = subprocess.run([sys.executable, "-B", str(tool), "--db", str(db), *args],
                                capture_output=True, text=True, timeout=3)
        assert result.returncode == code, (args, result.returncode, result.stderr)
        if "--check-downgrade" in args:
            assert "backup integrity" in result.stderr and "Concurrent writes" in result.stderr
        return json.loads(result.stdout) if result.stdout else None

    before = db.read_bytes()
    assert [row["id"] for row in run()] == [7]
    blockers = run("--check-downgrade", code=1)
    assert blockers["recovery_tasks"] == [{"id": 7, "state": "failed"}]
    assert blockers["rechecks"] == [{"task_id": 9, "state": "pending"}]
    run("--close", "7", code=2)
    assert db.read_bytes() == before
    conn.execute("UPDATE account_recovery_tasks SET state='completed'")
    conn.execute("UPDATE account_recovery_rechecks SET state='passed'")
    conn.commit()
    assert run() == []
    assert not any(run("--check-downgrade").values())
    conn.close()
print("PASS: read-only diagnostics, legacy records, pending rechecks and empty downgrade queues")
