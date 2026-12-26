// Offline browser contract check. No real accounts or external network access.
const { chromium } = require(process.env.PLAYWRIGHT_MODULE_PATH || 'playwright');
const http = require('node:http');
const fs = require('node:fs');
const path = require('node:path');
const assert = require('node:assert/strict');

(async () => {
    let rows, imports, statuses, deliveries, calls, pending, failFirst, codePosts;
    const json = (res, data, status = 200) => {
        res.writeHead(status, {'Content-Type':'application/json'});
        res.end(JSON.stringify(data));
    };
    const server = http.createServer(async (req, res) => {
        try {
            const url = new URL(req.url, 'http://localhost');
            let text = '';
            for await (const chunk of req) text += chunk;
            const body = text ? JSON.parse(text) : {};
            if (url.pathname === '/') {
                res.writeHead(200, {'Content-Type':'text/html'});
                return res.end(fs.readFileSync(path.join(__dirname, 'index.html')));
            }
            if (url.pathname.endsWith('.js')) {
                res.writeHead(200, {'Content-Type':'application/javascript'});
                return res.end(url.pathname === '/api/client.js' ? fs.readFileSync(path.join(__dirname,'client.js')) : '');
            }
            if (url.pathname === '/api/history') return json(res,{success:true,data:rows,imports,sub2_statuses:Object.fromEntries(Object.entries(statuses).map(([id,status])=>[id,{...status,stale:true}])),
                deliveries,sub2_configured:true,imports_available:true});
            if (url.pathname === '/api/sub2/import-settings') return json(res,{defaults:{priority:1,concurrency:3,group_ids:[]},
                groups_available:true,groups:[{id:7,name:'目标分组'}],egress_available:true,egress_routes:[{id:8,name:'测试出口',kind:'proxy',protocol:'http',eligible:true,public_ip:'192.0.2.8'}]});
            if (url.pathname === '/api/history/status') return json(res,{success:true,imports,sub2_statuses:statuses,
                versions:Object.fromEntries(rows.map(row=>[row.id,row.credential_version]))});
            if (url.pathname === '/api/history/login') {
                const id=body.account_id;
                assert.equal(req.method,'POST');
                assert.equal(body.bind_egress_route_id,8);
                assert.equal(body.expected_egress_revision,7);
                assert.equal(body.expected_remote_account_id,id+1000);
                assert.equal(body.expected_binding_operation_id,'original-'+id);
                assert.equal(body.expected_credential_version,4);
                assert.equal(body.manual_email_code,false);
                assert.equal(body.skip_email_verification,true);
                assert.equal(body.bind_group_id,7);
                assert.equal(body.auto_deliver,true);
                assert.equal(pending.size,0,'only one manual challenge can be active');
                calls.push(id);
                const challenge='code-'+id;
                statuses[id].primary_route_id=8;
                statuses[id].egress_revision=8;
                res.writeHead(200,{'Content-Type':'text/event-stream','Cache-Control':'no-store'});
                const emit=event=>res.write('data: '+JSON.stringify(event)+'\n\n');
                if (id===1 && failFirst==='disconnect') {res.end(); return;}
                if (id===1 && failFirst) {
                    emit({type:'result',success:false,error:{code:failFirst==='email'?'email_verification_required':'password_rejected',stage:'email',message:'fixture failure'}});
                } else {
                    const row=rows.find(r=>r.id===id);
                    Object.assign(row,{status:'active',credential_version:5,requires_action:false,last_error_code:''});
                    Object.assign(statuses[id],{status:'active',schedulable:true,effective_schedulable:true,
                        scheduling_verified:true,error_message:'',group_ids:[7],checked_at:new Date().toISOString()});
                    const ticket={id:200+id,account_id:id,credential_version:5,intent_revision:0,allow_create:false,state:'completed'};
                    deliveries[id]=ticket;
                    emit({type:'result',success:true,data:{delivery:ticket}});
                }
                res.end();
                return;
            }
            if (url.pathname === '/api/login/email-code') {
                codePosts++;
                throw new Error('attention batch must not submit email codes');
            }
            assert.equal(req.method,'GET','unexpected mutation '+url.pathname);
            return json(res,{success:true,auto_recovery_enabled:false,sub2_configured:true,max_concurrent:5});
        } catch (error) {
            server.failure=error;
            json(res,{message:'fixture error'},500);
        }
    });
    await new Promise(resolve=>server.listen(0,'127.0.0.1',resolve));
    const origin='http://127.0.0.1:'+server.address().port;
    const browser = await chromium.launch(process.env.PLAYWRIGHT_EXECUTABLE_PATH ? {executablePath:process.env.PLAYWRIGHT_EXECUTABLE_PATH} : {});
    try {
        for (failFirst of [false,'email','failure','disconnect']) {
            rows=[1,2].map(id=>({id,email:'batch'+id+'@example.test',status:'failed',sub2_policy:'eligible',
                last_error_code:id===1?'email_verification_required':'egress_unavailable',requires_action:true,retryable:false,credential_version:4}));
            imports=rows.map(({id})=>({account_id:id,sub2_account_id:id+1000,operation_id:'original-'+id,state:'imported',create_acknowledged:true}));
            statuses=Object.fromEntries(rows.map(({id})=>[id,{imported:true,exists:true,association_status:'imported',sub2_account_id:id+1000,
                status:'error',error_message:'Token revoked',schedulable:false,effective_schedulable:false,egress_revision:7,
                primary_route_id:3,group_ids:[9],checked_at:new Date().toISOString()}]));
            deliveries={}; calls=[]; codePosts=0; pending=new Map();
            const page=await browser.newPage({viewport:{width:390,height:844}});
            const errors=[];
            page.on('pageerror',e=>errors.push(e.message));
            page.setDefaultTimeout(7000);
            await page.route('**/*',r=>r.request().url().startsWith(origin) ? r.continue() : r.abort());
            await page.goto(origin+'/#panel-history');
            await page.locator('#historyAttentionSummary').click();
            await page.locator('#attentionAll').check();
            await page.locator('#attentionReview').click();
            await page.locator('#retryEgressRoute').selectOption('8');
            await page.locator('#retrySub2Group').selectOption('7');
            if (!failFirst) await page.screenshot({path:'/tmp/kkai-batch-group-mobile.png'});
            await page.locator('#actionConfirmAccept').click();
            const summary = failFirst === 'disconnect' ? '恢复成功 1，失败 0，待核对 1'
                : failFirst === 'email' ? '恢复成功 1，失败 0，待核对 0，跳过 1'
                : failFirst ? '恢复成功 1，失败 1' : '恢复成功 2，失败 0';
            await page.locator('#attentionReport').filter({hasText:summary}).waitFor();
            assert.equal(await page.locator('#historyEmailCodeForm').isHidden(),true);
            assert.equal(await page.locator('#historyEmailCodeInput').inputValue(),'');
            assert.deepEqual(imports.map(b=>b.sub2_account_id),[1001,1002]);
            assert.deepEqual(calls,[1,2]);
            assert.equal(codePosts,0);
            assert.deepEqual(statuses[1].group_ids,failFirst?[9]:[7]);
            assert.deepEqual(statuses[2].group_ids,[7]);
            assert.deepEqual(errors,[]);
            if(server.failure) throw server.failure;
            await page.close();
        }
        console.log('Batch flow passed: select IP/group, skip email without waiting, original IDs, verified success, partial failure and interrupted stream.');
    } finally {
        for (const work of pending?.values() || []) work.res.end();
        await browser.close();
        await new Promise(resolve=>server.close(resolve));
    }
})().catch(error=>{console.error(error);process.exitCode=1});
