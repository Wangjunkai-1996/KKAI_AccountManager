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
const ids = ['imageSupplyView', 'imageSupplyEnabled', 'imageSupplySettings', 'imageSupplyNotice', 'imageSupplyRetry',
    'imageSupplyProgress', 'imageSupplyList', 'imageSupplySearch', 'imageSupplyBackfill', 'imageSupplySelectPage',
    'imageSupplySelection', 'imageSupplyClear', 'imageSupplySubmit', 'imageSupplyListNotice', 'imageSupplyRows',
    'imageSupplyPageInfo', 'imageSupplyPageSize', 'imageSupplyPrev', 'imageSupplyNext', 'freePlanContent', 'freeRefresh',
    'freePanel', 'freeTitle', ...['Overview', 'ReadyCount', 'FreeCount', 'Matrix', 'Legend', 'ReasonLink', 'EnabledState',
        'DirectoryHead', 'BoundTab', 'BoundLabel', 'BoundCount', 'UnboundTab', 'UnboundCount', 'Total', 'TotalValue', 'Scale',
        'Pending', 'ListBody', 'ColumnHead', 'Sort', 'Toggle', 'ToolbarSetting', 'CardSetting'].map(name => 'imageSupply' + name)];
document.nodes = new Map(ids.map(id => [id, new Element('div', document)]));
for (const [id, node] of document.nodes) node.id = id;
document.append(...document.nodes.values());
document.getElementById('imageSupplyPageSize').value = '25';
document.getElementById('imageSupplyView').value = 'free';
document.getElementById('imageSupplySearch').value = '';

const timers = new Map(); let nextTimer = 0;
const storage = new Map();
const requests = [];
let settings = {enabled: false, revision: 1, configured: true, paused_reason: null, last_reconciled_at: null};
let listRows = [];
const overview = {free_available: 63, free_ready: 6, free_unbound: 57, free_bound_other: 0, backfill: 28, first_free: 6, unknown: 23,
    needs_credentials: 0, unconfigured: 0, bindings: 6, ready: 6, quota_remaining: 133, quota_unknown: 0, quota_max: 25};
let failActions = true;
const response = (status, body) => ({status, ok: status >= 200 && status < 300, json: async () => body});
window.adminFetch = async (url, options = {}) => {
    requests.push({url, options});
    if (url === '/api/image-supply/settings' && options.method === 'PUT') {
        settings = {...settings, enabled: JSON.parse(options.body).enabled, revision: settings.revision + 1};
        return response(200, settings);
    }
    if (url === '/api/image-supply/settings') return response(200, settings);
    if (url.startsWith('/api/image-supply/accounts?')) {
        const query = new URL(url, 'http://localhost').searchParams;
        const page = Number(query.get('page')); const pageSize = Number(query.get('page_size'));
        return response(200, {rows: listRows.slice((page - 1) * pageSize, page * pageSize), total: listRows.length, overview,
            page, page_size: pageSize, as_of: null});
    }
    if (url === '/api/image-supply/actions') {
        if (failActions) { failActions = false; throw Error('lost response'); }
        const request = JSON.parse(options.body);
        return response(202, {operation_id: 'op-' + request.account_id, account_id: request.account_id,
            image_supply: {revision: request.expected_revision + 1, state: 'queued'}, image_actions: ['retry']});
    }
    throw Error('unexpected URL ' + url);
};

