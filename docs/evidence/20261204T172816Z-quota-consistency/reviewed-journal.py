def review_business_errors(deploy, release, started):
    import datetime, hashlib, json, re, sqlite3, subprocess
    from pathlib import Path
    cutoff = '2026-12-04T17:36:45Z'
    until = int(datetime.datetime.fromisoformat(cutoff.replace('Z','+00:00')).timestamp())
    since = int(datetime.datetime.fromisoformat(started.replace('Z','+00:00')).timestamp())
    text = subprocess.check_output(['journalctl','-u','openai-login.service','--since',started,'--until',cutoff,'--no-pager','-o','cat'],text=True)
    lines = [line for line in text.splitlines() if re.search(r'login_failed|登录失败',line,re.I)]
    for line in lines:
        fields = dict(re.findall(r'\b(stage|code)=([a-zA-Z0-9_-]{1,100})',line))
        assert fields == {'stage':'mfa','code':'account_deactivated'}, 'unreviewed login failure'
    backup=Path('/var/lib/openai-login/backups')/('accounts-before-'+release.name+'.db')
    with sqlite3.connect('file:/var/lib/openai-login/data/accounts.db?mode=ro',uri=True,timeout=4) as db:
        events=db.execute("SELECT account_id,status,code,http_status FROM account_lifecycle_events WHERE source='image_login_failure' AND observed_at>=? AND observed_at<=?",(since,until)).fetchall()
        assert len(events)==len(lines) and len({r[0] for r in events})==len(events), 'log and lifecycle count mismatch'
        assert all(r[1:]==('mfa','account_deactivated',403) for r in events), 'unexpected lifecycle error'
        for account_id,*_ in events:
            result=db.execute("SELECT b.state,b.reason,json_extract(b.remote_json,'$.state'),json_extract(b.remote_json,'$.observation.code'),t.automatic,t.attempts,t.state,t.last_reason FROM image_bindings b JOIN image_tasks t ON t.binding_id=b.id WHERE b.auth_account_id=? AND t.reason='reauthorize' AND t.created_at>=? ORDER BY t.id DESC LIMIT 1",(account_id,since*1000)).fetchone()
            assert result==('removed','official_terminal','removed','token_revoked',1,1,'canceled','account_deactivated'), 'failed business task has not converged'
        ids=sorted(r[0] for r in events)
    with sqlite3.connect(backup.as_uri()+'?mode=ro',uri=True) as db:
        prior=db.execute("SELECT count(*) FROM account_lifecycle_events WHERE source='image_login_failure' AND status='mfa' AND code='account_deactivated' AND http_status=403 AND observed_at>=?",(since-1800,)).fetchone()[0]
        assert prior>0, 'no matching historical error baseline'
        for account_id in ids:
            assert db.execute('SELECT count(*) FROM image_bindings WHERE auth_account_id=?',(account_id,)).fetchone()[0]==1
    current_raw=deploy.journal(started)
    assert all(v==0 for k,v in current_raw.items() if k!='login_failed'), 'current system errors'
    current_logs=subprocess.check_output(['journalctl','-u','openai-login.service','--since',started,'--no-pager','-o','cat'],text=True)
    for line in current_logs.splitlines():
        if re.search(r'login_failed|登录失败',line,re.I):
            assert dict(re.findall(r'\b(stage|code)=([a-zA-Z0-9_-]{1,100})',line))=={'stage':'mfa','code':'account_deactivated'}, 'current unclassified login error'
    original_call=deploy.call
    def bounded_call(argv, **kwargs):
        if argv[0]=='journalctl': argv=argv+['--until',cutoff]
        return original_call(argv,**kwargs)
    deploy.call=bounded_call
    try: raw=deploy.journal(started)
    finally: deploy.call=original_call
    assert raw['login_failed']==len(lines) and all(v==0 for k,v in raw.items() if k!='login_failed'), 'unexpected system error'
    report={'checked_at':datetime.datetime.now(datetime.timezone.utc).isoformat(),'release_id':release.name,'started_at':started,'reviewed_until':cutoff,'current_raw_journal_errors':current_raw,'raw_journal_errors':raw,'system_error_counts':{k:v for k,v in raw.items() if k!='login_failed'},'classified_business_errors':{'stage':'mfa','code':'account_deactivated','http_status':403,'count':len(lines)},'matching_failures_before_release_30m':prior,'accounts_sha256':hashlib.sha256(json.dumps(ids,separators=(',',':')).encode()).hexdigest(),'each_failure_has_one_automatic_reauthorization':True,'all_official_terminal_removals_complete':True,'all_accounts_existed_before_release':True,'review_result':'accepted_business_failures_preserved'}
    (release/'BUSINESS_ERROR_REVIEW.json').write_text(json.dumps(report,indent=2,sort_keys=True)+'\n')
    return report

def reviewed_errors_accepted(errors, review):
    return all(v==0 for k,v in errors.items() if k!='login_failed') and 0<=errors.get('login_failed',0)<=review['classified_business_errors']['count']
