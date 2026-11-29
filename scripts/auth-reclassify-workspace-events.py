#!/usr/bin/env python3
"""Preview or apply a strictly local correction of proven workspace-only tombstones."""
import argparse
from contextlib import closing
import hashlib
import json
import os
from pathlib import Path
import sqlite3
import tempfile
import time

MIGRATION = "workspace-reclassification-v1"
WORKSPACE = {"payment_required", "subscription_expired", "deactivated_workspace"}
TERMINAL = {"deleted", "user_deleted", "account_deleted", "deactivated", "account_deactivated",
            "user_deactivated", "user_disabled", "account_disabled", "deleted_or_deactivated"}
EMAIL_VERIFICATION = {"email_verification_required", "email_verification_needed"}
PASSWORD_REJECTION = {"password_rejected", "invalid_password", "incorrect_password", "wrong_password"}
CREDENTIAL_REJECTION = {"credentials_rejected", "invalid_credentials", "incorrect_credentials", "invalid_username_or_password"}
PAGE = "you do not have an account because it has been deleted or deactivated."


def open_db(path, mode):
    db = sqlite3.connect(path.resolve().as_uri() + "?mode=" + mode, uri=True, timeout=5)
    db.row_factory = sqlite3.Row
    db.execute("PRAGMA foreign_keys=ON")
    return db


def digest(data):
    return hashlib.sha256(json.dumps(data, sort_keys=True, ensure_ascii=False, separators=(",", ":")).encode()).hexdigest()


def save_json(path, data):
    with tempfile.NamedTemporaryFile("w", dir=path.parent, delete=False, encoding="utf-8") as f:
        tmp = Path(f.name)
        try:
            json.dump(data, f, ensure_ascii=False, indent=2)
            f.write("\n")
            f.flush()
            os.fsync(f.fileno())
        except BaseException:
            tmp.unlink(missing_ok=True)
            raise
    try:
        os.link(tmp, path)
    finally:
        tmp.unlink(missing_ok=True)


def original(db, event, bindings, latest):
    key, code, account = event["dedupe_key"], event["code"], event["account_id"]
    if code not in WORKSPACE or PAGE in event["message"] or event["observed_at"] <= 0:
        return False
    if event["status"] not in ("deactivated", "deleted_or_deactivated"):
        return False
    if key.startswith("login_attempt:"):
        row = db.execute("""SELECT id,status,error_code,finished_at FROM login_attempts
                    WHERE account_id=? AND 'login_attempt:'||id=?""", (account,key)).fetchone()
        return bool(row and row["status"]=="failed" and row["id"] > latest and
                    row["error_code"]==code and row["finished_at"]==event["observed_at"])
    if key.startswith("account_check:"):
        row = db.execute("""SELECT state,request_attempted,credential_attempt_id,finished_at,
                       error_code,stream_error_code FROM account_checks WHERE account_id=? AND 'account_check:'||id=?""",
                         (account,key)).fetchone()
        if not row:
            return False
        codes = {row["error_code"],row["stream_error_code"]}
        return (row["state"]=="finished" and row["request_attempted"]==1 and row["finished_at"] is not None and latest>0 and
                row["credential_attempt_id"]==latest and row["finished_at"]//1000==event["observed_at"]
                and code in codes and not codes.intersection(TERMINAL))
    return latest > 0 and matching_binding(key, bindings, latest) is not None


def matching_binding(key, bindings, latest):
    for b in bindings:
        lookup = f"sub2-official:{b['id']}:{b['sub2_account_id']}:{latest}:{b['operation_id']}"
        if (key == lookup and b["credential_version"] == latest and b["destination_key"] and b["operation_id"] and
                b["create_acknowledged"] and b["sub2_account_id"] and b["unique_owner"]):
            return b
    return None


def discarded_login(failure):
    status = failure["http_status"] or 0
    if failure["retryable"] or status in (407, 408, 425, 429) or status >= 500:
        return False
    code = (failure["error_code"] or "").strip().lower()
    stage = (failure["stage"] or "").strip().lower()
    if code in EMAIL_VERIFICATION:
        return stage == "email"
    if code in CREDENTIAL_REJECTION:
        return stage in ("email", "password")
    return code in PASSWORD_REJECTION and stage == "password"


