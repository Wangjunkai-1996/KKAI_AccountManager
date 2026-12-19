const assert = require('node:assert/strict');
const {test} = require('node:test');
const {readFileSync} = require('node:fs');
const {join} = require('node:path');
const {runInNewContext} = require('node:vm');

class Element extends EventTarget {
    constructor(tag) {
        super();
        this.tagName = tag;
        this.dataset = {};
        this.children = [];
        this.textContent = '';
    }
    setAttribute(key, value) { this[key] = value; }
    append(...children) { this.children.push(...children); }
    replaceChildren(...children) { this.children = children; }
    get text() { return this.textContent + this.children.map(child => child.text).join(''); }
    querySelectorAll(selector) { return this.byClass(selector.slice(1)); }
    querySelector(selector) { return this.querySelectorAll(selector)[0]; }
    contains(node) { return this === node || this.children.some(child => child.contains(node)); }
    focus() { document.activeElement = this; this.dispatchEvent(new Event('focus')); }
    byClass(name) {
        const matching = this.className?.split(' ').includes(name) ? [this] : [];
        return matching.concat(this.children.flatMap(child => child.byClass(name)));
    }
}

const window = {};
const document = {createElement: tag => new Element(tag)};
const readAt = Date.parse('2026-11-29T12:00:00Z');
class SnapshotDate extends Date { static now() { return readAt; } }
runInNewContext(readFileSync(join(__dirname, 'image-supply-quota.js'), 'utf8'), {window, document, Date: SnapshotDate});
const render = image_supply => window.imageSupplyQuota.renderRow({account_id: 5, email: 'quota@example.test', image_supply});
const reset = '2026-11-30T02:00:00Z';
const previousReset = '2026-11-29T02:00:00Z';
const event = (seq, outcome, charge, fields = {}) => ({
    seq, at: '2026-11-29T03:0' + seq + ':00Z', outcome, charge, ...fields
});
const timeout = {code: 'upstream_timeout', stage: 'poll'};
const recent = [
    event(1, 'failure', 'unused', {...timeout, cycle_reset_at: reset, slot: 2}),
    event(2, 'success', 'used', {cycle_reset_at: reset, slot: 2}),
    event(3, 'failure', 'unused', {code: 'upstream_429', http_status: 429, cycle_reset_at: reset, slot: 3}),
    event(4, 'failure', 'unknown', {code: 'worker_failed', cycle_reset_at: previousReset, slot: 4})
];

test('account history uses the reported cumulative total and distinguishes zero from unavailable on both layouts', () => {
    for (const [total, desktop, mobile] of [[87, '87张', '87 张'], [0, '0张', '0 张'], [null, '—', '—'], [undefined, '—', '—']]) {
        const supply = {quota_remaining: 4, recent_usage: recent};
        if (total !== undefined) supply.successful_images_total = total;
        const row = window.imageSupplyQuota.renderRow({account_id: 5, image_supply: supply}, {status: '可生图'});
        assert.equal(row.byClass('qs-generated')[0].text, desktop);
        assert.equal(row.byClass('qs-generated-mobile')[0].text, ' · 累计出图 ' + mobile);
        assert.match(row.byClass('qs-id')[0].text, /ID 5 · 可生图 · 累计出图/);
        assert.deepEqual(Array.from(row.byClass('qs-row')[0].children, node => node.className), [
            'qs-user', 'qs-generated', 'qs-meter', 'qs-countdown', 'qs-time'
        ]);
    }
});

test('blocked rows show the prior balance while no unspent slot is presented as dispatchable', () => {
    for (const quota_total of [null, 5]) {
        const row = window.imageSupplyQuota.renderRow({
            account_id: 5, image_supply: {quota_total, quota_remaining: 3, quota_checked_at: '2026-11-29T12:05:00Z'}
        }, {status: '生成中', canDispatch: false});
        assert.match(row.byClass('qs-id')[0].text, /生成中/);
        assert.match(row.byClass('qs-meter')[0].text, /上次余额3.*额度核验.*20:05:00/);
        assert.equal(row.byClass('qs-open').length, 0);
        const blocked = row.byClass('qs-unverified');
        assert.equal(blocked.length, 3);
        assert.ok(blocked.every(slot => slot['aria-label'].includes('当前暂不可派单')));
    }
});

