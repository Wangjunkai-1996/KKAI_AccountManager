// Run with Playwright and Chromium already installed. All routes are synthetic.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { chromium } = require('playwright');

async function exercise(browser, width) {
    const page = await browser.newPage({ viewport: {width, height: 900}, reducedMotion: 'reduce' });
    page.setDefaultTimeout(4000);
    const errors = [], writes = [];
    page.on('pageerror', e => errors.push(e.message));
    const accounts = Array.from({length:21}, (_, i) => ({
        id:201+i,email:'demo-' + (201+i) + '@example.test',status:'active',plan_type:'plus',
        updated_at:new Date(Date.now()-i*60000).toISOString(),attempt_count:1
    }));
    const history = {success:true,data:accounts,sub2_configured:true,imports_available:true,
        imports:accounts.map(a=>({account_id:a.id,state:'imported',sub2_account_id:a.id+100})),
        sub2_statuses:{},checks_available:true,checks:{},recoveries:{}};
    let hold = false, delayed, expire = false;
    let enabled = false, revision = 0, reject = false, lostStop = false;
    const item = id => ({account_id:id,binding_version:'v'+id,included:id===201||id===202||id===203,
        manually_excluded:id>203,allow_paused:id===202||id===203,phase:id===203?'verifying':id<=202?'blocked':'excluded',
        outcome:id===203?'pending':null,reason:id===201?'paused':id===202?'egress_conflict':null,
        egress:id===202?'conflict':'configured'});
    await page.route('**/*', route => {
        const req = route.request(), url = new URL(req.url()), p = url.pathname;
        const send = json => route.fulfill({json});
        if (url.origin !== 'http://localhost:18089') return route.abort();
        if (req.method() !== 'GET') {
            writes.push([p,req.postDataJSON()]);
            if (reject) return route.fulfill({status:409,json:{success:false}});
            ++revision;
            if (p === '/api/plus-activation/settings') {
                enabled = req.postDataJSON().enabled;
                if (!enabled && lostStop) return route.abort();
                return send({success:true,enabled,revision});
            }
            return send({success:true,revision,changed:1,unchanged:0,skipped:1,
                results:[{account_id:204,result:'changed'},{account_id:221,result:'skipped',reason:'binding_changed'}]});
        }
        if (p==='/' || /^\/api\/[a-z-]+\.js$/.test(p)) return route.fulfill({
            path:path.join(__dirname,p==='/'?'index.html':path.basename(p)),contentType:p==='/'?'text/html; charset=utf-8':'text/javascript'});
        if (p==='/api/history') return send(history);
        if (p==='/health') return send({max_concurrent:10,sub2_configured:true});
        if (p==='/api/account-recovery/settings') return send({auto_recovery_enabled:true,running:true,interval_seconds:60});
        if (p==='/api/sub2/import-settings') return send({success:true,defaults:{group_ids:[],priority:1,concurrency:3},groups:[]});
        if (p==='/api/plus-activation') {
            const ids = url.searchParams.get('account_ids')?.split(',').map(Number) || [];
            if (expire) return route.fulfill({status:401,json:{code:'admin_auth_required'}});
            if (hold) {
                hold = false;
                delayed = () => send({success:true,scope:'fixture',settings:{enabled:false,revision:0},runtime:{},coverage:{},today:{},items:ids.map(item)});
                return;
            }
            return send({success:true,scope:'fixture',as_of:new Date().toISOString(),
                settings:{revision,enabled,model:'gpt-6-luna'},runtime:{running:enabled,in_flight:0,due:0,oldest_due_seconds:null},
                coverage:{bound_plus:21,included:3,eligible:1,paused_without_grant:1,blocked:1,unknown:0},
                today:{sent:1,pending:1,confirmed:0,failed:0,uncertain_active:0,already_active:0,skipped_by_reason:{egress_conflict:1}},
                items:ids.map(item)});
        }
        return send({success:true,batches:[],stats:{}});
    });
    const loc = selector => page.locator(selector);
    const check = id => loc('[data-history-select][data-history-id="'+id+'"]').check();
    const click = id => loc('#activation'+id).click();
    const wait = (id,text) => loc('#activation'+id).filter({hasText:text}).waitFor({state:'attached'});
    async function shot(name, selector) {
        const node = loc(selector);
        assert(await node.evaluate(e=>e.scrollWidth<=e.clientWidth+1),selector+' overflows at '+width);
        if (process.env.ACTIVATION_SCREENSHOTS) {
            fs.mkdirSync(process.env.ACTIVATION_SCREENSHOTS,{recursive:true});
            await node.screenshot({path:path.join(process.env.ACTIVATION_SCREENSHOTS,width+'-'+name+'.png')});
        }
    }
    try {
        await page.goto('http://localhost:18089/#panel-history');
        await wait('Summary','已关闭');
        await click('Summary');
        await shot('off','#plusActivationPanel');
        await check(201);
        await click('Batch');
        await loc('#activationAction').selectOption('allow_paused');
        await wait('Message','消耗');
        await shot('paused','#activationDialog');
        await page.keyboard.press('Escape');
        await loc('#activationDialog').waitFor({state:'hidden'});
        assert.equal(writes.length,0);
        await click('Summary');
        hold = true;
        const oldGet = page.waitForRequest(req => req.url().includes('plus-activation?account_ids='));
        await click('Summary');
        const oldRequest = await oldGet;
        await click('Toggle');
        await wait('Message','消耗');
        await click('Submit');
        await wait('State','已开启');
        assert.equal(writes[0][1].acknowledge_usage,true);
        await delayed();
        await (await oldRequest.response()).finished();
        await wait('State','已开启');
        await wait('Hint','暂停调度时也会激活');
        await shot('pending','#plusActivationPanel');
        await click('Batch');
        await loc('#activationAction').selectOption('exclude');
        await wait('Message','不会自动加回');
        assert(await loc('#activationSubmit').isEnabled());
        await click('Cancel');
        await shot('conflict','[data-activation-row="202"]');
        await loc('[data-history-select][data-history-id="201"]').uncheck();
        await check(204);
        await loc('#historyNextPageBtn').click();
        await check(221);
        await click('Batch');
        await loc('#activationAction').selectOption('include');
        await wait('Scope','其他页 1 个');
        await click('Submit');
        await wait('Notice','跳过 1');
        assert.deepEqual(writes[1][1].targets.map(x=>x.account_id),[204,221]);
        await loc('#activationFailures summary').click();
        await shot('partial','#activationFailures');
        reject=true;
        await click('Batch');
        await loc('#activationAction').selectOption('include');
        await click('Submit');
        await wait('Notice','配置已变更');
        reject=false;
        lostStop=true;
        await click('Toggle');
        await wait('Notice','重新读取已确认停止');
        assert.deepEqual(writes[3][1],{scope:'fixture',enabled:false});
        assert.deepEqual(writes.map(w=>w[0]),['settings','accounts','accounts','settings'].map(p=>'/api/plus-activation/'+p));
        expire = true;
        await click('Batch');
        await loc('#adminSessionExpired').waitFor({state:'visible'});
        await loc('#activationDialog').waitFor({state:'hidden'});
        assert.equal(writes.length,4);
        assert.deepEqual(errors,[]);
        console.log('PASS',width,'off, Esc, usage, paused, pending, conflict, cross-page, partial, 409, slow GET, stop readback, 401');
    } catch(e) {
        console.error(errors);
        throw e;
    } finally { await page.close(); }
}
(async () => {
    const browser = await chromium.launch();
    try { for (const width of [1440,1100,390]) await exercise(browser,width); }
    finally { await browser.close(); }
})().catch(e=>{console.error(e);process.exitCode=1;});
