(() => {
    'use strict';

    const $ = id => document.getElementById(id);
    const input = $('accountsInput'), grid = $('statusGrid'), startButton = $('startBtn'), stopButton = $('stopBtn');
    const retryButton = $('retryFailedBtn'), exportButton = $('exportBtn'), notice = $('imageBatchNotice');
    const image = $('loginTargetImage'), codex = $('loginTargetCodex');
    const host = window.imageBatchHost;
    if (!host || !image) return;

    const endpoint = '/api/image-supply/login-requests';
    const storageKey = 'auth-image-login-pending';
    const operationPattern = /^[a-zA-Z0-9_.:-]{1,128}$/;
    const requestPattern = /^image-login-[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;
    const dispositions = {accepted: '已受理', already_bound: '已在生图池', already_running: '已有任务处理中'};
    const outcomes = {unknown: '', installed: '接入完成', paused: '暂停已确认', removed: '移除已确认',
        validation_failed: '验收未通过', superseded_unconfirmed: '原操作已被替代，结果待核对'};
    const phases = {login: ['等待网页登录', '正在网页登录'], apply: ['等待交付', '正在交付'],
        verify: ['待核对生图验收', '正在核对生图验收'], review: ['等待复核', '正在复核']};
    const taskStates = new Set(['queued', 'running', 'retry_wait', 'review_required', 'done', 'canceled', 'superseded_pending', 'superseded']);
    const requiredActions = {none: '', edit_credentials: '需要更新登录资料', review_identity: '请核对生图身份',
        review_plan: '请核对个人套餐', view_supply: '请查看生图供应', repair_configuration: '请检查生图管理配置'};
    const errors = {invalid_request: '请求格式有误，请修正本行后重新提交。', request_too_large: '本行请求超过大小限制。',
        unsupported_media_type: '请求格式不受支持。', method_not_allowed: '请求方式不受支持。',
        request_key_conflict: '请求编号与原提交不匹配，请核对原结果。', version_changed: '账号状态已更新，本次重试未登记。',
        credentials_review_required: '提交资料与主档不一致，请先核对资料。', account_busy: '账号正在处理，稍后核对。',
        action_conflict: '账号当前不允许此操作，请查看生图供应。', account_terminal: '账号已停用、删除或被人工退役。',
        image_supply_paused: '生图供应暂停，已停止继续提交。', not_configured: '尚未配置生图供应，已停止继续提交。',
        image_supply_unavailable: '生图供应暂不可用，已停止继续提交。'};
    const bindingStates = window.imageSupplyLabels?.states || {};
    const observationKinds = new Set(['auth_invalid', 'official_terminal', 'workspace_issue', 'plan_unconfirmed', 'plan_paid',
        'identity_conflict', 'rate_limit', 'transient', 'integration_error', 'unknown_error']);
    const temporaryObservations = new Set(['rate_limit', 'transient', 'integration_error']);
    const categories = {success: 'successCount', linked: 'imageLinkedCount', failed: 'failedCount', pending: 'pendingCount', stopped: 'stoppedCount', checking: 'checkingCount'};
    const own = (object, key) => Object.hasOwn(object, key);
    const uint = value => Number.isSafeInteger(value) && value >= 0;
    const operationID = value => typeof value === 'string' && operationPattern.test(value) ? value : null;
    const date = value => typeof value === 'string' && Number.isFinite(Date.parse(value)) ? value : null;
    const dateText = value => value ? new Date(value).toLocaleString('zh-CN', {timeZone: 'Asia/Shanghai', hour12: false}) : '';
    const safeEmail = value => typeof value === 'string' && /^[a-z0-9._%+-]+@[a-z0-9.-]+\.[a-z]{2,}$/i.test(value) ? value : null;
    const reason = code => window.imageSupplyLabels?.diagnostic(code) || (code ? '原因待核实' : '原因未记录');
    const known = (value, list) => own(list, value) ? value : null;
    let rows = [], generation = 0, busy = false, stopping = false, activeSubmit, activeQuery, timer;
    let sessionStopped = false, storageAvailable = true, imageNotice = '';
    const nodes = new Map();

    function newKey() {
        if (typeof crypto.randomUUID === 'function') return `image-login-${crypto.randomUUID()}`;
        const bytes = crypto.getRandomValues(new Uint8Array(16));
        bytes[6] = bytes[6] & 15 | 64;
        bytes[8] = bytes[8] & 63 | 128;
        const hex = Array.from(bytes, byte => byte.toString(16).padStart(2, '0')).join('');
        return `image-login-${hex.slice(0,8)}-${hex.slice(8,12)}-${hex.slice(12,16)}-${hex.slice(16,20)}-${hex.slice(20)}`;
    }

    function persist() {
        const saved = rows.filter(row => row.key && row.track).map(row => ({request_key: row.key, line: row.line,
            account_id: row.receipt?.account_id || row.accountID || null, operation_id: row.receipt?.operation_id || row.operationID || null,
            expected_operation_id: row.expected?.expected_operation_id || null, expected_revision: row.expected?.expected_revision ?? null}));
        try {
            if (saved.length) sessionStorage.setItem(storageKey, JSON.stringify({target: 'image', rows: saved}));
            else sessionStorage.removeItem(storageKey);
        } catch (_) { storageAvailable = false; }
    }

    function restore() {
        try {
            const saved = JSON.parse(sessionStorage.getItem(storageKey) || 'null');
            if (saved?.target !== 'image' || !Array.isArray(saved.rows)) return;
            const seen = new Set();
            for (const value of saved.rows) {
                if (!requestPattern.test(value?.request_key) || !uint(value.line) || !value.line || seen.has(value.request_key)) continue;
                seen.add(value.request_key);
                rows.push({line: value.line, key: value.request_key, track: true, state: 'uncertain',
                    accountID: uint(value.account_id) ? value.account_id : null, operationID: operationID(value.operation_id),
                    expected: operationID(value.expected_operation_id) && uint(value.expected_revision) ?
                        {expected_operation_id: value.expected_operation_id, expected_revision: value.expected_revision} : null});
            }
            if (rows.length) {
                image.checked = true;
                codex.checked = false;
                imageNotice = '已恢复上次请求，正在核对回执。';
            }
        } catch (_) { storageAvailable = false; }
    }

    function readReceipt(raw, key, accountID, savedOperationID) {
        if (!raw || key && raw.request_key !== key || !uint(raw.account_id) || raw.account_id < 1 ||
            accountID && raw.account_id !== accountID || !operationID(raw.operation_id) ||
            savedOperationID && raw.operation_id !== savedOperationID) return null;
        const receipt = {account_id: raw.account_id, email: safeEmail(raw.email), operation_id: raw.operation_id,
            disposition: known(raw.disposition, dispositions), enrollment_source: raw.enrollment_source === 'direct_image' ? 'direct_image' : raw.enrollment_source === 'auth_free' ? 'auth_free' : null,
            task_state: taskStates.has(raw.task_state) ? raw.task_state : null, task_phase: known(raw.task_phase, phases),
            task_reason: raw.task_reason ? reason(raw.task_reason) : null, operation_outcome: known(raw.operation_outcome, outcomes),
            operation_reason: raw.operation_reason ? reason(raw.operation_reason) : null,
            relation: ['current', 'superseded'].includes(raw.relation) ? raw.relation : null,
            binding_operation_id: operationID(raw.binding_operation_id), superseded_by_operation_id: operationID(raw.superseded_by_operation_id),
            binding_state: known(raw.binding_state, bindingStates), binding_unknown: Boolean(raw.binding_state && !own(bindingStates, raw.binding_state)),
            required_action: known(raw.required_action, requiredActions), observation_kind: observationKinds.has(raw.observation_kind) ? raw.observation_kind : null,
            observation_code: raw.observation_code ? reason(raw.observation_code) : null, stale: raw.stale === true, retry_allowed: raw.retry_allowed === true};
        for (const name of ['managed_revision', 'control_revision', 'binding_managed_revision', 'accepted_revision', 'quota_remaining']) {
            receipt[name] = uint(raw[name]) ? raw[name] : null;
        }
        for (const name of ['operation_observed_at', 'checked_at', 'quota_reset_at', 'next_retry_at', 'next_check_at']) receipt[name] = date(raw[name]);
        if ((key && !receipt.disposition) || !receipt.operation_outcome || !receipt.relation || !receipt.task_state || !receipt.required_action ||
            receipt.binding_unknown || raw.task_phase && !receipt.task_phase || raw.observation_kind && !receipt.observation_kind) receipt.unknown = true;
        return receipt;
    }

    function operationText(row) {
        const r = row.receipt;
        if (!r) {
            if (row.state === 'uncertain' && row.notFound && !row.lookupFailed && row.errorCode !== 'request_key_conflict') {
                return '本次查询未见回执，可沿原请求继续';
            }
            return row.message || ({pending: '等待提交', sending: '正在登记', canceled: '已取消提交',
                uncertain: '待核对原请求', failed: '未登记'})[row.state];
        }
        let detail = outcomes[r.operation_outcome];
        if (!detail) {
            const phase = phases[r.task_phase];
            if (r.unknown) detail = '结果待核对';
            else if (r.relation === 'superseded') detail = '原操作已被替代，结果待核对';
            else if (r.task_state === 'review_required') detail = `需处理 · ${r.task_reason || '原因未记录'}`;
            else if (r.task_state === 'retry_wait') detail = ['等待重试', r.task_reason, r.next_retry_at && dateText(r.next_retry_at)].filter(Boolean).join(' · ');
            else if (r.task_phase === 'verify' && r.binding_operation_id === r.operation_id && r.accepted_revision === r.managed_revision) detail = '目标已接收，待验收';
            else if (r.task_state === 'canceled') detail = '任务已取消';
            else detail = phase && ['queued','running'].includes(r.task_state) ? phase[r.task_state === 'queued' ? 0 : 1] : '结果待核对';
        }
        return [dispositions[r.disposition], detail, r.operation_id, r.managed_revision !== null ? `版本 ${r.managed_revision}` : null,
            r.operation_reason, r.operation_observed_at && dateText(r.operation_observed_at),
            r.relation === 'superseded' && r.operation_outcome === 'installed' ? '后续操作已替代' : null,
            r.superseded_by_operation_id && `替代操作 ${r.superseded_by_operation_id}`].filter(Boolean).join(' · ');
    }

    function availability(r) {
        if (r?.binding_state === 'quota_wait' && temporaryObservations.has(r.observation_kind)) return 'deferred';
        if (r?.binding_state === 'quota_wait' && r.quota_remaining === 0) return 'waiting';
        if (r?.binding_state === 'ready' && r.quota_remaining > 0) return 'ready';
        return null;
    }

    function currentText(r) {
        if (!r) return '尚未取得生图状态';
        const state = {deferred: '暂缓使用', waiting: '已接入，等待额度', ready: '可生图'}[availability(r)] ||
            (r.binding_unknown ? '状态待核对' : r.binding_state === 'ready' ? '待核验' : bindingStates[r.binding_state] || '待核验');
        return [r.binding_managed_revision > r.accepted_revision && '新意图待目标确认', state,
            r.binding_operation_id && `目标操作 ${r.binding_operation_id}`, `剩余额度 ${r.quota_remaining ?? '未知'}`,
            r.quota_reset_at && `重置 ${dateText(r.quota_reset_at)}`, r.observation_code,
            r.checked_at && `检查 ${dateText(r.checked_at)}`, r.next_check_at && `下次检查 ${dateText(r.next_check_at)}`,
            r.stale && '状态可能过期'].filter(Boolean).join(' · ');
    }

    function category(row) {
        if (row.state === 'uncertain' || row.lookupFailed) return 'checking';
        if (row.state === 'canceled') return 'stopped';
        if (row.state === 'failed') return 'failed';
        const r = row.receipt;
        if (!r) return 'pending';
        if (r.unknown) return 'checking';
        if (r.operation_outcome === 'installed') return r.disposition === 'accepted' ? 'success' : 'linked';
        if (['paused', 'removed'].includes(r.operation_outcome) || r.task_state === 'canceled') return 'stopped';
        if (r.operation_outcome === 'validation_failed' || r.task_state === 'review_required') return 'failed';
        if (r.relation === 'superseded') return 'checking';
        if (r.disposition === 'already_bound') return 'linked';
        if (!['queued', 'running', 'retry_wait'].includes(r.task_state)) return 'checking';
        return 'pending';
    }

    function rowActions(row) {
        const r = row.receipt;
        const replay = row.track && row.state === 'uncertain' && row.notFound && !row.lookupFailed && row.errorCode !== 'request_key_conflict';
        const editable = r && !r.unknown && r.relation === 'current' && r.required_action === 'edit_credentials';
        return {retry: row.state === 'received' && r && !r.unknown && r.relation === 'current' && r.retry_allowed && !row.lookupFailed,
            replay, submit: row.state === 'canceled' || row.edited,
            edit: (editable && !row.lookupFailed) || row.errorCode === 'credentials_review_required' && (row.current?.account_id || row.accountID),
            supply: Boolean(r?.account_id || row.current?.account_id || row.accountID)};
    }

    function createRow(row) {
        const line = document.createElement('div');
        line.className = 'status-item image-batch-row';
        line.innerHTML = '<div class="status-email"></div><div class="status-message" data-image-operation></div>' +
            '<div class="status-message" data-image-current></div><div class="status-message" data-image-details></div>' +
            '<div class="status-actions"></div>';
        const toolbar = line.querySelector('.status-actions');
        const actions = Object.fromEntries(Object.entries({retry: '重试', replay: '继续原请求', submit: '提交本行', edit: '更新资料', supply: '查看生图供应'}).map(([name, title]) => {
            const button = document.createElement('button');
            button.type = 'button';
            button.className = 'btn-secondary';
            button.textContent = title;
            button.addEventListener('click', () => operate(row, name, button));
            toolbar.append(button);
            return [name, button];
        }));
        return {line, actions, name: line.querySelector('.status-email'), operation: line.querySelector('[data-image-operation]'),
            current: line.querySelector('[data-image-current]'), details: line.querySelector('[data-image-details]')};
    }

    function setText(node, value) { if (node.textContent !== value) node.textContent = value; }
    function render() {
        const disabled = busy || host.busy() || sessionStopped;
        for (const radio of document.querySelectorAll('#loginTarget input')) radio.disabled = busy || host.busy();
        if (!image.checked) return;
        if (grid.dataset.signature !== 'image') {
            grid.replaceChildren();
            nodes.clear();
            grid.dataset.signature = 'image';
        }
        if (!rows.length && !grid.childElementCount) grid.innerHTML = '<div class="empty-state"><p>粘贴账号，点击「开始生图登录」</p></div>';
        if (rows.length && !nodes.size) grid.replaceChildren();
        const totals = Object.fromEntries(Object.keys(categories).map(name => [name, 0]));
        const currentTotals = {ready: 0, waiting: 0, deferred: 0};
        for (const row of rows) {
            if (!nodes.has(row)) {
                const node = createRow(row);
                nodes.set(row, node);
                grid.append(node.line);
            }
            const node = nodes.get(row), r = row.receipt, current = row.current || r;
            const count = category(row);
            totals[count]++;
            const usable = availability(current);
            if (usable) currentTotals[usable]++;
            setText(node.name, [`第 ${row.line} 行`, row.email || r?.email || (row.accountID ? `账号 #${row.accountID}` : '')].filter(Boolean).join(' · '));
            setText(node.operation, '本次操作 · ' + operationText(row));
            setText(node.current, '当前账号状态 · ' + currentText(current));
            setText(node.details, [r && requiredActions[r.required_action], row.lookupFailed && `查询暂不可用${row.asOf ? ` · 上次核对 ${dateText(row.asOf)}` : ''}`,
                row.state === 'uncertain' && !row.password && '续交前请重新粘贴对应原行的相同资料',
                row.state === 'received' && row.message, row.repairNotice].filter(Boolean).join(' · '));
            const actions = rowActions(row);
            for (const [name, button] of Object.entries(node.actions)) {
                button.hidden = !actions[name];
                button.disabled = disabled && name !== 'supply';
            }
        }
        for (const [name, id] of Object.entries(categories)) setText($(id), String(totals[name]));
        setText($('totalCount'), String(rows.length));
        setText($('imageAvailability'), `当前状态 · 可生图 ${currentTotals.ready} · 等待额度 ${currentTotals.waiting} · 暂缓使用 ${currentTotals.deferred}`);
        setText($('successCountLabel'), '接入完成');
        setText($('stoppedCountLabel'), '已取消或停止');
        setText(startButton, busy ? '正在登记…' : '▶️ 开始生图登录');
        setText(stopButton, '停止继续提交');
        stopButton.title = '停止提交本批剩余请求，已受理的任务继续处理';
        stopButton.hidden = !busy;
        stopButton.disabled = !busy || stopping;
        startButton.disabled = disabled || rows.some(row => row.state === 'uncertain');
        retryButton.disabled = disabled || !rows.some(row => rowActions(row).retry);
        setText(retryButton, '重试可重试项');
        exportButton.disabled = !rows.length;
        setText(exportButton, '导出生图结果');
        const feedback = [imageNotice, !storageAvailable && '会话存储不可用，仅可在本页跟踪。'].filter(Boolean).join(' ');
        notice.hidden = !feedback;
        setText(notice, feedback);
    }

    function post(url, payload, signal) {
        return window.adminFetch(url, {method: 'POST', headers: {'Content-Type': 'application/json', Accept: 'application/json'},
            cache: 'no-store', body: JSON.stringify(payload), signal});
    }

    function pauseSession(status) {
        sessionStopped = true;
        stopping = true;
        if (status === 401) {
            input.value = '';
            rows.forEach(row => { row.password = row.totp = ''; });
        }
        imageNotice = status === 401 ? '管理会话需要重新登录，已停止继续提交。' : '页面请求被拒绝，已停止继续提交。';
    }

    async function submit(row) {
        row.track = true;
        row.state = 'sending';
        row.notFound = row.lookupFailed = false;
        row.errorCode = row.message = '';
        const controller = new AbortController();
        activeSubmit = controller;
        const deadline = setTimeout(() => controller.abort(), 30000);
        persist();
        render();
        try {
            const response = await post(endpoint, {request_key: row.key, email: row.email,
                password: row.password, totp_secret: row.totp, ...row.expected}, controller.signal);
            if ([401, 403].includes(response.status)) {
                row.state = 'uncertain';
                pauseSession(response.status);
                return;
            }
            const result = await response.json().catch(() => null);
            if (response.ok && result?.success === true && typeof result.replayed === 'boolean') {
                const receipt = readReceipt(result.receipt, row.key, row.accountID, row.operationID);
                if (!receipt) throw new Error('unconfirmed response');
                applyReceipt(row, receipt, date(new Date().toISOString()));
                row.message = result.replayed ? '已核对原请求' : '';
                return;
            }
            const code = result?.code;
            if (response.status >= 500) {
                row.state = 'uncertain';
                if (response.status === 503) {
                    stopping = true;
                    imageNotice = errors[code] || errors.image_supply_unavailable;
                }
                return;
            }
            if (!own(errors, code)) throw new Error('unconfirmed response');
            row.errorCode = code;
            row.message = errors[code];
            if (result.account_id > 0 && uint(result.account_id)) row.accountID = result.account_id;
            row.current = readReceipt(result.current, null, row.accountID);
            if (row.current && !row.current.email) row.current.email = row.email;
            if (code === 'account_busy' || code === 'request_key_conflict') {
                row.state = 'uncertain';
                const delay = Number(response.headers?.get('Retry-After')) || 2;
                row.lookupAfter = Date.now() + Math.max(1, Math.min(delay, 30)) * 1000;
                return;
            }
            row.track = false;
            row.state = 'failed';
            row.password = row.totp = '';
        } catch (_) {
            row.state = 'uncertain';
            row.message = '提交结果待核对。';
        } finally {
            clearTimeout(deadline);
            if (activeSubmit === controller) activeSubmit = null;
            persist();
            render();
        }
    }

    function applyReceipt(row, receipt, asOf) {
        row.receipt = receipt;
        row.current = null;
        row.accountID = receipt.account_id;
        row.operationID = receipt.operation_id;
        row.email = receipt.email;
        row.asOf = asOf;
        row.state = 'received';
        row.password = row.totp = '';
        row.lookupFailed = row.notFound = false;
        row.message = '';
    }

    const visible = () => image.checked && !document.hidden && !$('panel-login').hidden && !sessionStopped;
    function invalidateQuery() {
        generation++;
        activeQuery?.abort();
    }
    function schedule() {
        clearTimeout(timer);
        if (!visible() || !rows.some(row => row.track)) return;
        const active = rows.some(row => row.track && ['pending', 'checking'].includes(category(row)));
        timer = setTimeout(query, active ? 5000 : 60000);
    }

    async function query() {
        clearTimeout(timer);
        if (!visible() || activeQuery) return;
        const candidates = rows.filter(row => row.track && row.key && row.state !== 'sending' && !(row.lookupAfter > Date.now()));
        if (!candidates.length) { schedule(); return; }
        const revision = generation, controller = new AbortController();
        activeQuery = controller;
        try {
            for (let i = 0; i < candidates.length; i += 100) {
                const group = candidates.slice(i, i + 100).map(row => ({row, key: row.key}));
                const signal = AbortSignal.any([controller.signal, AbortSignal.timeout(15000)]);
                try {
                    const response = await post(endpoint + '/query', {request_keys: group.map(item => item.key)}, signal);
                    if (revision !== generation || controller.signal.aborted) break;
                    if ([401, 403].includes(response.status)) { pauseSession(response.status); activeSubmit?.abort(); break; }
                    const payload = await response.json().catch(() => null);
                    if (revision !== generation || controller.signal.aborted) break;
                    if (signal.aborted || !response.ok || payload?.success !== true || !date(payload.as_of) || payload.items?.length !== group.length) throw Error();
                    group.forEach(({row, key}, position) => {
                        if (row.key !== key || row.state === 'sending') return;
                        const item = payload.items[position];
                        const receipt = item?.request_key === key && item.found === true ? readReceipt(item.receipt, key, row.accountID, row.operationID) : null;
                        if (receipt) applyReceipt(row, receipt, payload.as_of);
                        else if (item?.request_key === key && item.found === false && item.receipt === null && !row.receipt) {
                            row.notFound = true;
                            row.lookupFailed = false;
                            row.asOf = payload.as_of;
                        } else row.lookupFailed = true;
                    });
                } catch (_) {
                    if (revision === generation) group.forEach(({row, key}) => { if (row.key === key) row.lookupFailed = true; });
                }
                if (controller.signal.aborted) break;
            }
        } finally {
            if (activeQuery === controller) activeQuery = null;
            if (revision === generation) { persist(); render(); }
            if (revision !== generation && visible()) void query(); else schedule();
        }
    }

    function credentialsFor(row, accounts) {
        if (row.password) return {email: row.email, password: row.password, totp: row.totp};
        const match = accounts.find(account => row.email ? account.email.toLowerCase() === row.email.toLowerCase() : account.lineNumber === row.line);
        return match ? {email: match.email.toLowerCase(), password: match.password, totp: match.totp_secret} : null;
    }

    async function run(queue) {
        if (!queue.length || busy || sessionStopped || host.busy()) return;
        busy = true;
        stopping = false;
        invalidateQuery();
        render();
        try {
            for (const {row, kind, credentials} of queue) {
                if (stopping) {
                    if (row.state === 'pending') row.state = 'canceled';
                    continue;
                }
                Object.assign(row, credentials);
                if (kind !== 'replay') {
                    row.expected = kind === 'retry' ? {expected_operation_id: row.receipt.operation_id, expected_revision: row.receipt.control_revision} : null;
                    row.key = newKey();
                    row.operationID = null;
                    row.receipt = row.current = null;
                    row.edited = false;
                }
                await submit(row);
            }
        } finally {
            busy = false;
            persist();
            render();
            void query();
        }
    }

    function start() {
        if (busy || sessionStopped || host.busy() || rows.some(row => row.state === 'uncertain')) return;
        const report = host.analyze();
        if (!report.accounts.length || report.errors.length || report.duplicates.length) {
            imageNotice = '请检查输入中的空行、格式错误或重复邮箱后再开始。';
            render();
            return;
        }
        grid.dataset.signature = '';
        imageNotice = '';
        rows = report.accounts.map(account => ({line: account.lineNumber, email: account.email.toLowerCase(), state: 'pending'}));
        return run(rows.map((row, index) => ({row, kind: 'submit', credentials: credentialsFor(row, [report.accounts[index]])})));
    }

    function stop() {
        if (!busy || stopping) return;
        stopping = true;
        imageNotice = '已停止继续提交，发出的请求会继续核对。';
        activeSubmit?.abort();
        render();
    }

    function runRows(selected, kind) {
        const report = host.analyze(), queue = [];
        if (report.errors.length || report.duplicates.length) {
            imageNotice = '输入有格式错误或重复邮箱，请修正后继续。';
            render();
            return;
        }
        for (const row of selected) {
            const credentials = credentialsFor(row, report.accounts);
            if (credentials) queue.push({row, kind, credentials});
        }
        imageNotice = queue.length < selected.length ? '请重新粘贴对应账号的资料后继续。' : '';
        render();
        return run(queue);
    }

    function operate(row, name, button) {
        if (button.disabled || !rowActions(row)[name]) return;
        const receipt = row.receipt || row.current;
        if (name === 'supply') {
            document.dispatchEvent(new CustomEvent('auth-open-image-supply', {detail: {query: receipt?.account_id || row.accountID || row.email}}));
        } else if (name === 'edit') {
            const account = receipt || {account_id: row.accountID, email: row.email};
            const canContinue = !account.unknown && account.relation === 'current' && account.required_action === 'edit_credentials' &&
                account.operation_id && uint(account.control_revision);
            host.edit(account, button, canContinue ? 'image' : 'none', row);
        } else return runRows([row], name);
    }

    function exportResults() {
        const items = rows.map(row => {
            const r = row.receipt || {}, current = row.current || r;
            return {line: row.line, request_key: row.key || null, account_id: r.account_id || row.accountID || null, email: r.email || row.email || null,
                operation_id: r.operation_id || null, disposition: r.disposition || null, operation_outcome: r.operation_outcome || null,
                relation: r.relation || null, operation_reason: r.operation_reason || null, task_reason: r.task_reason || null,
                operation_observed_at: r.operation_observed_at || null, binding_operation_id: current.binding_operation_id || null,
                binding_state: current.binding_state || null, observation_code: current.observation_code || null,
                quota_remaining: current.quota_remaining ?? null, checked_at: current.checked_at || null};
        });
        const blob = new Blob([JSON.stringify({type: 'image-login-results', version: 1, items}, null, 2)], {type: 'application/json'});
        const url = URL.createObjectURL(blob), link = document.createElement('a');
        link.href = url;
        link.download = `kkai-image-login-${Date.now()}.json`;
        link.click();
        URL.revokeObjectURL(url);
    }

    function changeTarget() {
        invalidateQuery();
        const selected = image.checked;
        for (const id of ['codexLoginOptions', 'codexDeliveryOptions', 'codexLoginAdvanced', 'importSub2Btn', 'batchImportStatus']) {
            const node = $(id);
            node.classList.toggle('image-target-hidden', selected);
        }
        $('imageBatchHint').hidden = !selected;
        $('imageLinkedStat').hidden = !selected;
        $('imageAvailability').hidden = !selected;
        if (selected) {
            host.resetStatusCache();
            render();
            void query();
        } else {
            notice.hidden = true;
            host.restore();
            schedule();
        }
    }
    function visibility() { invalidateQuery(); if (visible()) void query(); else clearTimeout(timer); }

    window.ImageBatchLogin = {start, stop, render, exportResults, retryFailed: () => runRows(rows.filter(row => rowActions(row).retry), 'retry')};
    image.addEventListener('change', changeTarget);
    codex.addEventListener('change', changeTarget);
    document.addEventListener('visibilitychange', visibility);
    document.addEventListener('auth-tab-changed', visibility);
    document.addEventListener('auth-admin-session-expired', () => {
        if (!image.checked && !rows.length) return;
        pauseSession(401);
        activeSubmit?.abort();
        visibility();
        render();
    });
    document.addEventListener('auth-image-credentials-saved', event => {
        const {row, target, state} = event.detail;
        if (rows.includes(row)) {
            row.password = row.totp = '';
            row.repairNotice = target === 'none' ? '资料已保存，可重新提交本行。' : state === 'image_waiting_receipt' ? '资料已保存，等待生图验收回执。' : '资料已保存，已登记生图续跑。';
            row.edited = target === 'none';
            row.errorCode = '';
        }
        render();
        void query();
    });
    restore();
    if (image.checked) changeTarget();
})();
