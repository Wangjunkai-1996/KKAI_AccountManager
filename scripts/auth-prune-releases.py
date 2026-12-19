#!/usr/bin/env python3
"""Remove superseded AUTH runtimes and verified temporary copies."""
import argparse
import hashlib
import json
import os
import pwd
import re
import shutil
import subprocess
import tempfile
import time
from pathlib import Path

from auth_ops import release_lock
from temporary_artifacts import duplicate_copy, process_paths

ROOT = Path("/opt/openai-login")
MOUNTINFO = Path("/proc/self/mountinfo")
RELEASE_ID = re.compile(r"[0-9]{8}T[0-9]{4}(?:[0-9]{2})?Z-[A-Za-z0-9][A-Za-z0-9._-]*")
KEEP_RECENT = 3
FRESH_SECONDS = 3600
CANDIDATE_SECONDS = 48 * 3600
UPLOAD_SECONDS = 24 * 3600
UPLOAD_DIRS = (Path("/tmp"), Path("/var/tmp"))
RUNTIME = {"openai-login-web", "node", "kkai-auth-login-smoke", "driver"}


def is_release(path, releases):
    return (path.parent == releases and RELEASE_ID.fullmatch(path.name)
            and not path.is_symlink() and path.is_dir()
            and (path / "openai-login-web").is_file() and (path / "node").is_file()
            and (path / "driver").is_dir())


def accepted_pair(root):
    releases = root / "releases"
    candidates = root / "candidates"
    link = root / "current"
    if (releases.resolve() != releases or candidates.resolve() != candidates or not link.is_symlink()
            or (root / "release-history").resolve() != root / "release-history"):
        raise ValueError("unexpected release layout")
    active = link.resolve(strict=True)
    if not is_release(active, releases):
        raise ValueError("current does not point at an AUTH release")
    receipt = json.loads((active / "DELAYED_ACCEPTANCE.json").read_text())
    errors = receipt.get("journal_errors")
    if (receipt.get("phase") != "delayed" or receipt.get("active_release") != str(active)
            or receipt.get("service_state") != "active" or receipt.get("nrestarts") != "0"
            or receipt.get("backup_integrity") != "ok" or not isinstance(errors, dict)
            or not errors or any(value != 0 for value in errors.values())):
        raise ValueError("current release has no successful delayed acceptance")
    rollback = Path(receipt.get("rollback_release", ""))
    if rollback == active or not is_release(rollback, releases):
        raise ValueError("verified rollback release is missing")
    return active, rollback


def live_releases(releases):
    live = set()
    running = set()
    for proc in Path("/proc").iterdir():
        if not proc.name.isdecimal():
            continue
        for name in ("exe", "cwd"):
            try:
                path = Path(os.readlink(proc / name))
            except (FileNotFoundError, ProcessLookupError, PermissionError):
                continue
            if path.is_relative_to(releases) and path != releases:
                release = releases / path.relative_to(releases).parts[0]
                live.add(release)
                if name == "exe" and path == release / "openai-login-web":
                    running.add(release)
    return live, running


def temporary_plan(root, protected, active_paths, now, owner):
    def busy(path):
        return any(ref.is_relative_to(path) for ref in active_paths)

    def old(path, age):
        return not path.is_symlink() and now - path.stat().st_mtime >= age

    directories = []
    for path in sorted((root / "candidates").iterdir()):
        if (not RELEASE_ID.fullmatch(path.name) or path.name in protected or path.is_symlink()
                or not path.is_dir() or not old(path, CANDIDATE_SECONDS) or busy(path)):
            continue
        # A retired release can no longer consume its isolated staging database.
        proof = root / "release-history" / path.name / "CANDIDATE_ACCEPTANCE.json"
        if ((root / "releases" / path.name).exists() or not proof.is_file()
                or json.loads(proof.read_text()).get("release_id") != path.name):
            continue
        if not (path / "candidate.log").is_file() or not (path / "accounts.db").is_file():
            continue
        allowed = {"accounts.db", "accounts.db-shm", "accounts.db-wal", "accounts.key",
                   "candidate.log", "oauth-smoke.log", "compat", "compat.log", "upgrade.log"}
        if all(f.name in allowed and old(f, CANDIDATE_SECONDS) for f in path.rglob("*")):
            directories.append(path)
    copies = []
    for base in UPLOAD_DIRS:
        for folder in sorted(base.glob("kkai-auth-*")):
            release_id = folder.name.removeprefix("kkai-auth-")
            if (not RELEASE_ID.fullmatch(release_id) or not folder.is_dir()
                    or folder.lstat().st_uid not in (0, owner) or folder.lstat().st_mode & 0o022
                    or release_id in protected or not old(folder, UPLOAD_SECONDS) or busy(folder)):
                continue
            for parent in ("releases", "release-history"):
                retained = root / parent / release_id
                if retained.is_symlink() or not (retained / "DELAYED_ACCEPTANCE.json").is_file():
                    continue
                receipt = json.loads((retained / "DELAYED_ACCEPTANCE.json").read_text())
                if (receipt.get("release_id") != release_id or receipt.get("phase") != "delayed"
                        or receipt.get("active_release") != str(root / "releases" / release_id)):
                    continue
                manifest = retained / "SOURCE.json"
                metadata = json.loads(manifest.read_text()) if manifest.is_file() else {}
                smoke = metadata.get("smoke_sha256") or metadata.get("file_sha256", {}).get("kkai-auth-login-smoke")
                for name in ("openai-login-web", "kkai-auth-login-smoke", "source.tar"):
                    source = folder / name
                    retained_file = retained / name
                    if source.is_file() and old(source, UPLOAD_SECONDS):
                        if name == "openai-login-web":
                            expected = receipt.get("binary_sha256", "")
                        elif name == "kkai-auth-login-smoke" and smoke:
                            expected = smoke
                        elif retained_file.is_file() and not retained_file.is_symlink():
                            with retained_file.open("rb") as handle:
                                expected = hashlib.file_digest(handle, "sha256").hexdigest()
                        else:
                            continue
                        if duplicate_copy(source, expected):
                            copies.append((source, expected))
                break
    return directories, copies


