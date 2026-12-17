// A usage period can outlive its AUTH row. All writes target a ledger ID or batch ID.
(() => {
    const $ = id => document.getElementById(id);
    const price = $('plusPrice'), result = $('plusBatchResult'), panel = $('plusCosts');
    const batch = $('plusBatch'), reason = $('plusReason'), sort = $('plusSort'), search = $('plusSearch');
    const dialog = $('plusCostDialog'), input = $('plusEditValue'), save = $('plusSave');
    const purchase = $('plusPurchase');
    const selected = new Set(), pageSize = 20;
    let rows = [], batches = new Map(), page = 1, pageIDs = [], action = null;
    let previewCount = 0, run = 0, loading = false, refreshedAt = 0;

    const money = fen => fen == null ? '待补价' : '¥' + (fen / 100).toFixed(2);
    const dollars = usd => usd == null ? '—' : usd > 0 && usd < .01 ? '&lt;$0.01' : '$' + usd.toFixed(2);
    const needsReview = r => r.review || r.usd == null || (r.ended_at > 0 && !r.settled);
    const ratio = r => !r.pending && !needsReview(r) && r.price_fen != null && r.usd > 0 ? r.price_fen / 100 / r.usd : null;
    const formatRatio = value => value == null ? '—' : value.toFixed(4);
    const unpriced = r => !r.pending && r.price_fen == null;
    const isOpen = () => !panel.hidden;
    const priceError = '请填写 0 至 999999.99 元，最多两位小数';
    function parseFen(value) {
        const text = value.trim();
        if (!text) return null;
        if (!/^(?:\d+(?:\.\d{0,2})?|\.\d{1,2})$/.test(text)) return NaN;
        const [whole, cents = ''] = text.split('.');
        const fen = Number(whole) * 100 + Number(cents.padEnd(2, '0'));
        return fen <= 99999999 ? fen : NaN;
    }

    function preview(count) {
        previewCount = count;
        const fen = parseFen(price.value), invalid = Number.isNaN(fen);
        price.setAttribute('aria-invalid', String(invalid));
        $('plusPriceHint').classList.toggle('error', invalid);
        $('plusPriceHint').textContent = invalid ? priceError : fen == null || !count ? '仅计新 Plus，留空可补价'
            : `若 ${count} 个均为新 Plus，预计 ${money(fen * count)}`;
    }

    function newBatch() {
        const price_fen = parseFen(price.value);
        if (Number.isNaN(price_fen)) {
            price.focus();
            return false;
        }
        const bytes = crypto.getRandomValues(new Uint8Array(16));
        return { batch_id: 'batch-' + Array.from(bytes, n => n.toString(16).padStart(2, '0')).join(''), price_fen };
    }

    function begin(firstRun) {
        run++;
        result.hidden = true;
        if (firstRun) {
            price.value = '';
            preview(previewCount);
        }
    }

    async function request(body, signal) {
        const response = await adminFetch('/api/plus-costs', {
            signal: signal ? AbortSignal.any([signal, AbortSignal.timeout(15000)]) : AbortSignal.timeout(15000),
            ...(body && { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) })
        });
        const data = await response.json().catch(() => null);
        if (!response.ok || data?.success !== true || (!body && !Array.isArray(data.records))) {
            throw new Error(data?.message || '成本记录暂不可用，请刷新核对');
        }
        return data.records;
    }

    async function finish(accounts) {
        const id = accounts[0]?.plusBatch?.batch_id, current = run;
        if (!id) return;
        try {
            const data = await request();
            if (current !== run) return;
            const own = data.filter(r => r.batch_id === id);
            const pending = own.filter(r => r.pending).length;
            const included = new Set(own.map(r => String(r.account_id)));
            const missing = accounts.filter(a => a.status === 'success' && a.historyID && !included.has(a.historyID)).length;
            result.textContent = `本批 Plus 已确认 ${own.length - pending} 个 · 待确认 ${pending} 个` +
                (missing ? ` · 未新增 ${missing} 个（如重复或非 Plus）` : '');
            if (isOpen() && !dialog.open) void refresh();
        } catch {
            if (current !== run) return;
            result.textContent = '本批成本暂未核对，请到账号表的「Plus 成本」刷新。';
        }
        result.hidden = false;
    }

    const batchLabel = id => id === 'legacy-initial' ? '历史 Plus'
        : id.startsWith('legacy-') ? '存量 #' + escapeHTML(id.slice(7)) : escapeHTML(id.slice(-6));
    const period = r => `自 ${formatHistoryTime(r.started_at)} 起 · 最多近 90 天`;
    const usage = r => r.pending ? '—' : (needsReview(r) && r.usd != null ? '已记录 ' : '') + dollars(r.usd);
    const state = r => r.ended_at ? escapeHTML(r.reason || '已结束') : r.pending ? '套餐待确认' : '在用';
    function notes(r) {
        if (r.pending) return r.ended_at ? '购入待确认' : '暂未计入成本';
        if (needsReview(r)) return '待核对';
        if (unpriced(r)) return '待补价';
        return r.usd === 0 ? '未使用' : r.ended_at ? '已结清' : '当前倍率';
    }

    async function showDetail(id, node, signal) {
        if (!node) return;
        try {
            const data = await request(null, signal);
            const records = data.filter(r => String(r.account_id) === id);
            if (signal.aborted || !node.isConnected || !records.length) return;
            node.hidden = false;
            node.innerHTML = records.map(r => `Plus 单价 ${money(r.price_fen)} · ${state(r)}<br>
                <strong>标准用量 ${usage(r)} · 倍率 ${formatRatio(ratio(r))} 元/美元</strong><br>
                ${notes(r)} · ${period(r)}<br>同步 ${formatHistoryTime(r.checked_at)}
                ${r.ended_at ? '<br>结束 ' + formatHistoryTime(r.ended_at) : ''}`).join('<hr>');
        } catch {
            if (signal.aborted || !node.isConnected) return;
            node.hidden = false;
            node.textContent = 'Plus 成本暂不可用，请刷新核对';
        }
    }

    function totals(group) {
        const confirmed = group.filter(r => !r.pending);
        const pending = group.length - confirmed.length;
        const missing = confirmed.filter(unpriced).length, review = confirmed.filter(needsReview).length;
        const active = confirmed.filter(r => !r.ended_at).length;
        const fen = confirmed.reduce((n, r) => n + (r.price_fen ?? 0), 0);
        const usd = confirmed.reduce((n, r) => n + (r.usd ?? 0), 0);
        const value = !pending && !missing && !review && usd > 0 ? fen / 100 / usd : null;
        const cost = confirmed.length > missing ? money(fen) : '—';
        const amount = confirmed.some(r => r.usd != null) ? dollars(usd) : '—';
        return { count: confirmed.length, pending, missing, review, active, cost, amount, value };
    }

    function totalsHTML(group) {
        if (!group.length) return '';
        const { count, pending, missing, review, active, cost, amount, value } = totals(group);
        const costLabel = missing || pending ? '已计成本' : '总成本';
        const label = active ? '当前倍率' : '最终倍率';
        const usageLabel = amount !== '—' && (review || pending) ? '已记录' : '标准用量';
        return `<strong>${batch.value ? '整批' : '全部批次'} · ${costLabel} ${cost} · ${usageLabel} ${amount} · ${label} ${formatRatio(value)}</strong>
            <span class="plus-meta">已确认 Plus ${count} 个 · 在用 ${active} · 已结束 ${count - active} · 待确认 ${pending} · 待补价 ${missing} · 用量待核对 ${review}</span>`;
    }

    function compareHTML(group) {
        const first = group[0];
        const { count, pending, review, active, cost, amount, value } = totals(group);
        const note = pending || review ? '待核对' : active ? '当前倍率' : '最终倍率';
        return `<tr>
            <td><button type="button" class="plus-batch-link" data-batch="${escapeHTML(first.batch_id)}">${formatHistoryTime(first.started_at)} · ${batchLabel(first.batch_id)}</button>
                <span class="plus-meta">Plus ${count} 个${pending ? ' · 待确认 ' + pending : ''}</span></td>
            <td data-label="单价">${money(first.price_fen)}</td>
            <td data-label="总成本">${cost}</td>
            <td data-label="标准用量">${amount !== '—' && (review || pending) ? '已记录 ' : ''}${amount}</td>
            <td data-label="综合倍率"><strong>${formatRatio(value)}</strong> · ${note}</td>
            <td data-label="已结束">${count - active}</td>
        </tr>`;
    }

    function rowHTML(r) {
        const name = escapeHTML(r.email || '已清理账号');
        const check = unpriced(r) ? `<input type="checkbox" data-select="${r.id}" aria-label="选择 AUTH #${r.account_id} 归批补价" ${selected.has(r.id) ? 'checked' : ''}>` : '';
        const end = !r.ended_at ? `<button type="button" class="btn-secondary" data-end="${r.id}" aria-label="手动结束 AUTH #${r.account_id} 的统计">结束统计</button>`
            : r.pending ? `<button type="button" class="btn-secondary" data-resolve="${r.id}" aria-label="核对购入 AUTH #${r.account_id}">核对购入</button>` : '—';
        return `<tr>
            <td>${check ? `<label>${check}<span>${name}</span></label>` : name}
                <span class="plus-meta">AUTH #${r.account_id} ·
                <button type="button" class="plus-batch-link" data-batch="${escapeHTML(r.batch_id)}">查看批次 ${batchLabel(r.batch_id)}</button></span></td>
            <td data-label="购入价">${money(r.price_fen)}</td>
            <td data-label="标准用量">${usage(r)}</td>
            <td data-label="倍率"><strong>${formatRatio(ratio(r))}</strong><span class="plus-meta ${needsReview(r) || r.pending ? 'plus-warning' : ''}">${notes(r)}</span></td>
            <td>${state(r)}${r.ended_at ? `<span class="plus-meta">结束 ${formatHistoryTime(r.ended_at)}</span>` : ''}
                <span class="plus-meta">${period(r)}<br>同步 ${formatHistoryTime(r.checked_at)}</span></td>
            <td>${end}</td>
        </tr>`;
    }

    function updateSelection() {
        const n = pageIDs.filter(id => selected.has(id)).length;
        $('plusSelectLabel').hidden = !pageIDs.length;
        $('plusSelect').checked = n > 0 && n === pageIDs.length;
        $('plusSelect').indeterminate = n > 0 && n < pageIDs.length;
        $('plusGroup').hidden = $('plusClear').hidden = !selected.size;
        $('plusGroup').disabled = selected.size > 500;
        $('plusGroup').textContent = selected.size > 500 ? '一次最多归批 500 个' : `归批补价（${selected.size}）`;
        $('plusClear').textContent = '清空选择' + (n < selected.size ? `（含本页外 ${selected.size - n} 个）` : '');
    }

    function render() {
        const group = batches.get(batch.value) || rows;
        const text = search.value.trim().toLowerCase();
        const visible = group.filter(r => (!text || r.email.toLowerCase().includes(text) || String(r.account_id).includes(text)) &&
            (!reason.value || (reason.value === 'active' ? !r.ended_at && !r.pending
                : reason.value === 'pending' ? r.pending : reason.value === 'ended' ? r.ended_at : r.ended_at && 'reason:' + r.reason === reason.value)));
        if (sort.value !== 'recent') visible.sort((a, b) => {
            const left = ratio(a), right = ratio(b);
            if (left == null || right == null) return Number(left == null) - Number(right == null);
            return sort.value === 'asc' ? left - right : right - left;
        });
        $('plusTotals').innerHTML = totalsHTML(group);
        $('plusEditBatch').hidden = !batch.value;
        $('plusEditBatch').textContent = group[0]?.price_fen == null ? '补填整批单价' : '修改整批单价';
        $('plusCount').textContent = `匹配 ${visible.length} 条`;
        const pages = Math.max(1, Math.ceil(visible.length / pageSize));
        page = Math.min(page, pages);
        const current = visible.slice((page - 1) * pageSize, page * pageSize);
        pageIDs = current.filter(unpriced).map(r => r.id);
        updateSelection();
        $('plusRows').innerHTML = current.map(rowHTML).join('');
        $('plusTable').hidden = !visible.length;
        $('plusEmpty').hidden = !!visible.length;
        $('plusEmpty').textContent = rows.length ? '没有匹配的记录，请调整筛选。' : '暂无成本记录。批量添加 Plus 后，可在这里查看用量和倍率。';
        $('plusPagination').hidden = pages <= 1;
        $('plusPage').textContent = `第 ${page} / ${pages} 页`;
        $('plusPrev').disabled = page <= 1;
        $('plusNext').disabled = page >= pages;
    }

    function display(data) {
        rows = data.sort((a, b) => b.started_at - a.started_at || b.id - a.id);
        batches = new Map();
        const reasons = new Set();
        const before = batch.value, filter = reason.value;
        for (const r of rows) {
            if (!batches.has(r.batch_id)) batches.set(r.batch_id, []);
            batches.get(r.batch_id).push(r);
            if (r.ended_at && r.reason) reasons.add(r.reason);
        }
        const priced = [...batches.values()].filter(group => group[0].price_fen != null);
        $('plusCompare').hidden = !priced.length;
        $('plusCompareTitle').textContent = `按批次对比（已定价 ${priced.length} 批）`;
        $('plusCompareRows').innerHTML = priced.map(compareHTML).join('');
        batch.innerHTML = '<option value="">全部批次</option>' + Array.from(batches, ([key, group]) =>
            `<option value="${escapeHTML(key)}">${formatHistoryTime(group[0].started_at)} · ${batchLabel(key)} · ${group.length} 个</option>`).join('');
        reason.innerHTML = '<option value="">全部状态</option><option value="active">在用</option><option value="pending">套餐待确认</option><option value="ended">全部已结束</option>' +
            Array.from(reasons, text => `<option value="reason:${escapeHTML(text)}">${escapeHTML(text)}</option>`).join('');
        batch.value = batches.has(before) ? before : '';
        reason.value = filter;
        if (reason.selectedIndex < 0) reason.value = '';
        const valid = new Set(rows.filter(unpriced).map(r => r.id));
        for (const id of selected) if (!valid.has(id)) selected.delete(id);
        render();
    }

    async function refresh(saved = false, silent = false) {
        if (loading || dialog.open) return;
        loading = $('plusRefresh').disabled = true;
        refreshedAt = Date.now();
        if (!silent) $('plusStatus').textContent = '正在读取成本记录…';
        try {
            display(await request());
            $('plusStatus').textContent = saved ? '已保存。' : '';
        } catch {
            $('plusStatus').textContent = (saved ? '已保存，' : '') + '成本记录读取失败，请刷新核对。';
        } finally {
            loading = $('plusRefresh').disabled = false;
        }
    }

    function edit(operation, title, hint) {
        if (loading || dialog.open) return;
        action = operation;
        const end = action.action === 'end', resolve = action.action === 'resolve';
        $('plusEditTitle').textContent = title;
        $('plusEditHint').textContent = hint;
        $('plusEditLabel').textContent = resolve ? '购入情况' : end ? '结束原因（1 至 60 字）' : 'Plus 单价（元/号）';
        $('plusEditLabel').htmlFor = resolve ? 'plusPurchase' : 'plusEditValue';
        input.disabled = input.hidden = resolve;
        purchase.disabled = purchase.hidden = !resolve;
        purchase.value = '';
        $('plusEditStatus').textContent = '';
        input.inputMode = end ? 'text' : 'decimal';
        input.value = '';
        save.textContent = resolve ? '确认核对结果' : end ? '确认结束统计' : '确认保存';
        dialog.showModal();
        (resolve ? purchase : input).focus();
    }

    $('plusEditForm').addEventListener('submit', async event => {
        event.preventDefault();
        if (save.disabled || !action) return;
        const end = action.action === 'end', resolve = action.action === 'resolve', text = input.value.trim(), fen = parseFen(text);
        const status = $('plusEditStatus');
        status.classList.add('error');
        if (resolve && !['yes','no'].includes(purchase.value)) return;
        if (!resolve && (end ? !text || [...text].length > 60 : !Number.isInteger(fen))) {
            status.textContent = end ? '请填写 1 至 60 字的结束原因' : priceError;
            input.focus();
            return;
        }
        save.disabled = $('plusCancel').disabled = true;
        status.textContent = '';
        try {
            const fields = resolve ? { purchased: purchase.value === 'yes' } : end ? { reason: text } : { price_fen: fen };
            await request({ ...action, ...fields });
            if (action.action === 'group') selected.clear();
            dialog.close();
            await refresh(true);
        } catch (error) {
            status.textContent = error.message.includes('成本') ? error.message : '操作结果待核对，请关闭后刷新成本记录。';
        } finally {
            save.disabled = $('plusCancel').disabled = false;
        }
    });

    $('plusCancel').addEventListener('click', () => dialog.close());
    dialog.addEventListener('cancel', event => { if (save.disabled) event.preventDefault(); });
    $('plusEditBatch').addEventListener('click', () => {
        const group = batches.get(batch.value);
        if (group) edit({ action: 'price', batch_id: batch.value }, '修改整批单价',
            `当前单价 ${money(group[0].price_fen)}。更改将应用到整批 ${group.length} 条记录，包括筛选外的账号。`);
    });
    $('plusGroup').addEventListener('click', () => edit({ action: 'group', ids: [...selected] }, '归批补价',
        `所选 ${selected.size} 条待补价记录将移入同一新批次，统一使用本次填写的单价。`));
    $('plusClear').addEventListener('click', () => { selected.clear(); render(); });
    $('plusSelect').addEventListener('change', event => {
        for (const id of pageIDs) event.target.checked ? selected.add(id) : selected.delete(id);
        render();
    });
    $('plusRows').addEventListener('change', event => {
        const id = Number(event.target.dataset.select);
        if (pageIDs.includes(id)) event.target.checked ? selected.add(id) : selected.delete(id);
        updateSelection();
    });
    function onRowClick(event) {
        const data = event.target.dataset;
        if (data.batch) {
            $('plusCompare').open = false;
            batch.value = data.batch;
            reason.value = search.value = '';
            page = 1;
            render();
            resetHistoryScroll();
            batch.focus();
        } else if (data.resolve) {
            const r = rows.find(row => row.id === Number(data.resolve));
            if (r) edit({ action: 'resolve', id: r.id }, '核对购入情况',
                `${r.email || 'AUTH #' + r.account_id} 已结束，套餐未确认。确认购入后，仅在能证实从未交付时按 $0 结算。核对只影响账务，提交后无法撤回。`);
        } else if (data.end) {
            const r = rows.find(row => row.id === Number(data.end));
            if (r) edit({ action: 'end', id: r.id }, '手动结束统计',
                `结束 ${r.email || 'AUTH #' + r.account_id} 的本次统计。用量按本次即时核对结果记录，无法撤回。账号状态不受影响。`);
        }
    }
    $('plusRows').addEventListener('click', onRowClick);
    $('plusCompareRows').addEventListener('click', onRowClick);

    for (const control of [search, batch, reason, sort]) {
        control.addEventListener(control === search ? 'input' : 'change', () => { page = 1; render(); });
    }
    $('plusPrev').addEventListener('click', () => { page--; render(); resetHistoryScroll(); });
    $('plusNext').addEventListener('click', () => { page++; render(); resetHistoryScroll(); });
    $('plusRefresh').addEventListener('click', () => refresh());
    document.addEventListener('auth-history-changed', () => {
        if (isOpen() && !$('panel-history').hidden && !$('historyMain').hidden &&
            !document.hidden && Date.now() - refreshedAt >= 30000) void refresh(false, true);
    });
    function toggle(open) {
        $('historyAccountsPane').hidden = open;
        panel.hidden = !open;
        updateActionBar(historySelectedIDs.size);
        resetHistoryScroll();
        $(open ? 'plusTitle' : 'openPlusCosts').focus();
        if (open) return refresh();
    }
    $('openPlusCosts').addEventListener('click', () => toggle(true));
    $('closePlusCosts').addEventListener('click', () => toggle(false));
    price.addEventListener('input', () => preview(previewCount));
    window.PlusCost = { preview, newBatch, begin, finish, showDetail, isOpen };
    price.disabled = $('openPlusCosts').disabled = false;
    renderAccountPreflight();
})();
