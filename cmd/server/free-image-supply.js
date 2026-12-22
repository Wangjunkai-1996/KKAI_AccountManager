(() => {
    'use strict';

    const names = ['Enabled', 'Settings', 'Notice', 'Retry', 'Progress', 'Search', 'ListNotice', 'Rows',
        'PageInfo', 'PageSize', 'Prev', 'Next', 'OverviewCount', 'FreeCoverage', 'RefreshStatus', 'Generated', 'GeneratedLabel', 'DirectoryTabs', 'EnabledState',
        'BoundTab', 'BoundLabel', 'BoundCount', 'UnboundTab', 'UnboundCount', 'Total', 'TotalValue', 'TotalLimit',
        'Pending', 'ListBody', 'Sort', 'GeneratedSort', 'RecentSort', 'Statistics'];
    const ui = Object.fromEntries(names.map(name => [name, document.getElementById('imageSupply' + name)]));
    if (!ui.Rows) return;
    const quota = window.imageSupplyQuota;
    const entry = document.getElementById('openFreeAccounts');
    const panel = document.getElementById('freePanel');
    const refreshButton = document.getElementById('freeRefresh');
    const base = '/api/image-supply/';
    const storageKey = 'auth-free-image-supply-pending';
    const states = {
        queued: '排队中', logging_in: '正在授权', delivering: '待交付', validating: '等待生效',
        ready: '可调度', quota_wait: '等待额度', pending_validation: '待核验', draining: '等待在途任务结束', reauth_required: '授权失效', recovering: '恢复中',
        retry_wait: '等待重试', review_required: '核对状态', paused: '已暂停', removing: '移除中', removed: '已移除'
    };
    const quotaBlocks = {
        quota_zero: '额度已用完', quota_unknown: '额度未知', quota_stale: '额度待复核',
        upstream_rate_limited: '上游限流', maintenance_lease: '额度复核中', generation_lease: '生成中',
        image_poll_cooldown: '生图冷却中'
    };
    const actionLabels = {enroll: '接入生图', retry: '重试', pause: '暂停供应', resume: '恢复供应', remove: '移出生图池', backfill: '手动接入'};
    const operationOutcomes = {
        applied: '原接入写入已生效，结案时额度未上报', installed: '原操作已通过接入验收', paused: '原操作已确认暂停', removed: '原操作已确认移除',
        validation_failed: '原操作未通过验收', superseded_unconfirmed: '原操作已被替代，接入结果未确认'
    };
    const reasons = {
        invalid_password: '登录资料无效', incorrect_password: '登录资料不匹配', invalid_otp: '验证码无效',
        invalid_totp: '动态验证码无效', invalid_mfa: '验证资料无效', needs_credentials: '缺少登录资料',
        credentials_missing: '缺少登录资料', credentials_incomplete: '登录返回的授权资料不完整', login_required: '登录未完成',
        account_unavailable: '登录服务报告账号不可用', timeout: '请求超时', interrupted: '操作中断',
        account_busy: '账号正由其他任务使用', supply_paused: '自动供应已暂停', network_error: '登录网络连接失败',
        login_failed: '网页登录失败', auth_page_timeout: '等待登录页面超时', auth_page_timeout_exhausted: '等待登录页面多次超时',
        challenge: '登录服务要求安全验证', operation_conflict: '生图服务操作发生冲突', workspace_issue: '账号工作区需要复核',
        official_terminal_unconfirmed: '账号的停用或删除状态待核实', plan_review_completed: '套餐复核已完成',
        email_verification_required: '需要邮箱验证', phone_verification_required: '需要手机验证',
        identity_mismatch: '生图身份待核对', binding_conflict: '生图身份已关联其他账号',
        plan_unconfirmed: '个人套餐待复核', plan_missing: '网页账号信息待复核', plan_conflict: '网页账号或工作区待复核',
        payment_required: '个人套餐待复核', subscription_expired: '个人套餐待复核', deactivated_workspace: '工作区待复核',
        quota_unknown: '图片额度未知', quota_unreported: '图服未提供额度，接入待核验', quota_exhausted: '图片额度已用完', paid_plan: '已确认付费套餐',
        plan_paid: '已确认付费套餐', operator_pause: '暂停供应', operator_remove: '移出生图池',
        official_terminal: '官方账号已停用或删除', source_deleted: '已清理 AUTH 主档',
        upstream_401: '生图授权已失效', token_revoked: '生图授权已撤销', invalid_grant: '生图授权已失效',
        upstream_429: '上游请求限流', upstream_timeout: '上游请求超时', upstream_5xx: '上游服务暂不可用',
        invalid_client: '生图授权配置待检查', target_instance_mismatch: '生图服务实例待核对',
        reconcile_conflict: '生图回执与本地记录不一致，自动接入已暂停',
        target_state_regressed: '目标状态回退，自动接入已暂停',
        integration_error: '生图连接配置待检查', pending_validation: '等待生图服务确认',
        password_rejected: '登录资料被拒绝', totp_rejected: '动态验证码被拒绝', credentials_rejected: '登录资料被拒绝',
        verification_code_rejected: '验证码被拒绝', unknown_error: '原因待核实'
    };
    const conflictReasons = {
        configuration_mismatch: '配置不匹配', revision_regressed: '修订回退', receipt_missing: '缺少操作回执',
        web_user_mismatch: '账号身份不匹配', installed_state_invalid: '接入状态无效', pending_receipt_mismatch: '待确认回执不匹配',
        cached_profile_mismatch: '已存资料不匹配', saved_receipt_mismatch: '已存回执不匹配', permanent_binding: '永久退役绑定冲突',
        unexpected_receipt_state: '回执状态异常', quota_unreported: '图服返回就绪但未提供额度，接入待核验'
    };
    const syncErrors = {
        deadline_exceeded: '同步超时', reconcile_conflict: '同步未完成，回执核对有冲突',
        transport: '同步未完成，无法连接图服', invalid_response: '同步未完成，图服响应无效',
        target_unavailable: '同步未完成，图服暂不可用', rate_limit: '同步未完成，图服限流',
        integration_auth: '同步未完成，图服认证失败', target_instance_mismatch: '同步未完成，图服实例不匹配'
    };
    const recoveryReasons = {
        cursor_invalid: '分页游标无效，本轮核对未完成', snapshot_unavailable: '无法确认跨页期间关键数据未变，保留暂停',
        snapshot_changed: '核对期间快照已变化', evidence_incomplete: '核对所需的记录不完整',
        pending_write: '仍有写入结果待确认', check_timeout: '本轮自动核对超时'
    };
    const observationStages = {identity: '身份校验', plan: '套餐校验', quota: '额度检查', refresh: '授权刷新',
        generate: '提交生图', poll: '等待出图', download: '下载图片'};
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
    const unreportedLabel = '身份和 Free 套餐已核验，上游未提供额度';
    window.imageSupplyLabels = {states, quotaBlocks, unreportedLabel, confirmedUnreported, snapshotTime,
        diagnostic: code => own(reasons, code) ? reasonText(code) : '原因待核实'};
    const actionMessages = {
        enroll: '后台将使用已保存的登录资料授权这个账号。',
        retry: '将重新登记此账号的生图供应操作。',
        pause: '暂停新派单，正在处理的任务可能中断。',
        resume: '后台将重新授权这个账号。验收通过后恢复供应。',
        remove: '这个账号将移出生图池并清除生图凭据。AUTH 主档仍可查阅。'
    };
    const validNumber = value => Number.isSafeInteger(value) && value >= 0;
    const own = (object, key) => Object.hasOwn(object, key);
    const isOpen = () => location.hash === '#free-accounts' && !panel.hidden && !document.hidden;
    const formatDate = value => value && Number.isFinite(Date.parse(value))
        ? new Date(value).toLocaleString('zh-CN', {timeZone: 'Asia/Shanghai', dateStyle: 'short', timeStyle: 'short'}) : '暂无记录';
    const diagnosticClock = new Intl.DateTimeFormat('zh-CN', {timeZone: 'Asia/Shanghai', dateStyle: 'short', timeStyle: 'medium', hourCycle: 'h23'});
    const refreshClock = new Intl.DateTimeFormat('zh-CN', {timeZone: 'Asia/Shanghai', timeStyle: 'medium', hourCycle: 'h23'});
    const syncMaxAge = 180000;
    const diagnosticTime = value => snapshotTime(value) ? diagnosticClock.format(new Date(value)) : '';
    let settings, settingsFresh = false, settingsSaving = false, settingsRead, listRead, listFresh = false;
    let opening = false, sending = false, page = 1, pages = 1, timer, countdownTimer, searchTimer;
    let lastHash = location.hash, lastPanelHidden = panel.hidden;
    let statisticsTimer, statisticsRead, lastStatistics, manualStatisticsRead;
    let pending = null;
    let overview = null, overviewStale, showUnbound = false, listSort = '';
    let displayedRows = [], displayedUsageCurrent = false, displayedSyncAge;
    let lastListRefresh = '', lastListAsOf = '', listEmpty = false, listSearch = '';

    function snapshot(row, action) {
        const sourceVersion = row.source_version ?? row.credential_version;
        const revision = row.image_supply?.revision ?? 0;
        if (!validNumber(row.account_id) || row.account_id === 0 || !validNumber(sourceVersion) || !validNumber(revision)) return null;
        return {account_id: row.account_id, action, expected_revision: revision, expected_source_version: sourceVersion};
    }

    const retryBlocked = task => task && own(task, 'stopped') && task.stopped !== false;
    function currentRow(row) {
        return listFresh && usageSnapshotCurrent() && (!row.image_supply || row.image_supply.stale === false);
    }

    function canAct(row, action) {
        const supply = row.image_supply;
        if (!listFresh || settingsSaving || settings?.inventory_epoch_pending) return false;
        if (!['pause', 'remove'].includes(action) && (!currentRow(row) || retryBlocked(supply?.current_task))) return false;
        return (!supply || own(states, supply.state)) && Array.isArray(row.image_actions) && row.image_actions.includes(action) &&
            !!snapshot(row, action);
    }

    function pendingAllowed() {
        const request = pending?.remaining[0];
        if (!request || !listFresh || settingsSaving) return false;
        const row = displayedRows.find(item => item.account_id === request.account_id);
        if (!row) return false;
        if (canAct(row, request.action)) return true;
        // The server can only return the original receipt or a conflict once the revision has advanced.
        return pending.uncertain && currentRow(row) && validNumber(row.image_supply?.revision) &&
            row.image_supply.revision > request.expected_revision;
    }

    function credentialRepairSource(row) {
        const supply = row.image_supply;
        const task = supply?.current_task;
        if (!window.imageBatchHost || !own(states, supply?.state) || supply.stale !== false || retryBlocked(task) ||
            task?.required_action !== 'edit_credentials' || task.state !== 'review_required' ||
            !/^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/.test(task.operation_id || '') ||
            !validNumber(row.account_id) || row.account_id === 0 || !validNumber(supply.revision)) return null;
        return {account_id: row.account_id, email: row.email, operation_id: task.operation_id, control_revision: supply.revision};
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

    function operationNotice(data) {
        const operation = data.operation;
        if (operation?.operation_id !== data.operation_id || operation.account_id !== data.account_id) return '';
        const outcome = operation.operation_outcome;
        if (operation.stopped === true) return '原操作已自动结束。当前供应状态见账号列表。';
        if (retryBlocked(operation)) return '原操作结果未知。';
        let label = own(operationOutcomes, outcome) ? operationOutcomes[outcome] : '';
        if (operation.superseded && outcome !== 'superseded_unconfirmed') {
            label = label ? label + ' · 后续操作已替代' : '原操作已被替代，接入结果待核对';
        } else if (!label && ['review_required', 'canceled'].includes(operation.task_state)) {
            label = '原操作未完成';
        }
        if (!label) return '';
        const code = operation.operation_reason || operation.task_reason;
        const reason = outcome === 'applied' && code === 'quota_unreported' ? '' : own(reasons, code) ? ' · ' + reasons[code] : '';
        return label + reason + '。当前供应状态见账号列表。';
    }

    const refreshBusy = () => Boolean(settingsRead || listRead || searchTimer || settingsSaving || manualStatisticsRead);

    function showRefreshStatus() {
        const busy = refreshBusy();
        refreshButton.setAttribute('aria-disabled', String(busy));
        refreshButton.setAttribute('aria-busy', String(busy));
        let message = '';
        if (isOpen()) {
            if (settingsSaving) message = '供应设置待确认…';
            else if (busy) message = '刷新中…';
            else if (!listFresh && !settingsFresh) message = '账号清单和供应设置刷新失败，请重试。';
            else if (!listFresh) message = '账号清单刷新失败，请重试。';
            else message = '本页读取于 ' + lastListRefresh + (settingsFresh ? '' : ' · 供应设置刷新失败，请重试。');
        }
        if (ui.RefreshStatus.textContent !== message) ui.RefreshStatus.textContent = message;
    }

    function controls() {
        showRefreshStatus();
        ui.Enabled.checked = settingsFresh && settings?.enabled === true;
        ui.Enabled.indeterminate = !settingsFresh;
        ui.Enabled.disabled = settingsSaving || !settingsFresh || !settings || (!settings.configured && !settings.enabled);
        const paused = ui.Enabled.checked && Boolean(settings.worker_paused || settings.paused_reason);
        ui.Enabled.dataset.running = String(ui.Enabled.checked && !paused && usageSnapshotCurrent());
        ui.Enabled.dataset.paused = String(paused);
        ui.EnabledState.textContent = !settingsFresh ? '设置待确认' : !ui.Enabled.checked ? '已关闭' : paused ? '已暂停' : '已开启';
        const toggle = ui.Enabled.labels?.[0];
        if (toggle) toggle.title = paused ? '已保存开启设置。点击可关闭自动供应。' : '';
        ui.Retry.hidden = !pending;
        ui.Retry.disabled = sending || !pendingAllowed();
        ui.Retry.title = pending && !sending && ui.Retry.disabled
            ? '请核对账号 ' + pending.remaining[0].account_id + ' 的最新清单后再试。' : '';
        ui.Retry.textContent = pending?.uncertain ? '重试原提交' : '继续提交剩余账号';
        ui.Prev.disabled = !listFresh || page <= 1;
        ui.Next.disabled = !listFresh || page >= pages;
        for (const button of document.querySelectorAll('[data-image-supply-action]')) button.disabled = !button.imageActionAvailable();
    }

    function syncAge() {
        const value = settings?.last_reconciled_at;
        if (value == null) return 'missing';
        if (!snapshotTime(value)) return 'invalid';
        const age = Date.now() - Date.parse(value);
        if (age < 0) return 'invalid';
        return age > syncMaxAge ? 'expired' : 'current';
    }

    function syncCurrent() {
        return settingsFresh && settings.configured && !settings.worker_paused && !settings.inventory_epoch_pending &&
            !settings.sync_error && syncAge() === 'current';
    }

    function listPredatesSync(asOf) {
        return snapshotTime(asOf) < snapshotTime(settings.last_reconciled_at);
    }

    function usageSnapshotCurrent() {
        // A refresh may preserve a valid view, but a settings response alone cannot revive it.
        return Boolean((listFresh || (listRead && displayedUsageCurrent)) && overviewStale !== true &&
            lastListAsOf && syncCurrent() && !listPredatesSync(lastListAsOf));
    }

    function showSettings() {
        const labels = [];
        displayedSyncAge = syncAge();
        const syncAt = displayedSyncAge === 'invalid' ? '' : diagnosticTime(settings?.last_reconciled_at);
        if (!settingsFresh) {
            labels.push('运行状态未知');
            if (syncAt) labels.push('上次记录的完整同步 · ' + syncAt + '（北京时间）');
        } else {
            if (!settings.configured) labels.push('生图服务尚未配置');
            const integrityPause = ['reconcile_conflict', 'target_state_regressed'].includes(settings.paused_reason);
            if (integrityPause) {
                labels.push(reasons[settings.paused_reason] + (settings.worker_paused || settings.sync_error ? '' : '，系统自动核对'));
                const pausedAt = diagnosticTime(settings.paused_at);
                if (pausedAt) labels.push('暂停于 ' + pausedAt + '（北京时间）');
                if (own(conflictReasons, settings.conflict_reason)) labels.push('最近冲突 · ' + conflictReasons[settings.conflict_reason]);
                if (validNumber(settings.conflict_count) && settings.conflict_count > 0) labels.push('本次暂停期间冲突事件 ' + settings.conflict_count + ' 次');
                if (own(recoveryReasons, settings.recovery_block_reason)) labels.push('恢复核对 · ' + recoveryReasons[settings.recovery_block_reason]);
            } else if (settings.paused_reason) {
                labels.push('自动接入已暂停' + (own(reasons, settings.paused_reason) ? ' · ' + reasons[settings.paused_reason] : ''));
            } else if (!settings.worker_paused) labels.push('接入和后台同步均未报告暂停');
            if (settings.worker_paused) labels.push('后台同步已暂停');
            if (displayedSyncAge === 'invalid') labels.push('最近完整同步时间无效');
            else labels.push('生图服务最近完整同步 · ' + (syncAt ? syncAt + '（北京时间）' : '尚未完成同步'));
            if (settings.inventory_epoch_pending) labels.push('号池更新待同步，仅显示上次记录');
            else if (settings.sync_error === 'snapshot_incomplete') {
                if (displayedSyncAge !== 'missing') labels.push('同步快照不完整');
            } else if (settings.sync_error) {
                const explained = settings.sync_error === 'reconcile_conflict' && settings.paused_reason === 'reconcile_conflict';
                labels.push(!explained && own(syncErrors, settings.sync_error) ? syncErrors[settings.sync_error] : '同步未完成');
            }
            if (displayedSyncAge === 'expired') labels.push('数据已过期');
        }
        ui.Settings.textContent = labels.join(' · ');
        if (listFresh || (listRead && lastListAsOf)) showListNotice();
        if (overview) drawOverview(overview);
        if (displayedUsageCurrent !== usageSnapshotCurrent()) renderRows(displayedRows);
        else controls();
    }

    function settingsValid(data) {
        return typeof data?.enabled === 'boolean' && typeof data.configured === 'boolean' && validNumber(data.revision) &&
            (!own(data, 'worker_paused') || typeof data.worker_paused === 'boolean') &&
            (!own(data, 'inventory_epoch_pending') || typeof data.inventory_epoch_pending === 'boolean') &&
            (!own(data, 'sync_error') || typeof data.sync_error === 'string') &&
            (data.paused_reason == null || typeof data.paused_reason === 'string');
    }

    function fetchJSON(path, options = {}) {
        return window.adminFetch(base + path, {cache: 'no-store', signal: AbortSignal.timeout(15000), ...options,
            headers: {Accept: 'application/json', ...options.headers}});
    }

    function readDeadline(read) {
        const deadline = setTimeout(() => read.abort(), 15000);
        read.signal.addEventListener('abort', () => clearTimeout(deadline), {once: true});
        return deadline;
    }

    async function loadSettings() {
        if (!isOpen() || settingsSaving) return;
        settingsRead?.abort();
        const read = new AbortController();
        settingsRead = read;
        showRefreshStatus();
        const deadline = readDeadline(read);
        try {
            const response = await fetchJSON('settings', {signal: read.signal});
            if (!response.ok) throw Error();
            const data = await response.json();
            if (settingsRead !== read || !isOpen()) return;
            if (read.signal.aborted) throw read.signal.reason;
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
            if (settingsRead === read) {
                settingsRead = null;
                showRefreshStatus();
            }
        }
    }

    async function saveSettings() {
        const enabled = ui.Enabled.checked;
        const before = settings;
        if (!before || !settingsFresh || settingsSaving || enabled === before.enabled) return showSettings();
        settingsSaving = true;
        settingsRead?.abort();
        listRead?.abort();
        settingsRead = listRead = null;
        controls();
        const title = enabled ? '启用自动供应' : '关闭自动供应';
        try {
            if (!await confirmAction({title, confirmLabel: title, message: enabled
                ? '启用后，当前可用且已保存登录资料的 Free 账号会自动接入，包括存量账号。授权失效的受管账号会自动重新登录。自动接入会遵循人工暂停和移除设置。'
                : '关闭后暂停自动接入和重新登录。已可生图的账号可以继续使用，移除任务继续处理。'})) return;
            const response = await fetchJSON('settings', {method: 'PUT', headers: {'Content-Type': 'application/json'},
                body: JSON.stringify({enabled, expected_revision: before.revision})});
            if (response.status === 409) {
                settingsFresh = false;
                ui.Notice.textContent = '设置已更新，请核对当前设置。';
                return;
            }
            const data = await response.json();
            if (!response.ok || !settingsValid(data) || data.enabled !== enabled) throw Error();
            settings = data;
            ui.Notice.textContent = '自动供应设置已保存。';
        } catch (_) {
            settingsFresh = false;
            ui.Notice.textContent = '设置结果待核对，正在重新读取当前状态。';
        } finally {
            settingsSaving = false;
            refresh();
            showSettings();
            ui.Enabled.focus({preventScroll: true});
        }
    }

    function detail(text) {
        const node = document.createElement('p');
        node.className = 'history-meta';
        node.textContent = text;
        return node;
    }

    // Keep RFC3339Nano precision when comparing the service's UTC snapshot timestamps.
    function snapshotTime(value) {
        const match = typeof value === 'string' && /^(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d)(?:\.(\d{1,9}))?Z$/.exec(value);
        if (!match || !Number.isFinite(Date.parse(value)) || new Date(value).toISOString().slice(0, 19) !== match[1]) return null;
        const time = match[1] + '.' + (match[2] || '').padEnd(9, '0');
        return time > '0001-01-01T00:00:00.000000000' ? time : null;
    }

    function confirmedUnreported(supply, asOf) {
        if (supply.schedulable !== true || supply.quota_mode !== 'unreported' || supply.quota_remaining !== null ||
            supply.stale !== false || own(supply, 'dispatch_block_reason')) return false;
        const checked = snapshotTime(supply.quota_checked_at), read = snapshotTime(asOf);
        if (!checked || !read || checked !== snapshotTime(supply.checked_at) || checked > read) return false;
        if (supply.quota_reset_at === null) return true;
        const reset = snapshotTime(supply.quota_reset_at);
        return Boolean(reset && (reset <= checked || reset > read));
    }

    function pendingReceiptConflict(supply) {
        return supply?.state === 'validating' && ['reconcile_conflict', 'quota_unreported'].includes(supply.reason);
    }

    function statusLabel(row) {
        if (!row.image_supply) return '未接入';
        const state = row.image_supply.state;
        const supply = row.image_supply;
        if (retryBlocked(supply.current_task)) return supply.current_task.stopped === true ? '已自动结束' : '结果未知';
        if (pendingReceiptConflict(supply)) return supply.reason === 'quota_unreported' ? reasons.quota_unreported : '接入回执待核对';
        if (state === 'ready' || state === 'quota_wait') {
            const block = supply.dispatch_block_reason;
            if (block === 'quota_stale') {
                const checked = snapshotTime(supply.quota_checked_at);
                const reset = snapshotTime(supply.quota_reset_at);
                const read = snapshotTime(lastListAsOf);
                if (checked && reset && read && checked < reset && reset <= read) return '额度已跨周期，待复核';
                if (supply.quota_remaining === 1) return '最后 1 张额度待复核';
                return '额度核验已过期';
            }
            if (block === 'quota_unknown' && supply.quota_recheck_not_before) return '待核对额度';
            if (block) return own(quotaBlocks, block) ? quotaBlocks[block] : '状态待确认';
            if (state === 'ready') {
                const reported = supply.schedulable === true && !own(supply, 'quota_mode') && !own(supply, 'dispatch_block_reason') &&
                    validNumber(supply.quota_remaining) && supply.quota_remaining > 0;
                return reported || confirmedUnreported(supply, lastListAsOf) ? states.ready : '待核验';
            }
            if (['upstream_429', 'upstream_timeout', 'upstream_5xx', 'network_error', 'timeout'].includes(supply.quota_observation_code || supply.reason)) return '暂缓使用';
            if (supply.quota_remaining === 0) return quotaBlocks.quota_zero;
            return supply.next_check_at ? '待核对额度' : quotaBlocks.quota_unknown;
        }
        return own(states, state) ? states[state] : '状态待核对';
    }

    function element(tag, className, text) {
        const node = document.createElement(tag);
        if (className) node.className = className;
        if (text !== undefined) node.textContent = text;
        return node;
    }

    function showDirectory(unbound) {
        showUnbound = unbound;
        ui.BoundTab.setAttribute('aria-pressed', String(!unbound));
        ui.UnboundTab.setAttribute('aria-pressed', String(unbound));
        ui.Pending.hidden = !unbound;
        ui.ListBody.hidden = unbound;
        ui.Search.hidden = unbound;
    }

    function drawOverview(data) {
        overview = data || null;
        const current = overviewStale === false && usageSnapshotCurrent();
        let pool = data ? '生图池全部账号 ' + data.bindings + ' 个' : '正在读取供应账号';
        if (validNumber(data?.bindings_auth_free) && validNumber(data?.bindings_direct_image)) {
            pool += `（普通 Free 供应 ${data.bindings_auth_free} 个，生图直登 ${data.bindings_direct_image} 个）`;
        }
        ui.OverviewCount.textContent = data && current ? pool + ' · 快照可调度 ' + data.ready + ' 个' : pool;
        ui.FreeCoverage.textContent = '';
        if (validNumber(data?.free_available) && validNumber(data?.free_covered) && validNumber(data?.free_covered_auth_free) && validNumber(data?.free_covered_direct_image)) {
            ui.FreeCoverage.textContent = `普通 Free 候选 ${data.free_available} 个，已接入生图 ${data.free_covered} 个（其中普通供应接入 ${data.free_covered_auth_free} 个，直登接入 ${data.free_covered_direct_image} 个）`;
        }
        ui.BoundCount.textContent = data?.bindings ?? '—';
        ui.BoundLabel.textContent = '已接入';
        ui.UnboundCount.textContent = data?.free_unbound ?? '—';
        ui.Generated.textContent = validNumber(data?.generated_images) ? data.generated_images + ' 张' : '—';
        if (ui.GeneratedLabel) ui.GeneratedLabel.textContent = current || !data ? '已生成图片 · 有记录以来'
            : !listFresh ? '累计出图 · 上次清单' : '累计出图 · 已记录';
        ui.Total.dataset.stale = String(!current);
        ui.TotalValue.textContent = !data ? '—' : !current ? '暂不可用' : data.quota_unknown
            ? (data.ready === data.quota_unknown ? '未知' : data.quota_remaining + '（已知）') : data.quota_remaining;
        ui.TotalLimit.textContent = current && validNumber(data?.quota_total) && data.quota_total_unknown === 0
            ? '/ ' + data.quota_total : '';
        ui.Total.title = data && current ? '快照中当前可派单账号的剩余额度合计' : '';
        ui.DirectoryTabs.hidden = !(data?.free_unbound > 0);
        if (ui.DirectoryTabs.hidden && showUnbound) {
            showDirectory(false);
            if (document.activeElement === ui.UnboundTab) ui.Search.focus();
        }
        ui.Pending.replaceChildren();
        if (!data) return;

        const awaitingEnrollment = data.backfill + data.first_free + data.unknown;
        let enrollmentLabel = '待自动接入';
        let enrollmentDescription = '当前已确认可用，后台会自动登记接入任务。登记后可在供应记录中查看排队和授权进度。';
        if (!settingsFresh || !settings) {
            enrollmentLabel = '接入设置待确认';
            enrollmentDescription = '读取自动供应设置后，将显示这些账号的接入安排。';
        } else if (!settings.configured) {
            enrollmentLabel = '等待生图配置';
            enrollmentDescription = '配置生图服务并开启自动供应后，后台会自动接入这些账号。';
        } else if (!settings.enabled) {
            enrollmentLabel = '等待开启自动供应';
            enrollmentDescription = '开启自动供应后，后台会自动接入这些当前可用的 Free 账号。';
        } else if (settings.paused_reason || settings.worker_paused) {
            enrollmentLabel = '自动接入已暂停';
            enrollmentDescription = '暂停期间不登记新的自动接入任务。';
        }
        const reasons = [
            [awaitingEnrollment, enrollmentLabel, enrollmentDescription],
            [data.needs_credentials, '缺少登录资料', '可在账号表中补齐登录资料。', '打开账号表'],
            [data.unconfigured, '生图服务尚未配置', '配置生图服务后可接入。']
        ];
        for (const [count, title, description, action] of reasons) {
            if (!count) continue;
            const group = element('div', 'supply-group');
            const icon = element('span', 'supply-group-icon');
            icon.setAttribute('aria-hidden', 'true');
            const body = element('div');
            body.append(element('h3', '', title), element('p', '', description));
            if (action) {
                const button = element('button', 'supply-link', action + ' →');
                button.type = 'button';
                button.addEventListener('click', () => document.getElementById('freeBack').click());
                body.append(button);
            }
            const number = element('strong', '', count);
            number.append(element('small', '', ' 个'));
            group.append(icon, body, number);
            ui.Pending.append(group);
        }
    }

    function reasonText(code) {
        if (typeof code !== 'string' || !/^[a-z][a-z0-9]*(?:_[a-z0-9]+)*$/.test(code) || code.length > 64) return '服务未提供可显示的原因';
        return own(reasons, code) ? reasons[code] + '（' + code + '）' : '原因待核实';
    }

    function retryDescription(supply) {
        if (supply?.state === 'retry_wait') return '将当前任务重新排队，提前重试。';
        if (supply?.state === 'review_required' && supply.current_task?.reauthorization) {
            return '将使用此账号已保存的登录资料，再次尝试网页登录并重新授权生图。';
        }
        return actionMessages.retry;
    }

    function taskDetails(supply, stale) {
        const lines = [];
        const task = supply.current_task;
        const trigger = task?.reauthorization && task.trigger;
        if (trigger) {
            const when = diagnosticTime(trigger.checked_at);
            const stage = own(observationStages, trigger.stage) ? observationStages[trigger.stage] : '';
            const http = Number.isInteger(trigger.http_status) && trigger.http_status >= 100 && trigger.http_status <= 599 ? 'HTTP ' + trigger.http_status : '';
            lines.push(['触发重授权', when, stage, http, reasonText(trigger.code)].filter(Boolean).join(' · '));
        }
        if (task?.reauthorization) {
            const label = task.automatic ? '自动重授权' : '手动重授权';
            const when = diagnosticTime(task.created_at);
            const attempts = validNumber(task.attempts) && task.attempts > 0
                ? (task.automatic ? '已自动重登 ' : '已尝试重登 ') + task.attempts + ' 次' : '';
            lines.push([label + '已登记', when, attempts].filter(Boolean).join(' · '));
        }
        if (['review_required', 'reauth_required', 'retry_wait', 'paused', 'removed', 'removing'].includes(supply.state)) {
            const loginStopped = task?.phase === 'login' && task?.attempts > 0 && ['review_required', 'retry_wait'].includes(task.state);
            const label = stale ? '上次状态原因' : loginStopped ? '当前网页登录问题' : '当前状态原因';
            lines.push(label + ' · ' + reasonText(supply.reason));
        } else if ((supply.state === 'ready' || supply.state === 'quota_wait') && supply.quota_observation_code && own(reasons, supply.quota_observation_code)) {
            lines.push('最近额度观察 · ' + reasonText(supply.quota_observation_code));
        } else if (supply.state === 'quota_wait' && !supply.dispatch_block_reason && own(reasons, supply.reason)) {
            lines.push((stale ? '上次状态原因 · ' : '当前状态原因 · ') + reasonText(supply.reason));
        }
        if (retryBlocked(task)) {
            const when = diagnosticTime(task.updated_at);
            lines.push(task.stopped === true ? '已自动结束' + (when ? ' · 任务更新于 ' + when : '') : '结果未知');
        } else if (stale) {
            const next = diagnosticTime(task ? task.next_retry_at : supply.next_retry_at);
            if (next && !task?.blocked_by_settings) lines.push('上次重试计划 · ' + next);
        } else if (task?.blocked_by_settings) {
            lines.push('任务受生图供应设置限制，恢复后继续。');
        } else if (task?.state === 'review_required') {
            const when = diagnosticTime(task.updated_at);
            lines.push('当前任务没有安排下次自动重试' + (when ? ' · 任务更新于 ' + when : ''));
        } else if (task?.state === 'retry_wait' || !task && supply.next_retry_at) {
            const next = diagnosticTime(task ? task.next_retry_at : supply.next_retry_at);
            lines.push(next ? '下次重试 · ' + next : '等待重试 · 时间待确认');
        } else if (!task && supply.state === 'review_required') {
            lines.push('暂无下次重试时间记录');
        }
        return lines.map(detail);
    }

    function checkPlan(supply, stale) {
        const earliest = snapshotTime(supply.quota_recheck_not_before);
        const planned = !supply.current_task && supply.state === 'quota_wait' && snapshotTime(supply.next_check_at);
        const asOf = snapshotTime(lastListAsOf);
        if (planned && (!earliest || planned >= earliest) && (stale || planned > asOf)) {
            return (stale ? '上次检查计划 · ' : '计划检查 · ') + diagnosticTime(supply.next_check_at);
        }
        if (earliest && (stale || earliest > asOf)) {
            const when = diagnosticTime(supply.quota_recheck_not_before);
            return stale ? '上次计划最早复核 · ' + when : '最早可复核 · ' + when + ' · 排队时可能推后';
        }
        return planned || earliest ? '已到复查时间' : '';
    }

    function accountContent(row, readable, status, canDispatch, state, stale) {
        const children = [detail('生图供应 · ' + status)];
        const supply = row.image_supply;
        if (supply) {
            if (state !== states.ready && state !== status) children.push(detail((stale ? '上次供应状态 · ' : '供应状态 · ') + state));
            if (supply.enrollment_source === 'direct_image') {
                children.push(detail('生图直登' + ((row.source_version ?? row.credential_version) === 0 ? ' · 尚未进行 Codex 登录' : '')));
            } else if (supply.enrollment_source === 'auth_free') children.push(detail('普通 Free 供应'));
            if (supply.supplier) children.push(detail('供应商 · ' + supply.supplier));
            const balance = validNumber(supply.quota_remaining) ? String(supply.quota_remaining) : '未知';
            const cooldown = supply.dispatch_block_reason === 'image_poll_cooldown';
            const quotaLabel = stale ? '额度上次记录' : cooldown && supply.quota_remaining > 0 ? '最近核验余额'
                : !canDispatch && supply.quota_remaining > 0 ? '上次余额' : '剩余额度';
            const reset = !stale && quota.estimatedReset?.(supply);
            children.push(detail(stale && !quota.hasQuotaRecord(supply) ? '额度暂无记录'
                : quotaLabel + ' ' + balance + (reset ? ' · 预计重置 ' + formatDate(reset) : '')));
            if (canDispatch && supply.quota_mode === 'unreported') children.push(detail(unreportedLabel));
            children.push(detail('该账号额度最近核验 · ' + (diagnosticTime(supply.quota_checked_at) || '时间未知')));
            const cooldownUntil = diagnosticTime(supply.cooldown_until);
            if (cooldownUntil) children.push(detail((stale ? '上次冷却记录至 · ' : '冷却至 · ') + cooldownUntil));
            else if (cooldown && !stale) children.push(detail('冷却结束时间待确认'));
            const plan = checkPlan(supply, stale);
            if (plan) children.push(detail(plan));
            children.push(detail('最近生图检查 · ' + (diagnosticTime(supply.checked_at) || '时间未知')));
            children.push(...taskDetails(supply, stale));
        }
        const actions = Object.keys(actionMessages).filter(action => Array.isArray(row.image_actions) && row.image_actions.includes(action) &&
            !(action === 'retry' && retryBlocked(supply?.current_task)));
        const repair = credentialRepairSource(row);
        if (!actions.length && !repair) return children;
        const toolbar = document.createElement('div');
        toolbar.className = 'history-toolbar image-supply-actions';
        for (const action of actions) {
            const button = document.createElement('button');
            button.type = 'button';
            button.className = 'btn-secondary';
            button.textContent = action === 'retry' ? '手动重试' : actionLabels[action];
            const message = action === 'retry' ? retryDescription(supply) : actionMessages[action];
            if (action === 'retry') button.title = message;
            button.dataset.imageSupplyAction = action;
            const allowed = () => isOpen() && readable() && canAct(row, action) && !sending && !pending;
            button.imageActionAvailable = () => !opening && allowed();
            button.disabled = !button.imageActionAvailable();
            button.addEventListener('click', () => {
                if (!button.imageActionAvailable()) return;
                return prepare([snapshot(row, action)], {title: actionLabels[action], confirmLabel: actionLabels[action],
                    message: `账号 ${row.account_id}。` + message, danger: action === 'remove'}, button, allowed);
            });
            toolbar.append(button);
        }
        if (repair) {
            const button = element('button', 'btn-secondary', '更新登录资料');
            button.type = 'button';
            button.dataset.imageSupplyAction = 'credentials';
            button.imageActionAvailable = () => isOpen() && readable() && currentRow(row) && !settingsSaving &&
                !retryBlocked(supply.current_task) && !opening && !sending && !pending;
            button.disabled = !button.imageActionAvailable();
            button.addEventListener('click', () => {
                if (button.imageActionAvailable()) window.imageBatchHost.edit(repair, button, 'image');
            });
            toolbar.append(button);
        }
        children.push(toolbar);
        return children;
    }

    function renderRows(rows) {
        displayedRows = rows;
        displayedUsageCurrent = usageSnapshotCurrent();
        const previous = quota.capture(ui.Rows);
        const items = rows.map(row => {
            const state = statusLabel(row);
            const usageStale = !displayedUsageCurrent || row.image_supply?.stale !== false;
            const canDispatch = !usageStale && state === states.ready;
            let status = '暂不可调度', showReason = true;
            if (usageStale) {
                showReason = pendingReceiptConflict(row.image_supply);
                status = showReason || quota.hasQuotaRecord(row.image_supply) ? '上次记录' : '暂无记录';
            } else if (canDispatch) {
                showReason = false;
                status = row.image_supply.quota_mode === 'unreported' ? '可调度 · 额度未知' : states.ready;
            }
            return quota.renderRow(row, {
                details: accountContent(row, () => displayedRows === rows, status, canDispatch, state, usageStale),
                status: showReason ? status + ' · ' + state : status, canDispatch, usageStale
            });
        });
        ui.Rows.replaceChildren(...items);
        quota.restore(ui.Rows, previous);
        controls();
    }

    function showListNotice() {
        let empty = '';
        if (listEmpty) {
            if (settingsFresh && !settings.configured) empty = '生图服务尚未配置。';
            else empty = listSearch ? '没有符合条件的账号。' : '暂无供应账号。';
        }
        const older = syncCurrent() && listPredatesSync(lastListAsOf);
        let note = '';
        if (older) note = listFresh ? ' · 早于最近完整同步，等待刷新' : ' · 早于最近完整同步，刷新中';
        else if (!usageSnapshotCurrent()) note = ' · 全池数据暂不可核实，仅显示上次记录';
        else if (overviewStale !== false) note = ' · 全池汇总暂不可用';
        ui.ListNotice.textContent = empty + '清单数据读取于 ' + formatDate(lastListAsOf) + note;
    }

    // While settings are pending, only withdraw conclusions. Never add availability from half a refresh.
    function withdrawStaleUsage(data) {
        if (!displayedUsageCurrent) return;
        if (data.overview_stale === true || (syncCurrent() && listPredatesSync(data.as_of))) {
            overviewStale = true;
            showSettings();
            return;
        }
        const stale = new Set(data.rows.filter(row => row.image_supply?.stale !== false).map(row => row.account_id));
        const affected = displayedRows.some(row => row.image_supply?.stale === false && stale.has(row.account_id));
        if (affected || data.overview_stale !== false) {
            // The previous total may include withdrawn rows. Only the server can supply the new total.
            overviewStale = undefined;
            drawOverview(overview);
            if (affected) renderRows(displayedRows.map(row => stale.has(row.account_id) && row.image_supply
                ? {...row, image_supply: {...row.image_supply, stale: true}} : row));
        }
    }

    async function loadList({settingsReady, retryOlder = true} = {}) {
        clearTimeout(searchTimer);
        searchTimer = null;
        listRead?.abort();
        if (!isOpen() || settingsSaving) return;
        settingsReady ??= loadSettings();
        const read = new AbortController();
        listRead = read;
        listFresh = false;
        controls();
        const deadline = readDeadline(read);
        const query = new URLSearchParams({view: 'bindings', page: String(page), page_size: ui.PageSize.value, q: ui.Search.value.trim()});
        if (listSort) query.set('sort', listSort);
        try {
            const response = await fetchJSON('accounts?' + query, {signal: read.signal});
            if (!response.ok) throw Error();
            const data = await response.json();
            if (listRead !== read || !isOpen()) return;
            if (read.signal.aborted) throw read.signal.reason;
            if (!validNumber(data?.total) || !validNumber(data.overview?.bindings) || !validNumber(data.overview?.ready) ||
                !snapshotTime(data.as_of) ||
                !Array.isArray(data.rows) ||
                !data.rows.every(row => validNumber(row?.account_id) && row.account_id > 0)) throw Error();
            if (settingsRead) withdrawStaleUsage(data);
            await settingsReady;
            if (listRead !== read || !isOpen()) return;
            if (read.signal.aborted) throw read.signal.reason;
            pages = Math.max(1, Math.ceil(data.total / Number(ui.PageSize.value)));
            if (page > pages) {
                page = pages;
                return loadList({settingsReady, retryOlder});
            }
            if (retryOlder && syncCurrent() && listPredatesSync(data.as_of)) {
                overviewStale = true;
                showSettings();
                return loadList({settingsReady, retryOlder: false});
            }
            overviewStale = data.overview_stale;
            lastListRefresh = refreshClock.format(new Date());
            lastListAsOf = data.as_of;
            listEmpty = !data.rows.length;
            listSearch = query.get('q');
            listFresh = true;
            drawOverview(data.overview);
            ui.PageInfo.textContent = `第 ${page} / ${pages} 页 · ${data.total} 个账号`;
            showListNotice();
            renderRows(data.rows);
        } catch (_) {
            if (listRead === read && isOpen()) {
                listFresh = false;
                ui.ListNotice.textContent = '清单读取失败，请刷新后重试。' +
                    (lastListRefresh ? '额度刷新失败，保留上次记录 · 清单数据读取于 ' + formatDate(lastListAsOf) : '');
                controls();
            }
        } finally {
            clearTimeout(deadline);
            if (listRead === read) {
                listRead = null;
                if (!listFresh && isOpen()) {
                    if (overview) drawOverview(overview);
                    if (displayedUsageCurrent) renderRows(displayedRows);
                    else controls();
                }
                else showRefreshStatus();
            }
        }
    }

    async function sendPending() {
        if (sending || !isOpen() || !pendingAllowed()) return;
        const batch = pending;
        sending = true;
        controls();
        let receiptNotice = '';
        try {
            while (batch.remaining.length && isOpen() && pendingAllowed()) {
                const request = batch.remaining[0];
                batch.uncertain = true;
                persist();
                const response = await fetchJSON('actions', {method: 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify(request)});
                // The administrator wrapper can reject an origin with plain text.
                const data = response.status === 403 ? null : await response.json();
                if (response.status === 409) {
                    batch.conflicts++;
                    ui.Notice.textContent = own(conflicts, data?.code) ? conflicts[data.code] : '账号状态已更新，请刷新后重新选择。';
                } else if ([400, 403, 404, 413, 415, 422].includes(response.status)) {
                    batch.rejected++;
                    ui.Notice.textContent = '请求未被接受，请刷新并核对账号状态。';
                } else if ([200, 202].includes(response.status) && data?.account_id === request.account_id &&
                    typeof data.operation_id === 'string' && data.operation_id && data.image_supply && Array.isArray(data.image_actions)) {
                    batch.accepted++;
                    receiptNotice = operationNotice(data);
                } else throw Error();
                batch.remaining.shift();
                batch.uncertain = false;
                persist();
                progress(batch);
            }
            if (!batch.remaining.length) {
                pending = null;
                if (!batch.conflicts && !batch.rejected) ui.Notice.textContent = receiptNotice || '操作已登记，后台继续处理。';
            }
        } catch (_) {
            ui.Notice.textContent = '提交结果待核对。重试会沿用原请求。';
        } finally {
            sending = false;
            controls();
            if (isOpen()) await loadList();
        }
    }

    async function prepare(snapshots, confirmation, trigger, allowed) {
        if (opening || sending || pending || !isOpen() || !snapshots.length) return;
        opening = true;
        controls();
        let accepted = false;
        try {
            accepted = await confirmAction(confirmation);
            if (!accepted) return;
            if (!allowed()) {
                ui.Notice.textContent = '清单已更新或状态暂不可核实，未提交操作。请刷新后重新选择。';
                return;
            }
            pending = {remaining: snapshots.map(request => ({...request, request_key: crypto.randomUUID()})),
                accepted: 0, conflicts: 0, rejected: 0, uncertain: false};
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

    function resetList(delay = 0) {
        listRead?.abort();
        settingsRead?.abort();
        listRead = settingsRead = null;
        listFresh = false;
        page = 1;
        clearTimeout(searchTimer);
        searchTimer = isOpen() ? setTimeout(loadList, delay) : null;
        controls();
    }

    // Ledger totals are descriptive only. Never feed them to drawOverview or currentRow.
    function showStatistics(failed) {
        if (!lastStatistics) {
            const message = '图服统计暂不可用，稍后重试';
            if (ui.Statistics.textContent !== message) ui.Statistics.textContent = message;
            return;
        }
        const {as_of, accounts, recorded_quota, unknown_quota} = lastStatistics;
        let quotaText = '暂无账面额度记录';
        if (accounts && accounts === unknown_quota) quotaText = '额度均未知';
        else if (accounts) quotaText = '已记录余额合计 ' + recorded_quota + '（含暂停账号，不代表可派额度）' +
            (unknown_quota ? ' · 另有 ' + unknown_quota + ' 个账号额度未知' : '');
        const note = failed ? '图服统计刷新失败，保留上次记录 · ' : '图服账面统计 · ';
        const label = note + '非移除账号 ' + accounts + ' 个 · ' + quotaText + ' · 统计读取于北京时间 ';
        const timestamp = diagnosticTime(as_of);
        if (ui.Statistics.textContent === label + timestamp) {
            const time = ui.Statistics.lastElementChild;
            if (time.dateTime !== as_of) time.dateTime = as_of;
            return;
        }
        const time = document.createElement('time');
        time.dateTime = as_of;
        time.textContent = timestamp;
        ui.Statistics.replaceChildren(document.createTextNode(label), time);
    }

    async function loadStatistics() {
        if (!isOpen() || !ui.Statistics || statisticsRead) return;
        clearTimeout(statisticsTimer);
        statisticsTimer = null;
        const read = new AbortController();
        statisticsRead = read;
        let delay = 30000;
        const deadline = readDeadline(read);
        try {
            const response = await fetchJSON('statistics', {signal: read.signal});
            if (!response.ok) throw Error();
            const {snapshot, refresh_failed, refresh_after_ms} = await response.json();
            if (statisticsRead !== read || !isOpen()) return;
            if (read.signal.aborted) throw read.signal.reason;
            if (validNumber(refresh_after_ms)) delay = Math.min(3600000, Math.max(1000, refresh_after_ms));
            const {as_of, accounts, recorded_quota, unknown_quota} = snapshot || {};
            if (refresh_failed !== false || !snapshotTime(as_of) || ![accounts, recorded_quota, unknown_quota].every(validNumber) ||
                unknown_quota > accounts || (accounts === unknown_quota && recorded_quota !== 0)) throw Error();
            lastStatistics = snapshot;
            showStatistics(false);
        } catch {
            if (statisticsRead === read && isOpen()) showStatistics(true);
        } finally {
            clearTimeout(deadline);
            if (statisticsRead === read) {
                statisticsRead = null;
                if (manualStatisticsRead === read) {
                    manualStatisticsRead = null;
                    showRefreshStatus();
                }
                if (isOpen()) statisticsTimer = setTimeout(loadStatistics, delay);
            }
        }
    }

    function refresh(event) {
        if (event?.type === 'click' && refreshBusy()) return;
        clearTimeout(timer);
        clearInterval(countdownTimer);
        if (!isOpen()) {
            clearTimeout(statisticsTimer);
            statisticsTimer = null;
            statisticsRead?.abort();
            statisticsRead = manualStatisticsRead = null;
            clearTimeout(searchTimer);
            searchTimer = null;
            listRead?.abort();
            settingsRead?.abort();
            listRead = settingsRead = null;
            listFresh = settingsFresh = false;
            showSettings();
            return;
        }
        quota.updateCountdowns(ui.Rows);
        countdownTimer = setInterval(() => {
            if (displayedSyncAge !== syncAge()) showSettings();
            quota.updateCountdowns(ui.Rows);
        }, 1000);
        if (!statisticsTimer || event?.type === 'click') void loadStatistics();
        if (event?.type === 'click') manualStatisticsRead = statisticsRead;
        void loadList();
        timer = setTimeout(refresh, 60000);
    }

    function navigate() {
        if (location.hash === lastHash && panel.hidden === lastPanelHidden) return;
        lastHash = location.hash;
        lastPanelHidden = panel.hidden;
        if (isOpen()) document.getElementById('freeTitle').focus();
        refresh();
    }

    entry.addEventListener('click', () => { location.hash = '#free-accounts'; });
    document.getElementById('freeBack').addEventListener('click', () => {
        location.hash = '#panel-history';
        setTimeout(() => entry.focus(), 0);
    });
    ui.Enabled.addEventListener('change', saveSettings);
    ui.BoundTab.addEventListener('click', () => showDirectory(false));
    ui.UnboundTab.addEventListener('click', () => showDirectory(true));
    const numericSorts = [
        {button: ui.GeneratedSort, key: 'generated', label: '累计出图', heading: '累计出图'},
        {button: ui.Sort, key: 'quota', label: '剩余额度', heading: '本周期额度 · 每格 1 份'}
    ];
    function updateSortHeadings() {
        for (const {button, key, label, heading} of numericSorts) {
            const descending = listSort === key + '_desc';
            const ascending = listSort === key + '_asc';
            const active = descending || ascending;
            button.textContent = active ? label + (descending ? ' ↓' : ' ↑') : heading + ' ↕';
            button.setAttribute('aria-pressed', String(active));
            button.setAttribute('aria-label', active
                ? label + (descending ? '从高到低，点击改为从低到高' : '从低到高，点击改为从高到低')
                : '按' + label + '从高到低排序');
        }
        ui.RecentSort.textContent = listSort ? '最近使用' : '最近使用 ↓';
        ui.RecentSort.setAttribute('aria-pressed', String(!listSort));
    }
    for (const {button, key} of numericSorts) {
        button.addEventListener('click', () => {
            listSort = key + (listSort === key + '_desc' ? '_asc' : '_desc');
            updateSortHeadings();
            resetList();
        });
    }
    ui.RecentSort.addEventListener('click', () => {
        if (!listSort) return;
        listSort = '';
        updateSortHeadings();
        resetList();
    });
    ui.Search.addEventListener('input', () => resetList(250));
    ui.PageSize.addEventListener('change', () => resetList());
    ui.Prev.addEventListener('click', () => { if (!ui.Prev.disabled) { page--; return loadList(); } });
    ui.Next.addEventListener('click', () => { if (!ui.Next.disabled) { page++; return loadList(); } });
    ui.Retry.addEventListener('click', sendPending);
    refreshButton.addEventListener('click', refresh);
    window.addEventListener('hashchange', navigate);
    window.addEventListener('popstate', navigate);
    document.addEventListener('auth-tab-changed', navigate);
    document.addEventListener('visibilitychange', refresh);
    document.addEventListener('auth-free-credentials-saved', event => {
        if (event.detail?.target === 'image' && isOpen()) ui.Notice.textContent = event.detail.state === 'image_waiting_receipt'
            ? '资料已保存，等待生图验收回执。' : '资料已保存，后台会继续生图。';
        return loadList();
    });
    document.addEventListener('auth-open-image-supply', event => {
        ui.Search.value = String(event.detail.query || '');
        showDirectory(false);
        if (location.hash === '#free-accounts') resetList();
        else { page = 1; location.hash = '#free-accounts'; }
    });
    document.addEventListener('auth-free-record-unavailable', loadList);
    if (pending) {
        progress(pending);
        ui.Notice.textContent = '还有待核对的账号，请继续原提交。';
    }
    showDirectory(false);
    updateSortHeadings();
    drawOverview(null);
    refresh();
})();
