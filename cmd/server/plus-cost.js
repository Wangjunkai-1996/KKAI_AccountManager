// A usage period can outlive its AUTH row. All writes target a ledger ID or batch ID.
(() => {
    const $ = id => document.getElementById(id);
    const price = $('plusPrice'), result = $('plusBatchResult'), panel = $('plusCosts');
    const batch = $('plusBatch'), reason = $('plusReason'), sort = $('plusSort'), search = $('plusSearch');
    const supplier = $('plusSupplier'), scope = $('plusScope');
    const dialog = $('plusCostDialog'), input = $('plusEditValue'), save = $('plusSave');
    const purchase = $('plusPurchase');
    const selected = new Set(), pageSize = 20;
    let rows = [], batches = new Map(), group = [], page = 1, pageIDs = [], action = null, refundRow = null;
    let previewCount = 0, run = 0, loading = false, refreshedAt = 0;

    const money = fen => fen == null ? '待补价' : '¥' + (fen / 100).toFixed(2);
    const dollars = usd => usd == null ? '—' : usd > 0 && usd < .01 ? '&lt;$0.01' : '$' + usd.toFixed(2);
    const needsReview = r => r.review || r.usd == null || (r.ended_at > 0 && !r.settled);
    const netFen = r => r.price_fen == null ? null : r.price_fen - (r.refund_fen ?? 0);
    const refundable = r => r.ended_at > 0 && !r.pending && r.price_fen > 0;
    const refundLabel = r => r.refund_fen === r.price_fen ? '全额退款' : '部分退款';
    const ratio = r => !r.pending && !needsReview(r) && r.price_fen != null && r.usd > 0 ? netFen(r) / 100 / r.usd : null;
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
    const supplierKey = r => 's:' + (r.supplier || '').trim();
    const supplierName = key => escapeHTML(key.slice(2) || '未标注');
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
            node.innerHTML = records.map(r => `供应商 ${supplierName(supplierKey(r))} · 购入价 ${money(r.price_fen)} · ${state(r)}<br>
                ${r.pending ? '' : `已退款 ${money(r.refund_fen ?? 0)} · 实际成本 ${money(netFen(r))}${r.refunded_at ? ' · 登记于 ' + formatHistoryTime(r.refunded_at) : ''}<br>`}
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
        const fen = confirmed.reduce((n, r) => n + (netFen(r) ?? 0), 0);
        const refunded = confirmed.filter(r => r.refund_fen > 0);
        const refund = refunded.reduce((n, r) => n + r.refund_fen, 0);
        const gross = confirmed.length > missing ? money(fen + refund) : '—';
        const usd = confirmed.reduce((n, r) => n + (r.usd ?? 0), 0);
        const value = !pending && !missing && !review && usd > 0 ? fen / 100 / usd : null;
        const cost = confirmed.length > missing ? money(fen) : '—';
        const amount = confirmed.some(r => r.usd != null) ? dollars(usd) : '—';
        return { count: confirmed.length, pending, missing, review, active, cost, amount, value, gross, refund, refunded: refunded.length };
    }

    function totalsHTML(group) {
        if (!group.length) return rows.length ? '当前统计范围内暂无账号' : '';
        const { count, pending, missing, review, active, cost, amount, value, gross, refund, refunded } = totals(group);
        const costLabel = missing || pending ? '已计实际成本' : '实际成本';
        const label = active ? '当前倍率' : '最终倍率';
        const usageLabel = amount !== '—' && (review || pending) ? '已记录' : '标准用量';
        const batchTitle = supplier.value || scope.value ? batchLabel(batch.value) : '整批';
        const title = [supplier.value && supplierName(supplier.value), batch.value ? batchTitle : '全部批次',
            scope.value && '仅已结束'].filter(Boolean).join(' · ');
        return `<strong>${title} · ${costLabel} ${cost} · ${usageLabel} ${amount} · ${label} ${formatRatio(value)}</strong>
            <span class="plus-meta">${missing || pending ? '已计购入金额' : '购入总额'} ${gross} · 已退款 ${money(refund)}（${refunded} 个）</span>
            <span class="plus-meta">已确认 Plus ${count} 个 · 在用 ${active} · 已结束 ${count - active} · 待确认 ${pending} · 待补价 ${missing} · 用量待核对 ${review}</span>`;
    }

    const refundNote = fen => fen ? `<span class="plus-meta">已退 ${money(fen)}</span>` : '';

    function byKey(items, keyOf) {
        const groups = new Map();
        for (const r of items) {
            const key = keyOf(r);
            if (!groups.has(key)) groups.set(key, []);
            groups.get(key).push(r);
        }
        return groups;
    }

    // A relative cost grade is meaningful only among comparable suppliers.
    // Never use a selected supplier as its own benchmark.
    function renderSuppliers(cohort) {
        const groups = Array.from(byKey(cohort, supplierKey), ([key, items]) => ({ key, ...totals(items) }));
        groups.sort((a, b) => (a.value ?? Infinity) - (b.value ?? Infinity) || b.count - a.count);
        const minCount = 5;
        const eligible = groups.filter(g => g.key !== 's:' && g.count >= minCount && g.value != null);
        const mid = Math.floor(eligible.length / 2);
        const median = eligible.length < 2 ? null : (eligible[mid].value + eligible[Math.floor((eligible.length - 1) / 2)].value) / 2;
        function grade(g) {
            if (g.key === 's:') return '不评级';
            if (g.pending) return '待确认';
            if (g.missing) return '待补价';
            if (g.review) return '待核对';
            if (g.value == null) return '无用量';
            if (g.count < minCount) return '样本不足';
            if (median == null) return '暂无对照';
            if (g.value === median) return 'B';
            if (median === 0) return 'C';
            // Compare relative differences with a small tolerance at exactly 10%.
            const change = (g.value - median) / median;
            return change <= -.1 + 1e-12 ? 'A' : change >= .1 - 1e-12 ? 'C' : 'B';
        }
        $('plusSuppliers').hidden = !groups.length;
        $('plusSupplierTitle').textContent = '供应商成本对比 · ' + (batch.value ? '所选批次' : '全部批次') +
            (scope.value ? ' · 仅已结束' : ' · 含在用账号');
        $('plusSupplierRows').innerHTML = groups.map(g => {
            const rating = grade(g);
            const note = g.pending || g.review || g.missing ? '数据不全' : g.active ? '当前' : '最终';
            return `<tr class="${supplier.value === g.key ? 'supplier-current' : ''}">
                <td><button type="button" class="plus-batch-link" data-supplier="${escapeHTML(g.key)}">${supplierName(g.key)}</button>
                    ${g.pending ? `<span class="plus-meta">另有 ${g.pending} 个待确认</span>` : ''}</td>
                <td data-label="已结束 / 总数">${g.count - g.active} / ${g.count}</td>
                <td data-label="实际成本">${g.missing && g.cost !== '—' ? '已计 ' : ''}${g.cost}${refundNote(g.refund)}</td>
                <td data-label="标准用量">${g.review && g.amount !== '—' ? '已记录 ' : ''}${g.amount}</td>
                <td data-label="综合倍率"><strong>${formatRatio(g.value)}</strong> · ${note}</td>
                <td data-label="成本评级">${rating.length === 1 ? `<strong class="grade-${rating.toLowerCase()}">${rating}</strong>` : rating}</td>
            </tr>`;
        }).join('');
        $('plusRatingNote').textContent = `每家至少 ${minCount} 个已确认账号，数据完整且用量大于零才参评。` +
            (median == null ? '至少需要 2 家参评。' : `参评倍率中位数 ${formatRatio(median)}。低 10% 及以上为 A，高 10% 及以上为 C，其余为 B。`) +
            '分组和流量分配也会影响倍率。' + (scope.value ? '' : '可切换至「仅已结束」对比。');
    }

    function compareHTML(group) {
        const first = group[0];
        const { count, pending, review, active, cost, amount, value, refund } = totals(group);
        const note = pending || review ? '待核对' : active ? '当前倍率' : '最终倍率';
        return `<tr>
            <td><button type="button" class="plus-batch-link" data-batch="${escapeHTML(first.batch_id)}">${formatHistoryTime(first.started_at)} · ${batchLabel(first.batch_id)}</button>
                <span class="plus-meta">Plus ${count} 个${pending ? ' · 待确认 ' + pending : ''}</span></td>
            <td data-label="单价">${money(first.price_fen)}</td>
            <td data-label="实际成本">${cost}${refundNote(refund)}</td>
            <td data-label="标准用量">${amount !== '—' && (review || pending) ? '已记录 ' : ''}${amount}</td>
            <td data-label="综合倍率"><strong>${formatRatio(value)}</strong> · ${note}</td>
            <td data-label="已结束">${count - active}</td>
        </tr>`;
    }

    function rowHTML(r) {
        const name = escapeHTML(r.email || '已清理账号');
        const check = unpriced(r) ? `<input type="checkbox" data-select="${r.id}" aria-label="选择 AUTH #${r.account_id} 归批补价" ${selected.has(r.id) ? 'checked' : ''}>` : '';
        const refundAction = r.refund_fen ? '修改退款' : '登记退款';
        const control = !r.ended_at ? `<button type="button" class="btn-secondary" data-end="${r.id}" aria-label="手动结束 AUTH #${r.account_id} 的统计">结束统计</button>`
            : r.pending ? `<button type="button" class="btn-secondary" data-resolve="${r.id}" aria-label="核对购入 AUTH #${r.account_id}">核对购入</button>`
            : refundable(r) ? `<button type="button" class="btn-secondary" data-refund="${r.id}" aria-label="${refundAction} AUTH #${r.account_id}">${refundAction}</button>` : '—';
        return `<tr>
            <td>${check ? `<label>${check}<span>${name}</span></label>` : name}
                <span class="plus-meta">${supplierName(supplierKey(r))} · AUTH #${r.account_id} ·
                <button type="button" class="plus-batch-link" data-batch="${escapeHTML(r.batch_id)}">查看批次 ${batchLabel(r.batch_id)}</button></span></td>
            <td data-label="购入价">${money(r.price_fen)}</td>
            <td data-label="已退款">${r.refund_fen ? `${money(r.refund_fen)}<span class="plus-meta">${refundLabel(r)}</span>` : '—'}</td>
            <td data-label="实际成本">${r.pending ? '—' : money(netFen(r))}</td>
            <td data-label="标准用量">${usage(r)}</td>
            <td data-label="倍率"><strong>${formatRatio(ratio(r))}</strong><span class="plus-meta ${needsReview(r) || r.pending ? 'plus-warning' : ''}">${notes(r)}</span></td>
            <td>${state(r)}${r.ended_at ? `<span class="plus-meta">结束 ${formatHistoryTime(r.ended_at)}</span>` : ''}
                <span class="plus-meta">${period(r)}<br>同步 ${formatHistoryTime(r.checked_at)}</span></td>
            <td>${control}</td>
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

    function renderScope() {
        const withinScope = items => scope.value === 'ended' ? items.filter(r => r.ended_at > 0) : items;
        const forSupplier = items => supplier.value ? items.filter(r => supplierKey(r) === supplier.value) : items;
        const cohort = withinScope(batches.get(batch.value) || rows);
        group = forSupplier(cohort);
        renderSuppliers(cohort);
        const priced = Array.from(byKey(forSupplier(withinScope(rows)), r => r.batch_id).values())
            .filter(items => items[0].price_fen != null);
        $('plusCompare').hidden = !priced.length;
        $('plusCompareTitle').textContent = '按批次对比' + (supplier.value ? ' · 所选供应商' : '') + (scope.value ? ' · 仅已结束' : '') + `（已定价 ${priced.length} 批）`;
        $('plusCompareRows').innerHTML = priced.map(compareHTML).join('');
        $('plusTotals').innerHTML = totalsHTML(group);
        $('plusEditBatch').hidden = !batch.value || !group.length;
        $('plusEditBatch').textContent = group[0]?.price_fen == null ? '补填整批单价' : '修改整批单价';
        render();
    }

    function matchesState(r) {
        switch (reason.value) {
            case '': return true;
            case 'active': return !r.ended_at && !r.pending;
            case 'pending': return r.pending;
            case 'ended': return r.ended_at > 0;
            case 'unrefunded': return refundable(r) && !r.refund_fen;
            case 'refunded': return r.refund_fen > 0;
            case 'full': return r.refund_fen > 0 && r.refund_fen === r.price_fen;
            case 'partial': return r.refund_fen > 0 && r.refund_fen < r.price_fen;
            default: return r.ended_at && 'reason:' + r.reason === reason.value;
        }
    }

    function render() {
        const text = search.value.trim().toLowerCase();
        const visible = group.filter(r => (!text || r.email.toLowerCase().includes(text) || String(r.account_id).includes(text)) &&
            matchesState(r));
        if (sort.value !== 'recent') visible.sort((a, b) => {
            const left = ratio(a), right = ratio(b);
            if (left == null || right == null) return Number(left == null) - Number(right == null);
            return sort.value === 'asc' ? left - right : right - left;
        });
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
        batches = byKey(rows, r => r.batch_id);
        const reasons = new Set(rows.filter(r => r.ended_at && r.reason).map(r => r.reason));
        const before = batch.value, filter = reason.value, source = supplier.value;
        const sources = byKey(rows, supplierKey);
        supplier.innerHTML = '<option value="">全部供应商</option>' + Array.from(sources.keys()).sort((a, b) => a.localeCompare(b, 'zh-CN')).map(key =>
            `<option value="${escapeHTML(key)}">${supplierName(key)}（${sources.get(key).length}）</option>`).join('');
        supplier.value = sources.has(source) ? source : '';
        batch.innerHTML = '<option value="">全部批次</option>' + Array.from(batches, ([key, group]) =>
            `<option value="${escapeHTML(key)}">${batchLabel(key)} · ${formatHistoryTime(group[0].started_at)} · ${group.length} 个</option>`).join('');
        reason.innerHTML = '<option value="">全部状态</option><option value="active">在用</option><option value="pending">套餐待确认</option><option value="ended">全部已结束</option>' +
            '<option value="unrefunded">未退款（已结束）</option><option value="refunded">已退款</option><option value="full">全额退款</option><option value="partial">部分退款</option>' +
            Array.from(reasons, text => `<option value="reason:${escapeHTML(text)}">${escapeHTML(text)}</option>`).join('');
        batch.value = batches.has(before) ? before : '';
        reason.value = filter;
        if (reason.selectedIndex < 0) reason.value = '';
        const valid = new Set(rows.filter(unpriced).map(r => r.id));
        for (const id of selected) if (!valid.has(id)) selected.delete(id);
        renderScope();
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

    function refundError(fen) {
        if (!Number.isInteger(fen) || fen < (refundRow.refund_fen ? 0 : 1)) return '请填写到账金额，最小为 ¥0.01，最多两位小数';
        return fen > refundRow.price_fen ? '退款金额不能超过购入价 ' + money(refundRow.price_fen) : '';
    }

    function previewRefund() {
        if (!refundRow || save.disabled) return;
        const fen = parseFen(input.value), error = fen == null ? '' : refundError(fen);
        const status = $('plusEditStatus');
        status.classList.toggle('error', !!error);
        status.textContent = error || (fen == null ? '请填写实际到账的退款总额' :
            (fen === 0 ? '撤销登记后' : '退款后') + '实际成本 ' + money(refundRow.price_fen - fen));
        save.textContent = fen === 0 && !error ? '确认撤销登记' : '确认保存';
    }

    function fillRefund(fen) {
        input.value = (fen / 100).toFixed(2);
        previewRefund();
        input.focus();
    }
    input.addEventListener('input', previewRefund);
    $('plusRefundFull').addEventListener('click', () => fillRefund(refundRow.price_fen));
    $('plusRefundClear').addEventListener('click', () => fillRefund(0));

    function edit(operation, title, hint, row = null) {
        if (loading || dialog.open) return;
        action = operation;
        refundRow = row;
        $('plusRefundTools').hidden = !row;
        $('plusRefundClear').hidden = !row?.refund_fen;
        const end = action.action === 'end', resolve = action.action === 'resolve';
        $('plusEditTitle').textContent = title;
        $('plusEditHint').textContent = hint;
        $('plusEditLabel').textContent = row ? '累计到账退款（元）' : resolve ? '购入情况' : end ? '结束原因（1 至 60 字）' : 'Plus 单价（元/号）';
        $('plusEditLabel').htmlFor = resolve ? 'plusPurchase' : 'plusEditValue';
        input.disabled = input.hidden = resolve;
        purchase.disabled = purchase.hidden = !resolve;
        purchase.value = '';
        $('plusEditStatus').textContent = '';
        input.inputMode = end ? 'text' : 'decimal';
        input.value = row?.refund_fen ? (row.refund_fen / 100).toFixed(2) : '';
        save.textContent = resolve ? '确认核对结果' : end ? '确认结束统计' : '确认保存';
        previewRefund();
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
        let error = '';
        if (refundRow) error = refundError(fen);
        else if (end && (!text || [...text].length > 60)) error = '请填写 1 至 60 字的结束原因';
        else if (!end && !resolve && !Number.isInteger(fen)) error = priceError;
        else if (action.action === 'price' && batches.get(action.batch_id).some(r => r.refund_fen > fen)) {
            error = '整批单价不能低于本批已登记的最高退款金额';
        }
        if (error) {
            status.textContent = error;
            input.focus();
            return;
        }
        save.disabled = $('plusCancel').disabled = true;
        if (refundRow) input.disabled = $('plusRefundFull').disabled = $('plusRefundClear').disabled = true;
        status.textContent = '';
        try {
            const fields = resolve ? { purchased: purchase.value === 'yes' } : end ? { reason: text }
                : refundRow ? { refund_fen: fen } : { price_fen: fen };
            await request({ ...action, ...fields });
            if (action.action === 'group') selected.clear();
            dialog.close();
            await refresh(true);
        } catch (error) {
            status.textContent = /成本|退款/.test(error.message) ? error.message : '操作结果待核对，请关闭后刷新成本记录。';
        } finally {
            save.disabled = $('plusCancel').disabled = false;
            if (refundRow) input.disabled = $('plusRefundFull').disabled = $('plusRefundClear').disabled = false;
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
        if (data.batch || data.supplier) {
            const control = data.batch ? batch : supplier;
            if (data.batch) $('plusCompare').open = false;
            control.value = data.batch || data.supplier;
            reason.value = search.value = '';
            page = 1;
            renderScope();
            resetHistoryScroll();
            control.focus();
        } else if (data.refund) {
            const r = rows.find(row => row.id === Number(data.refund));
            if (r && refundable(r)) edit({ action: 'refund', id: r.id }, r.refund_fen ? '修改退款' : '登记退款',
                `${r.email || 'AUTH #' + r.account_id} · 购入价 ${money(r.price_fen)}。仅记录已到账金额，不发起退款。` +
                (r.refund_fen ? `已登记 ${money(r.refund_fen)}，保存后将替换原金额。` : ''), r);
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
    $('plusSupplierRows').addEventListener('click', onRowClick);

    for (const control of [batch, supplier, scope]) {
        control.addEventListener('change', () => {
            page = 1;
            reason.value = search.value = '';
            renderScope();
        });
    }
    for (const control of [search, reason, sort]) {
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
