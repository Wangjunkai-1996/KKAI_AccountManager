#!/usr/bin/env python3
"""Report legacy recovery checkpoints and outstanding work before a downgrade."""
import argparse
import json
import sqlite3
import sys
from pathlib import Path


def downgrade_blockers(db):
    # The old monitor can adopt legacy failures even when they have no retry timestamp.
    tasks = db.execute("""SELECT id,state FROM account_recovery_tasks
        WHERE state NOT IN ('failed','unknown','canceled','completed') OR
              (state IN ('failed','unknown') AND (retry_action IN ('','resume','relogin')
               OR binding_snapshot IS NOT NULL OR error_code IN ('binding_evidence_missing','identity_changed')))
        ORDER BY id""")
    rechecks = db.execute("""SELECT task_id,state FROM account_recovery_rechecks
        WHERE state IN ('pending','checking') ORDER BY task_id""")
    repairs = db.execute("""SELECT account_id,state FROM account_credential_repairs
        WHERE state IN ('queued','checking','retry_wait','recovery_queued') ORDER BY account_id""")
    deliveries = db.execute("""SELECT id,state FROM account_deliveries
        WHERE state IN ('queued','checking','importing','retry_wait','verifying') ORDER BY id""")
    return {"recovery_tasks": [dict(row) for row in tasks], "rechecks": [dict(row) for row in rechecks],
            "repairs": [dict(row) for row in repairs], "deliveries": [dict(row) for row in deliveries]}


def main():
    p = argparse.ArgumentParser(description=__doc__, epilog=(
        "For a downgrade, run --check-downgrade on the stopped database after the release idle check and "
        "verified consistent backup, before starting an old worker. This checks existing recovery work only."))
    p.add_argument("--db", type=Path, required=True, help="existing SQLite database path")
    p.add_argument("--check-downgrade", action="store_true", help="report active or pending work for an old worker")
    args = p.parse_args()
    db = sqlite3.connect(args.db.resolve().as_uri() + "?mode=ro", uri=True)
    db.row_factory = sqlite3.Row
    try:
        db.execute("BEGIN")
        if args.check_downgrade:
            output = downgrade_blockers(db)
            print("Read-only queue snapshot. Service stop, release idle checks and backup integrity "
                  "must be verified separately. Concurrent writes can invalidate this result.", file=sys.stderr)
        else:
            output = [dict(row) for row in db.execute("""SELECT id,account_id,state,failure_stage,error_code,
                source_credential_attempt_id,result_credential_attempt_id,updated_at
                FROM account_recovery_tasks WHERE binding_snapshot IS NULL AND state NOT IN ('completed','canceled')
                ORDER BY id""")]
        print(json.dumps(output, ensure_ascii=False, sort_keys=True))
        return int(args.check_downgrade and any(output.values()))
    finally:
        db.close()


if __name__ == "__main__":
    try:
        raise SystemExit(main())
    except (ValueError, sqlite3.Error) as exc:
        raise SystemExit(str(exc))
