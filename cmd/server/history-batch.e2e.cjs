// Offline browser contract for the persistent batch page. No real accounts.
const { chromium } = require(process.env.PLAYWRIGHT_MODULE_PATH || 'playwright');
const http=require('node:http'),fs=require('node:fs'),path=require('node:path'),assert=require('node:assert/strict');
(async()=>{
 const accounts=[1,2,3].map(id=>({id,email:`batch${id}@example.test`,status:'failed',sub2_policy:'eligible',last_error_code:'email_verification_required',requires_action:true,credential_version:4}));
 const imports=accounts.map(a=>({account_id:a.id,sub2_account_id:a.id+1000,state:'imported',create_acknowledged:true,operation_id:'original-'+a.id}));
 const statuses=Object.fromEntries(accounts.map(a=>[a.id,{exists:true,imported:true,sub2_account_id:a.id+1000,status:'error',schedulable:false,effective_schedulable:false,error_message:'Token revoked',checked_at:new Date().toISOString()}]));
 let batch=null,posts=0,forbiddenLogins=0,sequence=0,rejected=false,lists=0;
 const counts=()=>{const c={};batch.items.forEach(i=>c[i.state]=(c[i.state]||0)+1);return c;};
 const snapshot=()=>batch?{...batch,counts:counts()}:null;
 const worker=setInterval(()=>{
  if(!batch||batch.state!=='running')return;
  const item=batch.items.find(i=>i.state==='queued');if(!item){batch.state='completed';return;}
  item.state=item.account_id===1?'email_skipped':item.account_id===2?'success':'review';item.stage=item.state;item.observed_ip='104.223.77.152';item.expected_ip='104.223.77.152';item.bound_route_id=198;
  item.attempt_id=100+item.account_id;item.delivery_id=item.account_id===1?0:200+item.account_id;item.group_ids=item.account_id===1?[9]:[7];
  item.message=item.state==='success'?'原 Sub2 账号恢复可用；出口及分组核验通过':item.state==='email_skipped'?'本次登录遇到邮箱验证码，已跳过；可单独填写':'原交付仍待核对，不重复登录';
  item.reviewed_at=Date.now();
  item.events.push({at:Date.now(),stage:item.state,message:item.message});sequence++;
 },1000);
 const server=http.createServer(async(req,res)=>{
  try{
   const url=new URL(req.url,'http://localhost');let raw='';for await(const c of req)raw+=c;const body=raw?JSON.parse(raw):{};
   const send=(data,status=200)=>{res.writeHead(status,{'Content-Type':'application/json'});res.end(JSON.stringify(data));};
   if(url.pathname==='/'){res.writeHead(200,{'Content-Type':'text/html'});res.end(fs.readFileSync(path.join(__dirname,'index.html')));return;}
   if(url.pathname.endsWith('.js')){res.writeHead(200,{'Content-Type':'application/javascript'});const file=url.pathname.slice(5);res.end(['client.js','relogin-batches.js'].includes(file)?fs.readFileSync(path.join(__dirname,file)):'');return;}
   if(url.pathname==='/api/history')return send({success:true,data:accounts,imports,sub2_statuses:statuses,sub2_configured:true,imports_available:true,checks_available:true});
   if(url.pathname==='/api/history/status')return send({success:true,imports,sub2_statuses:statuses,versions:{1:4,2:4,3:4}});
   if(url.pathname==='/api/sub2/import-settings')return send({success:true,defaults:{priority:1,concurrency:3,group_ids:[]},groups_available:true,groups:[{id:7,name:'指定分组'},{id:9,name:'原分组'}],egress_available:true,egress_routes:[{id:198,name:'racknerd-104-ipv4',public_ip:'104.223.77.152',kind:'proxy',protocol:'http',eligible:true}]});
   if(url.pathname==='/api/history/login'){forbiddenLogins++;return send({message:'browser must not dispatch OAuth'},500);}
   if(url.pathname==='/api/relogin-batches'){
    if(req.method==='GET'){lists++;return send({success:true,batches:batch?[{...snapshot(),items:undefined}]:[],worker_running:true});}
    if(rejected)return send({success:false,code:'batch_account_conflict',message:'批次未创建'},409);
    posts++;assert.deepEqual(body.account_ids,[1,2,3]);assert.equal(body.route_id,198);assert.equal(body.group_id,7);
    if(!batch)batch={id:1,request_key:body.request_key,parent_id:0,route_id:body.route_id,group_id:body.group_id,state:'paused',created_at:Date.now(),message:'',items:accounts.map(a=>({id:a.id,batch_id:1,account_id:a.id,email:a.email,state:'queued',stage:'queued',message:'等待后台处理',binding:{expected_remote_account_id:a.id+1000},events:[]}))};
    return send({success:true,batch:snapshot()},201);
   }
   if(url.pathname==='/api/relogin-batches/1')return send({success:true,batch:snapshot(),automatic_review:true});
   if(url.pathname.endsWith('/reconcile'))throw new Error('audit must not enqueue new work');
   if(url.pathname==='/api/relogin-batches/1/resume'){batch.state='running';return send({success:true,batch:snapshot()});}
   if(url.pathname==='/api/relogin-batches/1/pause'){batch.state='paused';return send({success:true,batch:snapshot()});}
   if(url.pathname==='/health')return send({max_concurrent:1,sub2_configured:true});
   if(url.pathname==='/api/account-recovery/settings')return send({auto_recovery_enabled:false,running:false});
   return send({success:true,batches:[],data:[]});
  }catch(e){server.failure=e;res.writeHead(500);res.end('{}');}
 });
 await new Promise(resolve=>server.listen(0,'127.0.0.1',resolve));const origin='http://127.0.0.1:'+server.address().port;
 const browser=await chromium.launch(process.env.PLAYWRIGHT_EXECUTABLE_PATH?{executablePath:process.env.PLAYWRIGHT_EXECUTABLE_PATH}:{});
 const errors=[];const context=await browser.newContext({viewport:{width:1440,height:1000}});
 await context.route('**/*',r=>r.request().url().startsWith(origin)?r.continue():r.abort());
 context.on('page',p=>{p.setDefaultTimeout(10000);p.on('pageerror',e=>errors.push(e.message));});
 try{
  let page=await context.newPage();await page.goto(origin+'/#panel-history');
  await page.locator('#historyAttentionSummary').click();await page.locator('#attentionReview').click();
  await page.locator('#batchSelectAll').check();await page.locator('#batchRoute').selectOption('198');await page.locator('#batchGroup').selectOption('7');
  assert.match(await page.locator('#batchSelection').textContent(),/已选 3/);
  await page.screenshot({path:'/tmp/auth-batch-draft-desktop.png',fullPage:true});
  await page.locator('#batchStart').click();await page.locator('#batchTitle').filter({hasText:'批次 #1'}).waitFor();
  assert.equal(posts,1);assert.equal(forbiddenLogins,0);
  await page.locator('#batchResume').click();await page.locator('#batchPause').click();await page.locator('#batchState').filter({hasText:'已暂停'}).waitFor();assert.equal(batch.state,'paused');
  await page.locator('#batchResume').click();await page.close();
  // Worker advances while there is no open page or ongoing browser request.
  await new Promise(resolve=>setTimeout(resolve,4500));assert.equal(sequence,3);
  page=await context.newPage();await page.goto(origin+'/#panel-batches?batch=1');
  await page.locator('#batchCounts').filter({hasText:'成功 1 · 验证跳过 1'}).waitFor();
  assert.equal(await page.locator('#batchItems [data-item]').count(),3);
  assert.match(await page.locator('#batchAuditSummary').innerText(),/后台自动核对原任务/);
  assert.match(await page.locator('#batchHistoryList').innerText(),/1 项后台核对/);
  assert.match(await page.locator('[data-item="3"] [data-message]').innerText(),/原交付仍待核对.*上次核对/);
  await page.locator('[data-expand="3"]').click();
  assert.match(await page.locator('[data-expanded="3"]').innerText(),/自动核对/);
  assert.equal(await page.locator('[data-reconcile]').count(),0);
  await page.locator('[data-expand="3"]').click();
  await page.locator('[data-expand="2"]').click();await page.locator('[data-expand="2"]').focus();
  await page.locator('#batchResultFilter').selectOption('success');await page.locator('[data-expand="2"]').focus();
  await new Promise(resolve=>setTimeout(resolve,3400));assert.equal(await page.locator('[data-expand="2"]').evaluate(el=>el===document.activeElement),true);
  assert.equal(await page.locator('#batchResultFilter').inputValue(),'success');assert.equal(await page.locator('[data-expanded="2"]').isVisible(),true);
  await page.locator('#batchResultFilter').selectOption('all');
  batch.items[2].state='failed';batch.items[2].message='自动核对完成，当前绑定为其他出口；上次登录失败，等待项可继续';
  batch.items[2].events.push({at:Date.now(),stage:'failed',message:batch.items[2].message});
  await page.locator('#batchRefresh').click();
  await page.locator('[data-item="3"] [data-message]').filter({hasText:'本次登录失败并已结束'}).waitFor();
  await page.locator('[data-expand="3"]').click();
  assert.doesNotMatch(await page.locator('[data-expanded="3"]').innerText(),/等待项可继续/);
  await page.locator('[data-expand="3"]').click();
  batch.items[2].state='waiting';batch.items[2].related_batch_id=1;batch.items[2].message='等待原任务自动核对';
  await page.waitForResponse(r=>r.url()===origin+'/api/relogin-batches/1');
  await page.locator('[data-item="3"] [data-status]').filter({hasText:'等待原任务'}).waitFor();
  assert.match(await page.locator('#batchCounts').textContent(),/等待原任务 1/);
  await page.locator('[data-expand="3"]').click();
  assert.equal(await page.locator('[data-related-batch="1"]').isVisible(),true);
  await page.locator('[data-expand="3"]').click();
  await page.screenshot({path:'/tmp/auth-batch-results-desktop.png',fullPage:true});
  await page.setViewportSize({width:390,height:844});await page.locator('#batchHistoryDisclosure').evaluate(el=>el.open=false);await page.screenshot({path:'/tmp/auth-batch-results-mobile.png',fullPage:true});
  await page.locator('[data-item="2"]').scrollIntoViewIfNeeded();await page.screenshot({path:'/tmp/auth-batch-rows-mobile.png',fullPage:true});
  const overflow=await page.evaluate(()=>document.documentElement.scrollWidth>window.innerWidth+1);assert.equal(overflow,false,'page must not overflow horizontally');
  await page.locator('[data-expand="1"]').click();await page.locator('[data-account="1"]').click();assert.equal(await page.locator('#panel-history').isVisible(),true);
  rejected=true;
  await page.locator('#tab-batches').click();
  await page.locator('#batchNew').click();
  await page.locator('#batchSelectAll').check();
  await page.locator('#batchStart').click();
  const error=page.locator('#batchSubmitError');
  await error.waitFor({state:'visible'});
  const before=lists;
  await page.waitForResponse(r=>r.url()===origin+'/api/relogin-batches' && r.request().method()==='GET');
  assert.ok(lists>before);
  assert.match(await error.innerText(),/批次未创建.*不会自动重新提交/);
  assert.equal(await error.isVisible(),true);
  assert.equal(forbiddenLogins,0);assert.deepEqual(errors,[]);if(server.failure)throw server.failure;
  console.log('PASS: independent page, IP/group, background progress after page close, durable deep link, pause/resume, distinct results, focus/filter stability, mobile, manual-code account entry.');
 }finally{clearInterval(worker);await browser.close();await new Promise(resolve=>server.close(resolve));}
})().catch(e=>{console.error(e);process.exitCode=1});
