(() => {
    'use strict';
    const ids = ['Panel', 'Title', 'Refresh', 'Back', 'View', 'Search', 'Sort', 'Status', 'CandidateLabel',
        'Candidate', 'Counts', 'Notice', 'Grid', 'PageSize', 'Prev', 'Next', 'PageInfo',
        'BatchRefresh', 'BatchSelect', 'BatchStop', 'BatchNotice', 'BatchCounts', 'BatchDetails', 'BatchItems', 'SelectPage', 'Selection', 'Submit', 'RetrySubmit', 'SubmitNotice'];
    const ui = Object.fromEntries(ids.map(key => [key, document.getElementById('free' + key)]));
    if (!ui.Panel) return;
    const entry = document.getElementById('openFreeAccounts');
    const imageSupply = window.freeImageSupply;
    const statuses = { available: '可用', needs_reconfirmation: '待复核', plan_unconfirmed: '套餐未确认', needs_credentials: '需补资料' };
    const sources = { paid_to_free: '历史付费降级', first_free: '首见即 Free', unknown: '来源待核实' };
    const reasons = { historical_paid: '历史付费', workspace_issue: '工作区或订阅异常' };
    const isOpen = () => location.hash === '#free-accounts';
    const format = value => {
        const date = new Date(value);
        return value && Number.isFinite(date.getTime()) ? date.toLocaleString('zh-CN', {dateStyle: 'short', timeStyle: 'short'}) : '暂无记录';
    };
    let page = 1, timer, read, lastHash = null, saved = false;

    const selected = new Set();
    let currentRows = [], readable = false, submitting = false, pendingRequest = null;
    try {
        const restored = JSON.parse(sessionStorage.getItem('auth-free-pending-confirmation') || 'null');
        if (restored && typeof restored.request_key === 'string' && Array.isArray(restored.account_ids) &&
            restored.account_ids.length > 0 && restored.account_ids.length <= 100 &&
            restored.account_ids.every(id => Number.isSafeInteger(id) && id > 0)) pendingRequest = restored;
    } catch (_) { /* Storage is optional and contains only the request key and IDs. */ }
    function selectionState() {
        ui.Selection.textContent = '已选 ' + selected.size + '（本页 ' + currentRows.filter(row => selected.has(row.account_id)).length + '）';
        ui.Submit.disabled = !readable || submitting || selected.size === 0 || !!pendingRequest;
        ui.RetrySubmit.hidden = !pendingRequest;
        ui.RetrySubmit.disabled = submitting;
        ui.SelectPage.disabled = !readable || submitting;
        ui.SelectPage.checked = currentRows.some(row => row.can_confirm && !row.active_item_id) &&
            currentRows.filter(row => row.can_confirm && !row.active_item_id).every(row => selected.has(row.account_id));
    }
    function rememberPending(value) {
        pendingRequest = value;
        try {
            if (value) sessionStorage.setItem('auth-free-pending-confirmation', JSON.stringify(value));
            else sessionStorage.removeItem('auth-free-pending-confirmation');
        } catch (_) { /* Keep the same request in memory when storage is unavailable. */ }
        selectionState();
    }
    async function submitIDs(ids, retry = false) {
        if (submitting || (!retry && (!readable || pendingRequest))) return;
        const trigger = document.activeElement;
        let canceled = false;
        submitting = true; selectionState();
        try {
            if (!retry) {
                ids = [...new Set(ids)].sort((a,b) => a-b);
                if (!ids.length || ids.length > 100) return;
                if (!await confirmAction({ title: '确认账号套餐', message: '后台复核 ' + ids.length +
                    ' 个账号，关闭页面后仍会继续。确认降为 Free 后将按现有证据退出相关付费池。', confirmLabel: '开始复核' })) {
                    canceled = true;
                    return;
                }
                rememberPending({request_key: crypto.randomUUID(), account_ids: ids});
            }
            const request = pendingRequest;
            const response = await window.adminFetch('/api/plan-confirmations', {
                method:'POST', headers:{'Content-Type':'application/json', Accept:'application/json'},
                body:JSON.stringify(request), cache:'no-store', signal:AbortSignal.timeout(15000)
            });
            const data = await response.json();
            if (response.status === 409) {ui.SubmitNotice.textContent = '原请求键发生冲突，请核对原批次；保留原请求供检查。';return;}
            if ([400,413,415].includes(response.status)) {
                rememberPending(null); ui.SubmitNotice.textContent = '请求未被接受，请刷新清单后重新选择。'; return;
            }
            if (!response.ok || data.success !== true || !data.batch || typeof data.batch.id !== 'string' ||
                !data.batch.id || !data.batch.counts || !Array.isArray(data.batch.items)) throw Error('uncertain submission');
            selectBatch(data.batch.id); batch = data.batch; renderBatch(batch);
            rememberPending(null); selected.clear();
            ui.SubmitNotice.textContent = '已取得批次回执，后台继续处理。';
            await load(); await refreshBatches();
        } catch (_) {
            ui.SubmitNotice.textContent = pendingRequest ? '提交结果待核对，请重试原提交；不会生成重复批次。' : '无法创建请求，请重试。';
        } finally {
            submitting = false;
            selectionState();
            if (canceled && isOpen() && trigger?.isConnected && !trigger.disabled) trigger.focus({ preventScroll: true });
        }
    }
    ui.Submit.addEventListener('click', () => submitIDs([...selected]));
    ui.RetrySubmit.addEventListener('click', () => submitIDs([], true));
    ui.SelectPage.addEventListener('change', () => {
        if (!readable) return;
        const eligible = currentRows.filter(row => row.can_confirm && !row.active_item_id);
        if (ui.SelectPage.checked && new Set([...selected, ...eligible.map(row => row.account_id)]).size > 100) {
            ui.SubmitNotice.textContent = '每次最多选择 100 个账号，当前还可选 ' + (100-selected.size) + ' 个。';
        } else for (const row of eligible) {
            if (ui.SelectPage.checked) selected.add(row.account_id); else selected.delete(row.account_id);
        }
        for (const checkbox of ui.Grid.querySelectorAll('input[data-select-id]')) checkbox.checked = selected.has(Number(checkbox.dataset.selectId));
        selectionState();
    });
    selectionState();

    const batchStates = { active: '进行中', stopping: '正在停止', completed: '已完成', stopped: '已停止' };
    const itemStates = { queued: '排队中', running: '复核中', retry_wait: '等待重试', completed: '已完成',
        requires_action: '需人工处理', failed: '失败', skipped: '已跳过', canceled: '已取消', superseded: '已被新结果取代' };
    const resultLabels = { free: 'Free', paid: '仍为付费', plan_unconfirmed: '套餐未确认' };
    const reasonLabels = { credentials_missing: '需补资料', identity_changed: '身份变化', workspace_issue: '工作区异常',
        interrupted: '执行中断', account_terminal: '账号已终止', account_missing: '账号不存在', stopped: '管理员停止',
        version_changed: '账号版本已更新', outside_scope: '不在复核范围', already_running: '其他批次正在复核' };
    let batchID = '', batch, batchRead, batchTimer, stopPending = false;
    try { batchID = sessionStorage.getItem('auth-free-last-batch') || ''; } catch (_) { /* Optional tab history. */ }

    function selectBatch(id) {
        batchID = id;
        try {
            if (id) sessionStorage.setItem('auth-free-last-batch', id);
            else sessionStorage.removeItem('auth-free-last-batch');
        } catch (_) { /* Active work remains available from the server. */ }
    }

    function renderBatch(value) {
        const counts = value?.counts;
        ui.BatchStop.disabled = !value || stopPending || value.state !== 'active';
        ui.BatchDetails.hidden = !value;
        ui.BatchNotice.textContent = !value ? '暂无进行中的复核批次。' : value.pause_reason === 'auto_recovery_disabled'
            ? '自动恢复已关闭，等待恢复领取。' : batchStates[value.state] || '批次状态待核对';
        const items = value?.items || [];
        const missing = items.filter(item => item.reason_code === 'credentials_missing').length;
        ui.BatchCounts.textContent = !counts ? '' : '完成 ' + counts.finished + ' / ' + counts.accepted +
            ' · 请求 ' + counts.requested + ' · 其他批次中 ' + counts.already_running + ' · 跳过 ' + counts.skipped +
            ' · Free ' + counts.free + ' · 仍付费 ' + counts.paid + ' · 套餐未确认 ' + counts.plan_unconfirmed +
            ' · 失败 ' + counts.failed + ' · 需人工处理 ' + counts.requires_action + ' · 其中需补资料 ' + missing +
            ' · 已取消 ' + counts.canceled + ' · 被取代 ' + counts.superseded;
        ui.BatchItems.replaceChildren(...items.map(item => {
            const li = document.createElement('li');
            const state = item.disposition === 'already_running' ? '其他批次中 ' + (item.owner_batch_id || '') : itemStates[item.state];
            const detail = [state, resultLabels[item.outcome], (item.reason_code ? reasonLabels[item.reason_code] || '请刷新核对' : ''),
                item.next_retry_at ? '下次尝试 ' + format(item.next_retry_at) : ''].filter(Boolean);
            li.textContent = '账号 ' + item.account_id + ' · ' + detail.join(' · ');
            return li;
        }));
    }

    async function refreshBatches() {
        clearTimeout(batchTimer);
        if (batchRead) batchRead.abort();
        batchRead = null;
        if (!isOpen() || document.hidden) return;
        const controller = new AbortController();
        batchRead = controller;
        const timeout = setTimeout(() => controller.abort(), 15000);
        let delay = 15000;
        async function get(path) {
            const response = await window.adminFetch(path, { cache: 'no-store', signal: controller.signal, headers: { Accept: 'application/json' } });
            if (!response.ok) throw Object.assign(Error('batch read failed'), {status: response.status});
            const data = await response.json();
            if (data.success !== true) throw Error('invalid batch response');
            return data;
        }
        try {
            const active = (await get('/api/plan-confirmations?state=active')).batches;
            if (controller !== batchRead || !isOpen()) return;
            if (!Array.isArray(active)) throw Error('invalid batch list');
            const choices = active.map(item => item.id);
            if (batchID && !choices.includes(batchID)) choices.push(batchID);
            if (!batchID && choices.length) selectBatch(choices[0]);
            ui.BatchSelect.replaceChildren(...choices.map(id => {
                const option = document.createElement('option');
                option.value = id;
                const item = active.find(value => value.id === id);
                option.textContent = (item?.trigger === 'workspace' ? '工作区复核 ' : '') + id;
                return option;
            }));
            ui.BatchSelect.value = batchID;
            ui.BatchSelect.disabled = choices.length === 0;
            if (!batchID) { batch = null; renderBatch(null); return; }
            const result = (await get('/api/plan-confirmations/' + encodeURIComponent(batchID))).batch;
            if (controller !== batchRead || !isOpen()) return;
            if (!result || result.id !== batchID || !Array.isArray(result.items) || !result.counts) throw Error('invalid batch');
            const terminal = ['completed', 'stopped'].includes(result.state);
            const justFinished = batch?.id === result.id && !['completed', 'stopped'].includes(batch.state) && terminal;
            batch = result;
            renderBatch(result);
            if (!terminal && result.pause_reason !== 'auto_recovery_disabled') delay = 3000;
            if (justFinished) void load();
        } catch (error) {
            if (controller !== batchRead || !isOpen()) return;
            if (error.status === 401) { delay = 0; }
            if (error.status === 404 && batchID) { selectBatch(''); batch = null; renderBatch(null); }
            ui.BatchNotice.textContent = '批次读取未完成，可点击“刷新批次”重试。';
            ui.BatchStop.disabled = true;
        } finally {
            clearTimeout(timeout);
            if (controller === batchRead && isOpen() && !document.hidden && delay) batchTimer = setTimeout(refreshBatches, delay);
        }
    }

    ui.BatchSelect.addEventListener('change', () => {
        selectBatch(ui.BatchSelect.value); batch = null; renderBatch(null); void refreshBatches();
    });
    ui.BatchRefresh.addEventListener('click', refreshBatches);
    ui.BatchStop.addEventListener('click', async () => {
        if (!batch || batch.state !== 'active' || stopPending) return;
        const target = batch.id;
        stopPending = true;
        ui.BatchStop.disabled = true;
        try {
            if (!await confirmAction({ title: '停止此批次', message: '停止批次 ' + target + ' 自己受理的工作，已完成的结果会保留。', confirmLabel: '停止批次' })) return;
            if (!isOpen() || batchID !== target || batch?.state !== 'active') return;
            const response = await window.adminFetch('/api/plan-confirmations/' + encodeURIComponent(target) + '/stop', {
                method: 'POST', headers: { 'Content-Type': 'application/json', Accept: 'application/json' },
                body: '{}', cache: 'no-store', signal: AbortSignal.timeout(15000)
            });
            if (!response.ok) throw Error('stop uncertain');
        } catch (_) {
            ui.BatchNotice.textContent = '停止结果待核对，正在重新读取批次。';
        } finally {
            stopPending = false;
            await refreshBatches();
        }
    });

    function detailRow(text) {
        const p = document.createElement('p');
        p.className = 'history-meta';
        p.textContent = text;
        return p;
    }

    function accountRow(row, serverTime, expanded) {
        const item = document.createElement('details');
        item.dataset.accountId = String(row.account_id);
        item.open = expanded.has(item.dataset.accountId);
        const summary = document.createElement('summary');
        summary.textContent = row.email + ' · ' + (statuses[row.eligibility] || '待核实') +
            (row.active_item_id ? ' · 复核中' : '') + ' · 最近确认 Free ' + format(row.last_free_at);
        item.append(summary, detailRow('账号 ID ' + row.account_id + ' · 套餐 ' + (row.current_plan || '未确认') +
            ' · ' + (sources[row.source] || sources.unknown)),
            detailRow('套餐观察 ' + format(row.plan_observed_at)),
            detailRow('AUTH 访问令牌到期 ' + format(row.expires_at) +
                (row.expires_at && Date.parse(row.expires_at) <= serverTime ? ' · 已过期' : '')),
            detailRow('登录资料' + (row.has_login_credentials ? '已保存' : '待补齐') +
                ' · OAuth 凭据' + (row.has_oauth ? '已保存' : '不完整')));
        const controls = document.createElement('div');
        const label = document.createElement('label');
        const checkbox = document.createElement('input');
        checkbox.type = 'checkbox'; checkbox.dataset.selectId = String(row.account_id);
        checkbox.disabled = !row.can_confirm || !!row.active_item_id;
        checkbox.checked = selected.has(row.account_id);
        checkbox.addEventListener('change', () => {
            if (!readable) {checkbox.checked = selected.has(row.account_id);return;}
            if (checkbox.checked && selected.size >= 100) {
                checkbox.checked = false;ui.SubmitNotice.textContent = '每次最多选择 100 个账号。';
            } else if (checkbox.checked) selected.add(row.account_id); else selected.delete(row.account_id);
            selectionState();
        });
        const choice = document.createElement('span');choice.textContent = '选择账号 ' + row.account_id;
        label.append(checkbox,choice);controls.append(label);
        const confirm = document.createElement('button');
        confirm.type = 'button';confirm.className = 'btn-secondary';confirm.textContent = '确认套餐';
        confirm.disabled = !row.can_confirm || !!row.active_item_id;
        confirm.addEventListener('click', () => submitIDs([row.account_id]));
        controls.append(confirm);item.append(controls);
        const why = (row.candidate_reasons || []).map(reason => reasons[reason]).filter(Boolean);
        if (why.length) item.appendChild(detailRow('候选原因 · ' + why.join('、')));
        if (!row.has_login_credentials && !row.active_item_id) {
            const edit = document.createElement('button');
            edit.type = 'button';
            edit.className = 'btn-secondary';
            edit.textContent = '更新资料';
            edit.addEventListener('click', () => openCredentialsEditor(String(row.account_id), edit,
                { id: String(row.account_id), email: row.email }));
            item.appendChild(edit);
        }
        if (imageSupply) item.append(...imageSupply.accountContent(row, format, () => readable && isOpen()));
        return item;
    }

    function setReadError() {
        readable = false; selectionState();
        imageSupply?.controls();
        ui.Notice.textContent = '清单读取失败，请点击刷新重试。';
        ui.Prev.disabled = ui.Next.disabled = true;
    }

    async function load() {
        clearTimeout(timer);
        if (read) read.abort();
        if (!isOpen() || document.hidden || imageSupply && !imageSupply.isFreeView()) return;
        const request = new AbortController();
        read = request;
        const timeout = setTimeout(() => request.abort(), 15000);
        const query = new URLSearchParams({view: ui.View.value, status: ui.Status.value, sort: ui.Sort.value,
            page: String(page), page_size: ui.PageSize.value, q: ui.Search.value.trim()});
        if (ui.View.value === 'candidates') query.set('candidate', ui.Candidate.value);
        try {
            const response = await window.adminFetch('/api/free-accounts?' + query, { cache: 'no-store', signal: request.signal, headers: {Accept: 'application/json'} });
            if (response.status === 401) {
                if (read === request && (!imageSupply || imageSupply.isFreeView())) setReadError();
                return;
            }
            const data = await response.json();
            if (read !== request || !isOpen() || imageSupply && !imageSupply.isFreeView()) return;
            if (!response.ok || data.success !== true || !Array.isArray(data.rows) || !Number.isSafeInteger(data.matched_total) ||
                data.matched_total < 0 || !Object.keys(statuses).every(key => Number.isSafeInteger(data.counts?.[key]) && data.counts[key] >= 0)) throw Error('Invalid list');
            const pages = Math.max(1, Math.ceil(data.matched_total / Number(ui.PageSize.value)));
            if (page > pages) {
                page = pages;
                return load();
            }
            currentRows = data.rows; readable = true;
            for (const row of currentRows) if (!row.can_confirm || row.active_item_id) selected.delete(row.account_id);
            selectionState();
            const expanded = new Set(Array.from(ui.Grid.querySelectorAll('details[open]'), node => node.dataset.accountId));
            const focused = document.activeElement?.closest?.('details[data-account-id]')?.dataset.accountId;
            const serverTime = Date.parse(data.as_of);
            const rows = data.rows.map(row => accountRow(row, serverTime, expanded));
            ui.Grid.replaceChildren(...rows);
            if (focused) rows.find(row => row.dataset.accountId === focused)?.querySelector('summary')?.focus({preventScroll: true});
            if (ui.View.value === 'free' && !query.get('q')) entry.textContent = 'Free 账号 · 可用 ' + data.counts.available;
            ui.Counts.textContent = Object.entries(statuses).filter(([key]) =>
                ui.View.value === 'free' || ['needs_reconfirmation','needs_credentials'].includes(key))
                .map(([key,label]) => label + ' ' + data.counts[key]).join(' · ');
            ui.Notice.textContent = (saved ? '资料已保存。' : '') + (rows.length ? '' : '没有符合条件的账号。') + '清单更新时间 ' + format(data.as_of);
            saved = false;
            ui.PageInfo.textContent = '第 ' + page + ' / ' + pages + ' 页 · ' + data.matched_total + ' 个账号';
            ui.Prev.disabled = page === 1;
            ui.Next.disabled = page >= pages;
            const untilExpiry = data.rows.map(row => Date.parse(row.expires_at) - serverTime).filter(delay => delay > 0);
            timer = setTimeout(load, Math.max(250, Math.min(60000, ...untilExpiry)));
        } catch (_) {
            if (read === request && isOpen() && (!imageSupply || imageSupply.isFreeView())) setReadError();
        } finally {
            clearTimeout(timeout);
        }
    }

    function reset(delay = 0) {
        if (read) { const previous = read; read = null; previous.abort(); }
        clearTimeout(timer);
        selected.clear(); readable = false; selectionState();
        imageSupply?.controls();
        page = 1;
        timer = setTimeout(load, delay);
    }
    function navigate() {
        if (location.hash === lastHash) return;
        lastHash = location.hash;
        void refreshBatches();
        if (isOpen()) {
            ui.Title.focus();
            void load();
        } else {
            clearTimeout(timer);
            if (read) { read.abort(); read = null; }
        }
    }
    entry.addEventListener('click', () => { location.hash = '#free-accounts'; });
    ui.Back.addEventListener('click', () => { location.hash = '#panel-history'; setTimeout(() => entry.focus(), 0); });
    ui.View.addEventListener('change', () => {
        const candidate = ui.View.value === 'candidates';
        ui.CandidateLabel.hidden = !candidate;
        ui.Candidate.value = 'all';
        for (const option of ui.Status.options) option.hidden = candidate && ['available','plan_unconfirmed'].includes(option.value);
        ui.Status.value = candidate ? 'all' : 'available';
        reset();
    });
    ui.Search.addEventListener('input', () => reset(250));
    for (const el of [ui.Status, ui.Candidate, ui.Sort, ui.PageSize]) el.addEventListener('change', () => reset());
    ui.Prev.addEventListener('click', () => { if (!ui.Prev.disabled) { page--; void load(); } });
    ui.Next.addEventListener('click', () => { if (!ui.Next.disabled) { page++; void load(); } });
    ui.Refresh.addEventListener('click', load);
    window.addEventListener('hashchange', navigate);
    window.addEventListener('popstate', navigate);
    document.addEventListener('auth-tab-changed', navigate);
    document.addEventListener('auth-free-credentials-saved', () => { saved = true; void load(); });
    document.addEventListener('auth-free-record-unavailable', load);
    document.addEventListener('auth-free-image-supply-refresh', load);
    document.addEventListener('visibilitychange', () => { void load(); void refreshBatches(); });
    navigate();
})();