test('stale balances distinguish recorded values from missing evidence without presenting available quota', () => {
    const checkedAt = '2026-11-29T11:55:00Z';
    const cases = [
        [{quota_remaining: 3}, '上次记录3', true],
        [{quota_remaining: 0}, '上次记录0', true],
        [{quota_remaining: null, quota_checked_at: checkedAt}, '上次记录未知', true],
        [{quota_remaining: null, quota_mode: 'unreported'}, '上次记录未知', true],
        [{}, '额度暂无记录', false],
        [{quota_remaining: null}, '额度暂无记录', false],
        [{quota_remaining: null, checked_at: checkedAt, updated_at: checkedAt}, '额度暂无记录', false],
        [{quota_remaining: null, quota_checked_at: 'invalid'}, '额度暂无记录', false],
        [{quota_remaining: -1}, '额度暂无记录', false],
        [{quota_remaining: '3'}, '额度暂无记录', false]
    ];
    for (const quota_total of [null, 5]) {
        for (const [fields, label, recorded] of cases) {
            const supply = {quota_total, quota_reset_at: reset, ...fields};
            const row = window.imageSupplyQuota.renderRow({account_id: 5, image_supply: supply},
                {usageStale: true, canDispatch: true, status: '上次记录'});
            assert.equal(window.imageSupplyQuota.hasQuotaRecord(supply), recorded);
            assert.equal(row.byClass('qs-meter-top')[0].text, label + (quota_total === null ? '总额待确认' : '/ 5'));
            assert.equal(row.byClass('qs-open').length, 0);
            assert.equal(row.byClass('qs-countdown')[0].tagName, 'span');
            for (const slot of row.byClass('qs-unit')) {
                assert.match(slot['aria-label'], /^上次记录/);
                assert.doesNotMatch(slot['aria-label'], /可用额度|本周期可用|当前暂不可派单/);
            }
            for (const slot of row.byClass('qs-unverified')) {
                if (fields.quota_remaining === 3) assert.match(slot['aria-label'], /当前可用性未知/);
            }
            assert.match(row.byClass('qs-meter')[0].text, fields.quota_checked_at === checkedAt
                ? /额度核验.*19:55:00/ : /额度核验时间未知/);
        }
    }
    const absent = window.imageSupplyQuota.renderRow({account_id: 5}, {usageStale: true});
    assert.match(absent.byClass('qs-meter-top')[0].text, /额度暂无记录/);
    assert.equal(window.imageSupplyQuota.hasQuotaRecord(undefined), false);
});

test('stale quota retains confirmed generation history while withdrawing available slots', () => {
    for (const quota_total of [null, 5]) {
        const row = window.imageSupplyQuota.renderRow({account_id: 5, image_supply: {
            quota_total, quota_remaining: 3, quota_reset_at: reset, recent_usage: recent
        }}, {usageStale: true, canDispatch: true, status: '上次记录'});
        assert.equal(row.byClass('qs-open').length, 0);
        const success = row.byClass('qs-good')[0];
        assert.ok(success);
        success.dispatchEvent(new Event('click'));
        assert.match(row.byClass('qs-detail')[0].text, /成功出图/);
        assert.match(row.byClass('qs-rack')[0]['aria-label'], /上次记录/);
    }
});

test('recent usage keeps its recorded timestamp and distinguishes history from no usage records', () => {
    const lastUsedAt = '2026-11-29T12:05:00Z';
    const recentUsage = (usageStale, last_used_at) => window.imageSupplyQuota.renderRow({
        account_id: 5, image_supply: {last_used_at}
    }, {usageStale, canDispatch: false}).byClass('qs-time')[0];
    const cached = recentUsage(true, lastUsedAt);
    assert.match(cached.text, /20:05.*上次记录/);
    assert.match(cached.title, /20:05:00/);
    assert.doesNotMatch(recentUsage(false, lastUsedAt).text, /上次记录/);
    assert.match(recentUsage(true).text, /暂无使用记录/);
    assert.match(recentUsage(false).text, /暂无使用记录/);
});