def table_exists(db, table):
    return db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name=?", (table,)).fetchone() is not None


# Only these exact legacy queues can grant work. Preserve completed history.
QUEUES = {
    "account_recovery_tasks": ("id", "account_id=?", "state NOT IN ('completed','canceled')",
        "retry_action='',next_retry_at=NULL,manual_action='',last_error=?,updated_at=?"),
    "account_deliveries": ("id", "account_id=?", "state NOT IN ('completed','canceled')",
        "next_retry_at=NULL,manual_action='',last_error=?,updated_at=?"),
    "account_recovery_rechecks": ("task_id", "task_id IN (SELECT id FROM account_recovery_tasks WHERE account_id=?)",
        "state NOT IN ('passed','canceled')", "next_check_at=NULL,manual_action='',last_error=?,updated_at=?"),
    "account_credential_repairs": ("account_id", "account_id=?", "state IN ('queued','retry_wait','checking','recovery_queued')",
        "next_retry_at=NULL,manual_action='',last_error=?,updated_at=?"),
    "account_checks": ("id", "account_id=?", "state IN ('queued','running')",
        "skip_reason='workspace_correction',error_code='workspace_correction',error_message=?,finished_at=?"),
}


def pending_work(db, account):
    work = {}
    for table, (key, owner, runnable, _) in QUEUES.items():
        if table_exists(db, table):
            rows = db.execute(f"SELECT * FROM {table} WHERE {owner} AND {runnable} ORDER BY {key}", (account,))
            work[table] = [{"id": row[key], "state": row["state"], "row_sha256": digest(dict(row))} for row in rows]
    return work


def cancel_pending_work(db, item, now):
    for table, entries in item["pending_work"].items():
        key, owner, runnable, columns = QUEUES[table]
        for entry in entries:
            result = db.execute(f"UPDATE {table} SET state='canceled',{columns} WHERE {owner} AND {runnable} AND {key}=? AND state=?",
                                ("旧工作区任务已终结，原远端结果须单独核对", now, item["account_id"], entry["id"], entry["state"]))
            if result.rowcount != 1:
                raise ValueError("queue changed during correction")
    if table_exists(db, "account_check_batches"):
        db.execute("""UPDATE account_check_batches SET state=CASE state WHEN 'stopping' THEN 'stopped' ELSE 'completed' END,
                   finished_at=?,proxy_cipher=NULL WHERE state IN ('active','stopping')
                   AND id IN (SELECT batch_id FROM account_checks WHERE account_id=?)
                   AND NOT EXISTS (SELECT 1 FROM account_checks WHERE batch_id=account_check_batches.id AND state IN ('queued','running'))""",
                   (now, item["account_id"]))


