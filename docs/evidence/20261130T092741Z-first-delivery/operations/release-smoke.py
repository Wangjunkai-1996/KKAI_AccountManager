#!/usr/bin/env python3
"""One authorized login; record classifications and counters, never secrets."""
import argparse
import importlib.util
import json
import sqlite3
import time
import urllib.request
import urllib.error
from auth_ops import admin_request, NoRedirect
from pathlib import Path

p=argparse.ArgumentParser()
p.add_argument('--release-id',required=True)
p.add_argument('--phase',choices=['candidate','production'],required=True)
p.add_argument('--account-id',type=int,required=True)
p.add_argument('--proxy')
args=p.parse_args()
release=Path('/opt/openai-login/releases')/args.release_id
candidate=Path('/opt/openai-login/candidates')/args.release_id
spec=importlib.util.spec_from_file_location('auth_stage',Path(__file__).with_name('auth-stage-release.py'))
stage=importlib.util.module_from_spec(spec);spec.loader.exec_module(stage)
proc=handle=None
port=18082
db=Path('/var/lib/openai-login/data/accounts.db')
evidence={'phase':args.phase,'account_id':args.account_id,'auto_deliver':False}
try:
 if args.phase=='candidate':
  db=candidate/'accounts.db';port=28082
  proc,handle=stage.launch(release,db,candidate/'accounts.key',port,candidate/'oauth-smoke.log')
  stage.wait_ready(proc,port)
 else:
  assert Path('/opt/openai-login/current').resolve()==release
 from verify_cards import verify
 verify(port,release,args.phase)
 with sqlite3.connect(f'file:{db}?mode=ro',uri=True) as conn:
  before=conn.execute('select count(*) from sub2_imports').fetchone()[0]
  previous_attempt=conn.execute('select coalesce(max(id),0) from login_attempts where account_id=?',(args.account_id,)).fetchone()[0]
 request_body={'account_id':args.account_id,'auto_deliver':False,'manual_attempt':True}
 if args.proxy is not None:request_body['proxy']=args.proxy
 if args.proxy=='direct':
  request_body['delivery_options']={'fingerprint_mode':'device','group_ids':[],'egress_route_ids':[],'priority':1,'concurrency':3}
 request=admin_request(f'http://127.0.0.1:{port}/api/history/login')
 request.data=json.dumps(request_body).encode();request.method='POST';request.add_header('Content-Type','application/json')
 started=time.monotonic()
 try: response=urllib.request.build_opener(urllib.request.ProxyHandler({}),NoRedirect()).open(request,timeout=210)
 except urllib.error.HTTPError as error: response=error
 if response.headers.get_content_type()=='text/event-stream':
  payload=None
  for line in response:
   if not line.startswith(b'data:'):continue
   event=json.loads(line[5:])
   if event.get('type')=='result':payload={key:event.get(key) for key in ('success','error','code')}
   elif event.get('type')=='progress':
    progress=event
    print(json.dumps({'phase':args.phase,'stage':progress.get('stage','')},ensure_ascii=False),flush=True)
   del event
  if payload is None:raise RuntimeError('login stream ended without result')
 else:payload=json.load(response)
 error=payload.get('error') or {}
 evidence.update({'http_status':response.status,'success':payload.get('success') is True,'elapsed_ms':int((time.monotonic()-started)*1000),'code':error.get('code') or payload.get('code',''),'stage':error.get('stage',''),'upstream_http_status':error.get('http_status',0),'proxy_selection':args.proxy or 'saved'})
 del payload
 with sqlite3.connect(f'file:{db}?mode=ro',uri=True) as conn:
  after=conn.execute('select count(*) from sub2_imports').fetchone()[0]
  row=conn.execute('select status,length(access_token_cipher)>0,length(refresh_token_cipher)>0 from accounts where id=?',(args.account_id,)).fetchone()
  attempt=conn.execute('select id,status from login_attempts where account_id=? order by id desc limit 1',(args.account_id,)).fetchone()
  evidence.update({'account_status':row[0],'tokens_persisted':bool(row[1] and row[2]),'new_successful_attempt':attempt[0]>previous_attempt and attempt[1]=='success','attempt_id':attempt[0],'sub2_import_count_unchanged':before==after,'database_integrity':conn.execute('pragma integrity_check').fetchone()[0]})
 target=release/(args.phase.upper()+'_LOGIN_ACCEPTANCE.json')
 target.write_text(json.dumps(evidence,ensure_ascii=False,indent=2)+'\n')
 print(json.dumps(evidence,ensure_ascii=False),flush=True)
 if not(evidence['success'] and evidence['new_successful_attempt'] and evidence['tokens_persisted'] and evidence['sub2_import_count_unchanged'] and evidence['database_integrity']=='ok'):
  raise SystemExit('login acceptance failed; safe evidence saved')
finally:
 if proc is not None:stage.stop_group(proc)
 if handle is not None:handle.close()