test('each confirmed quota unit keeps its position and the history of its own cycle', () => {
    const row = render({quota_total: 5, quota_remaining: 3, quota_reset_at: reset, recent_usage: recent, cycle_success_ranges: [[1, 1]]});
    const slots = row.byClass('qs-unit');
    assert.equal(slots.length, 5);
    assert.match(slots[0].className, /qs-good/);
    assert.match(slots[1].className, /qs-good qs-scar/);
    assert.match(slots[2].className, /qs-failed/);
    assert.match(slots[3].className, /qs-open/);
    const detail = row.byClass('qs-detail')[0];
    slots[1].dispatchEvent(new Event('focus'));
    assert.match(detail.text, /成功出图.*上游响应超时/);
    slots[2].dispatchEvent(Object.assign(new Event('pointerenter'), {pointerType: 'mouse'}));
    assert.match(detail.text, /第 3 格.*HTTP 429.*未记本地用量/);
    row.byClass('qs-unassigned')[0].dispatchEvent(new Event('click'));
    assert.match(detail.text, /执行进程失败.*用量待确认/);
});

test('attempt details use safe recorded diagnostics and distinguish missing historical evidence', () => {
    const id = '1234567890abcdef1234567890abcdef';
    const description = fields => {
        const row = render({recent_usage: [event(1, 'failure', 'unknown', {stage: 'generate', code: 'worker_failed', ...fields})]});
        row.byClass('qs-attempt')[0].dispatchEvent(new Event('click'));
        return row.byClass('qs-detail')[0].text;
    };
    const old = description({});
    assert.match(old, /具体阶段和原因未记录.*用量待确认/);
    assert.doesNotMatch(old, /提交生图|诊断编号/);
    assert.match(description({stage: 'download'}), /下载图片.*具体原因未记录/);
    assert.match(description({code: 'upstream_429', http_status: 429}), /提交生图.*上游请求限流.*HTTP 429/);
    const current = description({http_status: 503, diagnostic: {id, stage: 'download', code: 'upstream_http_error'}});
    assert.match(current, /下载图片.*上游返回 HTTP 错误.*诊断编号 1234567890abcdef1234567890abcdef.*HTTP 503.*用量待确认/);
    assert.doesNotMatch(current, /提交生图|worker_failed/);
    assert.match(description({code: 'no_image', diagnostic: {id, stage: 'stream', code: 'image_local_file_required'}}),
        /提示词依赖本机文件，请在本机运行项目或上传参考图.*诊断编号.*用量待确认/);
    assert.match(description({code: 'no_image', diagnostic: {id, stage: 'stream', code: 'image_text_only'}}),
        /上游仅返回文字，请直接描述所需画面/);
    assert.match(description({code: 'no_image', diagnostic: {id, stage: 'poll', code: 'image_result_missing'}}),
        /等待出图.*已检查上游结果，未取得图片/);
    assert.match(description({code: 'no_image', diagnostic: {id, stage: 'poll', code: 'image_upstream_quota_exhausted'}}),
        /等待出图.*上游账号报告生图额度不足.*用量待确认/);
    assert.match(description({diagnostic: {id, stage: 'unknown', code: 'worker_failed'}}), /阶段未知.*原因未分类.*诊断编号/);
    assert.doesNotMatch(description({diagnostic: {id: 'invalid-id', stage: 'stream', code: 'upstream_stream_error'}}), /invalid-id|诊断编号|提交生图|上游响应流异常/);
});

test('unknown total shows each reported remaining unit even without history or a cycle timestamp', () => {
    for (const balance of [5, 10, 25]) {
        const row = render({quota_remaining: balance});
        assert.equal(row.byClass('qs-open').length, balance);
        assert.equal(row.byClass('qs-good').length, 0);
        assert.equal(row.byClass('qs-meter-top')[0].text, '剩余' + balance + '总额待确认');
    }
    assert.equal(render({quota_remaining: 0}).byClass('qs-unit').length, 0);
    assert.match(render({quota_remaining: null}).text, /剩余未知总额待确认额度核验时间未知暂无使用记录/);
});