def classify(db, a):
    aid = a["id"]
    latest = db.execute("""SELECT COALESCE(MAX(id),0) FROM login_attempts WHERE account_id=? AND status='success'""",(aid,)).fetchone()[0]
    binds = [dict(r) for r in db.execute("""SELECT id,destination_key,sub2_account_id,operation_id,
        credential_version,create_acknowledged,state,updated_at,
        (SELECT count(*) FROM sub2_imports other WHERE other.destination_key=i.destination_key
          AND other.sub2_account_id=i.sub2_account_id)=1 AS unique_owner FROM sub2_imports i WHERE i.account_id=? ORDER BY id""",(aid,))]
    events = list(db.execute("""SELECT id,account_id,source,status,lower(trim(COALESCE(code,''))) code,
        lower(COALESCE(reason,'')) message,observed_at,dedupe_key,email=(SELECT a.email FROM accounts a WHERE a.id=e.account_id) same_account
        FROM account_lifecycle_events e WHERE account_id=? AND source IN ('official','login_discarded','cleanup_authorization')
        ORDER BY id""",(aid,)))
    origin = {}
    for table in ("login_attempts", "account_checks"):
        columns = {r[1] for r in db.execute(f"PRAGMA table_info({table})")}
        # Freeze original operation evidence without exporting any error body or token.
        fields = sorted(columns.intersection(("id", "account_id", "status", "stage", "http_status", "error_code",
            "stream_error_code", "stream_error_status", "proxy_http_status", "error_message", "state", "outcome",
            "request_attempted", "credential_attempt_id", "started_at", "finished_at", "retryable", "chatgpt_account_id",
            "plan_type", "observation_source")))
        origin[table] = [list(r) for r in db.execute(f"SELECT {','.join(fields)} FROM {table} WHERE account_id=? ORDER BY id", (aid,))]
    origin["lifecycle"] = [list(r) for r in db.execute("""SELECT * FROM account_lifecycle_events
                 WHERE account_id=? ORDER BY id""", (aid,))]
    base = {"account_id":aid,"status":a["status"],"policy":a["sub2_policy"],"source_version":latest,
            "has_password":bool(a["has_password"]),"has_access_token":bool(a["has_at"]),"has_refresh_token":bool(a["has_rt"]),
            "event_ids":[e["id"] for e in events],"bindings":binds,"quarantine":[],"workspace_code":None,
            "decision":"locked","reason":"insufficient_evidence","evidence_sha256":digest(origin),
            "pending_work":pending_work(db, aid)}
    verified = [e for e in events if e["source"]=="official" and e["same_account"] and original(db,e,binds,latest)]
    for b in binds:
        if b["state"] != "cleanup_pending":
            continue
        # The discarded-policy worker has its own grant type and scope.
        if a["sub2_policy"] == "discarded":
            continue
        grants = [e for e in events if e["same_account"] and matching_binding(e["dedupe_key"], [b], latest)]
        def terminal_grant(e):
            if e["code"] in TERMINAL:
                return True
            if e["source"] != "cleanup_authorization" or e["code"] in WORKSPACE or e["status"] != "deleted_or_deactivated":
                return False
            return any(x["same_account"] and x["source"] == "official" and x["status"] == e["status"]
                       and x["observed_at"] == e["observed_at"] and x["code"] == e["code"]
                       and PAGE in x["message"] and x["dedupe_key"].startswith("login_attempt:")
                       and db.execute("""SELECT 1 FROM login_attempts WHERE account_id=? AND status='failed'
                              AND finished_at=? AND 'login_attempt:'||id=?""", (aid,x["observed_at"],x["dedupe_key"])).fetchone()
                       for x in events)
        if not any(terminal_grant(e) for e in grants):
            base["quarantine"].append(b["id"])
    local_terminal = any(e["code"] in TERMINAL or e["source"]=="login_discarded" or PAGE in e["message"] for e in events)
    local_terminal = local_terminal or a["sub2_policy"]=="discarded" or a["status"]=="discarded"
    latest_failures = db.execute("""SELECT error_code,stage,retryable,http_status,error_message FROM login_attempts
                           WHERE account_id=? AND status='failed' AND id>?""",(aid,latest))
    for failed in latest_failures:
        code=(failed["error_code"] or "").strip().lower()
        if (code in TERMINAL or PAGE in (failed["error_message"] or "").lower() or
                discarded_login(failed)):
            local_terminal=True
    # A current check can carry a different code in the HTTP and stream columns.
    for row in db.execute("""SELECT error_code,stream_error_code FROM account_checks WHERE account_id=?
            AND state='finished' AND request_attempted=1 AND credential_attempt_id=?""",(aid,latest)):
        if TERMINAL.intersection((str(v or "").lower() for v in row)):
            local_terminal=True
    if local_terminal:
        base["reason"]="personal_terminal_or_discard"
        return base
    if not verified or a["status"] not in ("deactivated","deleted_or_deactivated") or a["sub2_policy"]!="official_unavailable":
        return base
    for e in events:
        if not e["same_account"]:
            return base
        if e["source"]=="official":
            if e not in verified: return base
        elif e["source"]=="cleanup_authorization":
            bound=matching_binding(e["dedupe_key"],binds,latest)
            matching=[x for x in verified if x["code"]==e["code"] and x["observed_at"]==e["observed_at"]]
            if not bound or len(matching)!=1: return base
        else:
            return base
    if any(b["state"]=="cleanup_pending" and b["id"] not in base["quarantine"] for b in binds):
        return base
    base.update(decision="correct",reason="verified_workspace_only",workspace_code=verified[-1]["code"])
    return base


