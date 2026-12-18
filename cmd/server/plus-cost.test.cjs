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

test('supplier filter intersects batches, scopes and totals without changing the price edit scope', async () => {
    const { $, records } = fixture();
    records[0].supplier = '甲';
    records[1].supplier = '乙';
    records[2].supplier = ' 甲 ';
    records.push({ ...records[0], id: 4, email: 'open@example.test', batch_id: 'batch-b', usd: 50, ended_at: 0, settled: false });
    await $('openPlusCosts').emit('click');
    $('plusSupplierRows').emit('click', { dataset: { supplier: 's:甲' } });
    assert.equal($('plusSupplier').value, 's:甲');
    assert.match($('plusTotals').innerHTML, /甲.*¥15\.00.*\$150\.00.*当前倍率 0\.1000/);
    assert.doesNotMatch($('plusRows').innerHTML, /acct1@/);
    assert.match($('plusCompareRows').innerHTML, /0\.1000/);
    assert.doesNotMatch($('plusCompareRows').innerHTML, /0\.1200/);
    $('plusScope').value = 'ended';
    $('plusScope').emit('change');
    assert.match($('plusTotals').innerHTML, /仅已结束.*¥10\.00.*\$100\.00.*最终倍率 0\.1000/);
    assert.doesNotMatch($('plusRows').innerHTML, /open@example/);
    $('plusCompareRows').emit('click', { dataset: { batch: 'batch-a' } });
    await $('plusRefresh').emit('click');
    assert.equal($('plusSupplier').value, 's:甲');
    assert.match($('plusTotals').innerHTML, /甲.*已确认 Plus 2 个/s);
    assert.match($('plusSupplierRows').innerHTML, /乙/);
    $('plusEditBatch').emit('click');
    assert.match($('plusEditHint').textContent, /整批 3 条/);
});

test('supplier grades use complete weighted totals, compare peers and ignore unassigned or incomplete groups', async () => {
    const { $, records } = fixture();
    const template = records[0];
    records.length = 0;
    const add = (supplier, usage, extra = {}) => usage.forEach(usd => {
        records.push({ ...template, id: records.length + 1, account_id: records.length + 1, supplier, usd, ...extra });
    });
    add('甲', [500,0,0,0,0]);
    add('乙', [50,50,50,50,50]);
    add('丙', [25,25,25,25,25]);
    add('小样本', [10000]);
    add('', [1,1,1,1,1]);
    add('<测试>', [1,1,1,1,1], { review: true });
    add('待定价', [1,1,1,1,1], { price_fen: null });
    add('无使用', [0,0,0,0,0]);
    await $('openPlusCosts').emit('click');
    assert.match($('plusRatingNote').textContent, /中位数 0\.1000/);
    const html = $('plusSupplierRows').innerHTML;
    assert.match(html, /甲[\s\S]*0\.0500[\s\S]*>A<[\s\S]*乙[\s\S]*>B<[\s\S]*丙[\s\S]*>C</);
    for (const text of ['样本不足','不评级','待核对','待补价','无用量']) assert.ok(html.includes(text));
    assert.doesNotMatch(html + $('plusSupplier').innerHTML, /<测试>/);
    $('plusSupplier').value = 's:丙';
    $('plusSupplier').emit('change');
    assert.match($('plusRatingNote').textContent, /中位数 0\.1000/);
    assert.match($('plusTotals').innerHTML, /0\.2000/);
    records.splice(5);
    await $('plusRefresh').emit('click');
    assert.equal($('plusSupplier').value, '');
    assert.match($('plusSupplierRows').innerHTML, /暂无对照/);
});

test('cost grade includes exact ten percent boundaries', async () => {
    const { $, records } = fixture();
    const first = records[0];
    records.length = 0;
    for (const price_fen of [450, 500, 550]) {
        for (let i = 0; i < 5; i++) {
            const id = records.length + 1;
            records.push({ ...first, id, account_id: id, price_fen, batch_id: 'batch-' + price_fen, supplier: String(price_fen), usd: 50 });
        }
    }
    await $('openPlusCosts').emit('click');
    assert.match($('plusSupplierRows').innerHTML, /450.*>A<.*500.*>B<.*550.*>C</s);
});

