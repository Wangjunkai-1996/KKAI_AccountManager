#!/usr/bin/env python3
"""Discard old, verified temporary image uploads. Never remove Docker objects."""
import argparse
import fcntl
import json
import os
import pwd
import re
import stat
import subprocess
import time
from contextlib import ExitStack
from pathlib import Path

from temporary_artifacts import duplicate_copy, process_paths

SERVICE = Path("/srv/kkai/chatgpt-web-image")
BASES = (Path("/tmp"), Path("/var/tmp"))
REPO = "kkai/chatgpt-web-image"
MIN_AGE = 7 * 86400
FOLDER = re.compile(r"cgimg-(?:release-[0-9]{8}T[0-9]{6}Z-[\w.-]+|(?:auto-)?sr-[0-9]{8}T[0-9]{6}Z)")


def inventory():
    def docker(*args):
        return subprocess.check_output(["docker", *args], text=True, timeout=15).splitlines()

    tags = dict(line.split() for line in docker(
        "image", "ls", "--no-trunc", "--format", "{{.Repository}}:{{.Tag}} {{.ID}}", REPO))
    containers = docker("ps", "-aq", "--no-trunc")
    used = set(docker("inspect", "--type=container", "--format", "{{.Image}}", *containers)) if containers else set()
    return {tag: ident for tag, ident in tags.items() if ident not in used}


def upload_plan(images, paths, now, owner):
    for base in BASES:
        for folder in sorted(base.glob("cgimg-*")):
            if not FOLDER.fullmatch(folder.name) or any(p.is_relative_to(folder) for p in paths):
                continue
            archive = folder / "image.tar.gz"
            manifest = folder / ("release.json" if folder.name.startswith("cgimg-release-") else "manifest.json")
            try:
                info, package, metadata = (p.lstat() for p in (folder, archive, manifest))
                if (not stat.S_ISDIR(info.st_mode) or not stat.S_ISREG(package.st_mode)
                        or not stat.S_ISREG(metadata.st_mode) or metadata.st_size > 65536
                        or any(s.st_uid != owner or s.st_mode & 0o022 or now - s.st_mtime < MIN_AGE
                               for s in (info, package, metadata))):
                    continue
                with os.fdopen(os.open(manifest, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK), "rb") as handle:
                    data = json.loads(handle.read(65537))
                if not isinstance(data, dict):
                    continue
                tag = data.get("tag") or data.get("image_tag")
                ident = data.get("image_config") or data.get("image_id")
                digest = data.get("artifact_sha256") or data.get("archive_sha256")
                if (isinstance(tag, str) and tag.startswith(REPO + ":") and images.get(tag)
                        and images[tag] == ident and duplicate_copy(archive, digest)):
                    yield archive, digest, tag, ident
            except (FileNotFoundError, ValueError):
                continue


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--apply", action="store_true")
    args = parser.parse_args()
    with ExitStack() as locks:
        for filename in (".image-protocol-release.lock", ".image-publish.lock", ".usage-release.lock"):
            lock = locks.enter_context((SERVICE / filename).open("rb"))
            try:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError:
                print("Image release busy, skipping temporary uploads")
                return
        plan = list(upload_plan(inventory(), process_paths(), time.time(), pwd.getpwnam("tokk").pw_uid))
        print(json.dumps({"apply": args.apply, "uploads": [str(row[0]) for row in plan]}), flush=True)
        if args.apply and plan:
            images, paths = inventory(), process_paths()
            for archive, digest, tag, ident in plan:
                if images.get(tag) == ident and not any(p.is_relative_to(archive.parent) for p in paths):
                    if duplicate_copy(archive, digest, apply=True):
                        print(f"removed {archive} sha256={digest} image={ident}", flush=True)


if __name__ == "__main__":
    main()
