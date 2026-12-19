import importlib.util
import json
import tempfile
from pathlib import Path
from datetime import datetime, timezone

spec = importlib.util.spec_from_file_location("tags", Path(__file__).with_name("prune-image-tags.py"))
tags = importlib.util.module_from_spec(spec)
spec.loader.exec_module(tags)
now = datetime(2026, 12, 19, tzinfo=timezone.utc)
rows = [(f"{tags.REPO}:202611{day:02d}-test", "sha256:" + f"{day:064x}",
         "2026-11-02T00:00:00Z") for day in range(1, 13)]
active, rollback, used, old, legacy = [r[:2] for r in rows[:5]]
mapping = {tag: ident for tag, ident, _ in rows}
with tempfile.TemporaryDirectory() as work:
    root = Path(work)
    (root / "release.json").write_text(json.dumps({"image_id": legacy[1]}))
    switch = root / "evidence/image-release-test/switch"
    switch.mkdir(parents=True)
    (switch / "published.json").write_text(json.dumps({"candidate": active[0]}))
    (switch / "rollback.json").write_text(json.dumps({"image": rollback[0], "image_id": rollback[1]}))
    keep = tags.release_protection(root, *active, mapping) | {used[1]}
    assert tags.image_plan(rows, keep, now) == [rows[6][:2], rows[5][:2], old]
    recent = [(f"{tags.REPO}:20261218-a", old[1], "2026-12-18T00:00:00Z")]
    recent += [(*old, "2026-12-19T00:00:00Z"), ("other:20261101-x", old[1], rows[0][2])]
    assert all(tag in mapping and ident != old[1] for tag, ident in tags.image_plan(recent + rows[7:], keep, now))
    mapping[rollback[0]] = old[1]
    try:
        tags.release_protection(root, *active, mapping)
    except ValueError:
        pass
    else:
        raise AssertionError("rollback drift accepted")
print("image tag safeguards passed")
