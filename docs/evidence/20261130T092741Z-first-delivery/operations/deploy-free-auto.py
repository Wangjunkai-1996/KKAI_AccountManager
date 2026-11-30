#!/usr/bin/env python3
import importlib.util
from pathlib import Path
import sqlite3

spec = importlib.util.spec_from_file_location('auth_deploy_release', Path(__file__).with_name('auth-deploy-release.py'))
deploy = importlib.util.module_from_spec(spec)
spec.loader.exec_module(deploy)
original_counts = deploy.counts


def counts(path):
    result = original_counts(path)
    with sqlite3.connect(f'file:{path}?mode=ro', uri=True) as db:
        # Queued unsent work is durable, not in flight. Claim sets running in
        # a transaction, and every control PUT persists sent before dispatch.
        # Both pre-stop and post-stop checks use this same counter.
        result['image_tasks_active'] = db.execute(
            "SELECT count(*) FROM image_tasks WHERE state='running' "
            "OR (sent=1 AND state IN ('queued','retry_wait'))"
        ).fetchone()[0]
    return result


deploy.counts = counts
if __name__ == '__main__':
    deploy.main()