def preview(db):
    rows=db.execute("""SELECT id,status,sub2_policy,length(password_cipher)>0 has_password,
       COALESCE(length(access_token_cipher),0)>0 has_at,COALESCE(length(refresh_token_cipher),0)>0 has_rt
       FROM accounts WHERE sub2_policy IN ('official_unavailable','discarded')
          OR status IN ('deleted','deactivated','deleted_or_deactivated','discarded') ORDER BY id""")
    items=[classify(db,row) for row in rows]
    result={"format_version":1,"migration_id":MIGRATION,"items":items,
            "counts":{"correct":sum(x["decision"]=="correct" for x in items),"locked":sum(x["decision"]!="correct" for x in items),
                      "isolate_bindings":sum(len(set(x["quarantine"])) for x in items)}}
    result["preview_sha256"]=digest(result)
    return result


def take_backup(dbpath, backup):
    if any(p.exists() or p.is_symlink() for p in (Path(str(backup)+s) for s in ("-wal","-shm","-journal"))):
        raise ValueError("backup path already has sidecar files")
    os.close(os.open(backup,os.O_CREAT|os.O_EXCL|os.O_WRONLY,0o600))
    try:
        with closing(open_db(dbpath,"ro")) as src, closing(open_db(backup,"rw")) as dest:
            src.backup(dest)
            dest.execute("PRAGMA journal_mode=DELETE")
            if dest.execute("PRAGMA integrity_check").fetchone()[0]!="ok":
                raise ValueError("backup did not pass integrity_check")
        h=hashlib.sha256()
        with backup.open("rb") as f:
            for block in iter(lambda:f.read(1024*1024),b""): h.update(block)
            os.fsync(f.fileno())
        return h.hexdigest()
    except BaseException:
        backup.unlink(missing_ok=True)
        raise


def correct(db, data):
    moments=int(time.time())
    columns={r[1] for r in db.execute("PRAGMA table_info(account_lifecycle_events)")}
    for name,typ in (("parent_event_id","INTEGER REFERENCES account_lifecycle_events(id) ON DELETE RESTRICT"),
                     ("source_credential_version","INTEGER"),("workspace_id","TEXT")):
        if name not in columns:
            db.execute(f"ALTER TABLE account_lifecycle_events ADD COLUMN {name} {typ}")
    changed=[]
    for item in data["items"]:
        aid=item["account_id"]
        for bid in set(item["quarantine"]):
            if db.execute("""UPDATE sub2_imports SET state='cleanup_quarantined',last_error='旧工作区授权已隔离',updated_at=?
                WHERE id=? AND account_id=? AND state='cleanup_pending'""",(moments,bid,aid)).rowcount!=1:
                raise ValueError("binding changed during correction")
        if item["decision"]!="correct":
            continue
        cancel_pending_work(db, item, moments * 1000)
        if db.execute("""UPDATE accounts SET status='failed',sub2_policy='unknown',last_error_code=?,last_error='工作区或订阅需核实',
                updated_at=? WHERE id=? AND status=? AND sub2_policy=?""",(item["workspace_code"],moments,aid,item["status"],item["policy"])).rowcount!=1:
            raise ValueError("account changed during correction")
        corrections=[]
        for eid in item["event_ids"]:
            row=db.execute("""INSERT INTO account_lifecycle_events(account_id,email,source,status,reason,code,dedupe_key,observed_at,parent_event_id,source_credential_version)
              SELECT account_id,email,'workspace_correction','corrected','旧工作区分类经原始证据纠正',code,?,?,id,?
              FROM account_lifecycle_events WHERE id=? AND account_id=? RETURNING id""",
                           (f"workspace-correction:v1:{eid}",moments,item["source_version"],eid,aid)).fetchone()
            if not row: raise ValueError("evidence changed during correction")
            corrections.append([eid,row[0]])
        episode=db.execute("""INSERT INTO account_lifecycle_events(account_id,email,source,status,code,dedupe_key,observed_at,source_credential_version,workspace_id)
             SELECT a.id,a.email,'workspace_issue','requires_action',?,?,?,?,
             NULLIF((SELECT chatgpt_account_id FROM login_attempts WHERE id=? AND account_id=a.id),'') FROM accounts a WHERE id=? RETURNING id""",
             (item["workspace_code"],f"workspace:migration:v1:{aid}",moments,item["source_version"],item["source_version"],aid)).fetchone()
        changed.append({"account_id":aid,"corrections":corrections,"workspace_event_id":episode[0]})
    return changed