test('only an exhausted balance with a future reset has a countdown, without losing cycle history', () => {
    const exhausted = {quota_remaining: 0, quota_reset_at: reset, dispatch_block_reason: 'quota_zero'};
    const countdown = render(exhausted).byClass('qs-countdown')[0];
    assert.equal(countdown.tagName, 'button');
    assert.match(countdown.text, /14 小时/);
    const available = {quota_remaining: 3, quota_reset_at: reset};
    const recorded = render(available).byClass('qs-countdown')[0];
    assert.equal(recorded.tagName, 'span');
    assert.match(recorded.text, /额度未用完/);
    for (const fields of [{stale: true}, {quota_reset_at: null}, {quota_reset_at: previousReset},
        {quota_checked_at: reset}, {dispatch_block_reason: 'generation_lease'}]) {
        assert.match(render({...available, ...fields}).byClass('qs-countdown')[0].text, /时间未知/);
    }
    for (const fields of [{quota_remaining: 1}, {quota_remaining: null, quota_mode: 'unreported'},
        {stale: true}, {quota_reset_at: previousReset}, {quota_checked_at: reset}, {dispatch_block_reason: 'generation_lease'}]) {
        const hidden = render({...exhausted, ...fields}).byClass('qs-countdown')[0];
        assert.equal(hidden.tagName, 'span');
        assert.match(hidden.text, /时间未知/);
    }
    const row = render({quota_remaining: null, quota_mode: 'unreported', quota_reset_at: reset, recent_usage: recent});
    assert.match(row.byClass('qs-meter-top')[0].text, /剩余未知/);
    assert.match(row.byClass('qs-good')[0]['aria-label'], /成功出图/);
});

test('unassigned current-cycle events show recorded debits and share the next available unit for unpaid failures', () => {
    const failures = [1, 2].map(seq => event(seq, 'failure', 'unused', {...timeout, cycle_reset_at: reset}));
    const renderCurrent = (recent_usage, quota_remaining) => render({quota_remaining, quota_reset_at: reset, recent_usage});
    const row = renderCurrent(failures, 5);
    assert.equal(row.byClass('qs-unit').length, 5);
    assert.equal(row.byClass('qs-failed').length, 1);
    const lastFail = row.byClass('qs-failed')[0];
    lastFail.dispatchEvent(Object.assign(new Event('pointerenter'), {pointerType: 'mouse'}));
    assert.equal((row.byClass('qs-detail')[0].text.match(/上游响应超时/g) || []).length, 2);
    assert.match(row.byClass('qs-detail')[0].text, /可用额度.*未记本地用量/);
    const success = event(3, 'success', 'used', {cycle_reset_at: reset});
    const updated = renderCurrent([...failures, success], 4);
    assert.equal(updated.byClass('qs-open').length, 4);
    assert.equal(updated.byClass('qs-scar').length, 1);
    updated.byClass('qs-scar')[0].dispatchEvent(new Event('click'));
    assert.equal(updated.byClass('qs-log-failure').length, 2);
    assert.match(updated.byClass('qs-detail')[0].text, /成功出图.*已记本地用量/);
    assert.equal(updated.byClass('qs-meter-top')[0].text, '剩余4总额待确认');
});

test('uncertain charge and previous-cycle events stay outside the reported remaining units', () => {
    const row = render({quota_remaining: 5, quota_reset_at: reset, recent_usage: [
        event(1, 'failure', 'unknown', {...timeout, cycle_reset_at: previousReset}),
        event(2, 'failure', 'unknown', {code:'token_revoked', http_status:401, cycle_reset_at: reset}),
        event(3, 'success', 'used', {})
    ]});
    assert.equal(row.byClass('qs-unit').length, 5);
    assert.equal(row.byClass('qs-open').length, 5);
    const [uncertain] = row.byClass('qs-uncertain');
    assert.match(uncertain.text, /× 失败 1 次/);
    uncertain.dispatchEvent(new Event('focus'));
    assert.match(row.byClass('qs-detail')[0].text, /token_revoked.*HTTP 401.*用量待确认/);
    assert.doesNotMatch(row.byClass('qs-detail')[0].text, /上游响应超时/);
    const other = row.byClass('qs-unassigned').find(node => node.text.startsWith('其他尝试'));
    other.dispatchEvent(new Event('click'));
    const [detail] = row.byClass('qs-detail');
    assert.equal(detail.byClass('qs-log-success').length, 1);
    assert.equal(detail.byClass('qs-log-failure').length, 1);
    assert.match(detail.text, /上游响应超时/);
});

