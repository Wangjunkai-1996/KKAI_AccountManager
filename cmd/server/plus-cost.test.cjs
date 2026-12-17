// Offline checks of the public UI hooks, rendered fields and ledger requests.
const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { join } = require('node:path');
const { test } = require('node:test');
const { webcrypto } = require('node:crypto');
const { runInNewContext } = require('node:vm');

function fixture() {
    const nodes = new Map(), posts = [], window = {};
    const $ = id => nodes.get(id);
    const html = readFileSync(join(__dirname, 'index.html'), 'utf8');
    for (const [, id, attrs] of html.matchAll(/id="([^"]+)"([^>]*)>/g)) {
        const events = {};
        nodes.set(id, {
            hidden: attrs.includes('hidden'), value: '', isConnected: true,
            setAttribute(name, value) { this[name] = value; },
            classList: { toggle() {}, add() {} }, focus() {},
            addEventListener(name, fn) { events[name] = fn; },
            emit(name, target = this) { return events[name]({ target, preventDefault() {} }); },
            showModal() { this.open = true; }, close() { this.open = false; }
        });
    }
    $('plusSort').value = 'recent';
    const records = [100, 25, 0].map((usd, i) => ({
        id: i + 1, account_id: i + 10, batch_id: 'batch-a', price_fen: 500, usd,
        email: 'acct' + i + '@example.test', started_at: 1, ended_at: 5, checked_at: 5,
        settled: true, reason: ['官方停用', '二次验证被拒', '官方删除'][i]
    }));
    runInNewContext(readFileSync(join(__dirname, 'plus-cost.js'), 'utf8'), {
        window, document: { getElementById: $, addEventListener() {} }, crypto: webcrypto, AbortSignal,
        escapeHTML: s => String(s).replaceAll('<', '&lt;'), formatHistoryTime: String,
        updateActionBar() {}, historySelectedIDs: new Set(), renderAccountPreflight() {}, resetHistoryScroll() {},
        async adminFetch(url, options) {
            assert.equal(url, '/api/plus-costs');
            if (options.method === 'POST') posts.push(JSON.parse(options.body));
            return { ok: true, json: async () => ({ success: true, records: structuredClone(records) }) };
        }
    });
    return { $, ui: window.PlusCost, records, posts };
}

test('optional per-account price, batch identity, preview and retry', () => {
    const { $, ui } = fixture();
    const price = $('plusPrice');
    assert.equal(ui.newBatch().price_fen, null);
    for (const text of ['-1', '5.001', '1e2', '1000000', 'bad']) {
        price.value = text;
        assert.equal(ui.newBatch(), false);
    }
    for (const [text, fen] of [['0', 0], ['1.01', 101], ['.5', 50], ['999999.99', 99999999]]) {
        price.value = text;
        assert.equal(ui.newBatch().price_fen, fen);
    }
    price.value = '5';
    ui.preview(3);
    assert.match($('plusPriceHint').textContent, /¥15\.00/);
    const frozen = ui.newBatch();
    ui.begin(true);
    assert.equal(price.value, '');
    assert.match(frozen.batch_id, /^batch-[a-f0-9]{32}$/);
    price.value = '7';
    ui.begin(false);
    assert.equal(price.value, '7');
    assert.equal(frozen.price_fen, 500);
    assert.notEqual(ui.newBatch().batch_id, frozen.batch_id);
});

test('use standard USD, count zero usage in total cost, sort unknown last and filter by reason', async () => {
    const { $, records } = fixture();
    records[0].total_cost = 50;
    await $('openPlusCosts').emit('click');
    assert.match($('plusTotals').innerHTML, /¥15\.00.*\$125\.00.*最终倍率 0\.1200/);
    assert.match($('plusRows').innerHTML, /0\.0500/);
    assert.match($('plusRows').innerHTML, /未使用/);
    $('plusSort').value = 'desc';
    $('plusSort').emit('change');
    assert.match($('plusRows').innerHTML, /0\.2000[\s\S]+0\.0500[\s\S]+未使用/);
    $('plusReason').value = 'reason:官方停用';
    $('plusReason').emit('change');
    assert.match($('plusRows').innerHTML, /acct0/);
    assert.doesNotMatch($('plusRows').innerHTML, /acct[12]/);
    assert.match($('plusTotals').innerHTML, /0\.1200/);
});

