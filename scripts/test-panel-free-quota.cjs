const assert=require('node:assert/strict');
const fs=require('node:fs');
const path=require('node:path');
const vm=require('node:vm');
const {test}=require('node:test');
const html=fs.readFileSync(path.join(__dirname,'../workbuddy/panel.html'),'utf8');
const start=html.indexOf('function quotaClock('),end=html.indexOf('function esc(',start);
assert.ok(start>0&&end>start);
const ctx=vm.createContext({tr:s=>s,Date});
vm.runInContext(html.slice(start,end),ctx);
vm.runInContext(html.slice(html.indexOf('function esc('),html.indexOf('function planLabel(')),ctx);
const now=Date.parse('2026-10-15T08:00:00Z');
test('countdown uses server UTC and expires to awaiting verification',()=>{
  assert.equal(ctx.quotaClock('2026-10-15T09:00:00Z',now),'1h 0m 00s');
  assert.equal(ctx.quotaClock('2026-10-15T08:00:00Z',now),'等待请求验证');
  assert.equal(ctx.quotaClock('',now),'等待请求验证');
});
test('429 age and upstream reset are independent, with no guessed 24-hour window',()=>{
  const out=ctx.quotaHTML({region:'global',free_quota:{status:'awaiting_verification',reset_at:'2026-10-15T08:00:00Z',last_429_at:'2026-10-14T08:00:00Z',paid_status:'exhausted',paid_reset_at:'2026-10-15T10:00:00Z',paid_last_429_at:'2026-10-14T09:00:00Z',paid_fallback:false}});
  assert.match(out,/等待请求验证/);
  assert.match(out,/免费模型429/);
  assert.match(out,/data-quota-reset-at=/);
  assert.match(out,/data-quota-429-at=/);
  assert.doesNotMatch(out,/免费额度耗尽/);
  assert.doesNotMatch(out,/最近一次实际选用了付费回退/);
  assert.doesNotMatch(out,/24小时/);
  assert.doesNotMatch(out,/quota-box/);
  const missing=ctx.quotaHTML({region:'global'});
  assert.match(missing,/尚未观测到 429/);
  assert.doesNotMatch(missing,/额度耗尽/);
  assert.equal(ctx.quotaHTML({region:'cn'}),'');
});
test('HTML escapes unknown API strings',()=>{
  const out=ctx.quotaHTML({region:'global',free_quota:{status:'<img src=x>',reset_at:'"><script>alert(1)</script>'}});
  assert.doesNotMatch(out,/<img|<script>/);
});
test('aggregate distinguishes all limited from unknown or disabled',()=>{
  assert.match(ctx.globalQuotaText('all_exhausted'),/已启用付费回退/);
  assert.match(ctx.globalQuotaText('exhausted_disabled'),/付费回退未开启/);
  assert.match(ctx.globalQuotaText('unknown'),/状态未知/);
  assert.match(ctx.globalQuotaText('unexpected'),/状态未知/);
});
test('DOM timer runs for quota cards and stops on expired UTC',()=>{
  const timer=html.slice(html.indexOf('let expiryVisibilityBound'),html.indexOf('// Package kind.'));
  assert.match(timer,/acctView\.mode==="table" && acctView\.expanded\.size>0\) \|\| document\.querySelectorAll\("\[data-quota-reset-at\],\[data-quota-429-at\]"\)\.length>0/);
  const time=html.slice(html.indexOf('function tickExpiry('),html.indexOf('let expiryVisibilityBound'));
  const realDate=Date;
  vm.runInContext(html.slice(html.indexOf('function fmtLeft('),html.indexOf('function tickExpiry(')),ctx);
  const reset={value:'2026-10-15T08:00:00Z',textContent:'',getAttribute(){return this.value},removeAttribute(){this.value='';},classList:{toggle(){}}};
  const last429={value:'2026-10-15T07:00:00Z',textContent:'',getAttribute(){return this.value},removeAttribute(){this.value='';},classList:{toggle(){}}};
  const c={document:{hidden:false,querySelectorAll(sel){if(sel.includes('data-quota-reset-at'))return reset.value?[reset]:[];if(sel.includes('data-quota-429-at'))return [last429];return [];}},quotaClock:ctx.quotaClock,quotaElapsed:ctx.quotaElapsed,fmtLeft:ctx.fmtLeft,tr:s=>s,Date:{now:()=>now,parse:realDate.parse}};
  const timerCtx=vm.createContext(c); vm.runInContext(time,timerCtx); timerCtx.tickExpiry();
  assert.equal(reset.textContent,'等待请求验证');
  assert.equal(reset.value,'');
  assert.match(last429.textContent,/1小时/);
  assert.doesNotMatch(time,/api\(|fetch\(|setChecked|toggleFreePaid/);
});
test('persisted toggle failure reverts and toggle cannot be re-entered',()=>{
  const code=html.slice(html.indexOf('async function toggleFreePaid('),html.indexOf('async function setRegion('));
  assert.match(code,/d\.persisted/);
  assert.match(code,/catch\(e\)/);
  assert.match(code,/await load\(false\)/);
  assert.match(code,/el\.disabled=true/);
});
test('successful toggle keeps the persisted value after a stale dashboard refresh',async()=>{
  const code=html.slice(html.indexOf('async function toggleFreePaid('),html.indexOf('async function setRegion('));
  let enabled=true;
  const messages=[];
  const el={checked:false,disabled:false};
  const c=vm.createContext({
    api:async()=>({enabled,persisted:true}),
    load:async()=>{el.checked=!enabled;},
    toast:(...args)=>messages.push(args),
    tr:s=>s
  });
  vm.runInContext(code,c);
  await c.toggleFreePaid(true,el);
  assert.equal(el.checked,true);
  assert.equal(el.disabled,false);
  assert.equal(messages.at(-1)[0],'付费回退已开启');
  enabled=false;
  el.checked=true;
  await c.toggleFreePaid(false,el);
  assert.equal(el.checked,false);
  assert.equal(el.disabled,false);
  assert.equal(messages.at(-1)[0],'付费回退已关闭');
});
test('empty JSON response becomes a clear error instead of JSON.parse exception',async()=>{
  const source=html.slice(html.indexOf('async function api('),html.indexOf('async function load('));
  const c=vm.createContext({API:'/v0/management/plugins/workbuddy',getKey:()=> 'test',authHeaders:()=> ({}),tr:s=>s,showAuth:()=>{},authFailCount:0,authFailUntil:0,fetch:async()=>({status:404,text:async()=>''})});
  vm.runInContext(source,c);
  await assert.rejects(c.api('/free-paid/config'),/HTTP 404/);
});