test('a delivered image survives a change in two still-future refill estimates without reducing the reported balance', () => {
    const previousEstimate = '2026-11-30T01:20:00Z';
    const accepted = event(1, 'success', 'used', {cycle_reset_at: previousEstimate});
    const supply = {quota_remaining: 4, quota_reset_at: reset, recent_usage: [accepted]};
    const row = render(supply);
    const [green] = row.byClass('qs-good');
    assert.equal(row.byClass('qs-unit').length, 5);
    assert.equal(row.byClass('qs-open').length, 4);
    assert.equal(row.byClass('qs-attempts').length, 0);
    assert.equal(row.byClass('qs-meter-top')[0].text, '剩余4总额待确认');
    assert.match(green['aria-label'], /成功出图.*已记本地用量.*预计重置时间已调整.*槽位待确认/);
    assert.doesNotMatch(green['aria-label'], /第.*格/);
    green.dispatchEvent(Object.assign(new Event('pointerenter'), {pointerType: 'mouse'}));
    assert.match(row.byClass('qs-detail')[0].text, /成功出图.*槽位待确认/);
    const refreshed = render({...supply, quota_reset_at: '2026-11-30T02:18:00Z'});
    assert.equal(refreshed.byClass('qs-good')[0].dataset.quotaKey, green.dataset.quotaKey);
    assert.equal(refreshed.byClass('qs-open').length, 4);
});

test('changed estimates keep each confirmed debit independent and never attach a previous retry across cycles', () => {
    const debit = event(2, 'failure', 'used', {cycle_reset_at: '2026-11-30T01:20:00Z', code:'upscale_failed'});
    const earlier = event(1, 'failure', 'unused', {...timeout, cycle_reset_at: reset});
    const later = event(3, 'success', 'used', {cycle_reset_at: reset});
    const row = render({quota_remaining: 2, quota_reset_at: reset, recent_usage: [later, debit, earlier]});
    assert.equal(row.byClass('qs-unit').length, 4);
    assert.match(row.byClass('qs-unit')[0].className, /qs-failed qs-charged/);
    assert.match(row.byClass('qs-unit')[0]['aria-label'], /本地图片放大失败.*已记本地用量.*槽位待确认/);
    assert.match(row.byClass('qs-unit')[1].className, /qs-good/);
    assert.equal(row.byClass('qs-scar').length, 0);
    assert.equal(row.byClass('qs-attempt').length, 1);
});

test('expired, absent, or invalid estimates and unconfirmed debits remain outside the quota track', () => {
    const old = '2026-11-30T01:20:00Z', now = new Date(readAt).toISOString();
    for (const [oldReset, newReset, time, charge] of [
        [now, reset, undefined, 'used'], [old, now, undefined, 'used'],
        [null, reset, undefined, 'used'], [old, null, undefined, 'used'], ['invalid', reset, undefined, 'used'],
        [old, reset, 'invalid', 'used'], [old, reset, '2026-11-29T13:00:00Z', 'used'],
        [old, reset, old, 'used'], [old, reset, undefined, 'unknown'], [old, reset, undefined, 'unused']
    ]) {
        const attempt = event(1, charge === 'used' ? 'success' : 'failure', charge, {cycle_reset_at: oldReset});
        if (time !== undefined) attempt.at = time;
        const row = render({quota_remaining: 4, quota_reset_at: newReset, recent_usage: [attempt]});
        assert.equal(row.byClass('qs-unit').length, 4);
        assert.equal(row.byClass('qs-open').length, 4);
        assert.equal(row.byClass('qs-attempt').length, 1);
    }
    const known = render({quota_remaining: 4, quota_total: 5, quota_reset_at: reset,
        recent_usage: [event(2, 'success', 'used', {cycle_reset_at: old, slot:1})]});
    assert.equal(known.byClass('qs-spent').length, 1);
    assert.equal(known.byClass('qs-good').length, 0);
    assert.equal(known.byClass('qs-attempt').length, 1);
});

