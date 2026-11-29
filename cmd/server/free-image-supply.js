(() => {
    'use strict';

    const names = ['View', 'Enabled', 'Settings', 'Notice', 'Retry', 'Progress', 'List', 'Search', 'Backfill',
        'SelectPage', 'Selection', 'Clear', 'Submit', 'ListNotice', 'Rows', 'PageInfo', 'PageSize', 'Prev', 'Next',
        'Overview', 'ReadyCount', 'FreeCount', 'Matrix', 'Legend', 'ReasonLink', 'EnabledState', 'DirectoryHead',
        'BoundTab', 'BoundLabel', 'BoundCount', 'UnboundTab', 'UnboundCount', 'Total', 'TotalValue', 'Scale',
        'Pending', 'ListBody', 'ColumnHead', 'Sort', 'Toggle', 'ToolbarSetting', 'CardSetting'];
    const ui = Object.fromEntries(names.map(name => [name, document.getElementById('imageSupply' + name)]));
    if (!ui.View) return;
    const planContent = document.getElementById('freePlanContent');
    const base = '/api/image-supply/';
    const storageKey = 'auth-free-image-supply-pending';
    const states = {
        queued: '待接入', logging_in: '正在授权', delivering: '待交付', validating: '等待生效',
        ready: '可生图', quota_wait: '等待额度', reauth_required: '授权失效', recovering: '恢复中',
        retry_wait: '等待重试', review_required: '需处理', paused: '已暂停', removing: '移除中', removed: '已移除'
    };
    const actionLabels = {enroll: '接入生图', retry: '重试', pause: '暂停供应', resume: '恢复供应', remove: '移出生图池', backfill: '接入存量'};
    const reasons = {
        invalid_password: '请更新登录资料', incorrect_password: '请更新登录资料', invalid_otp: '请更新 TOTP 资料',
        invalid_totp: '请更新 TOTP 资料', invalid_mfa: '请更新验证资料', needs_credentials: '请补齐登录资料',
        credentials_missing: '请补齐登录资料', login_required: '请检查登录资料或补充账号验证',
        email_verification_required: '需要邮箱验证', phone_verification_required: '需要手机验证',
        identity_mismatch: '生图身份待核对', binding_conflict: '生图身份已关联其他账号',
        plan_unconfirmed: '个人套餐待复核', plan_missing: '个人套餐待复核', plan_conflict: '两边套餐待复核',
        payment_required: '个人套餐待复核', subscription_expired: '个人套餐待复核', deactivated_workspace: '工作区待复核',
        quota_unknown: '图片额度未知', quota_exhausted: '图片额度已用完', paid_plan: '已确认付费套餐',
        plan_paid: '已确认付费套餐', operator_pause: '管理员已暂停供应', operator_remove: '管理员已登记移除',
        official_terminal: '官方账号已停用或删除', source_deleted: '已清理 AUTH 主档',
        upstream_401: '生图授权已失效', token_revoked: '生图授权已撤销', invalid_grant: '生图授权已失效',
        upstream_429: '上游请求限流', upstream_timeout: '上游请求超时', upstream_5xx: '上游服务暂不可用',
        invalid_client: '生图授权配置待检查', target_instance_mismatch: '生图服务实例待核对',
        integration_error: '生图连接配置待检查'
    };
    const conflicts = {
        request_key_conflict: '请求与原回执不匹配，请核对账号进度。',
        image_supply_unconfigured: '生图服务尚未配置。',
        image_supply_paused: '生图供应当前暂停，请查看设置。',
        binding_conflict: '生图身份已关联其他账号，请先核对。',
        version_changed: '账号状态已更新，请刷新后重新选择。',
        action_conflict: '当前生图操作与账号状态冲突，请刷新后核对。',
        not_configured: '生图服务尚未配置。',
        supply_paused: '生图供应当前暂停，请查看设置。'
    };
    const actionMessages = {
        enroll: '后台将使用已保存的登录资料授权这个账号。',
        retry: '后台将继续当前生图任务。请先解决页面显示的原因。',
        pause: '暂停此账号的新生图任务。正在生成的任务可以收尾。',
        resume: '后台将重新授权这个账号。验收通过后恢复供应。',
        remove: '这个账号将移出生图池并清除生图凭据。AUTH 主档仍可查阅。'
    };
    const validNumber = value => Number.isSafeInteger(value) && value >= 0;
    const own = (object, key) => Object.hasOwn(object, key);
    const isOpen = () => location.hash === '#free-accounts' && !document.hidden;
    const isFreeView = () => ui.View.value !== 'bindings' && ui.View.value !== 'backfill';
    const formatDate = value => value && Number.isFinite(Date.parse(value))
        ? new Date(value).toLocaleString('zh-CN', {timeZone: 'Asia/Shanghai', dateStyle: 'short', timeStyle: 'short'}) : '暂无记录';
    const selected = new Map();
    let settings, settingsFresh = false, settingsSaving = false, settingsRead, listRead, listFresh = false;
    let opening = false, sending = false, page = 1, pages = 1, rows = [], timer, searchTimer, lastHash = location.hash;
    let pending = null;
    let overview = null, showUnbound = false, quotaSort = '';
    const shortDate = new Intl.DateTimeFormat('zh-CN', {timeZone: 'Asia/Shanghai', month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', hourCycle: 'h23'});

    function snapshot(row, action) {
        const sourceVersion = row.source_version ?? row.credential_version;
        const revision = row.image_supply?.revision ?? 0;
        if (!validNumber(row.account_id) || row.account_id === 0 || !validNumber(sourceVersion) || !validNumber(revision)) return null;
        return {account_id: row.account_id, action, expected_revision: revision, expected_source_version: sourceVersion};
    }

    function canAct(row, action) {
        const supply = row.image_supply;
        return (!supply || own(states, supply.state)) && Array.isArray(row.image_actions) && row.image_actions.includes(action) &&
            (!supply?.stale || ['pause', 'remove'].includes(action)) && !!snapshot(row, action);
    }

    function storedRequest(value) {
        if (!value || typeof value.request_key !== 'string' || !/^[A-Za-z0-9_.-]{1,128}$/.test(value.request_key) ||
            !own(actionLabels, value.action) || !validNumber(value.account_id) || value.account_id === 0 ||
            !validNumber(value.expected_revision) || !validNumber(value.expected_source_version)) return null;
        const {request_key, account_id, action, expected_revision, expected_source_version} = value;
        return {request_key, account_id, action, expected_revision, expected_source_version};
    }

    try {
        const saved = JSON.parse(sessionStorage.getItem(storageKey) || 'null');
        if (saved?.remaining?.length && saved.remaining.length <= 100 && saved.remaining.every(storedRequest) &&
            validNumber(saved.accepted) && validNumber(saved.conflicts) && validNumber(saved.rejected)) {
            pending = {remaining: saved.remaining.map(storedRequest), accepted: saved.accepted, conflicts: saved.conflicts,
                rejected: saved.rejected, uncertain: saved.uncertain === true};
        }
    } catch (_) { /* Pending requests still work in memory if storage is unavailable. */ }

    function persist() {
        try {
            if (pending?.remaining.length) sessionStorage.setItem(storageKey, JSON.stringify(pending));
            else sessionStorage.removeItem(storageKey);
        } catch (_) { /* Keep the original request in memory. */ }
    }

    function progress(batch) {
        ui.Progress.hidden = !batch;
        if (!batch) return;
        ui.Progress.textContent = `已登记 ${batch.accepted} 项 · 仍待核对或提交 ${batch.remaining.length} 项 · 状态冲突 ${batch.conflicts} 项` +
            (batch.rejected ? ` · 未接受 ${batch.rejected} 项` : '');
    }

    function controls() {
        const busy = opening || sending || !!pending;
        ui.Enabled.checked = settings?.enabled === true;
        ui.Enabled.disabled = settingsSaving || !settingsFresh || !settings || (!settings.configured && !settings.enabled);
        ui.EnabledState.textContent = settings ? (settings.enabled ? '已开启' : '已关闭') : '待核对';
        ui.Retry.hidden = !pending;
        ui.Retry.disabled = sending;
        ui.Retry.textContent = pending?.uncertain ? '重试原提交' : '继续提交剩余账号';
        const eligible = rows.filter(row => canAct(row, 'backfill'));
        const pageSelection = rows.filter(row => selected.has(row.account_id)).length;
        ui.Selection.textContent = `已选 ${selected.size}（本页 ${pageSelection}）`;
        ui.SelectPage.checked = eligible.length > 0 && eligible.every(row => selected.has(row.account_id));
        ui.SelectPage.disabled = !listFresh || busy || !eligible.length;
        ui.Clear.disabled = busy || !selected.size;
        ui.Submit.disabled = !listFresh || busy || !selected.size;
        ui.Prev.disabled = !listFresh || page <= 1;
        ui.Next.disabled = !listFresh || page >= pages;
        for (const button of document.querySelectorAll('[data-image-supply-action]')) button.disabled = !button.imageActionAvailable();
        for (const checkbox of ui.Rows.querySelectorAll('[data-image-supply-select]')) checkbox.disabled = busy || !listFresh;
    }

    function showSettings() {
        const labels = [];
        if (!settings) labels.push('生图供应设置暂不可用');
        else {
            if (!settings.configured) labels.push('生图服务尚未配置');
            if (settings.paused_reason) labels.push((own(reasons, settings.paused_reason) && reasons[settings.paused_reason]) || '自动生图接入暂停，等待核对');
            labels.push('最近同步 ' + formatDate(settings.last_reconciled_at));
        }
        if (!settingsFresh && settings) labels.push('设置可能过期');
        ui.Settings.textContent = labels.join(' · ');
        controls();
    }

    function settingsValid(data) {
        return typeof data?.enabled === 'boolean' && typeof data.configured === 'boolean' && validNumber(data.revision);
    }

    function fetchJSON(path, options = {}) {
        return window.adminFetch(base + path, {cache: 'no-store', signal: AbortSignal.timeout(15000), ...options,
            headers: {Accept: 'application/json', ...options.headers}});
    }

    async function loadSettings() {
        if (!isOpen() || settingsSaving) return;
        settingsRead?.abort();
        const read = new AbortController();
        settingsRead = read;
        const deadline = setTimeout(() => read.abort(), 15000);
        try {
            const response = await fetchJSON('settings', {signal: read.signal});
            if (!response.ok) throw Error();
            const data = await response.json();
            if (settingsRead !== read || !isOpen()) return;
            if (!settingsValid(data)) throw Error();
            settings = data;
            settingsFresh = true;
            showSettings();
        } catch (_) {
            if (settingsRead === read && isOpen()) {
                settingsFresh = false;
                showSettings();
            }
        } finally {
            clearTimeout(deadline);
        }
    }

    async function saveSettings() {
        const enabled = ui.Enabled.checked;
        const before = settings;
        if (!before || !settingsFresh || settingsSaving || enabled === before.enabled) return showSettings();
        settingsSaving = true;
        controls();
        settingsRead?.abort();
        settingsRead = null;
        const title = enabled ? '启用自动供应' : '关闭自动供应';
        try {
            if (!await confirmAction({title, confirmLabel: title, message: enabled
                ? '启用后，新确认降为 Free 的账号可自动接入，授权失效的受管账号会自动重新登录。历史账号请在存量接入中选择。'
                : '关闭后暂停自动接入和重新登录。已可生图的账号可以继续使用，移除任务继续处理。'})) return;
            const response = await fetchJSON('settings', {method: 'PUT', headers: {'Content-Type': 'application/json'},
                body: JSON.stringify({enabled, expected_revision: before.revision})});
            if (response.status === 409) {
                ui.Notice.textContent = '设置已更新，请核对当前设置。';
                return;
            }
            const data = await response.json();
            if (!response.ok || !settingsValid(data) || data.enabled !== enabled) throw Error();
            settings = data;
            ui.Notice.textContent = enabled ? '已启用自动供应。' : '已关闭自动供应。';
        } catch (_) {
            ui.Notice.textContent = '设置结果待核对，正在重新读取当前状态。';
        } finally {
            settingsSaving = false;
            showSettings();
            ui.Enabled.focus({preventScroll: true});
            await loadSettings();
        }
    }

    function detail(text) {
        const node = document.createElement('p');
        node.className = 'history-meta';
        node.textContent = text;
        return node;
    }

    function statusLabel(row) {
        if (!row.image_supply) return '未接入';
        const state = row.image_supply.state;
        return own(states, state) ? states[state] : '状态待核对';
    }

    function element(tag, className, text) {
        const node = document.createElement(tag);
        if (className) node.className = className;
        if (text !== undefined) node.textContent = text;
        return node;
    }

    function switchView(view) {
        ui.View.value = view;
        ui.Search.value = '';
        ui.View.dispatchEvent(new Event('change'));
        ui.View.focus();
    }

    function showDirectory(unbound) {
        showUnbound = unbound;
        ui.BoundTab.setAttribute('aria-pressed', String(!unbound));
        ui.UnboundTab.setAttribute('aria-pressed', String(unbound));
        ui.Pending.hidden = !unbound;
        ui.ListBody.hidden = unbound;
        ui.Total.hidden = unbound;
        ui.Scale.hidden = unbound;
    }

    function drawOverview(data) {
        overview = data || null;
        ui.ReadyCount.textContent = data?.free_ready ?? '—';
        ui.FreeCount.textContent = data?.free_available ?? '—';
        ui.BoundCount.textContent = data?.bindings ?? '—';
        ui.BoundLabel.textContent = data && data.ready !== data.bindings ? '供应记录' : '已接入';
        ui.UnboundCount.textContent = data?.free_unbound ?? '—';
        ui.TotalValue.textContent = !data ? '—' : data.quota_unknown
            ? (data.ready === data.quota_unknown ? '未知' : data.quota_remaining + '（已知）') : data.quota_remaining;
        ui.Total.title = data ? ('可生图账号的已知剩余额度合计，' + data.quota_unknown + ' 个账号额度未知') : '';
        ui.Scale.textContent = data?.quota_max > 0 ? '横条按剩余额度对比，本组最高 ' + data.quota_max + '。' : '';
        ui.ReasonLink.textContent = data ? '查看 ' + data.free_unbound + ' 个未接入账号的原因 →' : '查看未接入原因 →';
        ui.ReasonLink.disabled = !data;
        ui.Legend.replaceChildren();
        ui.Matrix.replaceChildren();
        ui.Pending.replaceChildren();
        if (!data) return;

        const groups = [
            ['ready', '可生图', data.free_ready],
            ['backfill', '可批量接入', data.backfill],
            ['manual', '需逐号接入', data.first_free + data.unknown],
            ['other', '其他供应状态', data.free_bound_other],
            ['other', '待补资料或配置', data.needs_credentials + data.unconfigured]
        ];
        const cells = Math.min(63, data.free_available);
        let cumulative = 0, drawn = 0;
        for (const [tone, label, count] of groups) {
            if (!count) continue;
            const entry = element('span');
            entry.dataset.tone = tone;
            entry.append(element('i'), element('span', '', label), element('b', '', count));
            ui.Legend.append(entry);
            cumulative += count;
            const end = Math.round(cells * cumulative / data.free_available);
            for (; drawn < end; drawn++) {
                const cell = element('i');
                cell.dataset.tone = tone;
                ui.Matrix.append(cell);
            }
        }
        const reasons = [
            [data.backfill, '历史付费转 Free', '已有降级记录，可在「存量接入」中批量选择。', '查看存量接入', 'backfill'],
            [data.first_free, '首次记录即为 Free', '可在 Free 账号列表中逐号选择「接入生图」。', '查看 Free 账号', 'free'],
            [data.unknown, '付费历史未确认', '当前套餐已确认是 Free，可从账号详情逐号接入。', '查看 Free 账号', 'free'],
            [data.needs_credentials, '缺少登录资料', '请在账号详情中补齐登录资料。', '查看 Free 账号', 'free'],
            [data.unconfigured, '生图服务尚未配置', '配置生图服务后可接入。']
        ];
        for (const [count, title, description, action, view] of reasons) {
            if (!count) continue;
            const group = element('div', 'supply-group');
            const icon = element('span', 'supply-group-icon');
            icon.setAttribute('aria-hidden', 'true');
            const body = element('div');
            body.append(element('h3', '', title), element('p', '', description));
            if (view) {
                const button = element('button', 'supply-link', action + ' →');
                button.type = 'button';
                button.addEventListener('click', () => switchView(view));
                body.append(button);
            }
            const number = element('strong', '', count);
            number.append(element('small', '', ' 个'));
            group.append(icon, body, number);
            ui.Pending.append(group);
        }
        if (!data.free_unbound) ui.Pending.append(detail('当前可用 Free 账号均已有供应记录。'));
    }

    function bindingSummary(row) {
        const supply = row.image_supply || {};
        const summary = element('summary', 'supply-row');
        const identity = element('span', 'supply-identity');
        const avatar = element('span', 'supply-avatar', row.email?.charAt(0).toUpperCase() || '#');
        avatar.setAttribute('aria-hidden', 'true');
        const who = element('span', 'supply-who');
        who.append(element('b', '', row.email || '主档已清理'), element('small', '', 'ID ' + row.account_id));
        identity.append(avatar, who);
        const state = element('span', 'supply-state', statusLabel(row));
        state.dataset.tone = supply.state === 'ready' ? 'ready' : ['reauth_required', 'review_required'].includes(supply.state) ? 'danger'
            : ['queued', 'validating', 'quota_wait', 'retry_wait', 'logging_in', 'delivering', 'recovering'].includes(supply.state) ? 'wait' : 'neutral';
        const quota = element('span', 'supply-quota');
        quota.dataset.label = '剩余额度';
        const meter = element('span', 'supply-meter');
        const known = validNumber(supply.quota_remaining);
        if (known && validNumber(overview?.quota_max)) {
            const track = element('span', 'supply-track');
            track.setAttribute('aria-hidden', 'true');
            const fill = element('span', 'supply-fill');
            fill.style.width = (overview.quota_max > 0 ? Math.min(100, supply.quota_remaining / overview.quota_max * 100) : 0) + '%';
            track.append(fill);
            meter.append(track);
        }
        meter.append(element('b', '', known ? supply.quota_remaining : '未知'));
        quota.append(meter);
        summary.append(identity, state, quota);
        for (const [label, value] of [['预计重置', supply.quota_reset_at], ['最近检查', supply.checked_at]]) {
            const time = element('span', 'supply-date', value && Number.isFinite(Date.parse(value)) ? shortDate.format(new Date(value)) : '未知');
            time.dataset.label = label;
            if (label === '最近检查' && supply.stale) time.append(element('small', '', ' · 可能过期'));
            summary.append(time);
        }
        return summary;
    }

    function accountContent(row, format, readable) {
        const children = [detail('生图供应 · ' + statusLabel(row))];
        const supply = row.image_supply;
        if (supply) {
            const quota = validNumber(supply.quota_remaining) ? String(supply.quota_remaining) : '未知';
            children.push(detail('剩余额度 ' + quota + (supply.quota_reset_at ? ' · 预计重置 ' + format(supply.quota_reset_at) : '')));
            children.push(detail('最近生图检查 ' + format(supply.checked_at) +
                (supply.stale ? ' · 状态可能过期 · 上次更新 ' + format(supply.updated_at) : '') +
                (supply.next_retry_at ? ' · 下次重试 ' + format(supply.next_retry_at) : '')));
            if (supply.reason && ['review_required', 'reauth_required', 'retry_wait', 'paused', 'removed', 'removing', 'quota_wait'].includes(supply.state)) {
                children.push(detail(own(reasons, supply.reason) ? reasons[supply.reason] : '请核对当前账号状态。'));
            }
        }
        const actions = Object.keys(actionMessages).filter(action => Array.isArray(row.image_actions) && row.image_actions.includes(action));
        if (!actions.length) return children;
        const toolbar = document.createElement('div');
        toolbar.className = 'history-toolbar image-supply-actions';
        for (const action of actions) {
            const button = document.createElement('button');
            button.type = 'button';
            button.className = 'btn-secondary';
            button.textContent = actionLabels[action];
            button.dataset.imageSupplyAction = action;
            button.imageActionAvailable = () => isOpen() && readable() && canAct(row, action) && !opening && !sending && !pending;
            button.disabled = !button.imageActionAvailable();
            button.addEventListener('click', () => {
                if (!button.imageActionAvailable()) return;
                return prepare([snapshot(row, action)], {title: actionLabels[action], confirmLabel: actionLabels[action],
                    message: `账号 ${row.account_id}。` + actionMessages[action], danger: action === 'remove'}, button);
            });
            toolbar.append(button);
        }
        children.push(toolbar);
        return children;
    }

    function backfillChoice(row) {
        const label = document.createElement('label');
        const box = document.createElement('input');
        const text = document.createElement('span');
        box.type = 'checkbox';
        box.dataset.imageSupplySelect = String(row.account_id);
        box.checked = selected.has(row.account_id);
        text.textContent = ' 选择账号 ' + row.account_id;
        box.addEventListener('change', () => {
            if (!listFresh || opening || sending || pending) {
                box.checked = selected.has(row.account_id);
                return;
            }
            choose([row], box.checked);
            box.checked = selected.has(row.account_id);
        });
        label.append(box, text);
        return label;
    }

    function choose(visibleRows, checked) {
        const eligible = visibleRows.filter(row => canAct(row, 'backfill'));
        if (checked && new Set([...selected.keys(), ...eligible.map(row => row.account_id)]).size > 100) {
            ui.Notice.textContent = '每次最多选择 100 个账号。';
        } else {
            for (const row of eligible) {
                if (!checked) selected.delete(row.account_id);
                else if (!selected.has(row.account_id)) selected.set(row.account_id, snapshot(row, 'backfill'));
            }
        }
        for (const box of ui.Rows.querySelectorAll('[data-image-supply-select]')) box.checked = selected.has(Number(box.dataset.imageSupplySelect));
        controls();
    }

    function renderRows(expanded, focusID) {
        const backfill = ui.View.value === 'backfill';
        const items = rows.map(row => {
            const item = document.createElement('details');
            const summary = backfill ? element('summary', '', (row.email || '账号 ' + row.account_id) + ' · ' + statusLabel(row)) : bindingSummary(row);
            item.open = expanded.has(row.account_id);
            item.dataset.imageSupplyId = String(row.account_id);
            item.append(summary, detail('账号 ID ' + row.account_id), ...accountContent(row, formatDate, () => listFresh && !isFreeView()));
            if (backfill) item.append(canAct(row, 'backfill') ? backfillChoice(row) : detail('当前无法接入，请查看账号状态。'));
            return item;
        });
        ui.Rows.replaceChildren(...items);
        if (focusID) items.find(item => item.dataset.imageSupplyId === focusID)?.querySelector('summary')?.focus({preventScroll: true});
        controls();
    }

    async function loadList() {
        listRead?.abort();
        if (!isOpen() || isFreeView()) return;
        const read = new AbortController();
        listRead = read;
        listFresh = false;
        controls();
        const deadline = setTimeout(() => read.abort(), 15000);
        const view = ui.View.value;
        const query = new URLSearchParams({view, page: String(page), page_size: ui.PageSize.value, q: ui.Search.value.trim()});
        if (view === 'bindings' && quotaSort) query.set('sort', quotaSort);
        try {
            const response = await fetchJSON('accounts?' + query, {signal: read.signal});
            if (!response.ok) throw Error();
            const data = await response.json();
            if (listRead !== read || !isOpen() || ui.View.value !== view) return;
            if (!validNumber(data?.total) || !Array.isArray(data.rows) ||
                !data.rows.every(row => validNumber(row?.account_id) && row.account_id > 0)) throw Error();
            pages = Math.max(1, Math.ceil(data.total / Number(ui.PageSize.value)));
            if (page > pages) {
                page = pages;
                return loadList();
            }
            const expanded = new Set(Array.from(ui.Rows.querySelectorAll('details[open]'), node => Number(node.dataset.imageSupplyId)));
            const focusID = document.activeElement?.closest?.('[data-image-supply-id]')?.dataset.imageSupplyId;
            rows = data.rows;
            if (view === 'bindings') drawOverview(data.overview);
            for (const row of rows) if (selected.has(row.account_id) && !canAct(row, 'backfill')) selected.delete(row.account_id);
            listFresh = true;
            ui.PageInfo.textContent = `第 ${page} / ${pages} 页 · ${data.total} 个账号`;
            ui.ListNotice.textContent = (!showUnbound && !rows.length ? '没有符合条件的账号。' : '') + '清单更新时间 ' + formatDate(data.as_of);
            renderRows(expanded, focusID);
        } catch (_) {
            if (listRead === read && isOpen() && ui.View.value === view) {
                listFresh = false;
                ui.ListNotice.textContent = '清单读取失败，请刷新后重试。';
                controls();
            }
        } finally {
            clearTimeout(deadline);
        }
    }

    async function sendPending() {
        if (!pending || sending || !isOpen()) return;
        const batch = pending;
        sending = true;
        controls();
        try {
            while (batch.remaining.length && isOpen()) {
                const request = batch.remaining[0];
                batch.uncertain = true;
                persist();
                const response = await fetchJSON('actions', {method: 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify(request)});
                const data = await response.json();
                if (response.status === 409) {
                    batch.conflicts++;
                    ui.Notice.textContent = own(conflicts, data?.code) ? conflicts[data.code] : '账号状态已更新，请刷新后重新选择。';
                } else if ([400, 403, 404, 413, 415, 422].includes(response.status)) {
                    batch.rejected++;
                    ui.Notice.textContent = '请求未被接受，请刷新并核对账号状态。';
                } else if ([200, 202].includes(response.status) && data?.account_id === request.account_id &&
                    typeof data.operation_id === 'string' && data.operation_id && data.image_supply && Array.isArray(data.image_actions)) {
                    batch.accepted++;
                } else throw Error();
                batch.remaining.shift();
                batch.uncertain = false;
                persist();
                progress(batch);
            }
            if (!batch.remaining.length) {
                pending = null;
                if (!batch.conflicts && !batch.rejected) ui.Notice.textContent = '操作已登记，后台继续处理。';
            }
        } catch (_) {
            ui.Notice.textContent = '提交结果待核对。重试会沿用原请求。';
        } finally {
            sending = false;
            controls();
            if (isOpen()) {
                if (isFreeView()) document.dispatchEvent(new Event('auth-free-image-supply-refresh'));
                else await loadList();
            }
        }
    }

    async function prepare(snapshots, confirmation, trigger) {
        if (opening || sending || pending || !isOpen() || !snapshots.length) return;
        opening = true;
        controls();
        let accepted = false;
        try {
            accepted = await confirmAction(confirmation);
            if (!accepted) return;
            pending = {remaining: snapshots.map(request => ({...request, request_key: crypto.randomUUID()})),
                accepted: 0, conflicts: 0, rejected: 0, uncertain: false};
            selected.clear();
            ui.Notice.textContent = '';
            persist();
            progress(pending);
        } finally {
            opening = false;
            controls();
            if (!accepted && isOpen() && trigger?.isConnected && !trigger.disabled) trigger.focus({preventScroll: true});
        }
        await sendPending();
    }

    function resetList(delay = 0, clearSelection = false) {
        listRead?.abort();
        listRead = null;
        listFresh = false;
        page = 1;
        if (clearSelection) {
            selected.clear();
            rows = [];
            ui.Rows.replaceChildren();
            ui.PageInfo.textContent = '';
            ui.ListNotice.textContent = '';
        }
        controls();
        clearTimeout(searchTimer);
        searchTimer = setTimeout(loadList, delay);
    }

    function refresh() {
        clearTimeout(timer);
        if (!isOpen()) {
            listRead?.abort();
            settingsRead?.abort();
            listRead = settingsRead = null;
            listFresh = settingsFresh = false;
            controls();
            return;
        }
        void loadSettings();
        if (!isFreeView()) void loadList();
        timer = setTimeout(refresh, 60000);
    }

    function navigate() {
        if (location.hash === lastHash) return;
        lastHash = location.hash;
        refresh();
    }

    window.freeImageSupply = {accountContent, isFreeView, controls};
    ui.Enabled.addEventListener('change', saveSettings);
    function setView() {
        const bindings = ui.View.value === 'bindings';
        document.getElementById('freePanel').dataset.supplyView = ui.View.value;
        document.getElementById('freeTitle').textContent = bindings ? '生图供应' : isFreeView() ? 'Free 账号' : '存量接入';
        (bindings ? ui.CardSetting : ui.ToolbarSetting).append(ui.Toggle, ui.Settings);
        planContent.hidden = !isFreeView();
        ui.List.hidden = isFreeView();
        ui.Backfill.hidden = ui.View.value !== 'backfill';
        ui.Overview.hidden = ui.DirectoryHead.hidden = ui.ColumnHead.hidden = !bindings;
        showDirectory(false);
        ui.Scale.hidden = !bindings;
        drawOverview(null);
    }
    ui.View.addEventListener('change', () => {
        setView();
        resetList(0, true);
        if (isFreeView()) document.dispatchEvent(new Event('auth-free-image-supply-refresh'));
    });
    ui.BoundTab.addEventListener('click', () => showDirectory(false));
    ui.UnboundTab.addEventListener('click', () => showDirectory(true));
    ui.ReasonLink.addEventListener('click', () => { showDirectory(true); ui.UnboundTab.focus(); });
    ui.Sort.addEventListener('click', () => {
        quotaSort = quotaSort === 'quota_desc' ? 'quota_asc' : 'quota_desc';
        ui.Sort.textContent = quotaSort === 'quota_desc' ? '剩余额度 ↓' : '剩余额度 ↑';
        ui.Sort.setAttribute('aria-label', quotaSort === 'quota_desc' ? '剩余额度从高到低，再次点击从低到高' : '剩余额度从低到高，再次点击从高到低');
        resetList();
    });
    ui.Search.addEventListener('input', () => resetList(250));
    ui.PageSize.addEventListener('change', () => resetList());
    ui.Prev.addEventListener('click', () => { if (!ui.Prev.disabled) { page--; return loadList(); } });
    ui.Next.addEventListener('click', () => { if (!ui.Next.disabled) { page++; return loadList(); } });
    ui.SelectPage.addEventListener('change', () => { if (!ui.SelectPage.disabled) choose(rows, ui.SelectPage.checked); });
    ui.Clear.addEventListener('click', () => { if (!ui.Clear.disabled) { selected.clear(); choose(rows, false); } });
    ui.Submit.addEventListener('click', () => {
        if (!ui.Submit.disabled) return prepare([...selected.values()], {title: '接入所选账号', confirmLabel: '开始接入',
            message: `为 ${selected.size} 个账号登记生图接入。已登记账号会在后台授权。`}, ui.Submit);
    });
    ui.Retry.addEventListener('click', sendPending);
    document.getElementById('freeRefresh').addEventListener('click', refresh);
    window.addEventListener('hashchange', navigate);
    window.addEventListener('popstate', navigate);
    document.addEventListener('auth-tab-changed', navigate);
    document.addEventListener('visibilitychange', refresh);
    document.addEventListener('auth-free-credentials-saved', loadList);
    document.addEventListener('auth-free-record-unavailable', loadList);
    if (pending) {
        progress(pending);
        ui.Notice.textContent = '还有待核对的账号，请继续原提交。';
    }
    setView();
    controls();
    refresh();
})();