const context = {
    document, window, location, AbortController, AbortSignal, URLSearchParams, Event: class { constructor(type) { this.type = type; } },
    crypto: webcrypto, console, sessionStorage: {getItem: key => storage.get(key) || null,
        setItem: (key, value) => storage.set(key, value), removeItem: key => storage.delete(key)},
    confirmAction: async () => true,
    setTimeout(fn, ms) { const id = ++nextTimer; timers.set(id, {fn, ms}); return id; },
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
    vm.runInNewContext(fs.readFileSync(path.join(__dirname, 'free-image-supply.js'), 'utf8'), context);
    await tick();
    assert.equal(requests.filter(item => item.url === '/api/image-supply/settings').length, 1);

    const row = {account_id: 7, email: '<redacted>@example.test', credential_version: 3,
        image_supply: {revision: 4, state: 'ready', quota_remaining: 0, checked_at: null, updated_at: null}, image_actions: ['retry']};
    const content = window.freeImageSupply.accountContent(row, () => 'DATE', () => true);
    const host = document.createElement('div'); host.append(...content);
    assert.match(host.textContent, /剩余额度 0/);
    assert.ok(!host.textContent.includes('<redacted>'));
    const retry = host.querySelectorAll('[data-image-supply-action]')[0];
    assert.equal(retry.disabled, false);
    await retry.emit('click'); await tick();
    assert.equal(requests.filter(item => item.url === '/api/image-supply/actions').length, 1);
    const firstBody = JSON.parse(requests.at(-1).options.body);
    assert.match(firstBody.request_key, /^[A-Za-z0-9_.-]+$/);
    assert.ok(storage.has('auth-free-image-supply-pending'));
    assert.equal(document.getElementById('imageSupplyRetry').hidden, false);
    await document.getElementById('imageSupplyRetry').emit('click'); await tick();
    assert.equal(requests.filter(item => item.url === '/api/image-supply/actions').length, 2);
    assert.deepEqual(JSON.parse(requests.at(-1).options.body), firstBody);
    assert.equal(storage.has('auth-free-image-supply-pending'), false);

    const unknown = {...row, image_supply: {...row.image_supply, state: 'future_state'}, image_actions: ['retry']};
    const unknownHost = document.createElement('div'); unknownHost.append(...window.freeImageSupply.accountContent(unknown, () => 'DATE', () => true));
    assert.equal(unknownHost.querySelectorAll('[data-image-supply-action]')[0].disabled, true);

    listRows = Array.from({length: 101}, (_, index) => ({account_id: index + 1, email: `free-${index + 1}@example.test`, source_version: 1,
        image_supply: null, image_actions: ['backfill']}));
    const view = document.getElementById('imageSupplyView'); view.value = 'backfill'; await view.emit('change'); await runTimer(0);
    assert.equal(document.getElementById('imageSupplyRows').children.length, 25);
    const selectPage = document.getElementById('imageSupplySelectPage'); selectPage.checked = true; await selectPage.emit('change');
    assert.match(document.getElementById('imageSupplySelection').textContent, /已选 25/);
    assert.equal(document.getElementById('imageSupplySubmit').disabled, false);
    listRows = [10, 0, null].map((remaining, i) => ({...row, account_id: i+1, image_supply: {...row.image_supply, quota_remaining: remaining}}));
    view.value = 'bindings'; await view.emit('change'); await runTimer(0);
    const supply = name => document.getElementById('imageSupply' + name);
    assert.equal(supply('Matrix').children.length, 63);
    assert.equal(supply('TotalValue').textContent, '133');
    assert.equal(supply('FreeCount').textContent, '63');
    const meters = supply('Rows').children.map(item => item.children[0].children.find(node => node.className === 'supply-quota').children[0]);
    assert.equal(meters[0].children[0].children[0].style.width, '40%');
    assert.equal(meters[1].children[0].children[0].style.width, '0%');
    assert.equal(meters[2].children.length, 1);
    assert.equal(meters[2].textContent, '未知');
    await supply('ReasonLink').emit('click');
    assert.equal(supply('Pending').hidden, false);
    assert.equal(supply('Pending').children.length, 3);
    assert.equal(supply('ListBody').hidden, true);
    await supply('BoundTab').emit('click');
    await supply('Sort').emit('click'); await runTimer(0);
    assert.match(requests.at(-1).url, /sort=quota_desc/);
    location.hash = '#panel-history'; await window.emit('hashchange');
    console.log('PASS: image supply dashboard, quota scale, zero and unknown, sort, durable retry, and paged backfill');
}
main().catch(error => { console.error(error); process.exitCode = 1; });