test('refund totals, detail, sorting and filters retain original price and usage', async () => {
    const { $, ui, records } = fixture();
    Object.assign(records[0], { refund_fen: 225, refunded_at: 20 });
    records[1].refund_fen = 500;
    await $('openPlusCosts').emit('click');
    assert.match($('plusTotals').innerHTML, /实际成本 ¥7\.75.*\$125\.00.*0\.0620.*购入总额 ¥15\.00 · 已退款 ¥7\.25（2 个）/s);
    for (const id of ['plusCompareRows', 'plusSupplierRows']) {
        assert.match($(id).innerHTML, /¥7\.75.*已退 ¥7\.25.*\$125\.00.*0\.0620/s);
    }
    await ui.showDetail('10', $('plusTitle'), new AbortController().signal);
    assert.match($('plusTitle').innerHTML, /购入价 ¥5\.00.*已退款 ¥2\.25 · 实际成本 ¥2\.75 · 登记于 20.*倍率 0\.0275/s);
    $('plusSort').value = 'asc';
    $('plusSort').emit('change');
    assert.match($('plusRows').innerHTML, /全额退款.*0\.0000.*部分退款.*0\.0275.*未使用/s);
    for (const [value, expected] of [['full', [1]], ['partial', [0]], ['refunded', [1, 0]], ['unrefunded', [2]]]) {
        $('plusReason').value = value;
        $('plusReason').emit('change');
        assert.deepEqual([...$('plusRows').innerHTML.matchAll(/acct(\d)@/g)].map(m => Number(m[1])), expected);
        assert.match($('plusTotals').innerHTML, /0\.0620/);
    }
    $('plusRows').emit('click', { dataset: { batch: 'batch-a' } });
    $('plusEditBatch').emit('click');
    $('plusEditValue').value = '4.99';
    await $('plusEditForm').emit('submit');
    assert.match($('plusEditStatus').textContent, /不能低于/);
});

test('record, replace and clear the total refund only for eligible purchases', async () => {
    const { $, records, posts } = fixture();
    records[0].ended_at = 0;
    records[1].pending = true;
    records.push({ ...records[2], id: 4, price_fen: 0 }, { ...records[2], id: 5, price_fen: null });
    await $('openPlusCosts').emit('click');
    assert.deepEqual($('plusRows').innerHTML.match(/data-refund="\d+"/g), ['data-refund="3"']);
    const open = () => $('plusRows').emit('click', { dataset: { refund: '3' } });
    const input = $('plusEditValue'), submit = () => $('plusEditForm').emit('submit');
    open();
    assert.equal($('plusRefundClear').hidden, true);
    for (const value of ['', '0', '-1', '1.234', '5.01']) {
        input.value = value;
        await submit();
    }
    assert.equal(posts.length, 0);
    assert.match($('plusEditStatus').textContent, /不能超过/);
    input.value = '2.33';
    input.emit('input');
    assert.match($('plusEditStatus').textContent, /¥2\.67/);
    records[2].refund_fen = 233;
    await submit();
    open();
    assert.equal(input.value, '2.33');
    $('plusRefundFull').emit('click');
    assert.equal(input.value, '5.00');
    assert.match($('plusEditStatus').textContent, /¥0\.00/);
    records[2].refund_fen = 500;
    await submit();
    open();
    assert.equal($('plusRefundClear').hidden, false);
    $('plusRefundClear').emit('click');
    assert.match($('plusSave').textContent, /确认撤销/);
    assert.match($('plusEditStatus').textContent, /¥5\.00/);
    await submit();
    assert.deepEqual(posts, [233, 500, 0].map(refund_fen => ({ action: 'refund', id: 3, refund_fen })));
});

test('supplier grades include refunds and handle a zero median', async () => {
    const { $, records } = fixture();
    const [base] = records;
    records.length = 0;
    for (const supplier of ['甲', '乙', '丙']) {
        for (let i = 0; i < 5; i++) {
            records.push({ ...base, id: records.length + 1, supplier, refund_fen: supplier === '丙' ? 100 : 500 });
        }
    }
    await $('openPlusCosts').emit('click');
    assert.match($('plusRatingNote').textContent, /中位数 0\.0000/);
    assert.match($('plusSupplierRows').innerHTML, /0\.0000.*>B<.*0\.0000.*>B<.*丙.*0\.0400.*>C</s);
});
