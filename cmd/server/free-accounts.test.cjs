const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

class Element {
    constructor() {
        this.dataset = {}; this.events = new Map(); this.children = []; this.options = [];
        this.value = ''; this.textContent = ''; this.hidden = false;
    }
    addEventListener(name, fn) { this.events.set(name, fn); }
    emit(name) { return this.events.get(name)?.(); }
    append(...children) { this.children.push(...children); }
    appendChild(child) { this.children.push(child); }
    replaceChildren(...children) { this.children = children; }
    querySelectorAll() { return this.children.filter(node => node.open); }
    focus() {}
}
const root = __dirname;
const html = fs.readFileSync(path.join(root, 'index.html'), 'utf8');
const nodes = new Map([...html.matchAll(/id="([^"]+)"/g)].map(match => [match[1], new Element()]));
const el = id => nodes.get(id);
const window = new Element(), document = new Element(), location = { hash: '#free-accounts' };
Object.assign(document, { createElement: () => new Element(), getElementById: el });
for (const [id, value] of Object.entries({ freeView:'free', freeStatus:'available', freeSort:'confirmed_desc', freePageSize:'25', freeCandidate:'all' })) el(id).value = value;
const now = '2026-11-28T08:00:00Z';
const row = { account_id:12, email:'sample@example.test', current_plan:'free', eligibility:'available', source:'paid_to_free',
    last_free_at:now, plan_observed_at:now, has_oauth:true, has_login_credentials:true, expires_at:'2026-11-29T08:00:00Z', candidate_reasons:[] };
let reply = { success:true, rows:[row], counts:{ total:2, available:1, needs_reconfirmation:1, plan_unconfirmed:0, needs_credentials:0 }, matched_total:1, as_of:now };
const reads = [], timers = new Map();
const batchCalls = [], savedState = new Map();
const work = { id:'batch-1', trigger:'workspace', state:'active', pause_reason:'auto_recovery_disabled',
    counts:{requested:2,accepted:1,already_running:1,skipped:0,finished:0,free:0,paid:0,plan_unconfirmed:0,failed:0,
        requires_action:0,canceled:0,superseded:0},
    items:[{account_id:12,state:'queued',disposition:'accepted'}, {account_id:42,state:'skipped',
        disposition:'already_running',owner_batch_id:'other-batch',message:'hidden-upstream-secret'}] };
let active = [work], detail = work;
let discardReceipt = false;
let timerIndex = 0, gate = null, fail = false;
window.adminFetch = async (url, opts) => {
    if (url.startsWith('/api/plan-confirmations')) {
        batchCalls.push({url,opts});
        if (url === '/api/plan-confirmations' && discardReceipt) {
            discardReceipt = false;
            throw Error('simulated lost response');
        }
        if (url.endsWith('/stop')) {
            assert.equal(opts.method,'POST'); assert.equal(opts.body,'{}');
            active = [];
            detail = {...work,state:'stopped',pause_reason:null,counts:{...work.counts,finished:1,canceled:1}};
        }
        const result = url.endsWith('state=active') ? {batches:active} : {batch:detail};
        return {ok:true,status:200,json:async () => ({success:true,...result})};
    }
    reads.push({ url, opts });
    assert.match(url, /^\/api\/free-accounts\?/);
    if (gate) { const delayed = gate; gate = null; return delayed; }
    if (fail) throw Error('hidden-upstream-secret');
    return { ok:true, status:200, json:async () => reply };
};
const context = { document, window, location, AbortController, AbortSignal, URLSearchParams, console, crypto:require('node:crypto').webcrypto, confirmAction:async () => true,
    sessionStorage:{getItem:key => savedState.get(key),setItem:(key,value) => savedState.set(key,value),removeItem:key => savedState.delete(key)},
    setTimeout(fn, ms) { timers.set(++timerIndex, {fn, ms}); return timerIndex; }, clearTimeout(id) { timers.delete(id); } };
const tick = () => new Promise(resolve => setImmediate(resolve));
async function runTimer(ms) {
    const pair = [...timers].find(([,t]) => t.ms === ms);
    assert.ok(pair); timers.delete(pair[0]); await pair[1].fn(); await tick();
}
async function main() {
    vm.runInNewContext(fs.readFileSync(path.join(root, 'free-accounts.js'), 'utf8'), context);
    await tick();
    assert.equal(reads.length, 1);
    assert.equal(new URL(reads[0].url, 'http://localhost').searchParams.get('status'), 'available');
    assert.match(el('freeCounts').textContent, /可用 1/);
    assert.match(el('openFreeAccounts').textContent, /可用 1/);
    assert.match(el('freeGrid').children[0].children[0].textContent, /sample@example.test/);
    assert.equal(el('freeNext').disabled, true);
    assert.deepEqual(batchCalls.map(call => call.url), ['/api/plan-confirmations?state=active','/api/plan-confirmations/batch-1']);
    assert.equal(savedState.get('auth-free-last-batch'),'batch-1');
    assert.match(el('freeBatchNotice').textContent,/自动恢复已关闭/);
    assert.match(el('freeBatchCounts').textContent,/完成 0 \/ 1/);
    assert.match(el('freeBatchItems').children[1].textContent,/other-batch/);
    assert.ok(!el('freeBatchItems').children[1].textContent.includes('hidden-upstream'));
    reply = { ...reply, rows:[{ ...row, email:'<escaped>@example.test', source:'unknown', eligibility:'needs_credentials', has_login_credentials:false,
        candidate_reasons:['workspace_issue'], password:'sensitive fixture', refresh_token:'sensitive fixture' }],
        counts:{total:1,available:0,needs_credentials:1,plan_unconfirmed:0,needs_reconfirmation:0}, matched_total:1 };
    el('freeView').value = 'candidates'; el('freeView').emit('change'); await runTimer(0);
    assert.match(reads.at(-1).url, /view=candidates/); assert.match(reads.at(-1).url, /status=all/);
    assert.equal(el('freeCandidateLabel').hidden, false);
    assert.ok(el('freeGrid').children[0].children.some(node => node.textContent === '更新资料'));
    assert.ok(el('freeGrid').children[0].children.every(node => !node.textContent.includes('sensitive fixture')));
    assert.equal(el('freeGrid').children[0].children[0].textContent.startsWith('<escaped>@example.test'), true);

    let release;
    gate = new Promise(resolve => { release = resolve; });
    const old = el('freeRefresh').emit('click');
    el('freeSearch').value = 'new'; el('freeSearch').emit('input'); await runTimer(250);
    release({ ok:true, json:async () => ({ ...reply, matched_total:98, rows:[] }) });
    await old; assert.match(el('freePageInfo').textContent, /1 个账号/);
    fail = true; await el('freeRefresh').emit('click');
    assert.match(el('freeNotice').textContent, /失败/);
    assert.ok(!el('freeNotice').textContent.includes('hidden-upstream'));
    assert.equal(el('freeGrid').children.length, 1);
    await el('freeBatchStop').emit('click');
    assert.equal(el('freeBatchNotice').textContent,'已停止');
    assert.equal(el('freeBatchStop').disabled,true);
    assert.equal(batchCalls.filter(call => call.opts.method === 'POST').length,1);
    assert.equal(batchCalls.find(call => call.opts.method === 'POST').url,'/api/plan-confirmations/batch-1/stop');

    // A lost receipt may have committed. Replaying the same input should be
    // the only way to retry while the outcome is unknown.
    fail = false;
    const submissions = () => batchCalls.filter(call => call.url === '/api/plan-confirmations' && call.opts.method === 'POST');
    reply = { ...reply, matched_total:1, rows:[{...row,can_confirm:true}] };
    await el('freeRefresh').emit('click');
    const one = el('freeGrid').children[0].children.flatMap(n => n.children).find(n => n.textContent === '确认套餐');
    assert.equal(one.disabled,false);
    discardReceipt = true;
    await Promise.all([one.emit('click'),one.emit('click')]);
    assert.equal(submissions().length,1);
    const frozen = JSON.parse(submissions()[0].opts.body);
    assert.deepEqual(Object.keys(frozen).sort(),['account_ids','request_key']);
    assert.deepEqual(frozen.account_ids,[row.account_id]);
    assert.deepEqual(JSON.parse(savedState.get('auth-free-pending-confirmation')), frozen);
    vm.runInNewContext(fs.readFileSync(path.join(root, 'free-accounts.js'), 'utf8'), context);
    await tick();
    assert.equal(submissions().length,1,'a page refresh must not replay a mutation');
    assert.equal(el('freeRetrySubmit').hidden,false);
    await el('freeRetrySubmit').emit('click');
    assert.equal(submissions().length,2);
    assert.deepEqual(JSON.parse(submissions()[1].opts.body),frozen);
    assert.equal(savedState.has('auth-free-pending-confirmation'),false);

    el('freePageSize').value = '100';
    reply = {...reply, matched_total:101, rows:Array.from({length:100}, (_,i)=>({...row,account_id:i+1,can_confirm:true}))};
    await el('freeRefresh').emit('click');
    el('freeSelectPage').checked = true;
    await el('freeSelectPage').emit('change');
    assert.match(el('freeSelection').textContent,/已选 100/);
    reply = {...reply,rows:[{...row,account_id:101,can_confirm:true}]};
    await el('freeNext').emit('click'); await tick();
    el('freeSelectPage').checked = true; await el('freeSelectPage').emit('change');
    assert.match(el('freeSubmitNotice').textContent,/最多选择 100/);
    assert.match(el('freeSelection').textContent,/已选 100（本页 0）/);
    await el('freeSubmit').emit('click');
    assert.deepEqual(JSON.parse(submissions().at(-1).opts.body).account_ids,Array.from({length:100},(_,i)=>i+1));
    assert.equal(submissions().length,3);
    location.hash = '#panel-history'; window.emit('hashchange');
    const before = reads.length; document.emit('visibilitychange'); await tick();
    assert.equal(reads.length, before);
    console.log('PASS: Free list, candidate filters, server counts, redacted details, stale requests, failure and view isolation');
}
main().catch(error => { console.error(error); process.exitCode = 1; });
