const assert = require('node:assert/strict');
const {readFileSync} = require('node:fs');
const {webcrypto} = require('node:crypto');
const {join} = require('node:path');
const vm = require('node:vm');
const {test} = require('node:test');

const html = readFileSync(join(__dirname, 'index.html'), 'utf8');
const quotaSource = readFileSync(join(__dirname, 'image-supply-quota.js'), 'utf8');
const supplySource = readFileSync(join(__dirname, 'free-image-supply.js'), 'utf8');
const source = readFileSync(join(__dirname, 'image-batch-login.js'), 'utf8');
const endpoint = '/api/image-supply/login-requests';
const secret = 'fixture-local-password';
const totp = 'JBSWY3DPEHPK3PXP';
const original = '2cab2ca2-36f5-4046-8386-cd091759197a';
const next = 'e392c835-ef05-4d31-a025-9cfd6fcf6e54';
const asOf = '2026-11-30T08:09:15Z';
const reply = (status, body, retryAfter) => ({status, ok: status >= 200 && status < 300,
    json: async () => body, headers: new Map([['Retry-After', retryAfter]])});
const settle = () => new Promise(resolve => setImmediate(resolve));

class Element {
    constructor() {
        this.children = []; this.events = {}; this.dataset = {};
        this.textContent = ''; this.value = ''; this._html = ''; this.hidden = false; this.disabled = false;
        this.style = {}; this.attributes = new Map();
        const names = new Set();
        this.classList = {add: name => names.add(name), remove: name => names.delete(name),
            toggle: (name, on = !names.has(name)) => on ? names.add(name) : names.delete(name), contains: name => names.has(name)};
    }
    get childElementCount() { return this.children.length || (this._html ? 1 : 0); }
    set innerHTML(html) { this._html = html; this.children = []; }
    append(...items) { for (const item of items) this.insertBefore(item, null); }
    insertBefore(item, sibling) {
        item.remove?.();
        item.parentNode = this;
        const index = this.children.indexOf(sibling);
        this.children.splice(index < 0 ? this.children.length : index, 0, item);
    }
    remove() {
        if (!this.parentNode) return;
        const siblings = this.parentNode.children;
        siblings.splice(siblings.indexOf(this), 1);
        this.parentNode = null;
    }
    replaceChildren(...items) { this._html = ''; for (const child of [...this.children]) child.remove(); this.append(...items); }
    setAttribute(name, value) { this.attributes.set(name, String(value)); }
    getAttribute(name) { return this.attributes.get(name) ?? null; }
    removeAttribute(name) { this.attributes.delete(name); }
    toggleAttribute(name, force = !this.attributes.has(name)) { if (force) this.setAttribute(name, ''); else this.removeAttribute(name); }
    contains(node) { return this === node || this.children.some(child => child.contains(node)); }
    addEventListener(name, fn) { (this.events[name] ||= []).push(fn); }
    async emit(name, event = {}) { for (const handler of this.events[name] || []) await handler(event); }
    dispatchEvent(event) { return this.emit(event.type, event); }
    querySelector(selector) { return (this.fields ||= {})[selector] ||= new Element(); }
}