def removal_plan(root, pair, live, now):
    releases = root / "releases"
    history = sorted((path for path in releases.iterdir() if is_release(path, releases)
                      and path not in pair),
                     key=lambda path: (path.name.split("Z-", 1)[0].ljust(15, "0"), path.name),
                     reverse=True)
    keep = set(pair) | set(live) | set(history[:KEEP_RECENT])
    for path in history:
        candidate = root / "candidates" / path.name
        try:
            candidate_fresh = now - candidate.lstat().st_mtime < CANDIDATE_SECONDS
        except FileNotFoundError:
            candidate_fresh = False
        if candidate_fresh or now - path.stat().st_mtime < FRESH_SECONDS:
            keep.add(path)
    return sorted(keep), sorted(set(history) - keep)


def archive_evidence(release, archive):
    destination = archive / release.name
    if destination.is_dir() and not destination.is_symlink():
        return  # A completed archive can be reused if the previous removal was interrupted.
    with tempfile.TemporaryDirectory(prefix=".archive-", dir=archive) as work:
        staged = Path(work) / release.name
        staged.mkdir(mode=0o700)
        for path in release.iterdir():
            if path.name in RUNTIME:
                continue
            if path.is_dir() and not path.is_symlink():
                shutil.copytree(path, staged / path.name, symlinks=True)
            else:
                shutil.copy2(path, staged / path.name, follow_symlinks=False)
        staged.rename(destination)


def prune(apply):
    releases = ROOT / "releases"
    pair = accepted_pair(ROOT)
    if subprocess.run(["systemctl", "is-active", "--quiet", "openai-login.service"], timeout=5).returncode:
        raise ValueError("AUTH service is inactive")
    live, running = live_releases(releases)
    if pair[0] not in running:
        raise ValueError("current AUTH executable is not running")
    now = time.time()
    paths = process_paths()
    for ref in paths:
        if ref.is_relative_to(releases) and ref != releases:
            live.add(releases / ref.relative_to(releases).parts[0])
    keep, remove = removal_plan(ROOT, pair, live, now)
    protected = {p.name for p in (*pair, *live)}
    candidates, copies = temporary_plan(ROOT, protected, paths, now, pwd.getpwnam("tokk").pw_uid)
    print(json.dumps({"mode": "apply" if apply else "dry-run",
                      "keep": [path.name for path in keep],
                      "remove": [path.name for path in remove],
                      "remove_candidates": [path.name for path in candidates],
                      "remove_upload_copies": [str(path) for path, _ in copies]}, sort_keys=True), flush=True)
    if not apply or not (remove or candidates or copies):
        return
    # Refuse to traverse a mount, including a bind mount on the same filesystem.
    mounts = [Path(line.split()[4]) for line in MOUNTINFO.read_text().splitlines()]
    if any(mount.is_relative_to(path) for mount in mounts for path in (*remove, *candidates)):
        raise ValueError("unexpected mount inside a directory selected for cleanup")
    archive = ROOT / "release-history"
    archive.mkdir(mode=0o700, exist_ok=True)
    for path in remove:
        if (ROOT / "current").resolve(strict=True) != pair[0]:
            raise ValueError("current changed during cleanup")
        archive_evidence(path, archive)
        shutil.rmtree(path)
        print(f"removed {path.name}", flush=True)
    if not (candidates or copies):
        return
    used = process_paths()
    if (ROOT / "current").resolve(strict=True) != pair[0]:
        raise ValueError("current changed during cleanup")
    for path in candidates:
        if not any(ref.is_relative_to(path) for ref in used):
            shutil.rmtree(path)
            print(f"removed candidate {path.name}", flush=True)
    for path, expected in copies:
        if not any(ref.is_relative_to(path.parent) for ref in used) and duplicate_copy(path, expected, apply=True):
            print(f"removed upload copy {path}", flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--apply", action="store_true", help="delete releases (default is a dry run)")
    args = parser.parse_args()
    if os.geteuid() != 0:
        parser.error("run as root")
    try:
        with release_lock(ROOT):
            prune(args.apply)
    except BlockingIOError:
        print("Cleanup skipped: another release operation holds the lock.", flush=True)
    except (ValueError, OSError, subprocess.SubprocessError) as exc:
        raise SystemExit(f"Cleanup stopped: {exc}") from exc


if __name__ == "__main__":
    main()
