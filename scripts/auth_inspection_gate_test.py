"""Targeted fixtures for independent GET inventory and generation reconciliation."""
from collections import deque
from urllib.parse import parse_qs

from auth_inspection_gate import compare_manifest, read_remote_ids, reread_changes


def page(number, pages, total, *ids):
    return {"page": number, "pages": pages, "total": total, "page_size": 2, "items": [
        {"id": i, "status": "error" if int(i) % 2 else "active", "platform": "openai", "type": "oauth"} for i in ids]}


def read(*pages):
    pending = deque(pages)
    def get(query, deadline):
        data = pending.popleft()
        args = parse_qs(query[1:])
        assert args["platform"] == ["openai"] and args["type"] == ["oauth"] and args["sort_by"] == ["id"]
        return data
    result = read_remote_ids(get, 10)
    assert not pending, "returned before reading the last supplied page"
    return result


def reject(fn, *args):
    try:
        fn(*args)
    except RuntimeError:
        return
    raise AssertionError("accepted an incomplete or contradictory inventory")


assert read(page(1, 0, 0)) == (set(), set())
single = page(1, 1, 2, "9007199254740995", 9007199254740996)
del single["page_size"]
assert read(single) == ({9007199254740995, 9007199254740996}, {9007199254740995})
assert read(page(1, 1, 1, "9223372036854775807")) == ({9223372036854775807}, {9223372036854775807})
all_ids, errors = read(page(1, 2, 3, 1, 2), page(2, 2, 3, 3))
assert all_ids == {1, 2, 3} and errors == {1, 3}
reject(read, page(1, 2, 3, 1, 2), page(2, 2, 2, 3))
reject(read, page(1, 2, 3, 1, 2), page(2, 2, 3, 2))
reject(read, page(1, 2, 3, 1, 2), dict(page(2, 2, 3, 3), page_size=3))
reject(read, page(1, 2, 3, 1), page(2, 2, 3, 2, 3))
reject(read, page(1, 3, 3, 1, 2), page(2, 3, 3, 3), page(3, 3, 3))
reject(read, {"items": []})
reject(read, page(1, 1, 4, 1, 2, 3))
for bad_id in (True, 1.0, 0, -1, 9223372036854775808, "9223372036854775808", "1e0", "１"):
    invalid = page(1, 1, 1, 1)
    invalid["items"][0]["id"] = bad_id
    reject(read, invalid)
manifest = dict(destination="fixture", attempt_seq=4, complete_seq=4, complete=True,
                remote_ids=[1, 2, 3], error_ids=[1, 3], finding_ids=[1, 3])
assert compare_manifest(manifest, "fixture", 3, all_ids, errors)["errors"] == 2
reject(compare_manifest, manifest, "fixture", 4, all_ids, errors)
reject(compare_manifest, manifest, "fixture", 3, {1, 2, 4}, {1, 4})
reject(compare_manifest, dict(manifest, finding_ids=[1, 1, 3]), "fixture", 3, all_ids, errors)
reject(compare_manifest, dict(manifest, finding_ids=[1]), "fixture", 3, all_ids, errors)
print("PASS: exact pagination, drift rejection, lossless int64 IDs and unique per-error findings")


observed = []
def detail(suffix, deadline):
    observed.append(suffix)
    return {"id": suffix[1:]}
reread_changes(detail, [4, 9007199254740995], 10)
assert observed == ["/4", "/9007199254740995"]
reject(reread_changes, lambda path, deadline: {"id": 7}, [4], 10)
