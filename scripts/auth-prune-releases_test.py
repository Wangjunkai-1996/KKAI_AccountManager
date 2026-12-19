#!/usr/bin/env python3
"""Exercise retention on an isolated tree, including a dry run and deletion."""
import importlib.util
import hashlib
import json
import os
import tempfile
import time
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

spec = importlib.util.spec_from_file_location("prune", Path(__file__).with_name("auth-prune-releases.py"))
prune = importlib.util.module_from_spec(spec)
spec.loader.exec_module(prune)

with tempfile.TemporaryDirectory() as directory:
    root = Path(directory).resolve()
    releases = root / "releases"
    releases.mkdir()
    candidates = root / "candidates"
    candidates.mkdir()
    now = time.time()
    old = now - 72 * 3600
    paths = [releases / f"20261218T{index:02}0000Z-test" for index in range(12)]
    for path in paths:
        path.mkdir()
        (path / "driver").mkdir()
        (path / "openai-login-web").touch()
        (path / "node").touch()
        os.utime(path, (old, old))
    rollback, active = paths[0], paths[5]
    link = root / "current"
    link.symlink_to(active)
    receipt = active / "DELAYED_ACCEPTANCE.json"
    proof = dict(phase="delayed", active_release=str(active), rollback_release=str(rollback),
                 service_state="active", nrestarts="0", backup_integrity="ok", journal_errors={"panic": 0})
    receipt.write_text(json.dumps(proof))
    (candidates / paths[2].name).mkdir()
    stale_candidate = candidates / paths[7].name
    stale_candidate.mkdir()
    os.utime(stale_candidate, (old, old))
    os.utime(paths[3], (now, now))
    unexpected = releases / "20261218T120000Z-symlink"
    unexpected.symlink_to(rollback)
    unknown = releases / "unmanaged"
    unknown.mkdir()
    (paths[4] / "SOURCE.json").write_text("preserve release evidence")
    os.utime(paths[4], (old, old))
    archive = root / "release-history"
    expired_id = "20261110T000000Z-expired"
    archived_release = archive / expired_id
    archived_release.mkdir(parents=True)
    (archived_release / "CANDIDATE_ACCEPTANCE.json").write_text(json.dumps({"release_id": expired_id}))
    expired = candidates / expired_id
    expired.mkdir()
    for name in ("candidate.log", "accounts.db", "accounts.key"):
        (expired / name).touch()
        os.utime(expired / name, (old, old))
    os.utime(expired, (old, old))
    (archived_release / "DELAYED_ACCEPTANCE.json").write_text(json.dumps(
        dict(proof, active_release=str(releases / expired_id), release_id=expired_id,
             binary_sha256=hashlib.sha256(b"verified binary").hexdigest())))
    (archived_release / "source.tar").write_bytes(b"archived source")
    tmp = root / "tmp"
    upload = tmp / f"kkai-auth-{expired_id}"
    upload.mkdir(parents=True)
    binary = upload / "openai-login-web"
    binary.write_bytes(b"verified binary")
    unique = upload / "source.tar"
    unique.write_bytes(b"unmatched source")
    (upload / "kkai-auth-login-smoke").symlink_to(binary)
    for path in (binary, unique, upload):
        os.utime(path, (old, old))
    pair = prune.accepted_pair(root)
    assert pair == (active, rollback)
    keep, remove = prune.removal_plan(root, pair, {paths[1]}, now)
    assert set(keep) == set(paths[:4] + paths[5:6] + paths[-3:])
    assert remove == [paths[4], paths[6], paths[7], paths[8]]

    def assert_blocked(check):
        try:
            check()
        except (ValueError, FileNotFoundError):
            return
        raise AssertionError("unsafe release state accepted")

    with (patch.object(prune, "ROOT", root), patch.object(prune, "UPLOAD_DIRS", (tmp,)),
          patch.object(prune, "process_paths", return_value=set()),
          patch.object(prune.pwd, "getpwnam", return_value=SimpleNamespace(pw_uid=os.getuid())),
          patch.object(prune.subprocess, "run", return_value=SimpleNamespace(returncode=0))):
        assert prune.temporary_plan(root, set(), {binary, expired / "accounts.db"}, now, os.getuid()) == ([], [])
        dirs, copies = prune.temporary_plan(root, set(), set(), now, os.getuid())
        assert dirs == [expired] and [item[0] for item in copies] == [binary]
        with patch.object(prune, "live_releases", return_value=({paths[1]}, {paths[1]})):
            assert_blocked(lambda: prune.prune(True))
        with patch.object(prune, "live_releases", return_value=({paths[1], active}, {active})):
            receipt.write_text(json.dumps(dict(proof, journal_errors={"panic": 1})))
            assert_blocked(lambda: prune.prune(True))
            receipt.write_text(json.dumps(dict(proof, rollback_release=str(unexpected))))
            assert_blocked(lambda: prune.prune(True))
            receipt.write_text(json.dumps(proof))
            prune.prune(False)
            assert all(path.is_dir() for path in remove)
            assert expired.is_dir() and binary.is_file()
            mounts = root / "mountinfo"
            with patch.object(prune, "MOUNTINFO", mounts):
                mounts.write_text(f"10 1 0:1 / {remove[0]}/driver rw - tmpfs tmpfs rw\n")
                assert_blocked(lambda: prune.prune(True))
                assert all(path.is_dir() for path in remove)
                mounts.write_text("")
                prune.prune(True)
            assert all(not path.exists() for path in remove)
            assert all(path.is_dir() for path in keep)
            assert unexpected.is_symlink() and unknown.is_dir() and stale_candidate.is_dir()
            archived = root / "release-history" / paths[4].name
            assert (archived / "SOURCE.json").read_text() == "preserve release evidence"
            assert set(p.name for p in archived.iterdir()) == {"SOURCE.json"}
            assert not expired.exists() and not binary.exists() and unique.is_file()
            assert (archived_release / "source.tar").read_bytes() == b"archived source"
    with prune.release_lock(root):
        try:
            with prune.release_lock(root):
                raise AssertionError("lock allowed a concurrent release operation")
        except BlockingIOError:
            pass

print("PASS: retention, dry run, deletion, release lock and failed acceptance guards")
