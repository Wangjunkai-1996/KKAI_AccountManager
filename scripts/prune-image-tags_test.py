import importlib.util
import io
import json
import sys
import tempfile
from contextlib import redirect_stdout
from pathlib import Path
from datetime import datetime, timezone
from unittest import TestCase
from unittest.mock import patch

spec = importlib.util.spec_from_file_location("tags", Path(__file__).with_name("prune-image-tags.py"))
tags = importlib.util.module_from_spec(spec)
spec.loader.exec_module(tags)
now = datetime(2026, 12, 19, tzinfo=timezone.utc)
rows = [(f"{tags.REPO}:202611{day:02d}-test", "sha256:" + f"{day:064x}",
         "2026-11-02T00:00:00Z") for day in range(1, 13)]
active, rollback, used, old, legacy = [r[:2] for r in rows[:5]]
mapping = {tag: ident for tag, ident, _ in rows}
check = TestCase()


def record(switch, target=active, previous=rollback):
    switch.mkdir(parents=True, exist_ok=True)
    (switch / "preflight.json").write_text(json.dumps({
        "ok": True, "current_tag": previous[0], "image_id": previous[1], "candidate_tag": target[0]}))
    (switch / "published.json").write_text(json.dumps({"candidate": target[0]}))
    (switch / "rollback.json").write_text(json.dumps({"image": previous[0], "image_id": previous[1]}))
    (switch / "result.json").write_text(json.dumps({
        "ok": True, "image_id": target[1], "rollback_image_id": previous[1]}))


with tempfile.TemporaryDirectory() as work:
    root = Path(work)
    (root / "release.json").write_text(json.dumps({"image_id": legacy[1]}))
    switch = root / "evidence/image-release-test/switch"
    record(switch)
    keep = tags.release_protection(root, *active, mapping) | {used[1]}
    assert tags.image_plan(rows, keep, now) == [rows[6][:2], rows[5][:2], old]
    recent = [(f"{tags.REPO}:20261218-a", old[1], "2026-12-18T00:00:00Z")]
    recent += [(*old, "2026-12-19T00:00:00Z"), ("other:20261101-x", old[1], rows[0][2])]
    assert all(tag in mapping and ident != old[1] for tag, ident in tags.image_plan(recent + rows[7:], keep, now))
    with check.assertRaises(ValueError):
        tags.release_protection(root, *active, {**mapping, rollback[0]: old[1]})
    # A new release writes to ops, while the prior evidence and release.json remain.
    new = root / "ops/image-release-new/switch"
    record(new, used, active)
    keep = tags.release_protection(root, *used, mapping, used[0])
    assert set(used + active) <= keep
    assert active not in tags.image_plan(rows, keep, now)
    with check.assertRaises(ValueError):
        tags.release_protection(root, *used, mapping, active[0])
    link = root / "evidence/image-release-new/switch"
    link.parent.mkdir()
    link.symlink_to(new, target_is_directory=True)
    assert tags.release_protection(root, *used, mapping) == keep
    link.unlink()
    (new / "result.json").unlink()
    with check.assertRaises(FileNotFoundError):
        tags.release_protection(root, *used, mapping)
    record(new, used, active)
    (new / "result.json").write_text(json.dumps({
        "ok": True, "image_id": old[1], "rollback_image_id": active[1]}))
    with check.assertRaises(ValueError):
        tags.release_protection(root, *used, mapping)
    record(new, used, active)
    record(link, used, old)
    with check.assertRaises(ValueError):
        tags.release_protection(root, *used, mapping)

for layout in ("release-history/release", "release-history", "ops/image-release-a/switch"):
    with tempfile.TemporaryDirectory() as work:
        root = Path(work)
        record(root / layout)
        assert set(active + rollback) <= tags.release_protection(root, *active, mapping)

with tempfile.TemporaryDirectory() as work:
    root = Path(work)
    (root / "release.json").write_text(json.dumps({
        "image_tag": active[0], "image_id": active[1], "rollback_image_id": rollback[1]}))
    assert rollback[1] in tags.release_protection(root, *active, mapping)
    with check.assertRaises(ValueError):
        tags.release_protection(root, *active, mapping, active[0])
    record(root / "ops/image-release-new/switch")
    for lock in (".image-protocol-release.lock", ".image-publish.lock", ".usage-release.lock"):
        (root / lock).touch()
    with patch.object(tags, "SERVICE", root), patch.object(tags, "docker") as docker, \
            patch.object(sys, "argv", ["prune-image-tags.py", "--verify-release", active[0]]):
        docker.side_effect = [[" ".join((*active, "healthy"))], [f"{k} {v}" for k, v in mapping.items()]]
        with redirect_stdout(io.StringIO()) as output:
            tags.main()
        assert json.loads(output.getvalue())["verified"] and docker.call_count == 2
        docker.side_effect = [[" ".join((*active, "unhealthy"))]]
        with check.assertRaises(ValueError):
            tags.main()
        with (root / ".image-publish.lock").open("rb") as locked:
            tags.fcntl.flock(locked, tags.fcntl.LOCK_EX)
            with check.assertRaises(ValueError):
                tags.main()
print("image tag safeguards passed")
