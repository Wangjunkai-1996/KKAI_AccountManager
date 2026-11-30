"""Read-only release reconciliation for the configured Sub2 OpenAI OAuth destination."""
import hashlib
import json
import time
import urllib.error
import urllib.request
from urllib.parse import urlencode, urlsplit, urlunsplit

from auth_ops import NoRedirect


class InventoryDrift(RuntimeError):
    """A concurrent change requires a fresh pair of complete inventories."""

    def __init__(self, message, changed_ids=()):
        super().__init__(message)
        self.changed_ids = sorted(changed_ids)


def remote_reader(env):
    base = urlsplit(env.get("SUB2API_BASE_URL", "").strip())
    key = env.get("SUB2API_ADMIN_API_KEY", "").strip()
    if not key or base.scheme not in ("http", "https") or not base.hostname or base.username is not None:
        raise RuntimeError("independent inspection destination or credentials unavailable")
    path = base.path.rstrip("/")
    if not path.endswith("/api/v1"):
        path += "/api/v1"
    base_url = urlunsplit((base.scheme, base.netloc, path, "", ""))
    destination = base_url + "#" + (env.get("AUTH_INSTANCE_ID", "").strip() or "default")
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())

    def get(suffix, deadline):
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise TimeoutError("independent inventory deadline expired")
        request = urllib.request.Request(base_url + "/admin/accounts" + suffix,
                                         headers={"Accept": "application/json", "x-api-key": key})
        with opener.open(request, timeout=min(8, remaining)) as response:
            # Keep responses ephemeral. Evidence contains only counts and hashes.
            body = response.read((8 << 20) + 1)
            if len(body) > 8 << 20:
                raise RuntimeError("independent inventory page exceeds limit")
            payload = json.loads(body)
        if type(payload.get("code")) is not int or payload["code"] != 0 or not isinstance(payload.get("data"), dict):
            raise RuntimeError("independent Sub2 inventory response is invalid")
        return payload["data"]

    return destination, get


def remote_account_id(value):
    if isinstance(value, str) and value.isascii() and value.isdecimal():
        digits = value.lstrip("0")
        value = int(digits) if 0 < len(digits) <= 19 else 0
    if type(value) is int and 0 < value <= (1 << 63) - 1:
        return value
    return None


def read_remote_ids(get, deadline):
    ids, errors = set(), set()
    expected = None
    page, last_id = 1, 0
    while True:
        query = {"platform": "openai", "type": "oauth", "lite": "1", "sort_by": "id", "sort_order": "asc",
                 "page_size": 100, "page": page}
        data = get("?" + urlencode(query), deadline)
        total, pages, size, items = data.get("total"), data.get("pages"), data.get("page_size"), data.get("items")
        if size is None:
            size = 100
        if (type(total) is not int or total < 0 or type(pages) is not int or pages < 0 or
                type(size) is not int or not 1 <= size <= 100 or type(data.get("page")) is not int or
                data["page"] != page or not isinstance(items, list)):
            raise RuntimeError("independent inventory pagination incomplete")
        metadata = (total, pages, size)
        if expected is None:
            expected = metadata
        if metadata != expected:
            raise InventoryDrift("independent inventory pagination changed")
        if ((total == 0 and (page != 1 or pages not in (0, 1))) or
                (total > 0 and (pages != (total + size - 1) // size or page > pages)) or
                len(items) != min(size, total - len(ids))):
            raise InventoryDrift("independent inventory page has inconsistent coverage")
        for row in items:
            if not isinstance(row, dict):
                raise RuntimeError("independent inventory item is invalid")
            remote_id, status = remote_account_id(row.get("id")), row.get("status")
            if remote_id is None or remote_id <= last_id:
                raise InventoryDrift("independent inventory IDs duplicated or unordered")
            if row.get("platform") != "openai" or row.get("type") != "oauth" or not isinstance(status, str) or not status.strip():
                raise RuntimeError("independent inventory item has invalid scope or status")
            ids.add(remote_id)
            last_id = remote_id
            if status.strip().lower() == "error":
                errors.add(remote_id)
        if page >= pages:
            return ids, errors
        page += 1


def manifest_ids(manifest, key):
    values = manifest.get(key)
    if not isinstance(values, list) or any(type(value) is not int or value <= 0 for value in values):
        raise RuntimeError("inspection manifest has unknown or invalid " + key)
    ids = set(values)
    if len(ids) != len(values):
        raise RuntimeError("inspection manifest contains duplicate " + key)
    return ids


def compare_manifest(manifest, destination, baseline_seq, remote_ids, error_ids):
    attempt, complete = manifest.get("attempt_seq"), manifest.get("complete_seq")
    if (manifest.get("destination") != destination or manifest.get("complete") is not True or
            type(attempt) is not int or type(complete) is not int or not 0 < complete == attempt or
            complete <= baseline_seq):
        raise InventoryDrift("inspection manifest is stale or incomplete")
    observed_ids = manifest_ids(manifest, "remote_ids")
    observed_errors = manifest_ids(manifest, "error_ids")
    finding_ids = manifest_ids(manifest, "finding_ids")
    if not observed_errors <= observed_ids or finding_ids != observed_errors:
        raise RuntimeError("remote errors do not have exactly one current finding each")
    changed = (observed_ids ^ remote_ids) | (observed_errors ^ error_ids)
    if changed:
        raise InventoryDrift("independent inventory and inspection manifest differ", changed)

    def digest(values):
        return hashlib.sha256(json.dumps(sorted(values), separators=(",", ":")).encode()).hexdigest()
    return {"complete_seq": complete, "total": len(remote_ids), "errors": len(error_ids),
            "remote_ids_sha256": digest(remote_ids), "error_ids_sha256": digest(error_ids)}


def reread_changes(get, changed_ids, deadline):
    # A detail (including 404) never overwrites a manifest or proves acceptance.
    # It identifies drift; a subsequent pair of complete inventories must agree.
    for remote_id in changed_ids:
        try:
            item = get("/" + str(remote_id), deadline)
        except urllib.error.HTTPError as error:
            if error.code != 404:
                raise
            error.close()
            continue
        if remote_account_id(item.get("id")) != remote_id:
            raise RuntimeError("independent inventory detail identity changed")
