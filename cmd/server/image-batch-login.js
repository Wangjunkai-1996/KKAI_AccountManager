(() => {
    'use strict';

    const $ = id => document.getElementById(id);
    const input = $('accountsInput'), startButton = $('startBtn'), stopButton = $('stopBtn');
    const retryButton = $('retryFailedBtn'), exportButton = $('exportBtn'), notice = $('imageBatchNotice');
    const image = $('loginTargetImage'), codex = $('loginTargetCodex');
    const supplier = $('imageBatchSupplier');
    const host = window.imageBatchHost;
    if (!host || !image) return;

    const endpoint = '/api/image-supply/login-requests';
    const storageKey = 'auth-image-login-pending';
    const operationPattern = /^[a-zA-Z0-9_.:-]{1,128}$/;
    const requestPattern = /^image-login-[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;
    const dispositions = {accepted: '已受理', already_bound: '已在生图池', already_running: '已有任务处理中'};
    const outcomes = {unknown: '', applied: '接入写入已生效', installed: '接入完成', paused: '暂停已确认', removed: '移除已确认',
        validation_failed: '验收未通过', superseded_unconfirmed: '原操作已被替代，结果待核对'};
    const stageNames = {admission: '登记入队', login: '网页登录', apply: '交付生图', verify: '生图验收'};
    const browserNames = {browser: '启动浏览器', authorize: '打开授权页', email: '提交邮箱', password: '提交密码',
        mfa: '二次验证', oauth: '等待授权确认', consent: '确认授权', token: '获取登录令牌'};
    const stepStates = {done: '已完成', running: '进行中', waiting: '等待重试', failed: '失败',
        pending: '待开始', skipped: '未执行', unknown: '待核对'};
    const stepTones = {done: 'good', running: 'live', waiting: 'warn', failed: 'bad'};
    const groups = {success: ['接入完成', 'good'], failed: ['失败或废弃', 'bad'], stopped: ['已停止', 'neutral'],
        active: ['进行中', 'live'], retry: ['等待重试', 'warn'], checking: ['待核对', 'warn'], queued: ['等待提交', 'neutral']};
    const filterOrder = ['all', 'active', 'retry', 'success', 'failed', 'checking', 'queued', 'stopped'];
    const pageSize = 8;
    const phases = {login: ['等待网页登录', '正在网页登录'], apply: ['等待交付', '正在交付'],
        verify: ['待核对生图验收', '正在核对生图验收'], review: ['等待复核', '正在复核']};
    const taskStates = new Set(['queued', 'running', 'retry_wait', 'review_required', 'done', 'canceled', 'superseded_pending', 'superseded']);
    const requiredActions = {none: '', edit_credentials: '需要更新登录资料', review_identity: '请核对生图身份',
        review_plan: '请核对网页账号及生图能力', view_supply: '请查看生图供应', repair_configuration: '请检查生图管理配置'};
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
    const blocks = window.imageSupplyLabels?.quotaBlocks || {};
    const own = (object, key) => Object.hasOwn(object, key);
    const uint = value => Number.isSafeInteger(value) && value >= 0;
    const operationID = value => typeof value === 'string' && operationPattern.test(value) ? value : null;
    const date = value => typeof value === 'string' && Number.isFinite(Date.parse(value)) ? value : null;
    const dateText = value => value ? new Date(value).toLocaleString('zh-CN', {timeZone: 'Asia/Shanghai', hour12: false}) : '';
    const safeEmail = value => typeof value === 'string' && /^[a-z0-9._%+-]+@[a-z0-9.-]+\.[a-z]{2,}$/i.test(value) ? value : null;
    const reason = code => window.imageSupplyLabels?.diagnostic(code) || (code ? '原因待核实' : '原因未记录');
    const known = (value, list) => typeof value === 'string' && own(list, value) ? value : null;
    const compactTime = new Intl.DateTimeFormat('zh-CN', {timeZone: 'Asia/Shanghai', timeStyle: 'medium', hourCycle: 'h23'});
    const calendarDay = new Intl.DateTimeFormat('zh-CN', {timeZone: 'Asia/Shanghai', dateStyle: 'short'});
    const monotonicNow = () => window.performance?.now() ?? Date.now();
    let rows = [], generation = 0, busy = false, stopping = false, activeSubmit, activeQuery, timer;
    let sessionStopped = false, storageAvailable = true, imageNotice = '';
    let pollDelay = 0;
    let selected = null, filter = 'all', page = 0, progressVersion = 0, lastAsOf = null, clockTimer = null;
    let inputSummary = '', visibleRows = [], renderedRows = [], timelineSignature = '', modeActive = false;
    const tbody = $('imageBatchRows'), workspace = $('imageBatchWorkspace'), panel = $('panel-login');
    const search = $('imageBatchSearch'), intake = $('imageBatchIntake'), dialog = $('imageBatchStopDialog');
    const filters = new Map(), legend = new Map();

    function newKey() {
        if (typeof crypto.randomUUID === 'function') return `image-login-${crypto.randomUUID()}`;
        const bytes = crypto.getRandomValues(new Uint8Array(16));
        bytes[6] = bytes[6] & 15 | 64;
        bytes[8] = bytes[8] & 63 | 128;
        const hex = Array.from(bytes, byte => byte.toString(16).padStart(2, '0')).join('');
        return `image-login-${hex.slice(0,8)}-${hex.slice(8,12)}-${hex.slice(12,16)}-${hex.slice(16,20)}-${hex.slice(20)}`;
    }

    function persist() {
        const saved = rows.filter(row => row.key && row.track).map(row => ({request_key: row.key, line: row.line, supplier: row.supplier || undefined,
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
                    supplier: typeof value.supplier === 'string' ? value.supplier : '',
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

    function readReceipt(raw, key, accountID, savedOperationID, asOf) {
        if (!raw || key && raw.request_key !== key || !uint(raw.account_id) || raw.account_id < 1 ||
            accountID && raw.account_id !== accountID || !operationID(raw.operation_id) ||
            savedOperationID && raw.operation_id !== savedOperationID) return null;
        const receipt = {request_key: key, account_id: raw.account_id, email: safeEmail(raw.email), operation_id: raw.operation_id,
            supplier: typeof raw.supplier === 'string' ? raw.supplier : '',
            disposition: known(raw.disposition, dispositions), enrollment_source: raw.enrollment_source === 'direct_image' ? 'direct_image' : raw.enrollment_source === 'auth_free' ? 'auth_free' : null,
            task_state: taskStates.has(raw.task_state) ? raw.task_state : null, task_phase: known(raw.task_phase, phases),
            task_reason: raw.task_reason ? reason(raw.task_reason) : null, operation_outcome: known(raw.operation_outcome, outcomes),
            operation_reason: raw.operation_reason ? reason(raw.operation_reason) : null,
            relation: ['current', 'superseded'].includes(raw.relation) ? raw.relation : null,
            binding_operation_id: operationID(raw.binding_operation_id), superseded_by_operation_id: operationID(raw.superseded_by_operation_id),
            binding_state: known(raw.binding_state, bindingStates), binding_unknown: Boolean(raw.binding_state && !own(bindingStates, raw.binding_state)),
            required_action: known(raw.required_action, requiredActions), observation_kind: observationKinds.has(raw.observation_kind) ? raw.observation_kind : null,
            observation_code: raw.observation_code ? reason(raw.observation_code) : null, stale: raw.stale !== false, retry_allowed: raw.retry_allowed === true};
        receipt.block = own(raw, 'dispatch_block_reason') ? known(raw.dispatch_block_reason, blocks) || 'unknown' : null;
        receipt.unreported = window.imageSupplyLabels?.confirmedUnreported?.(raw, asOf) === true;
        receipt.schedulable = receipt.unreported || !own(raw, 'quota_mode') && (raw.schedulable === true ||
            !own(raw, 'schedulable') && !raw.observation_kind && !raw.observation_code);
        for (const name of ['managed_revision', 'control_revision', 'binding_managed_revision', 'accepted_revision', 'active_revision', 'quota_remaining']) {
            receipt[name] = uint(raw[name]) ? raw[name] : null;
        }
        receipt.quota_reset_at = window.imageSupplyQuota?.estimatedReset?.(raw, Date.parse(asOf));
        for (const name of ['operation_observed_at', 'checked_at', 'quota_checked_at', 'next_retry_at', 'next_check_at', 'quota_recheck_not_before']) receipt[name] = date(raw[name]);
        receipt.progress = readProgress(raw.login_progress);
        receipt.reviewStopped = raw.task_stopped === true && receipt.task_phase === 'review' && receipt.disposition === 'already_running' &&
            receipt.enrollment_source === 'auth_free' && raw.login_progress == null;
        receipt.invalidProgress = raw.login_progress != null && !receipt.progress ||
            own(raw, 'task_stopped') && raw.task_stopped !== false && !receipt.reviewStopped ||
            receipt.progress?.stopped && receipt.task_phase !== 'login';
        if (receipt.invalidProgress) receipt.progress = null;
        receipt.timeline = readTimeline(raw.timeline);
        if ((key && !receipt.disposition) || !receipt.operation_outcome || !receipt.relation || !receipt.task_state || !receipt.required_action ||
            receipt.binding_unknown || raw.task_phase && !receipt.task_phase || raw.observation_kind && !receipt.observation_kind) receipt.unknown = true;
        return receipt;
    }

    function readProgress(value) {
        if (!value || !['unknown', 'succeeded', 'failed'].includes(value.outcome)) return null;
        const optionalInt = (n, min) => n == null || uint(n) && n >= min;
        if (!optionalInt(value.browser_attempt, 1) || !optionalInt(value.challenge_failures, 0) ||
            value.browser_stage != null && !known(value.browser_stage, browserNames) ||
            value.observed_at != null && !date(value.observed_at)) return null;
        const snapshotTime = window.imageSupplyLabels?.snapshotTime;
        const raw = value.retirement;
        const retirement = raw && value.outcome === 'failed' && snapshotTime?.(raw.retired_at) &&
            ['pending', 'confirmed', 'unknown'].includes(raw.removal_state) &&
            (raw.removal_state !== 'confirmed' || snapshotTime(raw.removed_at)) ?
            {reason: typeof raw.reason_code === 'string' && reason(raw.reason_code),
                state: raw.removal_state, at: raw.retired_at, removedAt: date(raw.removed_at)} : null;
        if (own(value, 'stopped') && typeof value.stopped !== 'boolean' ||
            value.stopped && (value.outcome === 'succeeded' || value.removal != null || raw != null) ||
            raw != null && (!retirement || value.removal != null)) return null;
        let removal = null;
        if (own(value, 'removal')) {
            const state = value.removal?.state, at = value.removal?.removed_at;
            if (value.outcome !== 'failed') return null;
            if (state === 'confirmed' && snapshotTime?.(at)) removal = {state, at};
            else if (['pending', 'unconfirmed'].includes(state) && at === null) removal = {state};
            else removal = {state: 'unknown'};
        }
        return {outcome: value.outcome, stopped: value.stopped === true, removal, attempt: value.browser_attempt ?? null, stage: value.browser_stage ?? null,
            challenges: value.challenge_failures ?? null, challenge: value.reason_code === 'cloudflare_challenge',
            reason: typeof value.reason_code === 'string' && reason(value.reason_code), observedAt: date(value.observed_at), retirement};
    }

    function readTimeline(value) {
        if (!value || typeof value.steps !== 'object' || value.steps === null || Array.isArray(value.steps) ||
            !Array.isArray(value.browser_steps) || value.browser_steps.length > 16) return null;
        const readStep = step => step && known(step.state, stepStates) &&
            (step.observed_at == null || date(step.observed_at)) ?
            {state: step.state, at: date(step.observed_at), reason: typeof step.reason_code === 'string' && reason(step.reason_code)} : null;
        const steps = {};
        for (const name of Object.keys(stageNames)) {
            if (value.steps[name] == null) continue;
            const step = readStep(value.steps[name]);
            if (!step) return null;
            steps[name] = step;
        }
        const browser = [];
        for (const raw of value.browser_steps) {
            const step = readStep(raw);
            const stage = known(raw?.stage, browserNames);
            if (!step || !stage) return null;
            browser.push({...step, stage});
        }
        return {steps, browser};
    }

    function availability(r) {
        if (!r || r.stale || r.unknown || r.invalidProgress || r.block) return null;
        if (r?.binding_state === 'quota_wait' && temporaryObservations.has(r.observation_kind)) return 'deferred';
        if (r?.binding_state === 'quota_wait' && r.quota_remaining === 0) return 'waiting';
        if (r.binding_state === 'ready' && r.schedulable && (r.quota_remaining > 0 || r.unreported) && r.active_revision > 0 &&
            r.active_revision === r.accepted_revision && r.active_revision === r.binding_managed_revision &&
            (!r.observation_kind || r.observation_kind === 'transient') &&
            (r.relation !== 'current' || !readOnlyResult(r))) return 'ready';
        return null;
    }

    function readOnlyResult(r) {
        return r?.invalidProgress || r?.reviewStopped || r?.progress?.stopped || r?.progress?.retirement || r?.progress?.removal;
    }

    function category(row) {
        const r = row.receipt;
        if (r?.invalidProgress || r?.reviewStopped || r?.progress?.stopped && r.progress.outcome === 'unknown') return 'stopped';
        if (r?.progress?.outcome === 'failed') return 'failed';
        if (['applied', 'installed'].includes(r?.operation_outcome) || r?.disposition === 'already_bound' && !r.unknown) return 'success';
        if (row.state === 'failed' || r?.operation_outcome === 'validation_failed' ||
            r?.task_state === 'review_required') return 'failed';
        if (row.state === 'canceled' || ['paused', 'removed'].includes(r?.operation_outcome) || r?.task_state === 'canceled') return 'stopped';
        if (row.state === 'uncertain' || row.lookupFailed || r?.unknown || r?.relation === 'superseded') return 'checking';
        if (r?.task_state === 'retry_wait') return 'retry';
        if (row.state === 'sending' || ['queued', 'running'].includes(r?.task_state)) return 'active';
        return r ? 'checking' : 'queued';
    }

    function rowActions(row) {
        const r = row.receipt;
        if (readOnlyResult(r) || readOnlyResult(row.current)) return {};
        const replay = row.track && row.state === 'uncertain' && row.notFound && !row.lookupFailed && row.errorCode !== 'request_key_conflict';
        const editable = r && !r.unknown && r.relation === 'current' && r.required_action === 'edit_credentials';
        return {retry: row.state === 'received' && r && !r.unknown && r.task_state !== 'retry_wait' &&
                r.relation === 'current' && r.retry_allowed && !row.lookupFailed,
            replay, submit: row.state === 'canceled' || row.edited,
            edit: (editable && !row.lookupFailed) || row.errorCode === 'credentials_review_required' && (row.current?.account_id || row.accountID),
            supply: Boolean(r?.account_id || row.current?.account_id || row.accountID)};
    }

    function rowView(row, group) {
        const r = row.receipt;
        const current = row.current || r;
        const progress = r?.progress;
        const retirement = progress?.retirement;
        const [label, groupTone] = groups[group];
        let step = label, stepTone = groupTone;
        if (retirement) step = '已废弃';
        else if (r?.invalidProgress) step = '结果未知';
        else if (r?.reviewStopped) step = '核对已结束';
        else if (progress?.stopped) step = '已自动结束';
        else if (progress?.removal) step = {pending: '正在移出', confirmed: '已移出', unconfirmed: '无法确认移出', unknown: '移出待确认'}[progress.removal.state];
        else if (r?.operation_outcome === 'applied') step = outcomes.applied;
        else if (group === 'success') step = r.disposition === 'already_bound' ? '已在生图池' : '流程完成';
        else if (row.state === 'failed') step = '登记失败';
        else if (r?.operation_outcome === 'validation_failed') step = '验收未通过';
        else if (group === 'failed') step = progress?.outcome === 'failed' ? '登录失败' : '需处理';
        else if (group === 'stopped') step = row.state === 'canceled' ? '已停止提交' :
            r.operation_outcome === 'paused' ? '已暂停' : r.operation_outcome === 'removed' ? '已移出' : '任务已取消';
        else if (group === 'checking') step = '回执待核对';
        else if (group === 'retry') step = '等待自动重试';
        else if (row.state === 'sending') step = '正在登记';
        else if (r?.task_state === 'queued' && r.task_phase === 'login') step = '等待调度';
        else if (r && ['queued', 'running'].includes(r.task_state)) step = phases[r.task_phase]?.[r.task_state === 'queued' ? 0 : 1] || step;
        if (group === 'success') stepTone = 'neutral';

        let result = '尚无结论', resultTone = 'neutral';
        if (r?.invalidProgress) result = '结果未知';
        else if (r?.reviewStopped) result = '本次未登录';
        else if (progress?.stopped && progress.outcome === 'unknown') result = '登录结果未知';
        else if (progress?.outcome === 'failed') [result, resultTone] = ['登录失败', 'bad'];
        else if (r?.disposition === 'already_bound') result = '复用已有结果';
        else if (r?.disposition === 'already_running') result = '跟踪已有任务';
        else if (progress?.outcome === 'succeeded') [result, resultTone] = ['登录成功', 'good'];
        else if (['failed', 'canceled', 'pending'].includes(row.state)) result = '未开始';
        else if (!progress && ['success', 'failed', 'stopped'].includes(group)) result = '未记录';
        else if (group === 'checking') result = '结果待核对';

        const poolAvailability = !row.lookupFailed && availability(current);
        let pool = current ? bindingStates[current.binding_state] || '待核验' : '—', poolTone = 'neutral';
        if (retirement) {
            pool = {confirmed: '已废弃 · 已移出', pending: '已废弃 · 正在移出', unknown: '已废弃 · 移出待确认'}[retirement.state];
            poolTone = 'bad';
        } else if (current && (row.lookupFailed || current.stale)) pool = '待同步';
        else if (current?.block) pool = blocks[current.block] || '暂不可调度';
        else if (poolAvailability) {
            [pool, poolTone] = {deferred: ['暂缓使用', 'warn'], waiting: ['等待额度', 'warn'], ready: ['可调度', 'good']}[poolAvailability];
        } else if (['logging_in', 'ready', 'quota_wait'].includes(current?.binding_state) || current?.binding_unknown) pool = '待核验';
        else if (r?.relation === 'current' && r.operation_outcome === 'validation_failed') [pool, poolTone] = ['接入失败', 'bad'];
        else if (r?.relation === 'current' && r.task_phase === 'verify' && group === 'active') pool = '验收中';
        else if (r?.relation === 'current' && r.task_phase === 'apply' && group === 'active') pool = '待接入';
        return {step, stepTone, result, resultTone, pool, poolTone, poolAvailability};
    }

    function timelineFor(row) {
        const r = row.receipt;
        const p = r?.progress;
        const steps = {};
        const put = (name, state, at = null, why = null) => { steps[name] = {state, at, reason: why}; };
        if (r) put('admission', 'done');
        else if (row.state === 'failed') put('admission', 'failed');
        else if (row.state === 'canceled') put('admission', 'skipped');
        else put('admission', {sending: 'running', pending: 'pending'}[row.state] || 'unknown');
        if (p?.outcome === 'succeeded') put('login', 'done', p.observedAt);
        if (p?.outcome === 'failed') put('login', 'failed', p.observedAt, p.reason);
        if (r?.operation_outcome === 'installed' && r.disposition !== 'already_bound') {
            put('apply', 'done');
            put('verify', 'done', r.operation_observed_at);
        }
        if (r?.operation_outcome === 'validation_failed') {
            put('verify', 'failed', r.operation_observed_at, r.operation_reason);
        }
        if (r && r.relation === 'current' && own(stageNames, r.task_phase) && !steps[r.task_phase]) {
            const state = {running: 'running', retry_wait: 'waiting', queued: 'pending'}[r.task_state];
            if (state) put(r.task_phase, state, state === 'waiting' && r.task_phase === 'login' ? p?.observedAt : null);
        }
        if (r?.task_phase === 'verify' && r.binding_operation_id === r.operation_id && r.accepted_revision === r.managed_revision) {
            put('apply', 'done');
        }
        for (const name of Object.keys(stageNames)) {
            const detail = r?.timeline?.steps[name];
            const knownLoginOutcome = name === 'login' && ['succeeded', 'failed'].includes(p?.outcome);
            if (detail && (!knownLoginOutcome || detail.state === steps[name].state)) steps[name] = detail;
            if (!steps[name]) {
                let state = 'unknown';
                if (r?.disposition === 'already_bound' || ['failed', 'canceled'].includes(row.state) || p?.retirement && name !== 'login') state = 'skipped';
                else if (row.state === 'pending' || row.state === 'sending' ||
                    r?.relation === 'current' && r.task_phase === 'login' && ['queued', 'running', 'retry_wait'].includes(r.task_state) && name !== 'login') state = 'pending';
                put(name, state);
            }
        }
        if (r?.reviewStopped || p?.stopped || p?.removal || r?.invalidProgress) {
            put('login', r.reviewStopped ? 'skipped' : p?.outcome === 'failed' ? 'failed' : 'unknown', p?.observedAt, p?.reason);
            for (const stage of ['apply', 'verify']) put(stage, r.invalidProgress ? 'unknown' : 'skipped');
            return {steps, browser: r.reviewStopped || r.invalidProgress ? [] :
                (r.timeline?.browser || []).filter(step => ['done', 'failed'].includes(step.state))};
        }
        const browser = r?.timeline?.browser || (p?.stage && steps.login.state === 'running' ?
            [{stage: p.stage, state: 'running', at: p.observedAt}] : []);
        return {steps, browser};
    }

    function setText(node, value) {
        if (node.textContent !== value) node.textContent = value;
    }

    function setTone(node, text, tone) {
        setText(node, text);
        node.dataset.tone = tone;
    }

    function shortDate(value, reference) {
        if (!value) return '';
        if (reference && calendarDay.format(new Date(value)) === calendarDay.format(new Date(reference))) return compactTime.format(new Date(value));
        return dateText(value);
    }

    function createRow(row) {
        const line = document.createElement('tr');
        line.dataset.line = row.line;
        line.setAttribute('role', 'row');
        line.innerHTML = '<td class="ib-row-number"></td><td><button type="button" class="ib-account" data-image-account aria-controls="imageBatchDetail"></button></td>' +
            '<td><span class="ib-badge" data-image-step></span></td><td><span class="ib-badge ib-subtle" data-image-result></span></td>' +
            '<td><span class="ib-badge ib-subtle" data-image-pool></span></td>';
        const account = line.querySelector('[data-image-account]');
        const choose = event => {
            if (event.currentTarget === account) event.stopPropagation?.();
            selectRow(row, true);
        };
        account.addEventListener('click', choose);
        line.addEventListener('click', choose);
        return {line, account, number: line.querySelector('.ib-row-number'), step: line.querySelector('[data-image-step]'),
            result: line.querySelector('[data-image-result]'), pool: line.querySelector('[data-image-pool]')};
    }

    const names = {retry: '重试', replay: '继续原请求', submit: '提交本行', edit: '更新资料', supply: '查看生图供应'};
    const actions = new Map();
    function populateControls() {
        for (const name of filterOrder) {
            const button = document.createElement('button');
            button.type = 'button';
            button.dataset.imageFilter = name;
            button.addEventListener('click', () => { filter = name; page = 0; render(); });
            filters.set(name, button);
            $('imageBatchFilters').append(button);
        }
        for (const name of Object.keys(groups)) {
            const item = document.createElement('span');
            item.innerHTML = '<i aria-hidden="true"></i><span></span><b></b>';
            item.dataset.tone = groups[name][1];
            setText(item.querySelector('span'), groups[name][0]);
            legend.set(name, item.querySelector('b'));
            $('imageBatchLegend').append(item);
        }
        for (const [name, title] of Object.entries(names)) {
            const button = document.createElement('button');
            button.type = 'button';
            button.dataset.imageAction = name;
            button.hidden = true;
            setText(button, title);
            button.addEventListener('click', () => { if (selected) return operate(selected, name, button); });
            actions.set(name, button);
            $('imageBatchRowActions').append(button);
        }
    }

    function rowName(row) {
        return row.email || row.receipt?.email || (row.accountID ? '账号 #' + row.accountID : '待核对账号');
    }

    function selectRow(row, focus = false) {
        const needsDetail = selected !== row && row.track && row.key && !row.receipt?.timeline && progressVersion === 1;
        selected = row;
        render();
        if (needsDetail) schedule(true);
        if (focus && window.matchMedia?.('(max-width: 880px)').matches) {
            $('imageBatchDetail').scrollIntoView({block: 'start'});
            $('imageBatchDetailTitle').focus({preventScroll: true});
        }
    }

    function renderList(groupsByRow, counts) {
        const query = search.value.trim().toLowerCase().replace(/^#/, '');
        const matching = rows.filter(row => (filter === 'all' || groupsByRow.get(row) === filter) &&
            (!query || (/^\d+$/.test(query) ? row.line === Number(query) : rowName(row).toLowerCase().includes(query))));
        const pages = Math.max(1, Math.ceil(matching.length / pageSize));
        page = Math.min(page, pages - 1);
        const first = page * pageSize;
        visibleRows = matching.slice(first, first + pageSize);
        const selectionNotice = $('imageBatchSelectionNotice');
        selectionNotice.hidden = !selected || visibleRows.includes(selected);
        if (!selectionNotice.hidden) setText(selectionNotice, matching.includes(selected) ?
            '该账号不在当前页。' : '该账号不在当前筛选结果中。');
        for (const [name, button] of filters) {
            button.setAttribute('aria-pressed', String(filter === name));
            setText(button, (groups[name]?.[0] || '全部') + ' ' + (name === 'all' ? rows.length : counts[name]));
        }
        if (visibleRows.length !== renderedRows.length || visibleRows.some((row, i) => row !== renderedRows[i]) || !tbody.childElementCount) {
            const prior = new Map(renderedRows.map(row => [row, row.card]));
            for (const row of visibleRows) row.card = prior.get(row) || createRow(row);
            const focused = document.activeElement;
            const old = renderedRows.find(row => row.card?.account === focused);
            if (!visibleRows.length) {
                tbody.innerHTML = matching.length || rows.length ?
                    '<tr><td class="ib-empty" colspan="5">没有符合条件的账号。可更换关键词或筛选。</td></tr>' :
                    '<tr><td class="ib-empty" colspan="5">粘贴账号，点击「开始生图登录」。</td></tr>';
            } else tbody.replaceChildren(...visibleRows.map(row => row.card.line));
            for (const row of renderedRows) if (!visibleRows.includes(row)) delete row.card;
            renderedRows = visibleRows.slice();
            if (old) (old.card?.account || search).focus?.({preventScroll: true});
        }
        for (const row of visibleRows) {
            const {line, account, number, step, result, pool} = row.card;
            const view = rowView(row, groupsByRow.get(row));
            if (selected === row) line.setAttribute('data-selected', '');
            else line.removeAttribute('data-selected');
            account.setAttribute('aria-pressed', String(selected === row));
            account.title = rowName(row);
            setText(account, rowName(row));
            setText(number, '#' + String(row.line).padStart(3, '0'));
            setTone(step, view.step, view.stepTone);
            setTone(result, view.result, view.resultTone);
            setTone(pool, view.pool, view.poolTone);
        }
        setText($('imageBatchRange'), matching.length ? '显示 ' + (first + 1) + '–' + (first + visibleRows.length) + '，共 ' + matching.length + ' 个' : '0 个账号');
        setText($('imageBatchPage'), (page + 1) + ' / ' + pages);
        $('imageBatchPrev').disabled = page === 0;
        $('imageBatchNext').disabled = page === pages - 1;
    }

    function countdown() {
        clearTimeout(clockTimer);
        clockTimer = null;
        const count = $('imageBatchCountdown'), retryTime = $('imageBatchRetryTime');
        const row = selected;
        const r = row?.receipt;
        count.hidden = true;
        if (readOnlyResult(r) || r?.task_state !== 'retry_wait' || r.relation !== 'current') {
            setText(retryTime, '');
            return;
        }
        if (!r.next_retry_at) {
            setText(retryTime, '重试时间待确认');
            return;
        }
        const retryAt = '预计 ' + shortDate(r.next_retry_at, row.asOf) + '（北京时间）';
        setText(retryTime, retryAt + '自动重试');
        if (!row.asOf || !visible()) return;
        const seconds = Math.max(0, Math.ceil((Date.parse(r.next_retry_at) - Date.parse(row.asOf) - (monotonicNow() - row.receivedAt)) / 1000));
        if (!seconds) {
            setText(retryTime, retryAt + '。已到重试时间，等待后台领取。');
            return;
        }
        count.hidden = false;
        setText(count, String(Math.floor(seconds / 60)).padStart(2, '0') + ':' + String(seconds % 60).padStart(2, '0'));
        clockTimer = setTimeout(countdown, 1000);
    }

    function renderTimeline(row) {
        const r = row.receipt;
        const timeline = timelineFor(row);
        const signature = JSON.stringify([row.line, timeline, row.asOf && calendarDay.format(new Date(row.asOf)), r?.progress?.attempt]);
        if (signature === timelineSignature) return;
        timelineSignature = signature;
        const nodes = Object.entries(stageNames).map(([name, title]) => {
            const step = timeline.steps[name];
            const li = document.createElement('li');
            li.dataset.tone = stepTones[step.state] || 'neutral';
            li.dataset.state = step.state;
            li.innerHTML = '<span class="ib-step-icon" aria-hidden="true"></span><div><div class="ib-step-name"></div>' +
                '<div class="ib-step-note" hidden></div></div><span class="ib-step-state"></span>';
            setText(li.querySelector('.ib-step-name'), title);
            setText(li.querySelector('.ib-step-state'), stepStates[step.state]);
            const note = li.querySelector('.ib-step-note');
            const details = [shortDate(step.at, row.asOf), step.reason,
                name === 'login' && r?.progress?.attempt && '第 ' + r.progress.attempt + ' 次尝试'].filter(Boolean);
            note.hidden = !details.length;
            setText(note, details.join(' · '));
            if (name === 'login' && timeline.browser.length) {
                const list = document.createElement('ol');
                list.className = 'ib-substeps';
                list.setAttribute('aria-label', '网页登录步骤');
                for (const item of timeline.browser) {
                    const substep = document.createElement('li');
                    substep.innerHTML = '<span></span><span></span>';
                    setText(substep.querySelector('span:first-child'), browserNames[item.stage]);
                    setTone(substep.querySelector('span:last-child'), stepStates[item.state], stepTones[item.state] || 'neutral');
                    list.append(substep);
                }
                li.querySelector('div').append(list);
            }
            return li;
        });
        $('imageBatchTimeline').replaceChildren(...nodes);
    }

    function renderDetail(disabled) {
        const row = selected;
        $('imageBatchDetailEmpty').hidden = Boolean(row);
        $('imageBatchDetailBody').hidden = !row;
        if (!row) {
            setText($('imageBatchDetailEmail'), '');
            setText($('imageBatchDetailLine'), '');
            clearTimeout(clockTimer);
            clockTimer = null;
            return;
        }
        const group = category(row), view = rowView(row, group), r = row.receipt, current = row.current || r;
        const p = r?.progress, retire = p?.retirement;
        setText($('imageBatchDetailEmail'), rowName(row));
        setText($('imageBatchDetailLine'), '第 ' + row.line + ' 行');
        $('imageBatchDetailNotice').dataset.tone = view.poolTone === 'good' && group === 'success' ? 'good' : view.stepTone;
        setText($('imageBatchDetailState'), retire ? '账号已废弃' : view.step);
        let why = row.message || r?.task_reason || r?.operation_reason || requiredActions[r?.required_action] || '';
        if (retire) {
            const lead = p.challenge && p.challenges >= 2 ? '同一任务两次遇到 Cloudflare 安全验证。' : (retire.reason || p.reason || '登录失败。');
            why = lead + '凭据已清除。' + {confirmed: '已移出生图号池。', pending: '正在移出生图号池。', unknown: '移出状态待确认。'}[retire.state];
        } else if (r?.invalidProgress) {
            why = '结果未知';
        } else if (readOnlyResult(r)) {
            why = p?.reason || r.task_reason || r.operation_reason || '';
            if (p?.removal?.at) why += ' · 移出确认于 ' + dateText(p.removal.at) + '（北京时间）';
        } else if (group === 'retry' && p?.challenge && p.challenges) {
            why = '第 ' + p.challenges + ' 次遇到 Cloudflare 安全验证。';
        } else if (group === 'success' && view.poolAvailability) {
            why = view.poolAvailability === 'deferred' ? current.observation_code || '当前暂缓使用。' :
                current.unreported ? window.imageSupplyLabels.unreportedLabel : '剩余额度 ' + current.quota_remaining + ' 张。' +
                (current.quota_remaining === 0 && current.quota_reset_at ? '预计 ' + shortDate(current.quota_reset_at, row.asOf) + '（北京时间）恢复额度。' : '');
        } else if (group === 'checking' && !why) why = '正在核对原请求回执。';
        const locked = readOnlyResult(r) || readOnlyResult(row.current);
        setText($('imageBatchDetailReason'), [why, !locked && requiredActions[r?.required_action],
            row.state === 'uncertain' && row.notFound && !row.lookupFailed && !row.password && '续交前请重新粘贴对应原行的相同资料。',
            !locked && row.repairNotice].filter((value, i, all) => value && all.indexOf(value) === i).join(' '));
        const freshness = row.lookupFailed ? '查询暂不可用' : current?.stale ? '状态可能过期' : '';
        $('imageBatchDetailFreshness').hidden = !freshness;
        setText($('imageBatchDetailFreshness'), freshness + (freshness && row.asOf ? ' · 上次快照 ' + dateText(row.asOf) + '（北京时间）' : ''));
        setTone($('imageBatchLoginResult'), view.result, view.resultTone);
        setTone($('imageBatchPoolState'), view.pool, view.poolTone);
        const supplierName = r?.supplier || row.supplier || '';
        $('imageBatchSupplierResult').hidden = !supplierName;
        setText($('imageBatchSupplierName'), supplierName);
        const allowed = rowActions(row);
        for (const [name, action] of actions) {
            action.hidden = !allowed[name];
            action.disabled = disabled && name !== 'supply';
        }
        $('imageBatchRowActions').hidden = !Object.values(allowed).some(Boolean);
        const nextCheck = Date.parse(current?.next_check_at), earliest = Date.parse(current?.quota_recheck_not_before);
        const asOf = Date.parse(row.asOf);
        const check = nextCheck > asOf && !(earliest > nextCheck) ? '计划检查 ' + dateText(current.next_check_at) :
            earliest > asOf ? '最早可复核 ' + dateText(current.quota_recheck_not_before) : '';
        setText($('imageBatchTechnical'), [
            r?.operation_id && '本次操作 ' + r.operation_id,
            r?.managed_revision != null && '版本 ' + r.managed_revision,
            r?.superseded_by_operation_id && '替代操作 ' + r.superseded_by_operation_id,
            current?.binding_operation_id && '当前号池操作 ' + current.binding_operation_id,
            current && (view.poolAvailability ? '剩余额度 ' : '上次额度 ') + (current.quota_remaining ?? '未知'),
            current?.quota_checked_at && '上次额度检查 ' + dateText(current.quota_checked_at),
            current?.checked_at && '最近生图检查 ' + dateText(current.checked_at),
            current && !current.stale && !row.lookupFailed && check,
            row.asOf && '快照 ' + dateText(row.asOf) + '（北京时间）'
        ].filter(Boolean).join('\n') || '暂无技术信息');
        renderTimeline(row);
        countdown();
    }

    function render() {
        const disabled = busy || host.busy() || sessionStopped;
        for (const radio of document.querySelectorAll('#loginTarget input')) radio.disabled = busy || host.busy();
        if (!image.checked) return;
        const counts = Object.fromEntries(Object.keys(groups).map(name => [name, 0]));
        const groupsByRow = new Map();
        for (const row of rows) {
            const categoryName = category(row);
            counts[categoryName]++;
            groupsByRow.set(row, categoryName);
        }
        if (!selected || !groupsByRow.has(selected)) {
            selected = rows.find(row => ['active', 'retry', 'checking'].includes(groupsByRow.get(row))) || rows[0] || null;
        }
        const finished = counts.success + counts.failed + counts.stopped;
        const total = rows.length;
        setText($('imageBatchProcessed'), String(finished));
        setText($('imageBatchTotal'), String(total));
        const progress = $('imageBatchProgress');
        progress.setAttribute('aria-valuemin', '0');
        progress.setAttribute('aria-valuemax', String(total || 1));
        progress.setAttribute('aria-valuenow', String(finished));
        progress.setAttribute('aria-valuetext', finished + ' 个已结束，共 ' + total + ' 个账号');
        for (const name of ['Success', 'Failed', 'Stopped']) {
            $('imageBatchProgress' + name).style.width = (total ? 100 * counts[name.toLowerCase()] / total : 0) + '%';
        }
        for (const [name, node] of legend) setText(node, String(counts[name]));
        const live = counts.active + counts.retry + counts.checking;
        const activeStatus = busy ? (stopping ? '正在停止提交' : '运行中') : live ? '后台处理中' : counts.queued ? '等待提交' : total ? '本批已结束' : '待开始';
        setTone($('imageBatchStatus'), activeStatus, busy || live ? 'live' : 'neutral');
        setText($('imageBatchUpdated'), lastAsOf ? '快照 ' + shortDate(lastAsOf, new Date().toISOString()) + ' · 北京时间' : '');
        setText($('imageBatchInputSummary'), inputSummary || '批量输入与登录目标');
        supplier.disabled = busy;
        setText(startButton, busy ? '正在登记…' : '开始生图登录');
        setText(stopButton, '停止继续提交');
        stopButton.title = '停止提交本批剩余请求，已受理的任务继续处理';
        stopButton.hidden = !busy;
        stopButton.disabled = !busy || stopping;
        startButton.hidden = busy;
        startButton.disabled = disabled || rows.some(row => row.state === 'uncertain');
        retryButton.hidden = !rows.some(row => rowActions(row).retry);
        retryButton.disabled = disabled || retryButton.hidden;
        setText(retryButton, '重试可重试项');
        exportButton.disabled = !total;
        setText(exportButton, '导出结果');
        const feedback = [imageNotice, !storageAvailable && '会话存储不可用，仅可在本页跟踪。'].filter(Boolean).join(' ');
        notice.hidden = !feedback;
        setText(notice, feedback);
        renderList(groupsByRow, counts);
        renderDetail(disabled);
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
            rows.forEach(row => { row.password = row.totp = row.email_code_url = ''; });
        }
        imageNotice = status === 401 ? '管理会话需要重新登录，已停止继续提交。' : '页面请求被拒绝，已停止继续提交。';
    }

    async function submit(row) {
        row.track = true;
        row.writeRevision = (row.writeRevision || 0) + 1;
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
                password: row.password, totp_secret: row.totp, email_code_url: row.email_code_url, supplier: row.supplier || undefined,
                ...row.expected}, controller.signal);
            if ([401, 403].includes(response.status)) {
                row.state = 'uncertain';
                pauseSession(response.status);
                return;
            }
            const result = await response.json().catch(() => null);
            if (response.ok && result?.success === true && typeof result.replayed === 'boolean') {
                const receipt = readReceipt(result.receipt, row.key, row.accountID, row.operationID);
                if (!receipt) throw new Error('unconfirmed response');
                applyReceipt(row, receipt, null);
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
            row.password = row.totp = row.email_code_url = '';
        } catch (_) {
            row.state = 'uncertain';
            row.message = '提交结果待核对。';
        } finally {
            clearTimeout(deadline);
            if (activeSubmit === controller) activeSubmit = null;
            persist();
            render();
            schedule();
        }
    }

    function applyReceipt(row, receipt, asOf) {
        const previous = row.receipt;
        if (previous?.request_key && previous.request_key === receipt.request_key && previous.operation_id === receipt.operation_id) {
            if (previous.managed_revision != null && previous.managed_revision !== receipt.managed_revision) {
                row.lookupFailed = true;
                return;
            }
            if (previous.reviewStopped || previous.progress?.stopped || previous.progress?.removal?.state === 'confirmed' ||
                previous.progress?.retirement?.state === 'confirmed') {
                receipt.progress = previous.progress;
                receipt.reviewStopped = previous.reviewStopped;
                receipt.invalidProgress = false;
            } else if (['succeeded', 'failed'].includes(previous.progress?.outcome)) {
                if (!receipt.progress || receipt.progress.outcome !== previous.progress.outcome) {
                    receipt.progress = previous.progress;
                    if (previous.progress.retirement) receipt.invalidProgress = false;
                } else if (receipt.progress.outcome === 'failed') {
                    if (previous.progress.retirement && !receipt.progress.retirement ||
                        previous.progress.removal && !receipt.progress.removal) receipt.progress = previous.progress;
                }
            }
        }
        row.receipt = receipt;
        row.current = null;
        row.accountID = receipt.account_id;
        row.operationID = receipt.operation_id;
        row.email = receipt.email;
        if (row.asOf !== asOf || row.receivedAt == null) row.receivedAt = monotonicNow();
        row.asOf = asOf;
        if (asOf && (!lastAsOf || Date.parse(asOf) > Date.parse(lastAsOf))) lastAsOf = asOf;
        row.state = 'received';
        row.password = row.totp = row.email_code_url = '';
        row.lookupFailed = row.notFound = false;
        row.message = '';
    }

    const visible = () => image.checked && !document.hidden && !$('panel-login').hidden && !sessionStopped;
    function invalidateQuery() {
        generation++;
        clearTimeout(timer);
        timer = null;
        activeQuery?.abort();
    }

    function schedule(detailRequested = false) {
        if (!visible() || !rows.some(row => row.track && row.state !== 'sending')) return;
        const active = busy || detailRequested || rows.some(row => row.track &&
            (['active', 'retry', 'checking'].includes(category(row)) || row.receipt?.progress?.retirement?.state === 'pending' ||
                row.receipt?.progress?.removal?.state === 'pending'));
        const delay = active ? 5000 : 60000;
        if (timer != null && pollDelay <= delay) return;
        clearTimeout(timer);
        pollDelay = delay;
        timer = setTimeout(query, delay);
    }

    async function queryGroup(group, controller, timelineKey) {
        const signal = AbortSignal.any([controller.signal, AbortSignal.timeout(15000)]);
        const requestKeys = group.map(item => item.key);
        let response = await post(endpoint + '/query', timelineKey ?
            {request_keys: requestKeys, timeline_request_key: timelineKey} : {request_keys: requestKeys}, signal);
        let payload = await response.json().catch(() => null);
        if (!signal.aborted && timelineKey && response.status === 400 && payload?.code === 'invalid_request') {
            progressVersion = 0;
            response = await post(endpoint + '/query', {request_keys: requestKeys}, signal);
            payload = await response.json().catch(() => null);
        }
        return {response, payload, signal};
    }

    async function query() {
        clearTimeout(timer);
        timer = null;
        if (!visible() || activeQuery) return;
        const candidates = rows.filter(row => row.track && row.key && row.state !== 'sending' && !(row.lookupAfter > Date.now()));
        if (!candidates.length) { schedule(); return; }
        const revision = generation, controller = new AbortController();
        const current = ({row, key, writeRevision}) =>
            row.key === key && row.writeRevision === writeRevision && row.state !== 'sending';
        const snapshots = candidates.map(row => ({row, key: row.key, writeRevision: row.writeRevision}));
        const requestedTimelines = new Set();
        activeQuery = controller;
        try {
            for (let i = 0; i < snapshots.length; i += 100) {
                const group = snapshots.slice(i, i + 100);
                try {
                    const selectedKey = selected?.key;
                    const timelineKey = progressVersion === 1 && group.some(item => item.key === selectedKey) ? selectedKey : null;
                    if (timelineKey) requestedTimelines.add(timelineKey);
                    const {response, payload, signal} = await queryGroup(group, controller, timelineKey);
                    if (revision !== generation || controller.signal.aborted) break;
                    if ([401, 403].includes(response.status)) { pauseSession(response.status); activeSubmit?.abort(); break; }
                    if (signal.aborted || !response.ok || payload?.success !== true || !date(payload.as_of) ||
                        !Array.isArray(payload.items) || payload.items.length !== group.length) throw Error();
                    progressVersion = payload.progress_version === 1 ? 1 : 0;
                    group.forEach((snapshot, position) => {
                        if (!current(snapshot)) return;
                        const {row, key} = snapshot;
                        if (row.asOf && Date.parse(payload.as_of) < Date.parse(row.asOf)) return;
                        const item = payload.items[position];
                        const receipt = item?.request_key === key && item.found === true ?
                            readReceipt(item.receipt, key, row.accountID, row.operationID, payload.as_of) : null;
                        if (receipt) applyReceipt(row, receipt, payload.as_of);
                        else if (item?.request_key === key && item.found === false && item.receipt === null && !row.receipt) {
                            row.notFound = true;
                            row.lookupFailed = false;
                            row.asOf = payload.as_of;
                            row.receivedAt = monotonicNow();
                        } else row.lookupFailed = true;
                    });
                    if (!lastAsOf || Date.parse(payload.as_of) > Date.parse(lastAsOf)) lastAsOf = payload.as_of;
                } catch (_) {
                    if (revision === generation) group.forEach(snapshot => { if (current(snapshot)) snapshot.row.lookupFailed = true; });
                }
                if (controller.signal.aborted) break;
            }
        } finally {
            if (activeQuery === controller) activeQuery = null;
            if (revision === generation) { persist(); render(); }
            if (revision !== generation && visible()) void query();
            else schedule(progressVersion === 1 && selected?.track && selected.receipt &&
                !selected.receipt.timeline && !requestedTimelines.has(selected.key));
        }
    }

    function credentialsFor(row, accounts) {
        if (row.password) return {email: row.email, password: row.password, totp: row.totp, email_code_url: row.email_code_url || ''};
        const match = accounts.find(account => row.email ? account.email.toLowerCase() === row.email.toLowerCase() : account.lineNumber === row.line);
        return match ? {email: match.email.toLowerCase(), password: match.password, totp: match.totp_secret, email_code_url: match.email_code_url || ''} : null;
    }

    async function run(queue) {
        if (!queue.length || busy || sessionStopped || host.busy()) return;
        busy = true;
        stopping = false;
        render();
        try {
            for (const {row, kind, credentials} of queue) {
                if (stopping || readOnlyResult(row.receipt) || readOnlyResult(row.current)) {
                    if (row.state === 'pending') row.state = 'canceled';
                    credentials.password = credentials.totp = credentials.email_code_url = '';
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
                credentials.password = credentials.totp = credentials.email_code_url = '';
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
        const supplierName = supplier.value.trim();
        if (supplierName.length > 64 || /\p{Cc}/u.test(supplierName)) {
            imageNotice = '请输入 64 字以内的供应商名称，去掉控制字符后再提交。';
            intake.open = true;
            supplier.focus();
            render();
            return;
        }
        const report = host.analyze();
        if (!report.accounts.length || report.errors.length || report.duplicates.length) {
            imageNotice = '请检查输入中的空行、格式错误或重复邮箱后再开始。';
            render();
            return;
        }
        invalidateQuery();
        imageNotice = '';
        selected = null;
        lastAsOf = null;
        page = 0;
        filter = 'all';
        search.value = '';
        inputSummary = '批量输入 · ' + report.accounts.length + ' 行通过校验';
        rows = report.accounts.map(account => ({line: account.lineNumber, email: account.email.toLowerCase(), state: 'pending', supplier: supplierName}));
        const queue = rows.map((row, index) => ({row, kind: 'submit', credentials: credentialsFor(row, [report.accounts[index]])}));
        intake.open = false;
        return run(queue);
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
        if (imageNotice) intake.open = true;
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
                supplier: r.supplier || row.supplier || null,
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
        const imageMode = image.checked;
        for (const id of ['codexLoginOptions', 'codexDeliveryOptions', 'codexLoginAdvanced', 'importSub2Btn', 'batchImportStatus']) {
            $(id).classList.toggle('image-target-hidden', imageMode);
        }
        $('imageBatchHint').hidden = !imageMode;
        $('imageBatchSupplierGroup').hidden = !imageMode;
        workspace.hidden = !imageMode;
        if (imageMode === modeActive) return;
        const focusWasTarget = document.activeElement === (imageMode ? image : codex);
        modeActive = imageMode;
        const form = $('batchLoginFormBody'), controlBar = $('imageBatchActions');
        if (imageMode) {
            panel.dataset.loginMode = 'image';
            $('imageBatchInputSlot').append(form);
            $('imageBatchMessage').append(notice);
            controlBar.append(startButton, retryButton, exportButton, stopButton);
            intake.open = !rows.length;
            render();
            void query();
        } else {
            clearTimeout(clockTimer);
            clockTimer = null;
            delete panel.dataset.loginMode;
            $('batchLoginInputCard').insertBefore(form, $('batchLoginSubmitActions'));
            form.insertBefore(notice, $('batchAccountInput'));
            $('batchLoginSubmitActions').append(startButton, stopButton);
            $('batchLoginResultActions').insertBefore(retryButton, $('importSub2Btn'));
            $('batchLoginResultActions').append(exportButton);
            startButton.hidden = retryButton.hidden = false;
            notice.hidden = true;
            host.restore();
        }
        if (focusWasTarget) (imageMode ? image : codex).focus?.({preventScroll: true});
    }

    function visibility() {
        invalidateQuery();
        if (visible()) void query();
        else {
            clearTimeout(clockTimer);
            clockTimer = null;
        }
    }

    function confirmStop() {
        if (!busy || stopping || dialog.open) return;
        dialog.returnValue = '';
        dialog.showModal();
    }

    populateControls();
    search.addEventListener('input', () => { page = 0; render(); });
    $('imageBatchPrev').addEventListener('click', () => { page--; render(); });
    $('imageBatchNext').addEventListener('click', () => { page++; render(); });
    $('imageBatchBack').addEventListener('click', () => {
        const button = selected?.card?.account || search;
        button.focus({preventScroll: true});
        button.scrollIntoView({block: 'center'});
    });
    dialog.addEventListener('close', () => {
        if (dialog.returnValue === 'stop') stop();
        if (!stopButton.disabled) stopButton.focus?.({preventScroll: true});
    });
    window.ImageBatchLogin = {start, stop, confirmStop, render, exportResults,
        retryFailed: () => runRows(rows.filter(row => rowActions(row).retry), 'retry')};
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
            row.password = row.totp = row.email_code_url = '';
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
