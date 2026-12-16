"""Offline pagination checks for the image service using disposable synthetic data."""

import json
import os
from functools import partial
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest.mock import patch
from uuid import UUID

from cgimg import http_accounts, http_managed, http_sqlite_readonly
from cgimg.http_managed_schema import M, RECEIPT_FIELDS
from cgimg.http_sqlite_ledger import initialize_isolated


def synthetic_row(i, last=26):
    item = dict.fromkeys(RECEIPT_FIELDS)
    item.update(source_instance="fixture", account_id=i, operation_id=str(UUID(int=i)),
                accepted_revision=1, active_revision=1, credential_revision=1,
                state="paused", desired_state="paused", permanent=False,
                terminal_blocked=False, digest="0" * 64)
    row = {http_accounts.ID_FIELD: f"fixture-{i}", M: item}
    if i == last - 1:
        item["quota_remaining"] = 3
    if i == last:
        # Only the last row is waiting for quota without a planned check.
        item.update(state="quota_wait", desired_state="active",
                    web_user_id="fixture-user", workspace_id="fixture-workspace")
        row.update(access_token="synthetic-only", refresh_token="synthetic-only")
    return row


def observe(query):
    epoch = 1_800_000_000
    with patch("time.time", return_value=epoch) as clock:
        first = query("fixture", limit=25)
        last = query("fixture", after=25, limit=25)
        assert first["next_after_account_id"] == 25 and last["next_after_account_id"] is None
        assert len(first["rows"]) == 25 and len(last["rows"]) == 1
        assert first["snapshot_revision"] == last["snapshot_revision"]
        clock.return_value += 1
        again = query("fixture", limit=25)
        later = query("fixture", after=25, limit=25)
        assert first == again and last == later
        assert "quota_recheck_not_before" not in later["rows"][0]
        assert later["rows"][0]["dispatch_block_reason"] == "quota_unknown"
        return first, last


def assess_pages(directory, count):
    ledger = initialize_isolated(directory / f"sqlite-{count}", "synthetic")
    with ledger._transaction(write=True) as db:
        db.executemany("INSERT INTO accounts (payload) VALUES (?)",
                       ((json.dumps(synthetic_row(i, count)),) for i in range(1, count + 1)))
    query = partial(http_sqlite_readonly.query, ledger, "fixture", limit=25)
    with patch("time.time", return_value=1_800_000_000) as clock:
        for _ in range(3):
            after, revision = 0, None
            for start in range(1, count + 1, 25):
                page = query(after=after)
                end = min(start + 24, count)
                assert [row["account_id"] for row in page["rows"]] == list(range(start, end + 1))
                revision = revision or page["snapshot_revision"]
                assert revision and page["snapshot_revision"] == revision
                after = page["next_after_account_id"]
                assert after == (end if end < count else None)
                clock.return_value += 1
        print(f"SQLite: {count} rows, {(count + 24) // 25} pages, 3/3 scans stable as time advanced")

        # Contrast a local read transaction with the live query, starting page 45.
        # No HTTP request holds a transaction open in the actual service.
        with ledger._transaction() as reader:
            cursor = reader.execute("""
                SELECT source_account_id, json_extract(payload, '$._cgimg_managed.quota_remaining')
                FROM accounts WHERE source_instance = 'fixture' ORDER BY source_account_id
            """)
            seen = []
            for _ in range(44):
                seen.extend(cursor.fetchmany(25))
            assert len(seen) == 1100
            with ledger._transaction(write=True) as db:
                db.execute("UPDATE accounts SET payload = json_set(payload, '$._cgimg_managed.quota_remaining', 2)"
                           " WHERE source_account_id = ?", (count - 1,))
            changed = query(after=1100)["snapshot_revision"]
            assert changed != revision
            with ledger._transaction(write=True) as db:
                db.execute("DELETE FROM accounts WHERE source_account_id = ?", (count,))
            assert query(after=1100)["snapshot_revision"] != changed
            while page := cursor.fetchmany(25):
                seen.extend(page)
            assert [i for i, _ in seen] == list(range(1, count + 1))
            assert seen[-2:] == [(count - 1, 3), (count, None)]
        latest = query(after=count - 2)
        assert [(row["account_id"], row["quota_remaining"]) for row in latest["rows"]] == [(count - 1, 2)]
        assert latest["next_after_account_id"] is None
        print("SQLite: live page 45 changed twice, pinned read kept the old balance and deleted row")


def assess(directory):
    rows = [synthetic_row(i) for i in range(1, 27)]
    http_accounts._save_all(rows)
    ledger = initialize_isolated(directory / "sqlite", "synthetic")
    for row in rows:
        ledger.insert_account(row)
    json_result = observe(http_managed.query)
    sqlite_result = observe(partial(http_sqlite_readonly.query, ledger))
    assert json_result == sqlite_result
    print("JSON and SQLite: identical pages and revisions after one second")

    first, last = json_result
    receipts = first["rows"] + last["rows"]
    original = first["snapshot_revision"]
    receipts[-1]["active_revision"] -= 1
    assert http_managed.snapshot_revision("fixture", receipts) != original
    receipts[-1]["active_revision"] += 1
    assert http_managed.snapshot_revision("fixture", receipts) == original
    print("Both projections: restoring a changed field restores the original digest")
    for count in (1154, 2308):
        assess_pages(directory, count)


if __name__ == "__main__":
    if not __debug__:
        raise SystemExit("Assertions must be enabled")
    with TemporaryDirectory() as root, patch.dict(os.environ, {
        "CGIMG_HTTP_ACCOUNT_DIR": root,
        "CGIMG_HTTP_ACCOUNT_BACKEND": "json",
    }, clear=True):
        assess(Path(root))
