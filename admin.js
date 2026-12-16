'use strict';
const el = id => document.getElementById(id);
let token = '', data, view = 'families', busy = false;
const labels = {
  families:'家庭', devices:'设备', invites:'邀请码', deliveries:'投递记录', audit:'操作记录'
};
const kinds = { expiry_reminder:'到期提醒', test_notification:'单机测试' };
const actions = {invite:'生成邀请码',cancel:'作废',register:'激活家庭',suspend:'暂停',resume:'恢复',rotate:'轮换凭证',quota:'调整配额',revoke:'吊销设备'};
const results = {accepted:'华为已受理',failed:'未受理',unknown:'结果未知',invalid_token:'令牌失效',project_error:'检查项目配置',queued:'等待投递',sending:'投递中',cancelled:'已取消',interrupted:'发送前中断'};
const date = n => new Date(n*1000).toLocaleString('zh-CN',{timeZone:'Asia/Shanghai',hour12:false});
function tag(name, text) {
  const node = document.createElement(name);
  node.textContent = text;
  return node;
}
function button(text, callback) {
  const node = tag('button',text);
  node.onclick = callback;
  return node;
}
async function request(path,body) {
  const res = await fetch('/admin/'+path,{method:body?'POST':'GET',
    headers:{'Content-Type':'application/json',Authorization:'Bearer '+token},
    body:body ? JSON.stringify(body):undefined,credentials:'omit',redirect:'error',signal:AbortSignal.timeout(15000)});
  const json = await res.json();
  if (!res.ok) throw new Error(json.error || '请求失败');
  return json;
}
async function run(body) {
  if (busy) return;
  busy = true;
  el('error').hidden = true;
  document.querySelectorAll('button').forEach(b => b.disabled=true);
  try {
    if (body) {
      const res = await request('action',body);
      if (res.inviteCode || res.credential) {
        el('issued').textContent = res.inviteCode?'家庭邀请码 · 24 小时有效':'家庭新凭证 · 旧凭证已失效';
        el('recipient').textContent = res.inviteCode?'邀请码编号 '+res.inviteId:'家庭编号 '+body.family;
        el('value').value = res.inviteCode || res.credential;
        el('copy').textContent = '复制';
        el('reveal').showModal();
      }
    }
    data = await request('overview?requestId='+encodeURIComponent(el('request').value.trim()));
    el('signin').hidden=true;
    el('console').hidden=el('logout').hidden=false;
    render();
  } catch(err) {
    el('error').hidden=false;
    el('error').textContent=err.message+'。请核实连接和操作结果，再决定是否重试。';
    if (!data) token='';
  } finally {
    busy=false;
    document.querySelectorAll('button').forEach(b => b.disabled=false);
  }
}
function change(action,family,id,version) {
  return button(actions[action],()=>{
    const body = {action,family,id,version};
    if (action==='quota') {
      const input=prompt('允许绑定的设备上限（1–10 台）');
      if (input===null) return;
      body.quota=Number(input);
    } else {
      const note=action==='rotate'?'原凭证会立即失效，请在 NAS 上更新。':'';
      if (!confirm('确认对 '+[family,id].filter(Boolean).join(' / ')+' 执行「'+actions[action]+'」？'+note)) return;
    }
    run(body);
  });
}
function table(columns,rows,hint) {
  el('hint').textContent=hint;
  const t=tag('table','');
  const head=t.createTHead().insertRow();
  columns.forEach(v=>head.append(tag('th',v)));
  const tbody=t.createTBody();
  for(const row of rows) {
    const tr=tbody.insertRow();
    for(const value of row) tr.insertCell().append(...(Array.isArray(value)?value:[String(value)]));
  }
  el('records').replaceChildren(rows.length?t:tag('p','暂无记录'));
}
function render() {
  const {approved,devices,families,invites,deliveries,audit,totals}=data;
  el('approval').textContent=approved?'已开放接入 · 投递统计保留 30 天，时间均为北京时间':'暂未开放接入和发送。请先核对推送权益、部署地区和隐私说明。';
  const count=(...states)=>totals.filter(d=>states.includes(d.result)).reduce((n,d)=>n+d.total,0);
  const metrics = [
    ['启用家庭',families.filter(f=>f.enabled).length],['已验证设备',devices.filter(d=>d.verified).length],
    ['华为已受理',count('accepted')],['失败',count('failed','project_error','invalid_token','interrupted')],['结果未知',count('unknown')]
  ];
  el('metrics').replaceChildren(...metrics.map(([label,n])=>{
    const div=tag('div',label); div.append(tag('strong',n)); return div;
  }));
  el('tabs').replaceChildren(...Object.entries(labels).map(([key,label])=>{
    const b=button(label,()=>{view=key;render();el('records').scrollLeft=0;});
    b.setAttribute('aria-current',String(view===key)); return b;
  }));
  el('panelTitle').textContent=labels[view];
  el('invite').hidden=!approved||view!=='invites';
  el('search').hidden=view!=='deliveries';
  if(view==='families') table(['家庭编号','状态','设备上限','操作'],families.map(f=>[
    f.id,f.enabled?'已启用':'已暂停',f.quota,[change(f.enabled?'suspend':'resume',f.id),change('quota',f.id),change('rotate',f.id)]
  ]),'暂停后会拒绝该家庭的请求。轮换凭证后需要在对应 NAS 更新。');
  if(view==='devices') table(['家庭编号','设备引用','授权时间','操作'],devices.map(d=>[
    d.family,d.id,d.verified?date(d.verified):'待确认',[change('revoke',d.family,d.id,d.version)]
  ]),'吊销后该设备需要重新验证。已交给华为的通知仍可能到达。');
  if(view==='invites') table(['邀请码编号','到期时间','操作'],invites.map(i=>[
    i.id,date(i.expires),[change('cancel',undefined,i.id)]
  ]),'只显示未使用且未过期的邀请码编号。每个邀请码仅可激活一台 NAS。');
  if(view==='deliveries') table(['提交时间','家庭编号','请求编号','模板','结果','设备引用'],deliveries.map(d=>[
    date(d.created),d.family,d.request,kinds[d.kind],results[d.result]||d.result,d.device
  ]),'最近 100 条逐台投递记录。华为受理后，请在手机上核对是否收到。');
  if(view==='audit') table(['时间','操作','家庭编号','对象'],audit.map(d=>[
    date(d.at),actions[d.action]||d.action,d.family||'—',d.target||'—'
  ]),'最近 50 条维护操作、家庭激活和确认码发送异常。');
}
el('login').onsubmit=e=>{e.preventDefault();token=el('secret').value.trim();el('secret').value='';run();};
el('logout').onclick=()=>location.reload();
el('reload').onclick=()=>run();
el('search').onsubmit=e=>{e.preventDefault();run();};
el('invite').onclick=()=>run({action:'invite'});
el('copy').onclick=async()=>{
  try{await navigator.clipboard.writeText(el('value').value);el('copy').textContent='已复制';}
  catch{el('value').select();el('copy').textContent='请手动复制';}
};
el('close').onclick=()=>el('reveal').close();
el('reveal').oncancel=e=>e.preventDefault();
el('reveal').onclose=()=>{el('value').value='';};
