const assert = require('node:assert/strict');
const {readFileSync} = require('node:fs');
const {webcrypto} = require('node:crypto');
const {join} = require('node:path');
const vm = require('node:vm');
const {test} = require('node:test');

const html = readFileSync(join(__dirname, 'index.html'), 'utf8');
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
        const names = new Set();
        this.classList = {toggle: (name, on) => on ? names.add(name) : names.delete(name), contains: name => names.has(name)};
    }
    get childElementCount() { return this.children.length || (this._html ? 1 : 0); }
    set innerHTML(html) { this._html = html; this.children = []; }
    append(...items) { this.children.push(...items); }
    replaceChildren(...items) { this._html = ''; this.children = items; }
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
    doc.createElement = tag => Object.assign(new Element(), {click() { assert.equal(tag, 'a'); }});
    const edits = [], posts = [], timers = new Map();
    let sequence = 0, clock = 0, exported;
    const window = {
        imageSupplyLabels: {states: {ready: '可生图', quota_wait: '等待额度', paused: '已暂停', pending_validation: '待核验'},
            diagnostic: code => ({upstream_429: '上游请求限流', password_rejected: '请更新登录资料'})[code] || '原因待核实'},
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
    vm.runInNewContext(source, {window, document: doc, AbortController, AbortSignal, crypto: webcrypto, Blob, Date: class extends Date { static now() { return clock; } },
        URL: {createObjectURL: blob => { exported = blob; return 'blob:fixture'; }, revokeObjectURL() {}},
        CustomEvent: class { constructor(type, options) { this.type = type; this.detail = options.detail; } },
        setTimeout: (fn, ms) => { timers.set(++sequence, {fn, ms}); return sequence; }, clearTimeout: id => timers.delete(id),
        sessionStorage: {getItem: key => storage.get(key), setItem: (key, value) => storage.set(key, value), removeItem: key => storage.delete(key)}});
    const fields = index => elements.statusGrid.children[index].fields;
    const button = (index, text) => fields(index)['.status-actions'].children.find(node => node.textContent === text);
    const counts = () => ['successCount', 'failedCount', 'pendingCount', 'stoppedCount', 'checkingCount', 'imageLinkedCount'].map(name => Number(elements[name].textContent));
    return {els: elements, doc, storage, batch: window.ImageBatchLogin, edits, posts, fields, button, counts,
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
    required_action: 'none', binding_managed_revision: 1, accepted_revision: 0, ...fields});
const queryReply = (request, generate = () => null) => reply(200, {success: true, as_of: asOf,
    items: request.body.request_keys.map(key => { const value = generate(key); return {request_key: key, found: value !== null, receipt: value}; })});
const input = (ui, emails = ['one']) => { ui.els.accountsInput.value = emails.map(email => `${email}@example.test---${secret}---${totp}`).join('\n'); };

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
    assert.deepEqual(ui.counts(), [0, 0, 0, 1, 1, 0]);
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
    assert.match(refreshed.fields(0)['[data-image-operation]'].textContent, /接入完成.*后续操作已替代/);
    assert.match(refreshed.fields(0)['[data-image-current]'].textContent, /已暂停.*目标操作.*剩余额度 0/);
    assert.deepEqual(refreshed.counts(), [1, 0, 0, 0, 0, 0]);
    assert.equal(refreshed.button(0, '重试').hidden, true);
    refreshed.batch.exportResults();
    const exported = JSON.stringify(await refreshed.data());
    assert.doesNotMatch(exported, new RegExp(`${secret}|${totp}|password|token`));
    assert.match(exported, /"quota_remaining":0/);

    target = {...target, binding_state: 'quota_wait', observation_kind: 'rate_limit', observation_code: 'upstream_429', quota_remaining: null};
    await refreshed.timer(60000);
    assert.match(refreshed.fields(0)['[data-image-current]'].textContent, /暂缓使用.*剩余额度 未知.*上游请求限流/);
    assert.match(refreshed.els.imageAvailability.textContent, /可生图 0 · 等待额度 0 · 暂缓使用 1/);
    await refreshed.select('codex');
    assert.equal(refreshed.els.importSub2Btn.classList.contains('image-target-hidden'), false);
    await refreshed.select('image'); await settle();
    assert.equal(refreshed.els.importSub2Btn.classList.contains('image-target-hidden'), true);
    assert.match(refreshed.fields(0)['[data-image-operation]'].textContent, /接入完成/);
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
    assert.equal(ui.button(0, '继续原请求').hidden, false);
    assert.match(ui.fields(0)['[data-image-operation]'].textContent, /查询未见回执/);
    await ui.button(0, '继续原请求').emit('click'); await settle();
    const writes = () => ui.posts.filter(item => item.url === endpoint).map(item => item.body);
    assert.deepEqual(writes()[0], writes()[1]);
    assert.match(ui.fields(0)['[data-image-operation]'].textContent, /需处理.*原因未记录/);
    assert.equal(ui.button(0, '重试').hidden, false);
    await ui.button(0, '重试').emit('click'); await settle();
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
    assert.equal(ui.button(0, '重试').hidden, true);
    assert.deepEqual(ui.counts(), [0, 0, 0, 0, 101, 0]);
    const pause = launch(request => request.url === endpoint ? reply(503, {success: false, code: 'image_supply_paused'}) : queryReply(request));
    await pause.select('image'); input(pause, ['one', 'two']);
    await pause.batch.start(); await settle();
    assert.equal(pause.posts.filter(item => item.url === endpoint).length, 1);
    assert.match(pause.els.imageBatchNotice.textContent, /暂停.*停止继续提交/);
    assert.deepEqual(pause.counts(), [0, 0, 0, 1, 1, 0]);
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
    assert.match(ui.fields(0)['[data-image-operation]'].textContent, /账号正在处理/);
    assert.equal(ui.button(0, '继续原请求').hidden, true);
    await ui.timer(5000);
    assert.equal(ui.posts[1].body.request_keys[0], ui.posts[0].body.request_key);
    await ui.button(0, '继续原请求').emit('click'); await settle();
    assert.deepEqual(ui.posts[2].body, ui.posts[0].body);
    assert.match(ui.fields(0)['[data-image-operation]'].textContent, /已有任务处理中.*接入完成/);
    assert.deepEqual(ui.counts(), [0, 0, 0, 0, 1, 0], 'a missing query item after receipt preserves the last result as uncertain');

    let auth;
    auth = launch(request => { assert.equal(request.url, endpoint); return reply(401, {code: 'admin_auth_required'}); });
    await auth.select('image'); input(auth, ['one', 'two']);
    await auth.batch.start(); await settle();
    assert.equal(auth.posts.length, 1);
    assert.equal(auth.els.accountsInput.value, '');
    assert.match(auth.els.imageBatchNotice.textContent, /重新登录/);
    assert.equal(auth.els.startBtn.disabled, true);
});
