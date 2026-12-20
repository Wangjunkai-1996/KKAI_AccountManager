(() => {
    'use strict';

    const clock = new Intl.DateTimeFormat('zh-CN', {timeZone: 'Asia/Shanghai', hour: '2-digit', minute: '2-digit', hourCycle: 'h23'});
    const day = new Intl.DateTimeFormat('zh-CN', {timeZone: 'Asia/Shanghai', month: 'long', day: 'numeric'});
    const fullDate = new Intl.DateTimeFormat('zh-CN', {timeZone: 'Asia/Shanghai', year: 'numeric', month: '2-digit', day: '2-digit',
        hour: '2-digit', minute: '2-digit', second: '2-digit', hourCycle: 'h23'});
    const codes = {
        upstream_401: '上游拒绝授权', token_revoked: '生图授权已撤销', invalid_grant: '生图授权已失效',
        account_deleted: '账号已删除', account_deactivated: '账号已停用', payment_required: '上游要求付款',
        subscription_expired: '订阅已过期', deactivated_workspace: '工作区已停用', plan_missing: '缺少网页账号信息',
        plan_conflict: '网页账号或工作区待复核', paid_plan: '此前检测到付费套餐', identity_mismatch: '账号身份不匹配',
        quota_unknown: '上游未返回额度', quota_exhausted: '生图额度耗尽', upstream_429: '上游请求限流',
        upstream_403: '上游拒绝访问', upstream_timeout: '上游响应超时', upstream_5xx: '上游服务异常',
        invalid_client: '授权客户端无效', worker_timeout: '执行超时', worker_failed: '执行进程失败',
        lease_revoked: '本次执行已被撤销', invalid_image: '返回图片未通过校验', no_image: '上游未返回图片',
        image_local_file_required: '提示词依赖本机文件，请在本机运行项目或上传参考图',
        image_text_only: '上游仅返回文字，请直接描述所需画面',
        image_result_missing: '已检查上游结果，未取得图片',
        image_upstream_quota_exhausted: '上游账号报告生图额度不足',
        worker_interrupted: '执行进程中断', upscale_failed: '本地图片放大失败',
        upstream_connection_error: '上游连接失败', upstream_stream_error: '上游响应流异常',
        upstream_response_invalid: '上游响应格式异常', upstream_http_error: '上游返回 HTTP 错误',
        upstream_transport_error: '上游网络传输失败', local_processing_error: '本地处理失败',
        worker_start_failed: '执行进程启动失败', worker_protocol_error: '执行进程返回的数据格式异常'
    };
    const stages = {identity: '身份校验', plan: '套餐校验', quota: '额度检查', refresh: '授权刷新',
        generate: '提交生图', poll: '等待出图', download: '下载图片', stream: '读取上游响应流',
        process: '本地处理', upload: '上传参考图', prepare: '准备生图', unknown: '阶段未知'};
    const validCount = value => Number.isSafeInteger(value) && value >= 0;
    const milliseconds = value => typeof value === 'string' ? Date.parse(value) : NaN;
    const rowState = new WeakMap();

    function el(tag, className, value) {
        const element = document.createElement(tag);
        if (className) element.className = className;
        if (value !== undefined) element.textContent = value;
        return element;
    }

    function button(className, label) {
        const result = el('button', className, label);
        result.type = 'button';
        return result;
    }

    function countdown(left) {
        if (left <= 0) return '等待额度同步';
        if (left < 60000) return '不足 1 分钟';
        const minutes = Math.ceil(left / 60000);
        const hours = Math.floor(minutes / 60);
        if (hours >= 24) return Math.floor(hours / 24) + ' 天' + (hours % 24 ? ' ' + hours % 24 + ' 小时' : '');
        if (hours) return hours + ' 小时' + (minutes % 60 ? ' ' + minutes % 60 + ' 分钟' : '');
        return minutes + ' 分钟';
    }

    function currentReset(supply, now) {
        const reset = milliseconds(supply.quota_reset_at);
        if (Object.hasOwn(supply, 'quota_mode') || supply.stale ||
            !(reset > now) || supply.quota_checked_at != null && !(reset > milliseconds(supply.quota_checked_at))) return null;
        return supply.quota_reset_at;
    }

    function estimatedReset(supply, now = Date.now()) {
        if (supply.quota_remaining !== 0 ||
            Object.hasOwn(supply, 'dispatch_block_reason') && supply.dispatch_block_reason !== 'quota_zero') return null;
        return currentReset(supply, now);
    }

    function updateCountdowns(root) {
        const now = Date.now();
        for (const node of root.querySelectorAll('[data-reset-at]')) {
            const label = countdown(Number(node.dataset.resetAt) - now);
            if (label !== node.textContent) node.textContent = label;
        }
    }

    function hasQuotaRecord(supply) {
        return validCount(supply?.quota_remaining) || supply?.quota_remaining === null &&
            (Number.isFinite(milliseconds(supply.quota_checked_at)) || supply.quota_mode === 'unreported');
    }

    function describe(event) {
        const at = milliseconds(event.at);
        const parts = [Number.isFinite(at) ? fullDate.format(at) : '时间未知'];
        if (event.outcome === 'success') parts.push('成功出图');
        else {
            const diagnostic = event.diagnostic;
            const hasDiagnostic = typeof diagnostic?.id === 'string' && /^[0-9a-f]{32}$/.test(diagnostic.id);
            const {stage, code} = hasDiagnostic ? diagnostic : event;
            // Older workers defaulted to generate when they had no observation.
            const legacyFallback = !hasDiagnostic && code === 'worker_failed';
            const recordedStage = Object.hasOwn(stages, stage) && !(legacyFallback && stage === 'generate');
            if (recordedStage) parts.push(stages[stage]);
            if (code === 'worker_failed') {
                const reason = legacyFallback ? (recordedStage ? '具体原因未记录' : '具体阶段和原因未记录') : '原因未分类';
                parts.push('执行进程失败，' + reason + ' (worker_failed)');
            } else {
                parts.push(Object.hasOwn(codes, code) ? codes[code] + ' (' + code + ')' : '生图失败，服务未提供具体原因');
            }
            if (hasDiagnostic) parts.push('诊断编号 ' + diagnostic.id);
        }
        if (Number.isInteger(event.http_status) && event.http_status >= 100 && event.http_status <= 599) parts.push('HTTP ' + event.http_status);
        parts.push(event.charge === 'used' ? '已记本地用量' : event.charge === 'unused' ? '未记本地用量' : '用量待确认');
        return parts.join(' · ');
    }

    function renderRow(row, {expanded = false, details = [], status = '', canDispatch = true, usageStale = false} = {}) {
        const supply = row.image_supply || {};
        canDispatch = canDispatch && !usageStale;
        const total = validCount(supply.quota_total) ? supply.quota_total : null;
        const remaining = validCount(supply.quota_remaining) ? supply.quota_remaining : null;
        const spent = total !== null && remaining !== null && remaining <= total ? total - remaining : null;
        const resetAt = milliseconds(supply.quota_reset_at);
        const usedAt = milliseconds(supply.last_used_at);
        const cycleKey = Number.isFinite(resetAt) ? String(resetAt) : 'unknown';
        const availableEvents = Array.isArray(supply.recent_usage) ? supply.recent_usage : [];
        const attempts = availableEvents.filter(event => event && ['success', 'failure'].includes(event.outcome)).sort((a, b) => a.seq - b.seq);
        const readAt = Date.now();
        const ranges = Array.isArray(supply.cycle_success_ranges) && Number.isFinite(resetAt) ? supply.cycle_success_ranges : [];
        const bySlot = new Map();
        const unassigned = [];
        const observedUsed = [];
        let pendingFailures = [];
        const uncertain = [];
        for (const event of attempts) {
            const originalReset = milliseconds(event.cycle_reset_at);
            if (!Number.isFinite(resetAt) || originalReset !== resetAt) {
                unassigned.push(...pendingFailures);
                pendingFailures = [];
                // Both refill estimates are still ahead. Only the recorded debit is certain.
                if (total === null && event.charge === 'used' && originalReset > readAt && resetAt > readAt &&
                    milliseconds(event.at) <= readAt) {
                    observedUsed.push([event]);
                } else unassigned.push(event);
            } else if (total !== null && Number.isInteger(event.slot) && event.slot > 0 && event.slot <= total && event.charge !== 'unknown') {
                if (!bySlot.has(event.slot)) bySlot.set(event.slot, []);
                bySlot.get(event.slot).push(event);
            } else if (total === null && event.charge === 'used') {
                observedUsed.push([...pendingFailures, event]);
                pendingFailures = [];
            } else if (total === null && event.outcome === 'failure' && event.charge === 'unused') {
                pendingFailures.push(event);
            } else if (event.outcome === 'failure' && event.charge === 'unknown') {
                // A possible debit breaks the link between earlier retries and the next visible unit.
                unassigned.push(...pendingFailures);
                pendingFailures = [];
                uncertain.push(event);
            } else unassigned.push(event);
        }
        if (remaining === null || remaining === 0) {
            unassigned.push(...pendingFailures);
            pendingFailures = [];
        }
        const visibleUnits = total ?? Math.min(Number.MAX_SAFE_INTEGER, observedUsed.length + (remaining ?? 0));

        const section = el('section', 'qs-record');
        section.dataset.imageSupplyId = String(row.account_id);
        const grid = el('div', 'qs-grid qs-row');
        const account = button('qs-user');
        const name = row.email || '主档已清理';
        account.title = name;
        const avatar = el('span', 'qs-avatar', name[0]);
        avatar.setAttribute('aria-hidden', 'true');
        const identity = el('span', 'qs-id');
        const recorded = validCount(supply.successful_images_total);
        const generatedValue = recorded ? String(supply.successful_images_total) : '—';
        const generated = el('div', 'qs-generated');
        generated.append(el('b', 'qs-generated-value', generatedValue));
        if (recorded) generated.append(el('small', '', '张'));
        const idLine = el('small', '', 'ID ' + row.account_id + (status ? ' · ' + status : ''));
        idLine.append(el('span', 'qs-generated-mobile', ' · 累计出图 ' + generatedValue + (recorded ? ' 张' : '')));
        identity.append(el('span', 'qs-name', name), idLine);
        account.append(avatar, identity);
        const meter = el('div', 'qs-meter');
        const count = el('div', 'qs-meter-top');
        const previousBalance = remaining > 0 && !canDispatch;
        const quotaRecorded = hasQuotaRecord(supply);
        const balanceLabel = usageStale ? (quotaRecorded ? '上次记录' : '额度') : previousBalance ? '上次余额' : '剩余';
        const balanceValue = usageStale && !quotaRecorded ? '暂无记录' : remaining === null ? '未知' : String(remaining);
        count.append(el('span', '', balanceLabel), el('strong', '', balanceValue),
            el('span', '', total === null ? '总额待确认' : '/ ' + total));
        const rail = el('div', 'qs-rack');
        rail.setAttribute('role', 'group');
        rail.setAttribute('aria-label', usageStale ? '上次记录的额度槽位' : total === null ? '本地用量和剩余额度' : '本周期额度槽位');
        meter.append(count);
        const quotaAt = milliseconds(supply.quota_checked_at);
        if (row.image_supply) meter.append(el('small', 'qs-gap', Number.isFinite(quotaAt) ? '额度核验 ' + fullDate.format(quotaAt) : '额度核验时间未知'));
        if (visibleUnits > 0 || total !== null) meter.append(rail);

        const hasUsageTime = Number.isFinite(usedAt);
        const when = el('div', 'qs-time', hasUsageTime ? clock.format(usedAt) : '—');
        if (hasUsageTime) {
            when.append(el('small', '', day.format(usedAt) + (usageStale ? ' · 上次记录' : '')));
            when.title = '北京时间 ' + fullDate.format(usedAt);
        } else when.append(el('small', '', '暂无使用记录'));
        const detail = el('div', 'qs-detail');
        detail.id = 'quota-detail-' + row.account_id;
        detail.setAttribute('role', 'region');
        detail.setAttribute('aria-label', '额度与生图记录详情');
        detail.hidden = true;
        const accountDetail = el('div', 'qs-account-details');
        accountDetail.id = 'quota-account-' + row.account_id;
        accountDetail.append(...details);
        account.setAttribute('aria-controls', accountDetail.id);
        const showAccount = open => {
            account.setAttribute('aria-expanded', String(open));
            accountDetail.hidden = !open;
        };
        showAccount(expanded);
        account.addEventListener('click', () => showAccount(accountDetail.hidden));

        let activeKey = '', pinned = false, page = 0;
        const entries = new Map();
        function inspect(key, pin = false) {
            const old = entries.get(activeKey);
            if (old) old.control.setAttribute('aria-pressed', 'false');
            const entry = entries.get(key);
            activeKey = entry ? key : '';
            pinned = !!entry && pin;
            detail.hidden = !entry;
            if (!entry) return;
            entry.control.setAttribute('aria-pressed', 'true');
            detail.className = 'qs-detail' + (entry.red ? ' red' : '');
            detail.replaceChildren(el('span', 'qs-label', entry.label), el('span', '', entry.message));
            if (entry.history.length) {
                const log = el('ul', 'qs-log');
                for (const event of [...entry.history].reverse()) {
                    log.append(el('li', event.outcome === 'failure' ? 'qs-log-failure' : 'qs-log-success', describe(event)));
                }
                detail.append(log);
            }
        }
        function inspectable(control, key, label, message, history = [], red = false) {
            control.dataset.quotaKey = key;
            control.setAttribute('aria-controls', detail.id);
            control.setAttribute('aria-label', label + ' · ' + message);
            control.setAttribute('aria-pressed', 'false');
            entries.set(key, {control, label, message, history, red});
            control.addEventListener('pointerenter', event => {
                if (event.pointerType === 'mouse' && activeKey !== key) inspect(key);
            });
            control.addEventListener('focus', () => { if (activeKey !== key) inspect(key); });
            control.addEventListener('click', () => inspect(activeKey === key && pinned ? '' : key, true));
            return control;
        }

        const estimate = !usageStale && estimatedReset(supply, readAt);
        const reset = estimate ? button('qs-countdown') : el('span', 'qs-countdown');
        reset.append(el('span', 'qs-countdown-label', '重置 '));
        if (estimate) {
            const stamp = el('time', '', countdown(resetAt - readAt));
            stamp.dateTime = estimate;
            stamp.dataset.resetAt = String(resetAt);
            reset.append(stamp);
            inspectable(reset, 'reset-' + cycleKey, '预计重置', '北京时间 ' + fullDate.format(resetAt));
        } else {
            const availableWithReset = canDispatch && remaining > 0 && !Object.hasOwn(supply, 'dispatch_block_reason') &&
                currentReset(supply, readAt);
            reset.append(el('span', '', availableWithReset ? '额度未用完' : '时间未知'));
        }
        grid.append(account, generated, meter, reset, when);
        section.append(grid, detail, accountDetail);
        section.addEventListener('pointerleave', () => {
            if (!pinned && !section.contains(document.activeElement)) inspect('');
        });
        section.addEventListener('focusout', event => {
            if (!pinned && !section.contains(event.relatedTarget)) inspect('');
        });
        section.addEventListener('keydown', event => {
            if (event.key === 'Escape' && activeKey) { inspect(''); event.stopPropagation(); }
        });

        function mark(label, key, tone, message, history, red) {
            const unit = button('qs-unit ' + tone);
            const symbol = tone.includes('qs-failed') ? '×' : tone === 'qs-unverified' ? '?' : '';
            unit.append(el('span', 'qs-mark', symbol));
            inspectable(unit, key, label, message, history, red);
            return unit;
        }
        function slot(position) {
            const history = bySlot.get(position) || [];
            const failed = history.some(event => event.outcome === 'failure');
            const success = ranges.some(([start, end]) => start <= position && position <= end)
                || history.some(event => event.outcome === 'success');
            const latest = history.at(-1);
            let tone = 'qs-open', message = '本周期可用，尚无使用记录';
            if (success) {
                tone = 'qs-good' + (failed ? ' qs-scar' : '');
                message = '已成功出图' + (failed ? '，含此前失败记录' : '');
            } else if (failed) {
                tone = 'qs-failed' + (history.some(event => event.charge === 'used') ? ' qs-charged' : '');
                message = describe(latest);
            } else if (spent === null) {
                tone = 'qs-unverified';
                message = '此格使用情况待确认';
            } else if (position <= spent) {
                tone = 'qs-spent';
                message = '此份额度已消耗，暂无逐次使用记录';
            } else if (!canDispatch) {
                tone = 'qs-unverified';
                message = usageStale ? '当前可用性未知' : '当前暂不可派单';
            }
            return mark((usageStale ? '上次记录 · ' : '') + '第 ' + position + ' 格', 'slot-' + cycleKey + '-' + position, tone, message,
                failed && !success ? history.slice(0, -1) : history, failed);
        }
        function balanceUnit(position) {
            const history = observedUsed[position - 1];
            if (history) {
                const result = history.at(-1);
                const failed = result.outcome === 'failure';
                const tone = failed ? 'qs-failed qs-charged' : history.length > 1 ? 'qs-good qs-scar' : 'qs-good';
                const adjusted = milliseconds(result.cycle_reset_at) !== resetAt;
                const message = describe(result) + (adjusted ? ' · 预计重置时间已调整 · 槽位待确认' : '');
                return mark('已记本地用量', 'slot-used-' + result.seq + '-' + result.at, tone, message, history.slice(0, -1), failed);
            }
            const available = position - observedUsed.length;
            const failure = available === 1 ? pendingFailures.at(-1) : null;
            return mark((usageStale ? '上次记录' : canDispatch ? '可用额度' : '上次余额') + ' · 第 ' + available + ' 份',
                'slot-' + cycleKey + (failure ? '-retry-' + failure.seq : '-available-' + available),
                failure ? 'qs-failed' : canDispatch ? 'qs-open' : 'qs-unverified',
                failure ? describe(failure) : usageStale ? '当前可用性未知' : canDispatch ? '当前可用' : '当前暂不可派单',
                failure ? pendingFailures.slice(0, -1) : [], !!failure);
        }
        const perPage = 50;
        function drawRack(nextPage = 0) {
            const oldKeys = [...entries.keys()].filter(key => key.startsWith('slot-'));
            for (const key of oldKeys) entries.delete(key);
            rail.replaceChildren();
            page = visibleUnits ? Math.min(nextPage, Math.ceil(visibleUnits / perPage) - 1) : 0;
            const start = page * perPage;
            const end = Math.min(visibleUnits, start + perPage);
            let group;
            for (let i = start; i < end; i++) {
                if ((i - start) % 5 === 0) { group = el('div', 'qs-five'); rail.append(group); }
                const unit = total === null ? balanceUnit(i + 1) : slot(i + 1);
                unit.tabIndex = i === start ? 0 : -1;
                group.append(unit);
            }
            if (visibleUnits > perPage) {
                const paging = el('div', 'qs-slot-paging');
                const prev = button('qs-unassigned', '‹'), next = button('qs-unassigned', '›');
                prev.disabled = page === 0;
                next.disabled = end >= visibleUnits;
                prev.setAttribute('aria-label', '上一组额度槽位');
                next.setAttribute('aria-label', '下一组额度槽位');
                for (const [control, step] of [[prev, -1], [next, 1]]) {
                    control.addEventListener('click', () => { inspect(''); drawRack(page + step); rail.querySelector('.qs-unit')?.focus(); });
                }
                paging.append(prev, el('span', 'qs-gap', (start + 1) + '–' + end), next);
                rail.append(paging);
            }
        }
        if (visibleUnits > 0) drawRack();
        rail.addEventListener('keydown', event => {
            if (!['ArrowLeft', 'ArrowRight', 'Home', 'End'].includes(event.key)) return;
            const units = [...rail.querySelectorAll('.qs-unit')];
            const i = units.indexOf(event.target);
            if (i < 0) return;
            event.preventDefault();
            const position = {Home: 0, End: units.length - 1, ArrowLeft: Math.max(0, i - 1), ArrowRight: Math.min(units.length - 1, i + 1)}[event.key];
            units[i].tabIndex = -1;
            units[position].tabIndex = 0;
            pinned = false;
            units[position].focus();
        });
        if (uncertain.length) {
            const text = '失败 ' + uncertain.length + ' 次 · 用量待确认';
            const trigger = button('qs-unassigned qs-uncertain');
            trigger.append(el('span', 'qs-log-failure', '× ' + text));
            meter.append(inspectable(trigger, 'uncertain-' + cycleKey, text,
                describe(uncertain.at(-1)), uncertain.slice(0, -1), true));
        }
        if (unassigned.length) {
            unassigned.sort((a, b) => a.seq - b.seq);
            const text = '其他尝试 · ' + unassigned.length + ' 次';
            const activity = el('div', 'qs-attempts qs-meter-top');
            activity.setAttribute('role', 'group');
            activity.setAttribute('aria-label', '其他生图尝试');
            activity.append(inspectable(button('qs-unassigned', text), 'other', text, '以下记录未归入本周期槽位。', unassigned));
            for (const event of unassigned.slice(-6)) {
                const failed = event.outcome === 'failure';
                const marker = button('qs-attempt');
                marker.append(el('span', failed ? 'qs-log-failure' : 'qs-log-success', failed ? '×' : '✓'));
                activity.append(inspectable(marker, 'attempt-' + event.seq + '-' + event.at,
                    failed ? '其他尝试 · 失败' : '其他尝试 · 成功', describe(event), [], failed));
            }
            meter.append(activity);
        } else if (total === null && remaining === null && !attempts.length) meter.append(el('small', 'qs-gap', '暂无使用记录'));

        rowState.set(section, {
            capture() {
                const focus = document.activeElement;
                const focusKey = !section.contains(focus) ? null : focus === account ? 'account'
                    : focus.dataset.quotaKey || focus.dataset.imageSupplyAction || 'account';
                return {expanded: !accountDetail.hidden, activeKey, pinned, focusKey, page, cycleKey};
            },
            restore(state) {
                showAccount(state.expanded);
                if (visibleUnits > 0 && state.page && state.cycleKey === cycleKey) drawRack(state.page);
                const focused = state.focusKey;
                if (focused) {
                    const target = entries.get(focused)?.control || [...accountDetail.querySelectorAll('[data-image-supply-action]')]
                        .find(action => action.dataset.imageSupplyAction === focused) || account;
                    if (target.dataset.quotaKey?.startsWith('slot-')) {
                        for (const unit of rail.querySelectorAll('.qs-unit')) unit.tabIndex = unit === target ? 0 : -1;
                    }
                    target.focus({preventScroll: true});
                }
                inspect(state.activeKey, state.pinned);
            }
        });
        return section;
    }

    function capture(root) {
        const state = new Map();
        for (const row of root.children) {
            const value = rowState.get(row)?.capture();
            if (value && (value.activeKey || value.expanded || value.focusKey || value.page)) state.set(row.dataset.imageSupplyId, value);
        }
        return state;
    }

    function restore(root, state) {
        if (!state?.size) return;
        for (const row of root.children) {
            const previous = state.get(row.dataset.imageSupplyId);
            if (previous) rowState.get(row)?.restore(previous);
        }
    }

    window.imageSupplyQuota = {renderRow, capture, restore, updateCountdowns, estimatedReset, hasQuotaRecord};
})();