test('unconfirmed plan, unpriced, last reading and unknown differ from zero', async () => {
    const { $, ui, records } = fixture();
    Object.assign(records[0], { settled: false, review: true, usd: 92, reason: '<unsafe>' });
    Object.assign(records[1], { price_fen: null, usd: null });
    Object.assign(records[2], { pending: true, settled: false, ended_at: 0, reason: '' });
    await $('openPlusCosts').emit('click');
    assert.match($('plusTotals').innerHTML, /倍率 —.*[\s\S]*待确认 1 · 待补价 1 · 用量待核对 2/);
    assert.match($('plusRows').innerHTML, /已记录 \$92\.00/);
    assert.doesNotMatch($('plusRows').innerHTML, /<unsafe>|未使用|\$0\.00/);
    assert.doesNotMatch($('plusReason').innerHTML, /<unsafe>/);
    await ui.showDetail('10', $('plusTitle'), new AbortController().signal);
    assert.match($('plusTitle').innerHTML, /待核对.*最多近 90 天/);
    await ui.finish([{ plusBatch: { batch_id: 'batch-a' } }, { status: 'success', historyID: '25' }, { status: 'stopped' }]);
    assert.match($('plusBatchResult').textContent, /已确认 2 个 · 待确认 1 个 · 未新增 1 个/);
});

test('a batch without any usable readings never claims a recorded amount', async () => {
    const { $, records } = fixture();
    for (const row of records) Object.assign(row, { settled: false, review: true, usd: null });
    await $('openPlusCosts').emit('click');
    assert.match($('plusTotals').innerHTML, /标准用量 —.*倍率 —/);
    assert.doesNotMatch($('plusCompareRows').innerHTML, /已记录|\$0\.00/);
});

test('batch comparison excludes unpriced history and opens the matching batch', async () => {
    const { $, records } = fixture();
    for (const row of records) row.batch_id = 'legacy-initial';
    records.push({ ...records[0], id: 4, batch_id: 'batch-b', price_fen: 400, ended_at: 0, settled: false });
    records.push({ ...records[0], id: 5, batch_id: 'legacy-5', price_fen: null });
    await $('openPlusCosts').emit('click');
    assert.match($('plusCompareTitle').textContent, /已定价 2 批/);
    const comparison = $('plusCompareRows').innerHTML;
    assert.match(comparison, /历史 Plus/);
    assert.match(comparison, /0\.1200/);
    assert.match(comparison, /0\.0400/);
    assert.doesNotMatch(comparison, /legacy-5/);
    assert.match($('plusRows').innerHTML, /存量 #5[\s\S]+待补价/);
    $('plusCompareRows').emit('click', { dataset: { batch: 'batch-b' } });
    assert.match($('plusTotals').innerHTML, /整批.*当前倍率 0\.0400/);
    assert.doesNotMatch($('plusRows').innerHTML, /legacy-5|legacy-initial/);
});

test('edit full batch, group unpriced rows only and require reason before ending', async () => {
    const { $, records, posts } = fixture();
    Object.assign(records[0], { ended_at: 0, settled: false, reason: '' });
    Object.assign(records[2], { batch_id: 'legacy-3', price_fen: null });
    await $('openPlusCosts').emit('click');
    $('plusSelect').checked = true;
    $('plusSelect').emit('change');
    $('plusGroup').emit('click');
    const submit = value => { $('plusEditValue').value = value; return $('plusEditForm').emit('submit'); };
    await submit('0');
    $('plusRows').emit('click', { dataset: { batch: 'batch-a' } });
    $('plusEditBatch').emit('click');
    assert.match($('plusEditHint').textContent, /整批 2 条/);
    await submit('7.11');
    $('plusRows').emit('click', { dataset: { end: '1' } });
    await submit('  ');
    await submit('a'.repeat(61));
    await submit('已结束');
    assert.deepEqual(posts, [
        { action: 'group', ids: [3], price_fen: 0 },
        { action: 'price', batch_id: 'batch-a', price_fen: 711 },
        { action: 'end', id: 1, reason: '已结束' }
    ]);
});

test('a closed unknown purchase retains the reason and requires an explicit choice', async () => {
    const { $, records, posts } = fixture();
    Object.assign(records[2], { pending: true, settled: false, usd: null });
    await $('openPlusCosts').emit('click');
    assert.match($('plusRows').innerHTML, /官方删除[\s\S]+核对购入/);
    assert.match($('plusTotals').innerHTML, /倍率 —/);
    $('plusRows').emit('click', { dataset: { resolve: '3' } });
    assert.equal($('plusEditValue').disabled, true);
    await $('plusEditForm').emit('submit');
    assert.equal(posts.length, 0);
    $('plusPurchase').value = 'yes';
    await $('plusEditForm').emit('submit');
    assert.deepEqual(posts, [{ action: 'resolve', id: 3, purchased: true }]);
});
