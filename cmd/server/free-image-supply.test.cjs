const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const { webcrypto } = require('node:crypto');

class Element {
    constructor(tag = 'div', document = null) {
        this.tagName = tag.toUpperCase(); this.document = document; this.dataset = {};
        this.children = []; this.parentNode = null; this.events = new Map(); this.options = []; this.style = {};
        this.value = ''; this.hidden = false; this.disabled = false; this.checked = false;
        this.open = false; this.isConnected = true; this._text = '';
    }
    set textContent(value) { this._text = String(value ?? ''); }
    get textContent() { return this._text + this.children.map(child => child.textContent).join(''); }
    setAttribute(key, value) { this[key] = String(value); }
    dispatchEvent(event) { return this.emit(event.type, event); }
    addEventListener(name, fn) { if (!this.events.has(name)) this.events.set(name, new Set()); this.events.get(name).add(fn); }
    async emit(name, event = {}) {
        event.type = name; event.target ||= this;
        let result;
        for (const fn of this.events.get(name) || []) result = await fn(event);
        return result;
    }
    append(...children) { for (const child of children.flat()) { if (!child) continue;
        if (child.parentNode) child.parentNode.children = child.parentNode.children.filter(node => node !== child);
        child.parentNode = this; this.children.push(child); } }
    appendChild(child) { this.append(child); return child; }
    replaceChildren(...children) { this.children = []; this.append(...children); }
    contains(node) { return this === node || this.children.some(child => child.contains?.(node)); }
    closest(selector) {
        let node = this;
        while (node) { if (node.matches(selector)) return node; node = node.parentNode; }
        return null;
    }
    matches(selector) {
        if (selector === 'summary') return this.tagName === 'SUMMARY';
        if (selector === 'details[open]') return this.tagName === 'DETAILS' && this.open;
        if (selector === '[data-image-supply-action]') return this.dataset.imageSupplyAction !== undefined;
        if (selector === '[data-image-supply-select]') return this.dataset.imageSupplySelect !== undefined;
        if (selector === '[data-image-supply-id]') return this.dataset.imageSupplyId !== undefined;
        return false;
    }
    querySelectorAll(selector) {
        const found = [];
        const visit = node => { for (const child of node.children) { if (child.matches(selector)) found.push(child); visit(child); } };
        visit(this); return found;
    }
    focus() { if (this.document) this.document.activeElement = this; }
}

class Document extends Element {
    constructor() { super('#document'); this.activeElement = null; this.hidden = false; }
    createElement(tag) { return new Element(tag, this); }
    getElementById(id) { return this.nodes.get(id); }
    dispatchEvent(event) { return this.emit(event.type, event); }
}

const document = new Document();
const window = new Element('window', document);
const location = { hash: '#free-accounts' };
const ids = ['openFreeAccounts', 'freeBack', 'freeRefresh', 'freeTitle',
    ...['Enabled', 'Settings', 'Notice', 'Retry', 'Progress', 'Search', 'ListNotice', 'Rows',
        'PageInfo', 'PageSize', 'Prev', 'Next', 'OverviewCount', 'FreeCoverage', 'RefreshStatus', 'Generated', 'GeneratedLabel', 'DirectoryTabs', 'EnabledState',
        'BoundTab', 'BoundLabel', 'BoundCount', 'UnboundTab', 'UnboundCount', 'Total', 'TotalValue', 'TotalLimit',
        'Pending', 'ListBody', 'Sort', 'GeneratedSort', 'RecentSort'].map(name => 'imageSupply' + name)];
document.nodes = new Map(ids.map(id => [id, new Element('div', document)]));
for (const [id, node] of document.nodes) node.id = id;
document.append(...document.nodes.values());
document.getElementById('imageSupplyPageSize').value = '25';
document.getElementById('imageSupplySearch').value = '';

// Exercise the page controller through its rendered actions. Slot rendering has its own tests.
window.imageSupplyQuota = {
    capture() {}, restore() {}, updateCountdowns() {},
    renderRow(row, {details, usageStale, canDispatch}) {
        const item = document.createElement('section');
        item.dataset.imageSupplyId = String(row.account_id);
        item.usageStale = usageStale;
        item.canDispatch = canDispatch;
        item.append(...details);
        return item;
    }
};
const timers = new Map(); let nextTimer = 0;
const storage = new Map();
const requests = [];
const repairs = [];
window.imageBatchHost = {edit: (...args) => repairs.push(args)};
let settings = {enabled: false, revision: 1, configured: true, paused_reason: null, last_reconciled_at: null};
let listRows = [];
let overviewStale = false;
const overview = {free_available: 63, free_ready: 6, free_unbound: 57, free_bound_other: 0, backfill: 28, first_free: 6, unknown: 23,
    needs_credentials: 0, unconfigured: 0, bindings: 6, ready: 6, generated_images: 432, quota_remaining: 133, quota_unknown: 0, quota_total: 150, quota_total_unknown: 0,
    free_ready_auth_free: 5, free_ready_direct_image: 0, bindings_auth_free: 5, bindings_direct_image: 1,
    free_covered: 5, free_covered_auth_free: 5, free_covered_direct_image: 0};
