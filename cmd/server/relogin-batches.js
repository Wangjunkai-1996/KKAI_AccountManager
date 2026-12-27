/* Durable original-account recovery. This page never owns an OAuth queue. */
(() => {
    const $ = id => document.getElementById(id);
    if (!$('panel-batches')) return;
    $('batchHistoryDisclosure').open=!window.matchMedia('(max-width:600px)').matches;
    const labels = {running:'执行中', queued:'排队', delivering:'更新原账号', pausing:'正在暂停', paused:'已暂停', canceling:'正在取消', completed:'已结束', canceled:'已取消', success:'恢复成功', email_skipped:'邮箱验证跳过', failed:'失败', blocked:'未执行', review:'后台核对中', waiting:'等待原任务'};
    const stageLabels = {binding:'核对绑定',login:'重新登录',delivering:'写回原账号',queued:'等待处理'};
    const retryable = new Set(['failed','email_skipped','blocked','canceled']);
    const terminal = state => !['queued','running','delivering','waiting','review'].includes(state);
    const selected = new Set(), retrySelection = new Set(), expanded = new Set();
    let currentID = 0, batch = null, parentID = 0, loading = false, submitting = false, rows = [], request = null, lastUpdate = '', timer;
    const pendingKey = 'auth-original-relogin-request-v1';
    try { request = JSON.parse(localStorage.getItem(pendingKey) || 'null'); } catch { /* browser storage unavailable */ }
    const text = (id, value) => { if ($(id).textContent !== String(value)) $(id).textContent = value; };
    const time = at => new Date(at).toLocaleString('zh-CN', {hour12:false});
    const notice = (message, error = false) => { text('batchNotice',message); $('batchNotice').dataset.error = String(error); };
    const esc = value => escapeHTML(String(value ?? ''));
    async function api(url, options = {}) {
        const response = await adminFetch(url, {...options, signal:AbortSignal.timeout(45000), headers:{'Content-Type':'application/json',Accept:'application/json',...options.headers}});
        const data = await response.json().catch(() => ({}));
        if (!response.ok || data.success === false) { const e = new Error(data.message || `读取失败（HTTP ${response.status}）`); e.status = response.status; e.code = data.code; throw e; }
        return data;
    }
    function saveRequest(value) {
        request = value;
        try { if (value) localStorage.setItem(pendingKey,JSON.stringify(value)); else localStorage.removeItem(pendingKey); } catch { /* same-page retries still retain the exact request */ }
    }
    function visible() { return !$('panel-batches').hidden; }
    function showDetail(id, changeURL = true) {
        currentID = Number(id); expanded.clear(); retrySelection.clear(); $('batchItems').replaceChildren();
        $('batchDraft').hidden = true; $('batchDetail').hidden = false; $('batchWelcome').hidden = true;
        window.AuthTabs.select('batches');
        if (changeURL) window.history.replaceState(null,'',`#panel-batches?batch=${currentID}`);
        void refresh();
    }
    async function refresh() {
        if (loading || !visible() || adminSessionExpired) return;
        loading = true; $('batchRefresh').disabled = true;
        try {
            const data = await api('/api/relogin-batches');
            if (request) {
                const accepted = data.batches.find(b => b.request_key === request.request_key);
                if (accepted) { saveRequest(null); currentID = accepted.id; $('batchDraft').hidden = true; $('batchDetail').hidden = false; $('batchWelcome').hidden = true; window.history.replaceState(null,'',`#panel-batches?batch=${currentID}`); }
            }
            renderBatchHistory(data.batches);
            if (currentID) {
                const expected = currentID;
                const detail = await api('/api/relogin-batches/'+expected);
                if (currentID === expected) {batch = detail.batch;renderDetail();}
            }
            lastUpdate = new Date().toLocaleTimeString('zh-CN',{hour12:false});
            notice(data.worker_running===false ? `后台执行当前不可用，更新于 ${lastUpdate}。请检查服务配置或存储后恢复。` : `服务端记录 · 更新于 ${lastUpdate}。页面关闭不影响执行。`,data.worker_running===false);
        } catch (error) { notice(`${error.message}${lastUpdate ? '；显示上次 '+lastUpdate+' 的记录，暂非实时状态' : ''}。可点击刷新重新连接。`,true); }
        finally { loading = false; $('batchRefresh').disabled = false; }
    }
    function renderBatchHistory(batches) {
        $('batchHistoryEmpty').hidden = batches.length > 0;
        const host = $('batchHistoryList'), keep = new Set();
        for (const b of batches) {
            keep.add(String(b.id));
            let li = host.querySelector(`[data-entry="${b.id}"]`);
            if (!li) {li = document.createElement('li');li.dataset.entry = b.id;li.innerHTML = `<button type="button" data-batch-id="${b.id}"><strong></strong><small></small></button>`;host.append(li);}
            const button = li.firstElementChild;
            button.setAttribute('aria-current',String(currentID === b.id));
            button.querySelector('strong').textContent = `批次 #${b.id} · ${((b.state==='completed' && b.counts.review) ? '后台核对中' : labels[b.state] || b.state)}`;
            const total = Object.values(b.counts).reduce((a,n)=>a+n,0);
            button.querySelector('small').textContent = `${time(b.created_at)} · ${total} 个账号${b.counts.review ? ' · '+b.counts.review+' 项后台核对' : ''}`;
        }
        [...host.children].forEach(li => {if (!keep.has(li.dataset.entry)) li.remove();});
        // Reorder only when necessary; polling keeps focused buttons in place.
        batches.forEach((b,index)=>{const li=host.querySelector(`[data-entry="${b.id}"]`);if(host.children[index]!==li)host.insertBefore(li,host.children[index]||null);});
    }
    function routeName(id) {const r=deliverySettings?.egress_routes?.find(r=>Number(r.id)===id);return r ? `${r.name}${r.public_ip?' · '+r.public_ip:''}` : id ? `出口 #${id}` : '保留各账号原 IP';}
    function groupName(id) {return deliverySettings?.groups?.find(g=>Number(g.id)===id)?.name || (id ? '分组 #'+id : '保留各账号原分组');}
    // Older releases stored a promise about waiting work even when none existed.
    function itemMessage(message) {
        return ({
            '自动核对完成，当前绑定为其他出口；上次登录失败，等待项可继续':'自动核对完成，当前绑定为其他出口，本次登录失败并已结束',
            '自动核对完成，所选出口绑定已生效；上次登录失败，等待项可继续':'自动核对完成，当前绑定与所选出口一致，本次登录失败并已结束',
            '自动核对完成，上次登录失败，等待项可继续':'自动核对完成，本次登录失败并已结束'
        })[message] || message;
    }
    function renderDetail() {
        const b = batch;
        text('batchTitle',`批次 #${b.id}`);text('batchState',((b.state==='completed' && b.counts.review) ? '后台核对中' : labels[b.state] || b.state));
        text('batchPolicy',`${time(b.created_at)} · ${routeName(b.route_id)} · ${groupName(b.group_id)} · 本次遇邮箱验证码跳过${b.parent_id?' · 重试自批次 #'+b.parent_id:''}`);
        const total=b.items.length, done=b.items.filter(i=>terminal(i.state)).length;
        $('batchProgress').max=Math.max(1,total);$('batchProgress').value=done;
        text('batchCounts',`${done} / ${total} 已结束 · 成功 ${b.counts.success||0} · 验证跳过 ${b.counts.email_skipped||0} · 失败 ${b.counts.failed||0} · 未执行 ${b.counts.blocked||0} · 后台核对 ${b.counts.review||0} · 等待原任务 ${b.counts.waiting||0} · 取消 ${b.counts.canceled||0}`);
        text('batchMessage',b.message || ({pausing:'停止派发下一项，正在执行的账号将在安全边界暂停。',canceling:'停止后续账号，正在核对已提交的操作。已生效的 IP 和交付不会回滚。'}[b.state] || '成功仅指原 Sub2 账号恢复可用。'));
        const reviewCount = b.counts.review || 0, waitingCount = b.counts.waiting || 0;
        $('batchAuditSummary').hidden = !(reviewCount || waitingCount);
        text('batchAuditSummary', '后台自动核对原任务，结案后继续等待中的账号。其他账号照常处理，无需手动确认。');
        $('batchPause').hidden=b.state!=='running';$('batchResume').hidden=b.state!=='paused';$('batchCancel').hidden=!['running','paused','pausing'].includes(b.state);
        const filter=$('batchResultFilter').value, host=$('batchItems');let visibleRows=0;
        for(const i of b.items){
            let row=host.querySelector(`[data-item="${i.id}"]`);
            if(!row){row=document.createElement('tr');row.dataset.item=i.id;row.innerHTML=`<td><input type="checkbox" data-retry="${i.id}"></td><td><strong data-email></strong><small data-ids></small></td><td><span class="batch-item-state" data-status></span><small data-message></small></td><td><span data-ip></span><small data-group></small></td><td><button type="button" class="btn-secondary" data-expand="${i.id}" aria-expanded="false">详情</button></td>`;host.append(row);}
            row.hidden=filter!=='all'&&(filter==='working'?terminal(i.state):i.state!==filter);if(!row.hidden)visibleRows++;
            const check=row.querySelector('input');check.disabled=!retryable.has(i.state);check.checked=retrySelection.has(i.id);check.setAttribute('aria-label','选择重试 '+i.email);
            row.querySelector('[data-email]').textContent=i.name||i.email;
            row.querySelector('[data-ids]').textContent=`AUTH #${i.account_id} · 原 Sub2 #${i.binding.expected_remote_account_id||'未确认'}`;
            const status=row.querySelector('[data-status]');status.textContent=labels[i.state]||i.state;status.dataset.state=i.state;
            const review = i.state === 'review';
            const finding = (itemMessage(i.message) || '等待后台自动核对') + (i.reviewed_at ? `（上次核对 ${time(i.reviewed_at)}）` : '');
            row.querySelector('[data-message]').textContent=review ? finding : i.state==='canceled'?'已取消，未开始处理':itemMessage(i.message) || stageLabels[i.stage] || i.stage;
            row.querySelector('[data-ip]').textContent=i.observed_ip?`登录实测 ${i.observed_ip}`:i.expected_ip?`目标 ${i.expected_ip} · 尚未实测`:'IP 待核验';
            row.querySelector('[data-group]').textContent=`绑定出口 ${i.bound_route_id?'#'+i.bound_route_id:'待核对'} · ${i.group_ids?.length?i.group_ids.map(groupName).join('、'):'原分组待核对'}`;
            row.querySelector('[data-expand]').setAttribute('aria-expanded',String(expanded.has(i.id)));
            let detail=host.querySelector(`[data-expanded="${i.id}"]`);
            if(expanded.has(i.id)){
                if(!detail){detail=document.createElement('tr');detail.className='batch-expanded';detail.dataset.expanded=i.id;row.after(detail);}
                detail.hidden=row.hidden;
                const html=`<td colspan="5"><dl><dt>账号</dt><dd>${esc(i.email)}</dd><dt>阶段</dt><dd>${esc(labels[i.stage]||stageLabels[i.stage]||i.stage)}</dd><dt>IP 核验</dt><dd>目标：${esc(i.expected_ip||'未知')}；登录实测：${esc(i.observed_ip||'未核验')}；回读绑定出口：${i.bound_route_id?'#'+i.bound_route_id:'未核验'}${i.state==='success'?' · 一致':''}</dd><dt>分组</dt><dd>${esc(i.group_ids?.map(groupName).join('、')||'待核对')}</dd>${i.related_batch_id?`<dt>原任务</dt><dd><button type="button" class="btn-secondary" data-related-batch="${i.related_batch_id}">查看批次 #${i.related_batch_id}</button></dd>`:''}<dt>回执</dt><dd>登录 #${i.attempt_id||'未开始'} · ${i.delivery_id?'交付 #'+i.delivery_id:'批次未记录交付编号'}</dd>${review?`<dt>自动核对</dt><dd>${esc(finding)}</dd>`:''}</dl><ol>${(i.events||[]).map(e=>`<li><time>${esc(time(e.at))}</time>${esc(itemMessage(e.message))}</li>`).join('')}</ol><div class="batch-inline"><button type="button" class="btn-secondary" data-account="${i.account_id}">${i.state==='email_skipped'?'去账号表填写验证码':'查看账号'}</button></div></td>`;
                if(detail._content!==html){
                    const focused=detail.contains(document.activeElement)?document.activeElement.dataset:null;
                    detail.innerHTML=html;detail._content=html;
                    if(focused?.account)detail.querySelector('[data-account]')?.focus({preventScroll:true});
                    else if(focused?.relatedBatch)detail.querySelector('[data-related-batch]')?.focus({preventScroll:true});
                }
            }else if(detail)detail.remove();
        }
        $('batchNoResults').hidden=visibleRows>0;
        text('batchResultSelection',`已选 ${retrySelection.size} 项`);$('batchRetry').disabled=!retrySelection.size;
    }
    function filteredRows(){const term=$('batchSearch').value.trim().toLowerCase(),reason=$('batchReason').value;return rows.filter(a=>($('batchSource').value==='all'||a.attention)&& (reason==='all'||a.reason===reason)&&(!term||`${a.name} ${a.email} ${a.id}`.toLowerCase().includes(term)));}
    function renderCandidates(){
        const list=filteredRows();
        $('batchCandidates').innerHTML=list.map(a=>`<tr><td><input type="checkbox" data-select="${esc(a.id)}" aria-label="选择 ${esc(a.email)}" ${selected.has(a.id)?'checked':''} ${request?'disabled':''}></td><td><strong>${esc(a.name||a.email)}</strong><small>${esc(a.email)} · AUTH #${esc(a.id)}</small></td><td>${a.remote?'Sub2 #'+a.remote:'无已确认绑定，将标记未执行'}<small>${esc(a.message)}</small></td></tr>`).join('') || '<tr><td colspan="3">没有符合条件的账号，请调整筛选。</td></tr>';
        text('batchSelection',`已选 ${selected.size} / 当前筛选 ${list.length}`);
        $('batchSelectAll').checked=list.length>0&&list.every(a=>selected.has(a.id));$('batchSelectAll').indeterminate=list.some(a=>selected.has(a.id))&&!$('batchSelectAll').checked;
        $('batchSelectAll').disabled=Boolean(request);$('batchClear').disabled=Boolean(request);
        $('batchStart').disabled=submitting||(!request&&!selected.size);
        text('batchStart',request?'核对并重试提交':'开始后台处理');
    }
    async function draft(ids=[], retryParent=0, options={}){
        currentID=0;batch=null;parentID=retryParent;selected.clear();ids.map(String).forEach(id=>selected.add(id));
        window.AuthTabs.select('batches');window.history.replaceState(null,'','#panel-batches');
        $('batchSubmitError').hidden=true;$('batchDraft').hidden=false;$('batchDetail').hidden=true;$('batchWelcome').hidden=true;$('batchStart').disabled=true;
        notice('正在读取账号、出口和分组…');
        await Promise.all([loadHistory({force:true}),loadDeliverySettings(false)]);
        if(historyLoadError||!deliverySettings){notice('账号或交付目录读取失败，请刷新后重试。',true);return;}
        rows=historyAccounts.filter(a=>!terminalHistoryAccount(a)).map(a=>({id:a.id,email:a.email,name:historyAccountName(a),remote:historyImports.get(a.id)?.create_acknowledged?historyImports.get(a.id)?.sub2_account_id:0,
            attention:historyAttentionReasons(a).length>0,reason:attentionKind(a),message:historyAttentionReasons(a).join('；')||'未发现需处理原因'}));
        const routes=deliverySettings.egress_available===false?[]:deliverySettings.egress_routes||[];
        $('batchRoute').innerHTML='<option value="0">保留各账号当前绑定 IP</option>'+routes.filter(r=>r.kind==='proxy'&&selectableDeliveryEgress(r)).map(r=>`<option value="${Number(r.id)}">${esc(r.name)} · ${esc(r.public_ip||'IP 未提供')}</option>`).join('');
        $('batchGroup').innerHTML='<option value="0">保留各账号当前分组</option>'+(deliverySettings.groups_available===false?[]:deliverySettings.groups||[]).map(g=>`<option value="${Number(g.id)}">${esc(g.name)}</option>`).join('');
        if(request){selected.clear();request.account_ids.map(String).forEach(id=>selected.add(id));parentID=request.parent_id;options=request;}
        $('batchRoute').value=String(options.route_id||0);$('batchGroup').value=String(options.group_id||0);
        $('batchRoute').disabled=Boolean(request);$('batchGroup').disabled=Boolean(request);
        $('batchSource').value=ids.length||request?'all':'attention';$('batchSearch').value='';$('batchReason').value='all';
        text('batchDraftHint',request?'上次提交结果未确认。将沿用原请求核对，不会新建重复批次。':`关闭页面也会继续。${parentID?'重试自批次 #'+parentID+'。':''}`);
        renderCandidates();notice('账号列表已读取。选择 IP 和分组后，点击开始后台处理。');
    }
    $('batchDraft').addEventListener('submit',async event=>{
        event.preventDefault();if(submitting||(!request&&!selected.size))return;submitting=true;$('batchStart').disabled=true;$('batchSubmitError').hidden=true;
        try { if(!request)saveRequest({request_key:'login-'+crypto.randomUUID(),account_ids:[...selected].map(Number),route_id:Number($('batchRoute').value),group_id:Number($('batchGroup').value),parent_id:parentID});
        const data=await api('/api/relogin-batches',{method:'POST',body:JSON.stringify(request)});saveRequest(null);showDetail(data.batch.id);}
        catch(error){
            if(error.status>=400&&error.status<500&&error.status!==401)saveRequest(null);
            const conflict = error.status===409 && error.code==='batch_account_conflict';
            const reason = conflict ? '批次未创建。所选账号中有正在处理或结果未确认的记录。系统会自动核对已有回执，不会自动重新提交。'
                : error.message+(request?'；请求已保留，可点击“核对并重试提交”。':'');
            text('batchSubmitError',reason);
            $('batchSubmitError').hidden=false;
            notice(reason,true);
        }
        finally{submitting=false;$('batchRoute').disabled=Boolean(request);$('batchGroup').disabled=Boolean(request);renderCandidates();}
    });
    async function control(action){
        if(!batch)return;
        if(action==='cancel'&&!await confirmAction({title:'取消这个批次？',message:'未开始的账号将取消，正在执行的操作会停止或核对结果。已经生效的 IP 改绑和交付会保留。',confirmLabel:'取消批次',danger:true}))return;
        try{const data=await api(`/api/relogin-batches/${batch.id}/${action}`,{method:'POST',body:'{}'});batch=data.batch;renderDetail();await refresh();}catch(error){notice(error.message,true);}
    }
    $('batchNew').addEventListener('click',()=>draft());$('batchRefresh').addEventListener('click',()=> $('batchDraft').hidden ? refresh() : draft([...selected],parentID,{route_id:Number($('batchRoute').value),group_id:Number($('batchGroup').value)}));
    $('batchHistoryList').addEventListener('click',e=>{const button=e.target.closest('[data-batch-id]');if(button)showDetail(button.dataset.batchId);});
    ['batchSearch','batchSource','batchReason'].forEach(id=>$(id).addEventListener('input',renderCandidates));
    $('batchSelectAll').addEventListener('change',()=>{filteredRows().forEach(a=>$('batchSelectAll').checked?selected.add(a.id):selected.delete(a.id));renderCandidates();});
    $('batchClear').addEventListener('click',()=>{selected.clear();renderCandidates();});
    $('batchCandidates').addEventListener('change',e=>{const id=e.target.dataset.select;if(id){e.target.checked?selected.add(id):selected.delete(id);renderCandidates();}});
    $('batchResultFilter').addEventListener('change',()=>batch&&renderDetail());
    $('batchItems').addEventListener('change',e=>{const id=Number(e.target.dataset.retry);if(id){e.target.checked?retrySelection.add(id):retrySelection.delete(id);renderDetail();}});
    $('batchItems').addEventListener('click',e=>{
        const related=e.target.closest('[data-related-batch]');if(related){showDetail(related.dataset.relatedBatch);return;}
        const expand=e.target.closest('[data-expand]');if(expand){const id=Number(expand.dataset.expand);expanded.has(id)?expanded.delete(id):expanded.add(id);renderDetail();}
        const account=e.target.closest('[data-account]');if(account){window.AuthTabs.select('history');historySearchInput.value=String(account.dataset.account);historyStatusFilter.value='all';renderHistory();void loadHistory();}
    });
    $('batchRetry').addEventListener('click',()=>{const ids=batch.items.filter(i=>retrySelection.has(i.id)&&retryable.has(i.state)).map(i=>i.account_id);void draft(ids,batch.id,{route_id:batch.route_id,group_id:batch.group_id});});
    ['pause','resume','cancel'].forEach(action=>$('batch'+action[0].toUpperCase()+action.slice(1)).addEventListener('click',()=>control(action)));
    function enter(){if(!visible())return;const id=Number(new URLSearchParams(location.hash.split('?')[1]||'').get('batch'));if(id&&id!==currentID){showDetail(id,false);return;}void refresh();}
    document.addEventListener('auth-tab-changed',enter);window.addEventListener('hashchange',enter);
    document.addEventListener('auth-admin-session-expired',()=>clearInterval(timer));
    timer=setInterval(()=>{if(visible())void refresh();},3000);
    window.ReloginBatches={draft};enter();
})();
