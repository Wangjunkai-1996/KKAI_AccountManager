#!/usr/bin/env python3
"""Remove expired, unused tags from the managed image service repository."""

import argparse
import fcntl
import json
import re
import subprocess
from contextlib import ExitStack
from datetime import datetime, timedelta, timezone
from pathlib import Path


SERVICE = Path("/srv/kkai/chatgpt-web-image")
REPO = "kkai/chatgpt-web-image"
CONTAINER = "kkai-chatgpt-web-image"
TAG = re.compile(re.escape(REPO) + r":(20[0-9]{6})[T-][\w.-]+", re.ASCII)
IMAGE_ID = re.compile(r"sha256:[0-9a-f]{64}")
MIN_AGE = timedelta(days=7)
KEEP_LATEST = 5


def docker(*args):
    return subprocess.check_output(["docker", *args], text=True, timeout=20).splitlines()


def image_plan(images, protected, now):
    dated = []
    for tag, image_id, created in images:
        match = TAG.fullmatch(tag)
        if not match or not IMAGE_ID.fullmatch(image_id):
            continue
        try:
            tag_date = datetime.strptime(match[1], "%Y%m%d").replace(
                tzinfo=timezone.utc) + timedelta(days=1)
            created = datetime.fromisoformat(created.replace("Z", "+00:00"))
        except ValueError:
            continue
        dated.append((max(tag_date, created), tag, image_id))
    return [(tag, image_id) for age, tag, image_id in sorted(dated, reverse=True)[KEEP_LATEST:]
            if now - age >= MIN_AGE and tag not in protected and image_id not in protected]


def release_protection(root, current, current_id, tags):
    metadata = json.loads((root / "release.json").read_text())
    protected = {metadata.get(key) for key in ("image_tag", "image_id", "rollback_image_id", "base_image")}
    if tags.get(current) != current_id:
        raise ValueError("active image tag does not match its container")
    found = (metadata.get("image_tag") == current and metadata.get("image_id") == current_id
             and metadata.get("rollback_image_id") in tags.values())
    for published in (root / "evidence").glob("image-release-*/switch/published.json"):
        if json.loads(published.read_text()).get("candidate") != current:
            continue
        rollback = json.loads(published.with_name("rollback.json").read_text())
        tag, image_id = rollback["image"], rollback["image_id"]
        if tag == current or image_id == current_id or tag not in tags or tags[tag] != image_id:
            raise ValueError("published rollback tag does not match its recorded image")
        protected.update((tag, image_id))
        found = True
    if not found:
        raise ValueError("active release has no verified rollback image")
    return protected | {current, current_id}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--apply", action="store_true")
    args = parser.parse_args()
    with ExitStack() as locks:
        for name in (".image-protocol-release.lock", ".image-publish.lock", ".usage-release.lock"):
            lock = locks.enter_context((SERVICE / name).open("rb"))
            try:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError:
                print("Image release busy, skipping image cleanup")
                return
        current, current_id, health = docker("inspect", "--type=container", "--format",
            "{{.Config.Image}} {{.Image}} {{.State.Health.Status}}", CONTAINER)[0].split()
        if health != "healthy":
            print("Image service unhealthy, skipping image cleanup")
            return
        images = [line.split() for line in docker("image", "ls", "--no-trunc",
                  "--format", "{{.Repository}}:{{.Tag}} {{.ID}}", REPO)]
        protected = release_protection(SERVICE, current, current_id, dict(images))
        containers = docker("ps", "-aq", "--no-trunc")
        protected.update(docker("inspect", "--type=container", "--format", "{{.Image}}", *containers))
        protected.update(docker("compose", "--project-directory", str(SERVICE),
            "-f", str(SERVICE / "compose.yml"), "-f", str(SERVICE / "compose.management.yml"),
            "config", "--images"))
        dated = []
        for tag, image_id in images:
            if TAG.fullmatch(tag):
                dated.append((tag, image_id, docker("image", "inspect", "--format", "{{.Created}}", image_id)[0]))
        plan = image_plan(dated, protected, datetime.now(timezone.utc))
        print(json.dumps({"apply": args.apply, "images": plan}), flush=True)
        errors = 0
        if args.apply:
            for tag, image_id in plan:
                if docker("image", "inspect", "--format", "{{.Id}}", tag) != [image_id]:
                    raise ValueError(f"image changed during cleanup: {tag}")
                result = subprocess.run(["docker", "image", "rm", "--no-prune", tag],
                                        timeout=25, stdout=subprocess.DEVNULL)
                errors += result.returncode != 0
                if result.returncode == 0:
                    print(f"removed {tag} {image_id}", flush=True)
        return 1 if errors else 0


if __name__ == "__main__":
    try:
        raise SystemExit(main())
    except (OSError, ValueError, KeyError, IndexError, subprocess.SubprocessError) as exc:
        raise SystemExit(f"Image cleanup failed: {exc}") from None