function launch(handle, storage = new Map()) {
    const doc = new Element();
    const elements = Object.fromEntries([...html.matchAll(/id="([^"]+)"/g)].map(([, id]) => [id, new Element()]));
    doc.getElementById = id => elements[id];
    doc.querySelectorAll = selector => selector === '#loginTarget input' ? [elements.loginTargetImage, elements.loginTargetCodex] : [];
    doc.createElement = tag => Object.assign(new Element(), {
        click() { assert.equal(tag, 'a'); }, focus() { doc.activeElement = this; }, scrollIntoView() {}
    });
    const edits = [], posts = [], timers = new Map();
    let sequence = 0, clock = 0, exported;
    const window = {
        matchMedia: () => ({matches: false}),
        addEventListener() {},
        imageBatchHost: {
            analyze: () => ({errors: [], duplicates: [], accounts: elements.accountsInput.value.split('\n').filter(Boolean).map((line, index) => {
                const [email, password, totp_secret] = line.split('---');
                return {email, password, totp_secret, lineNumber: index + 1};
            })}),
            busy: () => false, resetStatusCache() { elements.statusGrid.dataset.signature = ''; }, restore() { elements.statusGrid.replaceChildren(); },
            edit: (...args) => edits.push(args)
        },
        adminFetch: async (url, options) => {
            assert.ok([endpoint, endpoint + '/query'].includes(url));
            assert.equal(options.method, 'POST');
            const request = {url, body: JSON.parse(options.body), signal: options.signal};
            posts.push(request);
            return handle(request);
        }
    };
    vm.runInNewContext(quotaSource, {window, document: doc});
    vm.runInNewContext(supplySource, {window, document: doc, location: {hash: '#panel-login'}, clearTimeout, clearInterval});
    vm.runInNewContext(source, {window, document: doc, AbortController, AbortSignal, crypto: webcrypto, Blob, Date: class extends Date { static now() { return clock; } },
        matchMedia: window.matchMedia, performance: {now: () => clock},
        URL: {createObjectURL: blob => { exported = blob; return 'blob:fixture'; }, revokeObjectURL() {}},
        CustomEvent: class { constructor(type, options) { this.type = type; this.detail = options.detail; } },
        setTimeout: (fn, ms) => { timers.set(++sequence, {fn, ms}); return sequence; }, clearTimeout: id => timers.delete(id),
        sessionStorage: {getItem: key => storage.get(key), setItem: (key, value) => storage.set(key, value), removeItem: key => storage.delete(key)}});
    const row = index => elements.imageBatchRows.children[index];
    const fields = index => row(index).fields;
    const action = name => elements.imageBatchRowActions.children.find(node => node.dataset.imageAction === name || node.getAttribute('data-image-action') === name);
    const total = id => Number(elements[id].textContent);
    const filterCount = name => {
        const button = elements.imageBatchFilters.children.find(node => node.dataset.imageFilter === name || node.getAttribute('data-image-filter') === name);
        const text = button?.textContent || button?.children.map(child => child.textContent).join(' ') || '';
        return Number(text.match(/\d+$/)?.[0]);
    };
    return {els: elements, doc, storage, batch: window.ImageBatchLogin, edits, posts, fields, row, action, total, filterCount,
        data: async () => JSON.parse(await exported.text()),
        select: async value => {
            const selected = value === 'image';
            elements.loginTargetImage.checked = selected;
            elements.loginTargetCodex.checked = !selected;
            await (selected ? elements.loginTargetImage : elements.loginTargetCodex).emit('change');
        },
        timer: async delay => {
            const item = [...timers].find(([, timer]) => timer.ms === delay);
            assert.ok(item, `expected ${delay} ms timer`);
            timers.delete(item[0]); clock += delay;
            await item[1].fn(); await settle();
        }};
}

const receipt = (key, fields = {}) => ({request_key: key, account_id: 7, email: 'one@example.test', operation_id: original,
    disposition: 'accepted', enrollment_source: 'direct_image', managed_revision: 1, control_revision: 1,
    task_state: 'queued', task_phase: 'login', operation_outcome: 'unknown', relation: 'current', retry_allowed: false,
    required_action: 'none', binding_managed_revision: 1, accepted_revision: 0, stale: false, ...fields});
const queryReply = (request, generate = () => null, fields = {}) => reply(200, {success: true, as_of: asOf, ...fields,
    items: request.body.request_keys.map(key => { const value = generate(key); return {request_key: key, found: value !== null, receipt: value}; })});
const input = (ui, emails = ['one']) => { ui.els.accountsInput.value = emails.map(email => `${email}@example.test---${secret}---${totp}`).join('\n'); };

test('supplier applies to the batch and survives receipt restoration and export', {timeout: 2000}, async () => {
    const byKey = new Map();
    const handle = request => {
        if (request.url !== endpoint) return queryReply(request, key => byKey.get(key));
        const {request_key, email, supplier} = request.body;
        assert.equal(supplier, '样例供应商');
        const result = receipt(request_key, {email, supplier});
        byKey.set(request_key, result);
        return reply(202, {success: true, replayed: false, receipt: result});
    };
    const ui = launch(handle);
    await ui.select('codex');
    assert.equal(ui.els.imageBatchSupplierGroup.hidden, true);
    await ui.select('image');
    assert.equal(ui.els.imageBatchSupplierGroup.hidden, false);
    ui.els.imageBatchSupplier.value = '  样例供应商  ';
    input(ui, ['one', 'two']);
    await ui.batch.start();
    assert.equal(byKey.size, 2);
    assert.equal(ui.els.imageBatchSupplierName.textContent, '样例供应商');

    const restored = launch(handle, ui.storage);
    await settle();
    assert.equal(restored.els.imageBatchSupplierName.textContent, '样例供应商');
    restored.batch.exportResults();
    assert.deepEqual((await restored.data()).items.map(row => row.supplier), ['样例供应商', '样例供应商']);
});

test('polling updates an earlier account while a later submission is in flight', {timeout: 2000}, async () => {
    let firstRequest, blockedRequest;
    let offline = false, supportsProgress = true;
    let observed = {task_state: 'retry_wait', task_reason: 'challenge', next_retry_at: '2026-11-30T08:09:16Z',
        login_progress: {outcome: 'unknown', browser_attempt: 1, browser_stage: null, challenge_failures: 1,
            reason_code: 'cloudflare_challenge', observed_at: asOf, retirement: null}};
    const ui = launch(request => {
        if (request.url.endsWith('/query')) {
            if (offline) return reply(503, {success: false, code: 'storage_unavailable'});
            return queryReply(request, key => key === firstRequest.body.request_key ? receipt(key, observed) : null,
                supportsProgress ? {progress_version: 1} : {});
        }
        if (!firstRequest) {
            firstRequest = request;
            return reply(202, {success: true, replayed: false, receipt: receipt(request.body.request_key)});
        }
        assert.equal(blockedRequest, undefined, 'the unsent third input must not be written');
        blockedRequest = request;
        return new Promise((_, reject) => request.signal.addEventListener('abort', reject, {once: true}));
    });
    await ui.select('image'); input(ui, ['one', 'two', 'three']);
    const running = ui.batch.start();
    await settle();
    assert.ok(blockedRequest);
    await ui.timer(5000);
    const queries = () => ui.posts.filter(item => item.url.endsWith('/query'));
    assert.deepEqual(queries().at(-1).body.request_keys, [firstRequest.body.request_key]);
    assert.match(ui.fields(0)['[data-image-step]'].textContent, /等待.*重试/);
    assert.match(ui.els.imageBatchLoginResult.textContent, /尚无结论|未有结论/);
    assert.equal(ui.action('retry').hidden, true);
    assert.equal(ui.els.imageBatchCountdown.textContent, '00:01');
    await ui.timer(1000);
    assert.match(ui.els.imageBatchRetryTime.textContent, /等待后台领取/);
    await ui.timer(5000);
    assert.equal(ui.els.imageBatchCountdown.hidden, true, 'the same snapshot must not restart the countdown');
    assert.match(ui.els.imageBatchRetryTime.textContent, /等待后台领取/);
    const snapshotLabel = ui.els.imageBatchUpdated.textContent;
    offline = true;
    await ui.timer(5000);
    assert.match(ui.els.imageBatchRetryTime.textContent, /等待后台领取/);
    assert.match(ui.els.imageBatchDetailFreshness.textContent, /查询暂不可用.*上次快照/);
    assert.equal(ui.els.imageBatchUpdated.textContent, snapshotLabel);
    offline = false;
    observed = {...observed, task_phase: 'verify', task_state: 'done', task_reason: null, next_retry_at: null,
        operation_outcome: 'installed', binding_state: 'quota_wait', quota_remaining: 0,
        login_progress: {...observed.login_progress, outcome: 'succeeded', reason_code: null}};
    await ui.timer(5000);
    assert.equal(queries().at(-1).body.timeline_request_key, firstRequest.body.request_key);
    assert.match(ui.fields(0)['[data-image-result]'].textContent, /登录成功/);
    assert.match(ui.fields(0)['[data-image-pool]'].textContent, /等待额度/);
    supportsProgress = false;
    observed = {...observed, login_progress: null, timeline: {steps: {login: {state: 'unknown'}}, browser_steps: []}};
    await ui.timer(5000);
    assert.match(ui.els.imageBatchLoginResult.textContent, /登录成功/);
    assert.equal(ui.els.imageBatchTimeline.children[1].dataset.state, 'done');
    assert.equal(ui.els.imageBatchDetailFreshness.hidden, true);
    assert.equal(ui.posts.filter(item => item.url === endpoint).length, 2);
    ui.batch.stop();
    await running;
    await settle();
    assert.equal(ui.posts.filter(item => item.url === endpoint).length, 2);
    assert.ok(queries().at(-1).body.request_keys.includes(blockedRequest.body.request_key));
    assert.equal(ui.total('imageBatchProcessed'), 2);
    assert.equal(ui.filterCount('stopped'), 1);
});

test('a server without timeline support is queried once by the same keys', {timeout: 2000}, async () => {
    let advertised = false;
    const storage = new Map([['auth-image-login-pending', JSON.stringify({target: 'image', rows: [{line: 1,
        request_key: 'image-login-' + webcrypto.randomUUID()}]})]]);
    const ui = launch(request => {
        assert.equal(request.url, endpoint + '/query');
        if (request.body.timeline_request_key) return reply(400, {success: false, code: 'invalid_request'});
        const extra = advertised ? {} : {progress_version: 1};
        advertised = true;
        return queryReply(request, key => receipt(key), extra);
    }, storage);
    await settle();
    await ui.timer(5000);
    assert.equal(ui.posts.length, 3);
    assert.equal(ui.posts[1].body.timeline_request_key, ui.posts[0].body.request_keys[0]);
    assert.deepEqual(ui.posts[2].body, ui.posts[0].body);
    assert.match(ui.fields(0)['[data-image-step]'].textContent, /等待调度/);
});

test('a restored completed account gets a targeted timeline after capability discovery', {timeout: 2000}, async () => {
    const requestKey = 'image-login-' + webcrypto.randomUUID();
    const storage = new Map([['auth-image-login-pending', JSON.stringify({target: 'image', rows: [{line: 1, request_key: requestKey}]})]]);
    const ui = launch(request => {
        const timeline = request.body.timeline_request_key === requestKey ? {
            steps: {login: {state: 'done', observed_at: asOf}}, browser_steps: [{stage: 'email', state: 'done', observed_at: asOf}]
        } : null;
        return queryReply(request, key => receipt(key, {task_phase: 'verify', task_state: 'done', operation_outcome: 'installed', timeline}),
            {progress_version: 1});
    }, storage);
    await settle();
    assert.equal(ui.posts[0].body.timeline_request_key, undefined);
    assert.equal(ui.total('imageBatchProcessed'), 1);
    await ui.timer(5000);
    assert.equal(ui.posts[1].body.timeline_request_key, requestKey);
    assert.equal(ui.els.imageBatchTimeline.children[1].dataset.state, 'done');
    await ui.timer(60000);
});

test('ended requests override waiting steps, hide retries and keep the original outcome', {timeout: 2000}, async () => {
    for (const [fields, label, login, group] of [
        [{login_progress: {stopped: true, outcome: 'failed'}}, '已自动结束', 'failed', 'failed'],
        [{login_progress: {stopped: true, outcome: 'unknown'}}, '已自动结束', 'unknown', 'stopped'],
        [{task_phase: 'review', enrollment_source: 'auth_free', disposition: 'already_running', task_stopped: true},
            '核对已结束', 'skipped', 'stopped'],
        [{task_phase: 'login', task_stopped: true}, '结果未知', 'unknown', 'stopped'],
        [{login_progress: {stopped: 'true', outcome: 'failed'}}, '结果未知', 'unknown', 'stopped']
    ]) {
        const key = 'image-login-' + webcrypto.randomUUID();
        const storage = new Map([['auth-image-login-pending', JSON.stringify({target: 'image', rows: [{line: 1, request_key: key}]})]]);
        const ui = launch(request => queryReply(request, id => receipt(id, {...fields, task_state: 'review_required',
            retry_allowed: true, required_action: 'edit_credentials', task_reason: 'secret_provider_code',
            timeline: {steps: {login: {state: 'waiting'}, apply: {state: 'pending'}, verify: {state: 'pending'}}, browser_steps: []}})), storage);
        await settle();
        assert.equal(ui.els.imageBatchDetailState.textContent, label);
        assert.equal(ui.filterCount(group), 1);
        assert.equal(ui.total('imageBatchProcessed'), 1);
        assert.equal(ui.els.imageBatchTimeline.children[1].dataset.state, login);
        if (label !== '结果未知') for (const i of [2,3]) assert.equal(ui.els.imageBatchTimeline.children[i].dataset.state, 'skipped');
        assert.equal(ui.action('retry').hidden, true);
        assert.equal(ui.action('edit').hidden, true);
        assert.equal(ui.els.retryFailedBtn.hidden, true);
        assert.doesNotMatch(ui.els.imageBatchDetailReason.textContent, /secret_provider_code|请更新|需要更新/);
        assert.ok(ui.posts.every(request => request.url === endpoint + '/query'));
    }
});

test('ordinary removal retains the original failure without implying retirement', {timeout: 2000}, async () => {
    const key = 'image-login-' + webcrypto.randomUUID();
    const storage = new Map([['auth-image-login-pending', JSON.stringify({target: 'image', rows: [{line: 1, request_key: key}]})]]);
    const progress = {outcome: 'failed', removal: {state: 'pending', removed_at: null}};
    const ui = launch(request => queryReply(request, id => receipt(id, {
        task_state: 'canceled', relation: 'superseded', binding_state: 'removed', login_progress: progress})), storage);
    await settle();
    assert.equal(ui.filterCount('failed'), 1);
    assert.equal(ui.els.imageBatchDetailState.textContent, '正在移出');
    assert.equal(ui.els.imageBatchLoginResult.textContent, '登录失败');
    progress.removal = {state: 'confirmed', removed_at: null};
    await ui.timer(5000);
    assert.doesNotMatch(ui.els.imageBatchDetailState.textContent, /已移出/);
    for (const invalid of ['0001-01-01T00:00:00Z', '2026-02-30T08:09:15Z', '2026-11-30T08:09:15+00:00']) {
        progress.removal.removed_at = invalid;
        await ui.timer(60000);
        assert.equal(ui.els.imageBatchDetailState.textContent, '移出待确认');
        assert.doesNotMatch(ui.els.imageBatchDetailReason.textContent, /移出确认于/);
    }
    progress.removal.removed_at = asOf;
    await ui.timer(60000);
    assert.equal(ui.els.imageBatchDetailState.textContent, '已移出');
    assert.doesNotMatch(ui.els.imageBatchDetailReason.textContent, /清除|废弃/);
    progress.removal = {state: 'pending', removed_at: null};
    await ui.timer(60000);
    assert.equal(ui.els.imageBatchDetailState.textContent, '已移出');
    progress.outcome = 'unknown';
    delete progress.removal;
    await ui.timer(60000);
    assert.equal(ui.els.imageBatchDetailState.textContent, '已移出');
    assert.equal(ui.els.imageBatchLoginResult.textContent, '登录失败');
});

test('a discarded account waits for explicit proof of permanent removal', {timeout: 2000}, async () => {
    const storage = new Map([['auth-image-login-pending', JSON.stringify({target: 'image', rows: [{line: 1,
        request_key: 'image-login-' + webcrypto.randomUUID()}]})]]);
    const retirement = {reason_code: 'cloudflare_challenge', retired_at: asOf, removal_state: 'pending', removed_at: null};
    const outcome = {relation: 'superseded', task_state: 'canceled', binding_state: 'removed', binding_operation_id: next,
        login_progress: {outcome: 'failed', browser_attempt: 2, browser_stage: null, challenge_failures: 2,
            reason_code: 'cloudflare_challenge', observed_at: asOf, retirement}};
    const ui = launch(request => {
        assert.equal(request.url, endpoint + '/query');
        return queryReply(request, key => receipt(key, outcome), {progress_version: 1});
    }, storage);
    await settle();
    assert.match(ui.els.imageBatchLoginResult.textContent, /登录失败/);
    assert.match(ui.els.imageBatchPoolState.textContent, /正在移出/);
    assert.equal(ui.action('retry').hidden, true);
    const timeline = ui.els.imageBatchTimeline.children;
    assert.equal(timeline[2].dataset.state, 'skipped');
    assert.equal(timeline[3].dataset.state, 'skipped');
    retirement.removal_state = 'confirmed';
    await ui.timer(5000);
    assert.match(ui.els.imageBatchPoolState.textContent, /正在移出/);
    retirement.removed_at = '2026-02-30T08:09:15Z';
    await ui.timer(5000);
    assert.match(ui.els.imageBatchPoolState.textContent, /正在移出/);
    retirement.removed_at = asOf;
    await ui.timer(5000);
    assert.match(ui.els.imageBatchPoolState.textContent, /已废弃.*已移出/);
    retirement.removal_state = 'pending';
    retirement.removed_at = null;
    await ui.timer(60000);
    assert.match(ui.els.imageBatchPoolState.textContent, /已废弃.*已移出/);
});

test('stopping preserves the in-flight key, reload checks it, and safe retained results distinguish current quota', {timeout: 2000}, async () => {
    let first;
    const ui = launch(request => {
        if (request.url !== endpoint) return queryReply(request);
        return new Promise((_, reject) => { request.signal.addEventListener('abort', reject, {once: true}); first = request; });
    });
    await ui.select('image'); input(ui, ['one', 'two']);
    const waiting = ui.batch.start();
    ui.batch.start();
    assert.equal(ui.posts.filter(item => item.url === endpoint).length, 1);
    assert.equal(ui.els.loginTargetImage.disabled, true);
    ui.batch.stop();
    await waiting; await settle();
    assert.equal(ui.total('imageBatchProcessed'), 1);
    assert.equal(ui.filterCount('stopped'), 1);
    assert.equal(ui.filterCount('checking'), 1);
    assert.equal(ui.els.startBtn.disabled, true);
    const serialized = [...ui.storage.values()].join('');
    assert.doesNotMatch(serialized, new RegExp(`${secret}|${totp}|one@example.test|password|token`));
    assert.match(serialized, new RegExp(first.body.request_key));

    let target = receipt(first.body.request_key, {task_state: 'done', task_phase: 'verify', operation_outcome: 'installed',
        binding_operation_id: next, binding_state: 'paused', binding_managed_revision: 2, quota_remaining: 0, accepted_revision: 2,
        relation: 'superseded', superseded_by_operation_id: next, checked_at: asOf, password: secret, refresh_token: totp});
    const refreshed = launch(request => { assert.notEqual(request.url, endpoint); return queryReply(request, () => target); }, ui.storage);
    await settle();
    assert.equal(refreshed.els.loginTargetImage.checked, true);
    assert.match(refreshed.fields(0)['[data-image-step]'].textContent, /完成|已结束/);
    assert.match(refreshed.fields(0)['[data-image-pool]'].textContent, /已暂停/);
    assert.equal(refreshed.total('imageBatchProcessed'), 1);
    assert.equal(refreshed.action('retry').hidden, true);
    refreshed.batch.exportResults();
    const exported = JSON.stringify(await refreshed.data());
    assert.doesNotMatch(exported, new RegExp(`${secret}|${totp}|password|token`));
    assert.match(exported, /"quota_remaining":0/);

    target = {...target, binding_state: 'quota_wait', observation_kind: 'rate_limit', observation_code: 'upstream_429', quota_remaining: null};
    await refreshed.timer(60000);
    assert.match(refreshed.fields(0)['[data-image-pool]'].textContent, /暂缓使用/);
    target = {...target, observation_kind: null, observation_code: null};
    await refreshed.timer(60000);
    assert.equal(refreshed.els.imageBatchPoolState.textContent, '待核验');
    await refreshed.select('codex');
    assert.equal(refreshed.els.importSub2Btn.classList.contains('image-target-hidden'), false);
    await refreshed.select('image'); await settle();
    assert.equal(refreshed.els.importSub2Btn.classList.contains('image-target-hidden'), true);
    assert.equal(refreshed.total('imageBatchProcessed'), 1);
});

test('unknown transport results replay the original input and explicit task retries compare current control revision', {timeout: 2000}, async () => {
    let submissions = 0, lastReceipt;
    const ui = launch(request => {
        if (request.url !== endpoint) return queryReply(request, key => lastReceipt?.request_key === key ? lastReceipt : null);
        submissions++;
        if (submissions === 1) throw Error('transport closed');
        if (submissions === 2) lastReceipt = receipt(request.body.request_key, {task_state: 'review_required', retry_allowed: true, control_revision: 4});
        else lastReceipt = receipt(request.body.request_key, {operation_id: next});
        return reply(submissions === 2 ? 200 : 202, {success: true, replayed: submissions === 2, receipt: lastReceipt});
    });
    await ui.select('image'); input(ui);
    await ui.batch.start(); await settle();
    assert.equal(ui.action('replay').hidden, false);
    assert.match(ui.els.imageBatchDetailReason.textContent, /待核对/);
    await ui.action('replay').emit('click'); await settle();
    const writes = () => ui.posts.filter(item => item.url === endpoint).map(item => item.body);
    assert.deepEqual(writes()[0], writes()[1]);
    assert.match(ui.fields(0)['[data-image-step]'].textContent, /需处理|等待处理/);
    assert.equal(ui.action('retry').hidden, false);
    await ui.action('retry').emit('click'); await settle();
    assert.notEqual(writes()[2].request_key, writes()[0].request_key);
    assert.equal(writes()[2].expected_operation_id, original);
    assert.equal(writes()[2].expected_revision, 4);
    assert.doesNotMatch([...ui.storage.values()].join(''), new RegExp(`${secret}|${totp}`));
});

test('503 stops remaining writes, batch queries page by key, and uncertain or unknown records do not expose writes', {timeout: 2000}, async () => {
    const keys = Array.from({length: 101}, (_, index) => ({line: index + 1, request_key: 'image-login-' + webcrypto.randomUUID()}));
    const storage = new Map([['auth-image-login-pending', JSON.stringify({target: 'image', rows: keys})]]);
    const ui = launch(request => queryReply(request, key => receipt(key, {task_state: 'future_hidden_state', retry_allowed: true})), storage);
    await settle();
    assert.deepEqual(ui.posts.map(item => item.body.request_keys.length), [100, 1]);
    assert.equal(ui.action('retry').hidden, true);
    assert.equal(ui.filterCount('checking'), 101);
    assert.ok(ui.els.imageBatchRows.children.length <= 8);
    const pause = launch(request => request.url === endpoint ? reply(503, {success: false, code: 'image_supply_paused'}) : queryReply(request));
    await pause.select('image'); input(pause, ['one', 'two']);
    await pause.batch.start(); await settle();
    assert.equal(pause.posts.filter(item => item.url === endpoint).length, 1);
    assert.match(pause.els.imageBatchNotice.textContent, /暂停.*停止继续提交/);
    assert.equal(pause.total('imageBatchProcessed'), 1);
    assert.equal(pause.filterCount('stopped'), 1);
    assert.equal(pause.filterCount('checking'), 1);
});

test('account lock backoff checks the original key and a linked receipt does not count as a new login', {timeout: 2000}, async () => {
    let writes = 0;
    const ui = launch(request => {
        if (request.url !== endpoint) return queryReply(request);
        if (++writes === 1) return reply(409, {success: false, code: 'account_busy'}, '5');
        return reply(200, {success: true, replayed: false, receipt: receipt(request.body.request_key,
            {disposition: 'already_running', task_state: 'done', operation_outcome: 'installed'})});
    });
    await ui.select('image'); input(ui);
    await ui.batch.start(); await settle();
    assert.equal(ui.posts.length, 1);
    assert.match(ui.els.imageBatchDetailReason.textContent, /账号正在处理/);
    assert.equal(ui.action('replay').hidden, true);
    await ui.timer(5000);
    assert.equal(ui.posts[1].body.request_keys[0], ui.posts[0].body.request_key);
    await ui.action('replay').emit('click'); await settle();
    assert.deepEqual(ui.posts[2].body, ui.posts[0].body);
    assert.match(ui.fields(0)['[data-image-result]'].textContent, /已有|复用|跟踪/);
    assert.equal(ui.total('imageBatchProcessed'), 1, 'a missing query item preserves the original completed result');
    assert.match(ui.els.imageBatchDetailFreshness.textContent, /查询暂不可用/);
    assert.equal(ui.action('retry').hidden, true);

    let auth;
    auth = launch(request => { assert.equal(request.url, endpoint); return reply(401, {code: 'admin_auth_required'}); });
    await auth.select('image'); input(auth, ['one', 'two']);
    await auth.batch.start(); await settle();
    assert.equal(auth.posts.length, 1);
    assert.equal(auth.els.accountsInput.value, '');
    assert.match(auth.els.imageBatchNotice.textContent, /重新登录/);
    assert.equal(auth.els.startBtn.disabled, true);
});

test('polling preserves the current result against older snapshots and crossed receipts', {timeout: 2000}, async () => {
    const key = 'image-login-' + webcrypto.randomUUID();
    const otherKey = 'image-login-' + webcrypto.randomUUID();
    const storage = new Map([['auth-image-login-pending', JSON.stringify({target: 'image', rows: [
        {line: 1, request_key: key, account_id: 7, operation_id: original}
    ]})]]);
    const installed = receipt(key, {task_state: 'done', task_phase: 'verify',
        operation_outcome: 'installed', binding_state: 'ready', quota_remaining: 3, active_revision: 1, accepted_revision: 1});
    let response = queryReply({body: {request_keys: [key]}}, () => receipt(key));
    const ui = launch(request => {
        assert.equal(request.url, endpoint + '/query');
        assert.deepEqual(request.body.request_keys, [key]);
        return response;
    }, storage);
    await settle();
    const pool = () => ui.els.imageBatchPoolState.textContent;
    const timestamp = ui.els.imageBatchUpdated.textContent;
    assert.ok(timestamp);
    response = reply(200, {success: true, as_of: '2026-11-30T08:09:14Z',
        items: [{request_key: key, found: true, receipt: installed}]});
    await ui.timer(5000);
    assert.notEqual(pool(), '可调度');
    assert.equal(ui.els.imageBatchUpdated.textContent, timestamp);

    for (const [envelopeKey, candidate] of [
        [otherKey, installed], [key, {...installed, request_key: otherKey}],
        [key, {...installed, account_id: 8}], [key, {...installed, operation_id: next}]
    ]) {
        response = reply(200, {success: true, as_of: '2026-11-30T08:09:17Z',
            items: [{request_key: envelopeKey, found: true, receipt: candidate}]});
        await ui.timer(5000);
        assert.notEqual(pool(), '可调度');
        assert.match(ui.els.imageBatchDetailFreshness.textContent, /查询暂不可用.*上次快照/);
    }

    response = reply(200, {success: true, as_of: '2026-11-30T08:09:18Z',
        items: [{request_key: key, found: true, receipt: installed}]});
    await ui.timer(5000);
    assert.equal(pool(), '可调度');
    assert.equal(ui.els.imageBatchDetailFreshness.hidden, true);
    for (const fields of [{active_revision: 2}, {binding_managed_revision: 2}, {stale: true}, {dispatch_block_reason: 'untrusted'},
        {schedulable: false}, {schedulable: 'true'}, {schedulable: null}, {schedulable: true, quota_remaining: 0},
        {schedulable: true, quota_remaining: null, quota_mode: 'unreported'}]) {
        response = queryReply({body: {request_keys: [key]}}, () => ({...installed, ...fields}), {as_of: '2026-11-30T08:09:19Z'});
        await ui.timer(60000);
        assert.notEqual(pool(), '可调度');
    }
    response = queryReply({body: {request_keys: [key]}}, () => ({...installed, schedulable: true,
        observation_kind: 'transient', observation_code: 'upstream_timeout'}), {as_of: '2026-11-30T08:09:20Z'});
    await ui.timer(60000);
    assert.equal(pool(), '可调度');
    response = queryReply({body: {request_keys: [key]}}, () => ({...installed, managed_revision: 2}), {as_of: '2026-11-30T08:09:21Z'});
    await ui.timer(60000);
    assert.equal(pool(), '待同步');
    response = reply(503, {});
    await ui.timer(60000);
    assert.equal(pool(), '待同步');
});

test('batch displays confirmed unreported quota only with complete evidence from the same snapshot', async () => {
    const key = 'image-login-' + original;
    const storage = new Map([['auth-image-login-pending', JSON.stringify({target: 'image', rows: [
        {line: 1, request_key: key, account_id: 7, operation_id: original}
    ]})]]);
    const checked = '2026-11-30T08:09:14.999999999Z';
    const confirmed = receipt(key, {task_state: 'done', task_phase: 'verify', operation_outcome: 'installed',
        binding_state: 'ready', active_revision: 1, accepted_revision: 1, checked_at: checked, quota_checked_at: checked,
        quota_mode: 'unreported', quota_remaining: null, quota_reset_at: null, schedulable: true});
    let response = confirmed;
    const ui = launch(request => {
        assert.equal(request.url, endpoint + '/query');
        return queryReply(request, () => response);
    }, storage);
    await settle();
    const pool = () => ui.els.imageBatchPoolState.textContent;
    assert.equal(pool(), '可调度');
    assert.match(ui.els.imageBatchDetailReason.textContent, /身份和 Free 套餐已核验，上游未提供额度/);
    assert.match(ui.els.imageBatchTechnical.textContent, /剩余额度 未知/);
    for (const fields of [{quota_reset_at: checked}, {quota_reset_at: '2026-11-30T08:09:15.000000001Z'}]) {
        response = {...confirmed, ...fields};
        await ui.timer(60000);
        assert.equal(pool(), '可调度');
    }
    for (const candidate of [
        ...['quota_remaining', 'quota_reset_at', 'checked_at', 'quota_checked_at', 'schedulable'].map(name => {
            const copy = {...confirmed};
            delete copy[name];
            return copy;
        }),
        ...[{quota_remaining: 3}, {quota_remaining: 'invalid'}, {quota_mode: 'unknown'}, {quota_reset_at: asOf},
            {checked_at: '2026-11-30T08:09:14.999999998Z'}, {schedulable: false}, {schedulable: 'true'},
            {active_revision: 2}, {dispatch_block_reason: 'generation_lease'}, {stale: true}]
            .map(fields => ({...confirmed, ...fields}))
    ]) {
        response = candidate;
        await ui.timer(60000);
        assert.notEqual(pool(), '可调度');
        assert.doesNotMatch(ui.els.imageBatchDetailReason.textContent, /身份和 Free 套餐已核验|null 张/);
    }
    response = {...confirmed, binding_state: 'quota_wait', quota_remaining: 0, schedulable: false, quota_reset_at: checked};
    delete response.quota_mode;
    await ui.timer(60000);
    assert.doesNotMatch(ui.els.imageBatchDetailReason.textContent, /恢复额度/);
    response = {...response, quota_reset_at: '2026-11-30T09:00:00Z'};
    await ui.timer(60000);
    assert.match(ui.els.imageBatchDetailReason.textContent, /剩余额度 0 张。预计.*恢复额度/);

    response = {...confirmed, operation_outcome: 'applied', operation_reason: 'quota_unreported', schedulable: false};
    delete response.quota_mode;
    await ui.timer(60000);
    assert.equal(ui.els.imageBatchDetailState.textContent, '接入写入已生效');
    assert.notEqual(pool(), '可调度');
    assert.match(ui.els.imageBatchTechnical.textContent, /额度 未知/);
});

for (const status of [401, 403]) {
    test(`query ${status} stops the submit queue and retains the in-flight request identity`, {timeout: 2000}, async () => {
        let inFlight;
        const ui = launch(request => {
            if (request.url.endsWith('/query')) return reply(status, {success: false});
            if (request.body.email === 'one@example.test') {
                return reply(202, {success: true, replayed: false, receipt: receipt(request.body.request_key)});
            }
            inFlight = request;
            return new Promise((_, reject) => request.signal.addEventListener('abort', reject, {once: true}));
        });
        await ui.select('image');
        input(ui, ['one', 'two', 'three']);
        const running = ui.batch.start();
        await settle();
        assert.ok(inFlight);
        await ui.timer(5000);
        await running;
        await settle();
        assert.equal(inFlight.signal.aborted, true);
        assert.deepEqual(ui.posts.map(request => request.url), [endpoint, endpoint, endpoint + '/query']);
        assert.match(ui.els.imageBatchNotice.textContent, status === 401 ? /重新登录.*已停止/ : /被拒绝.*已停止/);
        assert.equal(ui.els.startBtn.disabled, true);
        assert.equal(ui.filterCount('stopped'), 1);
        assert.equal(ui.filterCount('checking'), 1);
        const saved = [...ui.storage.values()].join('');
        assert.ok(saved.includes(inFlight.body.request_key));
        assert.doesNotMatch(saved, new RegExp(`${secret}|${totp}`));
        if (status === 401) assert.equal(ui.els.accountsInput.value, '');
    });
}