let failActions = true;
let actionHistory = null;
let rejectOrigin = false;
let failSettings = false;
let failList = false;
let settingsGate, listGate;
let now = Date.parse('2026-11-29T12:32:00Z'), countdown;
let listAsOf = '2026-11-29T12:30:00Z';
const response = (status, body) => ({status, ok: status >= 200 && status < 300, json: async () => body});
window.adminFetch = async (url, options = {}) => {
    requests.push({url, options});
    if (url === '/api/image-supply/settings' && options.method === 'PUT') {
        settings = {...settings, enabled: JSON.parse(options.body).enabled, revision: settings.revision + 1};
        return response(200, settings);
    }
    if (url === '/api/image-supply/settings') {
        const delayed = await settingsGate;
        if (failSettings) throw Error('settings unavailable');
        return response(200, delayed || settings);
    }
    if (url.startsWith('/api/image-supply/accounts?')) {
        const delayed = await listGate;
        if (failList) return response(503);
        const query = new URL(url, 'http://localhost').searchParams;
        const page = Number(query.get('page')); const pageSize = Number(query.get('page_size'));
        const search = query.get('q');
        const matched = search ? listRows.filter(row => row.email?.includes(search) || String(row.account_id) === search) : listRows;
        return response(200, delayed || {rows: matched.slice((page - 1) * pageSize, page * pageSize), total: matched.length, overview,
            page, page_size: pageSize, as_of: listAsOf, ...(overviewStale === undefined ? {} : {overview_stale: overviewStale})});
    }
    if (url === '/api/image-supply/actions') {
        if (failActions) { failActions = false; throw Error('lost response'); }
        if (rejectOrigin) return {status: 403, ok: false, json: async () => { throw Error('plain text origin rejection'); }};
        const request = JSON.parse(options.body);
        return response(202, {operation_id: 'op-' + request.account_id, account_id: request.account_id,
            operation: actionHistory,
            image_supply: {revision: request.expected_revision + 1, state: 'queued'}, image_actions: ['retry']});
    }
    throw Error('unexpected URL ' + url);
};

const context = {
    document, window, location, AbortController, AbortSignal, URLSearchParams, Event: class { constructor(type) { this.type = type; } },
    Date: class extends Date { static now() { return now; } },
    crypto: webcrypto, console, sessionStorage: {getItem: key => storage.get(key) || null,
        setItem: (key, value) => storage.set(key, value), removeItem: key => storage.delete(key)},
    confirmAction: async () => true,
    setTimeout(fn, ms) { const id = ++nextTimer; timers.set(id, {fn, ms}); return id; },
    setInterval(fn) { countdown = fn; return ++nextTimer; }, clearInterval() { countdown = null; },
    clearTimeout(id) { timers.delete(id); }
};
window.setTimeout = context.setTimeout; window.clearTimeout = context.clearTimeout;
window.Event = context.Event;
window.dispatchEvent = event => window.emit(event.type, event);
const tick = () => new Promise(resolve => setImmediate(resolve));
async function runTimer(ms) {
    const pair = [...timers].find(([, value]) => value.ms === ms);
    assert.ok(pair, 'expected timer ' + ms);
    timers.delete(pair[0]); await pair[1].fn(); await tick();
}