def run(dbpath, preview_path=None, apply_path=None, backup=None, receipt=None):
    paths=[p for p in (dbpath,preview_path,apply_path,backup,receipt) if p is not None]
    if len(set(p.resolve() for p in paths))!=len(paths):
        raise ValueError("input and output paths overlap")
    sidecars={Path(str(p.resolve())+suffix) for p in paths for suffix in ("-shm","-journal","-wal")}
    if any(p.resolve() in sidecars for p in paths):
        raise ValueError("input or output overlaps a database sidecar")
    if preview_path:
        if apply_path or backup or receipt: raise ValueError("preview only accepts db and output")
        with closing(open_db(dbpath,"ro")) as db:
            db.execute("BEGIN")
            data=preview(db)
        save_json(preview_path,data)
        return data
    if not (apply_path and backup and receipt): raise ValueError("apply requires preview, backup and receipt")
    data=json.loads(apply_path.read_text())
    expected=data.pop("preview_sha256",None)
    if data.get("migration_id")!=MIGRATION or data.get("format_version")!=1 or expected!=digest(data):
        raise ValueError("invalid preview or digest")
    data["preview_sha256"]=expected
    with closing(open_db(dbpath,"rw")) as db:
        db.execute("BEGIN IMMEDIATE")
        db.execute("""CREATE TABLE IF NOT EXISTS workspace_reclassification_runs(migration_id TEXT PRIMARY KEY NOT NULL,
          preview_sha256 TEXT NOT NULL,backup_sha256 TEXT NOT NULL,applied_at INTEGER NOT NULL,receipt_json TEXT NOT NULL)""")
        row=db.execute("SELECT preview_sha256,receipt_json FROM workspace_reclassification_runs WHERE migration_id=?",(MIGRATION,)).fetchone()
        if row:
            if expected!=row[0]: raise ValueError("already applied with a different preview")
            report=json.loads(row[1])
            db.rollback()
        else:
            if receipt.exists(): raise ValueError("receipt path already exists")
            if preview(db)!=data: raise ValueError("evidence changed since preview")
            bh=take_backup(dbpath,backup)
            changed=correct(db,data)
            now=int(time.time())
            report={"format_version":1,"migration_id":MIGRATION,"preview_sha256":expected,"backup_sha256":bh,
                    "applied_at":now,"counts":data["counts"],"changed":changed}
            db.execute("INSERT INTO workspace_reclassification_runs VALUES(?,?,?,?,?)",(MIGRATION,expected,bh,now,json.dumps(report)))
            db.commit()
    if not receipt.exists(): save_json(receipt,report)
    elif json.loads(receipt.read_text())!=report: raise ValueError("receipt file does not match database receipt")
    return report


if __name__=="__main__":
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--db",type=Path,required=True)
    mode=parser.add_mutually_exclusive_group(required=True)
    mode.add_argument("--preview",type=Path)
    mode.add_argument("--apply",type=Path)
    parser.add_argument("--backup",type=Path)
    parser.add_argument("--receipt",type=Path)
    args=parser.parse_args()
    try:
        summary=run(args.db,args.preview,args.apply,args.backup,args.receipt)
        print(json.dumps(summary["counts"],ensure_ascii=False))
    except (OSError, ValueError, sqlite3.Error) as error:
        parser.exit(1,f"{error}\n")