test('other attempts show six result marks separately from quota with accessible error details and older history', () => {
    const history = Array.from({length: 8}, (_, i) => event(i + 1, 'success', 'used'));
    history[6] = event(7, 'failure', 'unknown', {code: 'token_revoked', http_status: 401, stage: 'generate'});
    const row = render({quota_total: 5, quota_remaining: 5, quota_reset_at: reset, recent_usage: history});
    const [rack] = row.byClass('qs-rack');
    const marks = row.byClass('qs-attempt');
    const [detail] = row.byClass('qs-detail');
    assert.equal(rack.byClass('qs-unit').length, 5);
    assert.equal(rack.byClass('qs-attempt').length, 0);
    assert.equal(marks.length, 6);
    assert.match(marks[0].dataset.quotaKey, /^attempt-3-/);
    assert.match(marks[5].dataset.quotaKey, /^attempt-8-/);
    assert.equal(marks[4].text, '×');
    assert.equal(marks[4].byClass('qs-log-failure').length, 1);
    marks[4].dispatchEvent(Object.assign(new Event('pointerenter'), {pointerType: 'mouse'}));
    assert.match(detail.text, /其他尝试 · 失败.*token_revoked.*HTTP 401/);
    marks[5].focus();
    assert.match(detail.text, /其他尝试 · 成功.*成功出图/);
    row.byClass('qs-unassigned')[0].dispatchEvent(new Event('click'));
    assert.equal(detail.byClass('qs-log')[0].children.length, 8);
    assert.equal(render({quota_remaining: 5}).byClass('qs-attempts').length, 0);
});

test('known balance with large unknown capacity paginates slots and moves focus from the keyboard', () => {
    for (const quota_total of [null, 120]) {
        const row = render({quota_remaining: 120, quota_total});
        const [rack] = row.byClass('qs-rack');
        assert.equal(rack.byClass('qs-unit').length, 50);
        assert.equal(rack.byClass('qs-slot-paging').length, 1);
        rack.byClass('qs-slot-paging')[0].children[2].dispatchEvent(new Event('click'));
        let group = rack.byClass('qs-unit');
        assert.match(group[0]['aria-label'], /51/);
        assert.equal(document.activeElement, group[0]);
        const arrow = new Event('keydown', {cancelable: true});
        Object.defineProperties(arrow, {key: {value:'ArrowRight'}, target: {value:group[0]}});
        rack.dispatchEvent(arrow);
        assert.equal(document.activeElement, group[1]);
        assert.equal(group[0].tabIndex, -1);
        assert.equal(group[1].tabIndex, 0);
        const root = new Element('div');
        root.append(row);
        group[1].dispatchEvent(new Event('click'));
        const saved = window.imageSupplyQuota.capture(root);
        const refreshed = window.imageSupplyQuota.renderRow({
            account_id: 5, image_supply: {quota_remaining: 120, quota_total}
        }, {status: '生成中', canDispatch: false});
        root.replaceChildren(refreshed);
        window.imageSupplyQuota.restore(root, saved);
        const restored = refreshed.byClass('qs-unit');
        assert.equal(document.activeElement, restored[1]);
        assert.equal(restored[0].tabIndex, -1);
        assert.equal(restored[1].tabIndex, 0);
        assert.match(refreshed.byClass('qs-detail')[0].text, /52.*当前暂不可派单/);
        rack.byClass('qs-slot-paging')[0].children[2].dispatchEvent(new Event('click'));
        group = rack.byClass('qs-unit');
        assert.equal(group.length, 20);
        assert.match(group[19]['aria-label'], /120/);
    }
});

test('a failed delivery with a confirmed debit keeps its slot and specific reason', () => {
    const last = event(1, 'failure', 'used', {cycle_reset_at: reset, slot: 1, code: 'upscale_failed'});
    const row = render({quota_total: 2, quota_remaining: 1, quota_reset_at: reset, recent_usage: [last]});
    const [slot] = row.byClass('qs-unit');
    assert.match(slot.className, /qs-failed qs-charged/);
    slot.dispatchEvent(new Event('focus'));
    assert.match(row.byClass('qs-detail')[0].text, /本地图片放大失败.*已记本地用量/);
});
