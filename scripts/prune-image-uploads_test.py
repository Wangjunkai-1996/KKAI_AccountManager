import hashlib
import importlib.util
import json
import os
import tempfile
import time
from pathlib import Path

spec = importlib.util.spec_from_file_location("uploads", Path(__file__).with_name("prune-image-uploads.py"))
uploads = importlib.util.module_from_spec(spec)
spec.loader.exec_module(uploads)

with tempfile.TemporaryDirectory() as work:
    uploads.BASES = (Path(work),)
    folder = Path(work) / "cgimg-release-20261120T100000Z-test"
    folder.mkdir(mode=0o700)
    archive = folder / "image.tar.gz"
    metadata = folder / "release.json"
    tag = uploads.REPO + ":test"
    digest = hashlib.sha256(b"payload").hexdigest()
    archive.write_bytes(b"payload")
    metadata.write_text(json.dumps(dict(tag=tag, image_config="id", artifact_sha256=digest)))
    now = time.time() + uploads.MIN_AGE + 60

    def plan(images, refs=(), check_time=now):
        return list(uploads.upload_plan(images, refs, check_time, os.getuid()))

    assert not plan({tag: "id"}, check_time=time.time())
    assert not plan({}) and not plan({tag: "other"})
    assert not plan({tag: "id"}, [archive])
    assert plan({tag: "id"}) == [(archive, digest, tag, "id")]
    archive.write_bytes(b"changed")
    assert not plan({tag: "id"}) and not uploads.duplicate_copy(archive, digest, apply=True)
    archive.unlink()
    archive.symlink_to(metadata)
    assert not plan({tag: "id"}) and metadata.is_file()
print("PASS: verified image uploads only, recent, referenced, changed and symlinked archives retained")
