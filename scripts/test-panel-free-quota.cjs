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
test('free and paid deadlines render independently, no inferred exhaustion',()=>{
  const out=ctx.quotaHTML({region:'global',free_quota:{status:'awaiting_verification',reset_at:'2026-10-15T08:00:00Z',paid_status:'exhausted',paid_reset_at:'2026-10-15T10:00:00Z',paid_fallback:false}});
  assert.match(out,/等待请求验证/);
  assert.match(out,/data-quota-kind="paid"/);
  assert.doesNotMatch(out,/data-quota-kind="free"/);
  assert.doesNotMatch(out,/免费额度耗尽/);
  assert.doesNotMatch(out,/最近一次实际选用了付费回退/);
  const missing=ctx.quotaHTML({region:'global'});
  assert.match(missing,/状态未知/);
  assert.doesNotMatch(missing,/额度耗尽/);
  assert.equal(ctx.quotaHTML({region:'cn'}),'');
  const paid=ctx.quotaHTML({region:'global',free_quota:{status:'unknown',paid_status:'unknown',paid_fallback:true}});
  assert.match(paid,/最近一次实际选用了付费回退/);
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
  assert.match(timer,/acctView\.mode==="table" && acctView\.expanded\.size>0\) \|\| document\.querySelectorAll\("\[data-quota-utc\]"\)\.length>0/);
  const time=html.slice(html.indexOf('function tickExpiry('),html.indexOf('let expiryVisibilityBound'));
  const realDate=Date;
  vm.runInContext(html.slice(html.indexOf('function fmtLeft('),html.indexOf('function tickExpiry(')),ctx);
  const el={value:'2026-10-15T08:00:00Z',textContent:'',getAttribute(){return this.value},removeAttribute(){this.value='';},classList:{toggle(){}}};
  const c={document:{hidden:false,querySelectorAll:()=>[el]},quotaClock:ctx.quotaClock,fmtLeft:ctx.fmtLeft,tr:s=>s,Date:{now:()=>now,parse:realDate.parse}};
  c.document.querySelectorAll = () => el.value ? [el] : [];
  const timerCtx=vm.createContext(c); vm.runInContext(time,timerCtx); timerCtx.tickExpiry();
  assert.equal(el.textContent,'等待请求验证');
  assert.equal(el.value,'');
  assert.doesNotMatch(time,/api\(|fetch\(|setChecked|toggleFreePaid/);
});
test('persisted toggle failure reverts and toggle cannot be re-entered',()=>{
  const code=html.slice(html.indexOf('async function toggleFreePaid('),html.indexOf('async function setRegion('));
  assert.match(code,/d\.persisted/);
  assert.match(code,/catch\(e\)/);
  assert.match(code,/await load\(false\)/);
  assert.match(code,/el\.disabled=true/);
});