async function main() {
    const stub = window.imageSupplyQuota;
    vm.runInNewContext(fs.readFileSync(path.join(__dirname, 'image-supply-quota.js'), 'utf8'), context);
    Object.assign(window.imageSupplyQuota, stub);
    vm.runInNewContext(fs.readFileSync(path.join(__dirname, 'free-image-supply.js'), 'utf8'), context);
    await tick();
    assert.equal(requests.filter(item => item.url === '/api/image-supply/settings').length, 1);

    const row = {account_id: 7, email: '<redacted>@example.test', credential_version: 3,
        image_supply: {revision: 4, state: 'ready', stale: false, quota_remaining: 0, checked_at: null, updated_at: null}, image_actions: ['retry']};
    const supply = name => document.getElementById('imageSupply' + name);
    async function showRows(rows) {
        listRows = rows;
        await document.getElementById('freeRefresh').emit('click'); await tick();
        return supply('Rows').children;
    }
    assert.match(supply('Settings').textContent, /生图服务最近完整同步 · 尚未完成同步/);
    assert.equal(supply('TotalValue').textContent, '待同步');
    assert.equal(supply('TotalLimit').textContent, '');
    assert.doesNotMatch(supply('OverviewCount').textContent, /可调度/);
    settings = {...settings, last_reconciled_at: '2026-11-29T12:30:00Z'};
    const [host] = await showRows([row]);
    assert.match(host.textContent, /剩余额度 0/);
    assert.ok(!host.textContent.includes('<redacted>'));
    const [direct] = await showRows([{...row, source_version: 0, image_supply: {...row.image_supply, enrollment_source: 'direct_image'}}]);
    assert.match(direct.textContent, /生图直登 · 尚未进行 Codex 登录/);
    assert.match(supply('OverviewCount').textContent, /生图池全部账号 6 个（普通 Free 供应 5 个，生图直登 1 个） · 快照可调度 6 个/);
    assert.equal(supply('FreeCoverage').textContent, '普通 Free 候选 63 个，已接入生图 5 个（其中普通供应接入 5 个，直登接入 0 个）');
    assert.match(supply('PageInfo').textContent, /1 个账号/);
    const operationID = '2cab2ca2-36f5-4046-8386-cd091759197a';
    const editSource = {...row, source_version: 0, image_supply: {...row.image_supply, enrollment_source: 'direct_image', state: 'review_required',
        current_task: {state: 'review_required', required_action: 'edit_credentials', operation_id: operationID}}, image_actions: []};
    const [repairable] = await showRows([editSource]);
    const edit = repairable.querySelectorAll('[data-image-supply-action]')[0];
    await edit.emit('click');
    assert.equal(edit.textContent, '更新登录资料');
    assert.equal(repairs[0][0].operation_id, operationID);
    assert.equal(repairs[0][0].control_revision, 4);
    assert.equal(repairs[0][2], 'image');
    const [unconfirmedRepair] = await showRows([{...editSource, image_supply: {...editSource.image_supply, stale: true}}]);
    assert.equal(unconfirmedRepair.querySelectorAll('[data-image-supply-action]').length, 0);
    await showRows([row]);
    const retry = supply('Rows').children[0].querySelectorAll('[data-image-supply-action]')[0];
    assert.equal(retry.disabled, false);
    await retry.emit('click'); await tick();
    assert.equal(requests.filter(item => item.url === '/api/image-supply/actions').length, 1);
    const firstBody = JSON.parse(requests.filter(item => item.url === '/api/image-supply/actions').at(-1).options.body);
    assert.match(firstBody.request_key, /^[A-Za-z0-9_.-]+$/);
    assert.ok(storage.has('auth-free-image-supply-pending'));
    assert.equal(document.getElementById('imageSupplyRetry').hidden, false);
    await document.getElementById('imageSupplyRetry').emit('click'); await tick();
    assert.equal(requests.filter(item => item.url === '/api/image-supply/actions').length, 2);
    assert.deepEqual(JSON.parse(requests.filter(item => item.url === '/api/image-supply/actions').at(-1).options.body), firstBody);
    assert.equal(storage.has('auth-free-image-supply-pending'), false);

    // A replay describes its own historical result even after the binding moves on.
    actionHistory = {operation_id: 'op-7', account_id: 7, operation_outcome: 'installed', superseded: true,
        task_state: 'completed', task_reason: 'SECRET_PROVIDER_TEXT'};
    const [replayHost] = await showRows([row]);
    await replayHost.querySelectorAll('[data-image-supply-action]')[0].emit('click'); await tick();
    assert.match(supply('Notice').textContent, /原操作已通过接入验收.*后续操作已替代/);
    assert.doesNotMatch(supply('Notice').textContent, /SECRET_PROVIDER_TEXT|后台继续处理/);
    assert.equal(storage.has('auth-free-image-supply-pending'), false);

    actionHistory = {...actionHistory, operation_outcome: 'superseded_unconfirmed'};
    const [unconfirmedHost] = await showRows([row]);
    await unconfirmedHost.querySelectorAll('[data-image-supply-action]')[0].emit('click'); await tick();
    assert.match(supply('Notice').textContent, /原操作已被替代，接入结果未确认/);
    assert.doesNotMatch(supply('Notice').textContent, /通过接入验收/);

    actionHistory = {...actionHistory, stopped: true, operation_outcome: 'unknown'};
    const [endedHost] = await showRows([row]);
    await endedHost.querySelectorAll('[data-image-supply-action]')[0].emit('click'); await tick();
    assert.match(supply('Notice').textContent, /原操作已自动结束/);
    assert.doesNotMatch(supply('Notice').textContent, /需处理|SECRET_PROVIDER_TEXT/);

    actionHistory = {...actionHistory, account_id: 99};
    const [wrongReceiptHost] = await showRows([row]);
    await wrongReceiptHost.querySelectorAll('[data-image-supply-action]')[0].emit('click'); await tick();
    assert.equal(supply('Notice').textContent, '操作已登记，后台继续处理。');
    actionHistory = null;

    rejectOrigin = true;
    const [rejectedHost] = await showRows([row]);
    await rejectedHost.querySelectorAll('[data-image-supply-action]')[0].emit('click'); await tick();
    assert.match(supply('Notice').textContent, /请求未被接受/);
    assert.equal(storage.has('auth-free-image-supply-pending'), false);
    rejectOrigin = false;

    const unknown = {...row, image_supply: {...row.image_supply, state: 'future_state'}, image_actions: ['retry']};
    const [unknownHost,queuedHost] = await showRows([unknown, {...row, account_id: 8, image_supply: {...row.image_supply, state: 'queued'}}]);
    assert.equal(unknownHost.querySelectorAll('[data-image-supply-action]')[0].disabled, true);
    assert.match(queuedHost.textContent, /生图供应 · 暂不可调度.*供应状态 · 排队中/);

    const diagnostics = fields => ({...row, image_supply: {...row.image_supply, ...fields}});
    const task = {automatic: true, reauthorization: true, phase: 'login', state: 'review_required', attempts: 1,
        created_at: '2026-11-29T12:06:44Z', updated_at: '2026-11-29T12:06:54Z',
        trigger: {stage: 'generate', code: 'token_revoked', http_status: 401, checked_at: '2026-11-29T12:06:31Z'}};
    const [manual, scheduled, blocked, legacy, unsafe, quotaWait] = await showRows([
        diagnostics({state: 'review_required', reason: 'account_unavailable', current_task: task}),
        diagnostics({state: 'retry_wait', reason: 'network_error', current_task: {...task, trigger: undefined, state: 'retry_wait', next_retry_at: '2026-11-29T12:15:00Z'}}),
        diagnostics({state: 'retry_wait', reason: 'timeout', current_task: {...task, state: 'retry_wait', blocked_by_settings: true, next_retry_at: '2026-11-29T12:15:00Z'}}),
        diagnostics({state: 'review_required', reason: 'new_provider_error'}),
        diagnostics({state: 'review_required', reason: 'upstream said Bearer PRIVATE'}),
        diagnostics({state: 'quota_wait', reason: 'quota_exhausted', next_check_at: '2026-11-29T13:00:00Z'})
    ]);
    const lines = manual.children.map(node => node.textContent);
    assert.ok(lines.some(text => /触发重授权.*20:06:31.*提交生图.*HTTP 401.*生图授权已撤销（token_revoked）/.test(text)));
    assert.ok(lines.some(text => /自动重授权已登记.*20:06:44.*已自动重登 1 次/.test(text)));
    assert.ok(lines.includes('当前网页登录问题 · 登录服务报告账号不可用（account_unavailable）'));
    assert.ok(lines.some(text => /没有安排下次自动重试.*任务更新于.*20:06:54/.test(text)));
    assert.doesNotMatch(manual.textContent, /已删除|已停用/);
    const manualRetry = manual.querySelectorAll('[data-image-supply-action]')[0];
    assert.equal(manualRetry.textContent, '手动重试');
    assert.match(manualRetry.title, /再次尝试网页登录并重新授权生图/);
    assert.match(scheduled.textContent, /登录网络连接失败（network_error）.*下次重试.*20:15:00/);
    assert.doesNotMatch(scheduled.textContent, /触发重授权/);
    assert.match(scheduled.querySelectorAll('[data-image-supply-action]')[0].title, /重新排队/);
    assert.match(blocked.textContent, /受生图供应设置限制/);
    assert.doesNotMatch(blocked.textContent, /下次重试.*20:15/);
    assert.match(legacy.textContent, /原因待核实.*暂无下次重试时间记录/);
    assert.doesNotMatch(legacy.textContent, /new_provider_error/);
    assert.doesNotMatch(legacy.textContent, /触发重授权|已自动重登/);
    assert.match(unsafe.textContent, /服务未提供可显示的原因/);
    assert.doesNotMatch(unsafe.textContent, /PRIVATE/);
    assert.match(quotaWait.textContent, /计划检查.*21:00:00/);
    assert.doesNotMatch(quotaWait.textContent, /下次重试/);
    for (const stopped of [true, 'true', null]) {
        const [ended] = await showRows([diagnostics({state: 'review_required', reason: 'credentials_missing',
            current_task: {...task, stopped, operation_id: operationID, required_action: 'edit_credentials'}})]);
        assert.match(ended.textContent, stopped === true ? /已自动结束/ : /结果未知/);
        assert.doesNotMatch(ended.textContent, /请补齐|需人工|下次重试/);
        assert.equal(ended.querySelectorAll('[data-image-supply-action]').length, 0);
    }

    const valid = {quota_remaining: 4, schedulable: true};
    for (const flag of [false, true, 'false', undefined]) {
        overviewStale = flag;
        const [ready] = await showRows([diagnostics(valid)]);
        assert.equal(ready.canDispatch, flag !== true);
        assert.equal(supply('TotalValue').textContent, flag === false ? '133' : '待同步');
        await showRows([]);
        assert.equal(supply('TotalValue').textContent, flag === false ? '133' : '待同步');
    }
    overviewStale = false;
    await showRows([diagnostics(valid)]);
    now += 60001;
    countdown();
    assert.equal(supply('Rows').children[0].canDispatch, false);
    assert.equal(supply('TotalValue').textContent, '待同步');
    now -= 60001;
    for (const negative of [{schedulable: false}, {schedulable: 'true'}, {stale: true}, {dispatch_block_reason: 'unknown'},
        {quota_remaining: 0}, {quota_remaining: null, quota_mode: 'unreported'}]) {
        const [blocked] = await showRows([diagnostics({...valid, ...negative})]);
        assert.equal(blocked.canDispatch, false);
    }

    const checked = '2026-11-29T12:29:59.999999999Z';
    const [elapsed, due] = await showRows([diagnostics({quota_reset_at: checked}),
        diagnostics({quota_reset_at: '2026-11-29T12:40:00Z', dispatch_block_reason: 'quota_zero'})]);
    assert.doesNotMatch(elapsed.textContent, /预计重置/);
    assert.match(due.textContent, /剩余额度 0 · 预计重置/);
    const confirmed = {quota_remaining: null, quota_mode: 'unreported', schedulable: true, checked_at: checked,
        quota_checked_at: checked, quota_reset_at: null};
    for (const reset of [null, checked, '2026-11-29T12:30:00.000000001Z']) {
        const [available] = await showRows([diagnostics({...confirmed, quota_reset_at: reset})]);
        assert.equal(available.canDispatch, true);
        assert.match(available.textContent, /剩余额度 未知.*身份和 Free 套餐已核验，上游未提供额度/);
        assert.doesNotMatch(available.textContent, /预计重置|无限|null 张/);
    }
    for (const invalid of [{schedulable: false}, {schedulable: 'true'}, {quota_remaining: 3}, {quota_mode: 'unknown'},
        {stale: true}, {state: 'quota_wait'}, {dispatch_block_reason: 'generation_lease'}, {quota_reset_at: listAsOf},
        {checked_at: '2026-11-29T12:29:59.999999998Z'}, {quota_reset_at: '2026-02-30T12:30:00Z'},
        {checked_at: '0001-01-01T00:00:00Z', quota_checked_at: '0001-01-01T00:00:00Z'},
        {checked_at: '2026-11-29T12:30:00.000000001Z', quota_checked_at: '2026-11-29T12:30:00.000000001Z'}]) {
        const [unavailable] = await showRows([diagnostics({...confirmed, ...invalid})]);
        assert.equal(unavailable.canDispatch, false);
        assert.doesNotMatch(unavailable.textContent, /身份和 Free 套餐已核验/);
    }
    for (const key of ['quota_remaining', 'quota_reset_at', 'checked_at', 'quota_checked_at', 'schedulable']) {
        const incomplete = diagnostics(confirmed);
        delete incomplete.image_supply[key];
        const [unavailable] = await showRows([incomplete]);
        assert.equal(unavailable.canDispatch, false);
    }

    const [occupied, awaiting, rateLimited, transient, newerBlock, paused, cooled, undated, malformed, exhausted] = await showRows([
        diagnostics({state: 'ready', quota_remaining: 4, dispatch_block_reason: 'generation_lease', quota_checked_at: '2026-11-29T12:20:00Z'}),
        diagnostics({state: 'quota_wait', quota_remaining: null, dispatch_block_reason: 'quota_unknown', quota_observation_code: 'quota_exhausted',
            quota_recheck_not_before: '2026-11-29T12:22:00Z', cooldown_until: '2026-11-29T12:21:00Z'}),
        diagnostics({state: 'ready', quota_remaining: 3, dispatch_block_reason: 'upstream_rate_limited'}),
        diagnostics({state: 'quota_wait', quota_remaining: 3, quota_observation_code: 'upstream_timeout'}),
        diagnostics({state: 'ready', quota_remaining: 3, dispatch_block_reason: 'UNKNOWN_REMOTE_VALUE'}),
        diagnostics({state: 'paused', quota_remaining: 3}),
        diagnostics({state: 'ready', quota_remaining: 3, dispatch_block_reason: 'image_poll_cooldown',
            quota_checked_at: '2026-11-29T12:20:00Z', cooldown_until: '2026-11-29T12:21:00Z'}),
        diagnostics({state: 'ready', quota_remaining: 3, dispatch_block_reason: 'image_poll_cooldown'}),
        diagnostics({state: 'ready', quota_remaining: 3, dispatch_block_reason: 'image_poll_cooldown', cooldown_until: 'bad-date'}),
        diagnostics({state: 'quota_wait', quota_remaining: 0, dispatch_block_reason: 'quota_zero'})
    ]);
    assert.match(occupied.textContent, /生成中.*上次余额 4.*额度最近核验.*20:20:00/);
    assert.match(awaiting.textContent, /待核对额度.*剩余额度 未知.*冷却至.*20:21:00.*最早可复核.*20:22:00.*排队时可能推后.*最近额度观察.*quota_exhausted/);
    assert.match(rateLimited.textContent, /上游限流.*上次余额 3/);
    assert.match(transient.textContent, /暂缓使用.*上次余额 3.*最近额度观察.*upstream_timeout/);
    assert.match(newerBlock.textContent, /状态待确认/);
    assert.doesNotMatch(newerBlock.textContent, /UNKNOWN_REMOTE_VALUE/);
    assert.match(paused.textContent, /已暂停/);
    assert.doesNotMatch(paused.textContent, /冷却/);
    assert.match(cooled.textContent, /生图冷却中.*最近核验余额 3.*额度最近核验.*20:20:00.*冷却至.*20:21:00/);
    assert.match(undated.textContent, /生图冷却中.*冷却结束时间待确认/);
    assert.match(malformed.textContent, /生图冷却中.*冷却结束时间待确认/);
    assert.match(exhausted.textContent, /额度已用完.*剩余额度 0/);
    assert.equal(supply('BoundLabel').textContent, '已接入');
    assert.match(supply('Settings').textContent, /生图服务最近完整同步.*20:30:00/);
    await showRows([]);
    assert.match(supply('ListNotice').textContent, /暂无供应账号.*清单更新时间/);

    const originalSettings = settings;
    const originalListAsOf = listAsOf;
    const usageIsStale = () => supply('Rows').children[0].usageStale;
    settings = {...settings, enabled: true, paused_reason: 'reconcile_conflict', last_reconciled_at: '2026-11-29T12:30:00Z'};
    const [current, stale] = await showRows([row, {...diagnostics({stale: true}), account_id: 8}]);
    assert.match(supply('Settings').textContent, /生图回执与本地记录不一致，自动接入已暂停/);
    assert.equal(current.usageStale, false);
    assert.equal(stale.usageStale, true);
    for (const enabled of [false, true]) {
        supply('Enabled').checked = enabled;
        await supply('Enabled').emit('change'); await tick();
        assert.equal(supply('Notice').textContent, '自动供应设置已保存。');
        assert.equal(supply('Enabled').checked, enabled);
        assert.equal(supply('Enabled').dataset.running, 'false');
        assert.equal(supply('EnabledState').textContent, enabled ? '已暂停' : '已关闭');
    }
    assert.doesNotMatch(supply('Settings').textContent, /暂停于|冲突事件/);
    settings = {...settings, paused_at: '2026-11-29T12:23:45Z', conflict_reason: 'receipt_missing', conflict_count: 2,
        recovery_block_reason: 'snapshot_unavailable'};
    await showRows([diagnostics(valid)]);
    assert.match(supply('Settings').textContent, /暂停于.*20:23:45.*缺少操作回执.*冲突事件 2 次.*同一份快照/);
    assert.equal(supply('Rows').children[0].canDispatch, true);
    settings = {...settings, conflict_reason: 'secret_provider_code', recovery_block_reason: 'secret_recovery_code'};
    await showRows([row]);
    assert.doesNotMatch(supply('Settings').textContent, /secret_|同一份快照/);

    settings = {...settings, worker_paused: true};
    await showRows([row]);
    assert.equal(usageIsStale(), true);
    assert.equal(supply('Enabled').checked, true);
    assert.equal(supply('Enabled').dataset.running, 'false');
    assert.equal(supply('EnabledState').textContent, '已暂停');
    assert.match(supply('Settings').textContent, /后台同步已暂停/);
    assert.equal(supply('Generated').textContent, '432 张');
    assert.equal(supply('GeneratedLabel').textContent, '累计出图 · 已记录');
    assert.equal(supply('Total').dataset.stale, 'true');
    assert.equal(supply('TotalValue').textContent, '待同步');
    settings = {...settings, worker_paused: false, sync_error: 'deadline_exceeded'};
    await showRows([row]);
    assert.equal(usageIsStale(), true);
    assert.match(supply('Settings').textContent, /同步超时，将自动重试/);

    // When the list arrives before recovered settings, update the rows as soon as settings arrive.
    let finishUsageSettings;
    settings = {...settings, sync_error: ''};
    settingsGate = new Promise(resolve => { finishUsageSettings = resolve; });
    await showRows([row]);
    assert.equal(usageIsStale(), true);
    finishUsageSettings(); await tick();
    assert.equal(usageIsStale(), false);
    assert.equal(supply('Total').dataset.stale, 'false');
    assert.equal(supply('TotalValue').textContent, '133');
    settingsGate = undefined;

    failList = true;
    await showRows([row]);
    assert.equal(usageIsStale(), true);
    assert.equal(supply('GeneratedLabel').textContent, '累计出图 · 上次清单');
    failList = false;
    await showRows([row]);
    assert.equal(usageIsStale(), false);
    failSettings = true;
    await showRows([row]);
    assert.equal(usageIsStale(), true);
    assert.equal(supply('EnabledState').textContent, '待核对');
    failSettings = false;

    const listRequestCount = () => requests.filter(({url}) => url.startsWith('/api/image-supply/accounts?')).length;
    settingsGate = new Promise(resolve => { finishUsageSettings = resolve; });
    listAsOf = '2026-11-29T12:29:59Z';
    let initialReadCount = listRequestCount();
    await showRows([row]);
    assert.equal(listRequestCount() - initialReadCount, 1);
    assert.equal(usageIsStale(), true);
    listAsOf = '2026-11-29T12:31:00Z';
    finishUsageSettings(); await tick();
    assert.equal(listRequestCount() - initialReadCount, 2);
    assert.equal(usageIsStale(), false, 'one new request should recover a list that predates settings');
    settingsGate = undefined;

    listAsOf = '2026-11-29T12:29:59Z';
    initialReadCount = listRequestCount();
    await showRows([row]);
    assert.equal(listRequestCount() - initialReadCount, 2);
    assert.equal(usageIsStale(), true, 'the list predates the reported reconciliation');
    assert.match(supply('ListNotice').textContent, /早于最近完整同步，等待刷新/);
    settings = {...settings, last_reconciled_at: '2026-11-29T12:28:59Z'};
    await showRows([row]);
    assert.equal(usageIsStale(), true, 'the most recent successful reconciliation is over three minutes old');
    settings = originalSettings;
    listAsOf = originalListAsOf;

    listRows = Array.from({length: 101}, (_, index) => ({...row, account_id: index + 1}));
    await showRows(listRows);
    assert.equal(supply('Rows').children.length, 25);
    await supply('Next').emit('click');
    assert.equal(supply('Rows').children[0].dataset.imageSupplyId, '26');
    assert.equal(supply('TotalValue').textContent, '133');
    assert.equal(supply('TotalLimit').textContent, '/ 150');
    assert.equal(supply('Generated').textContent, '432 张');
    supply('Search').value = '101';
    await supply('Search').emit('input'); await runTimer(250);
    assert.equal(supply('Rows').children.length, 1);
    assert.equal(supply('Rows').children[0].dataset.imageSupplyId, '101');
    assert.equal(supply('Generated').textContent, '432 张');
    assert.equal(supply('TotalValue').textContent, '133');
    delete overview.generated_images;
    await document.getElementById('freeRefresh').emit('click'); await tick();
    assert.equal(supply('Generated').textContent, '—');
    overview.generated_images = 0;
    supply('Search').value = '';
    await supply('Search').emit('input'); await runTimer(250);
    assert.equal(supply('Generated').textContent, '0 张');
    overview.quota_total_unknown = 1;
    await document.getElementById('freeRefresh').emit('click'); await tick();
    assert.equal(supply('TotalLimit').textContent, '');
    assert.match(supply('OverviewCount').textContent, /生图池全部账号 6 个/);
    assert.equal(supply('DirectoryTabs').hidden, false);
    await supply('UnboundTab').emit('click');
    assert.equal(supply('Pending').hidden, false);
    assert.equal(supply('Pending').children.length, 1);
    assert.match(supply('Pending').textContent, /等待开启自动供应/);
    assert.match(supply('Pending').textContent, /57 个/);
    assert.doesNotMatch(supply('Pending').textContent, /付费历史|逐号|排队中/);
    assert.equal(supply('ListBody').hidden, true);

    supply('Enabled').checked = true;
    await supply('Enabled').emit('change'); await tick();
    assert.match(supply('Pending').textContent, /待自动接入/);
    assert.doesNotMatch(supply('Pending').textContent, /等待开启自动供应/);
    assert.equal(supply('Enabled').dataset.running, 'true');

    settings = {...settings, paused_reason: 'invalid_client'};
    await document.getElementById('freeRefresh').emit('click'); await tick();
    assert.equal(supply('EnabledState').textContent, '已暂停');
    assert.match(supply('Pending').textContent, /自动接入已暂停/);

    failSettings = true;
    await document.getElementById('freeRefresh').emit('click'); await tick();
    assert.match(supply('Pending').textContent, /接入设置待确认/);
    assert.match(supply('RefreshStatus').textContent, /^清单读取于 \d{2}:\d{2}:\d{2} · 供应设置刷新失败，请重试。$/);
    failList = true;
    await document.getElementById('freeRefresh').emit('click'); await tick();
    assert.equal(supply('RefreshStatus').textContent, '账号清单和供应设置刷新失败，请重试。');
    failSettings = false;
    await document.getElementById('freeRefresh').emit('click'); await tick();
    assert.equal(supply('RefreshStatus').textContent, '账号清单刷新失败，请重试。');
    assert.match(supply('ListNotice').textContent, /已显示清单可能过期 · 清单更新时间/);
    failList = false;

    const refresh = document.getElementById('freeRefresh');
    const status = supply('RefreshStatus');
    let finishSettings, finishList;
    settingsGate = new Promise(resolve => { finishSettings = resolve; });
    listGate = new Promise(resolve => { finishList = resolve; });
    await refresh.emit('click');
    assert.equal(refresh.disabled, true);
    assert.equal(status.textContent, '刷新中…');
    finishList(); await tick();
    assert.equal(refresh.disabled, true);
    assert.equal(status.textContent, '刷新中…');
    finishSettings(); await tick();
    assert.equal(refresh.disabled, false);
    assert.match(status.textContent, /^清单读取于 \d{2}:\d{2}:\d{2}$/);
    settingsGate = listGate = undefined;

    settingsGate = new Promise(resolve => { finishSettings = resolve; });
    listGate = new Promise(resolve => { finishList = resolve; });
    await refresh.emit('click');
    settingsGate = listGate = undefined;
    settings = {...settings, last_reconciled_at: '2026-11-29T12:28:00Z'};
    listAsOf = '2026-11-29T12:31:00Z';
    await runTimer(60000);
    assert.match(supply('Settings').textContent, /生图服务最近完整同步.*20:28:00.*状态可能过期/);
    assert.match(supply('ListNotice').textContent, /清单更新时间.*20:31/);
    const acknowledged = status.textContent;
    finishSettings({...settings, last_reconciled_at: '2026-11-29T12:27:00Z'});
    finishList({rows: [], total: 0, overview, as_of: '2026-11-29T12:29:00Z'});
    await tick();
    assert.equal(status.textContent, acknowledged);
    assert.match(supply('Settings').textContent, /生图服务最近完整同步.*20:28:00/);
    assert.match(supply('ListNotice').textContent, /清单更新时间.*20:31/);
    assert.equal(supply('Rows').children.length, 25);

    settingsGate = new Promise(resolve => { finishSettings = resolve; });
    listGate = new Promise(resolve => { finishList = resolve; });
    await refresh.emit('click');
    await runTimer(15000);
    await runTimer(15000);
    assert.ok(requests.slice(-2).every(({options}) => options.signal.aborted));
    finishSettings({...settings, last_reconciled_at: '2026-11-29T12:50:00Z'});
    finishList({rows: [], total: 0, overview, as_of: '2026-11-29T12:51:00Z'});
    await tick();
    assert.equal(refresh.disabled, false);
    assert.equal(status.textContent, '账号清单和供应设置刷新失败，请重试。');
    assert.match(supply('Settings').textContent, /生图服务最近完整同步.*20:28:00.*设置可能过期/);
    assert.match(supply('ListNotice').textContent, /已显示清单可能过期 · 清单更新时间.*20:31/);
    assert.equal(supply('Rows').children.length, 25);
    settingsGate = listGate = undefined;

    settings = {...settings, configured: false, paused_reason: null};
    await document.getElementById('freeRefresh').emit('click'); await tick();
    assert.match(supply('Pending').textContent, /等待生图配置/);
    overview.free_unbound = 0;
    await document.getElementById('freeRefresh').emit('click'); await tick();
    assert.equal(supply('DirectoryTabs').hidden, true);
    assert.equal(supply('ListBody').hidden, false);
    assert.equal(supply('Search').hidden, false);
    await supply('Sort').emit('click'); await runTimer(0);
    assert.match(requests.at(-1).url, /sort=quota_desc/);
    await supply('Next').emit('click');
    await supply('GeneratedSort').emit('click'); await runTimer(0);
    const currentQuery = () => new URL(requests.at(-1).url, 'http://localhost').searchParams;
    assert.equal(currentQuery().get('page'), '1');
    assert.equal(currentQuery().get('sort'), 'generated_desc');
    assert.equal(supply('GeneratedSort').textContent, '累计出图 ↓');
    assert.equal(supply('Sort')['aria-pressed'], 'false');
    assert.equal(supply('RecentSort')['aria-pressed'], 'false');
    await supply('Next').emit('click');
    assert.equal(currentQuery().get('page'), '2');
    assert.equal(currentQuery().get('sort'), 'generated_desc');
    await supply('GeneratedSort').emit('click'); await runTimer(0);
    assert.equal(currentQuery().get('sort'), 'generated_asc');
    assert.equal(supply('GeneratedSort').textContent, '累计出图 ↑');
    supply('Search').value = '101';
    await supply('Search').emit('input'); await runTimer(250);
    assert.equal(currentQuery().get('sort'), 'generated_asc');
    assert.equal(currentQuery().get('q'), '101');
    await supply('RecentSort').emit('click'); await runTimer(0);
    assert.doesNotMatch(requests.at(-1).url, /sort=/);
    assert.equal(supply('RecentSort')['aria-pressed'], 'true');
    assert.equal(supply('GeneratedSort')['aria-pressed'], 'false');
    assert.ok(requests.every(item => !item.url.includes('view=backfill') && !item.url.includes('plan-confirmations')));
    location.hash = '#panel-history'; await window.emit('hashchange');
    console.log('PASS: image supply dashboard, reauthorization diagnostics, retry schedule, usage sorting, pagination, and durable retry');
}
main().catch(error => { console.error(error); process.exitCode = 1; });
