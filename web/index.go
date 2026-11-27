package web

// indexHTML 是检视器单页前端。纯原生 HTML/CSS/JS，无外部依赖，
// 通过 fetch 轮询 /api/* 渲染。所有中文标签对应验收需求里的可见项。
const indexHTML = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>buoykv 文件内部检视器</title>
<style>
  :root { --bg:#0f1420; --panel:#182030; --line:#28344c; --fg:#dbe4f0;
          --muted:#8a97ab; --accent:#5aa2ff; --green:#46d188; --amber:#f0b452;
          --red:#f06c6c; --purple:#b58cff; }
  * { box-sizing:border-box; }
  body { margin:0; background:var(--bg); color:var(--fg);
         font:14px/1.5 -apple-system,"PingFang SC","Microsoft YaHei",monospace; }
  header { padding:14px 20px; border-bottom:1px solid var(--line);
           display:flex; align-items:baseline; gap:16px; flex-wrap:wrap; }
  header h1 { font-size:17px; margin:0; }
  .muted { color:var(--muted); }
  main { padding:18px 20px; display:grid; gap:16px;
         grid-template-columns:repeat(auto-fit,minmax(340px,1fr)); }
  .card { background:var(--panel); border:1px solid var(--line);
          border-radius:10px; padding:14px 16px; min-width:0; }
  .card h2 { font-size:13px; margin:0 0 12px; color:var(--accent);
             text-transform:uppercase; letter-spacing:.5px; }
  .kv { display:grid; grid-template-columns:auto 1fr; gap:4px 14px; }
  .kv .k { color:var(--muted); }
  table { width:100%; border-collapse:collapse; font-size:12.5px; }
  th,td { text-align:left; padding:5px 7px; border-bottom:1px solid var(--line);
          white-space:nowrap; }
  th { color:var(--muted); font-weight:600; position:sticky; top:0;
       background:var(--panel); }
  .scroll { max-height:300px; overflow:auto; }
  .tag { display:inline-block; padding:1px 7px; border-radius:10px; font-size:11.5px; }
  .t-meta{background:#2a3550;color:#9db8ff;} .t-tree{background:#173d2b;color:var(--green);}
  .t-freelist{background:#3a3220;color:var(--amber);} .t-free{background:#233044;color:#7fc0ff;}
  .t-pending{background:#3a2540;color:var(--purple);} .t-orphan{background:#402222;color:var(--red);}
  .t-corrupt{background:#402222;color:var(--red);}
  .grid-pages { display:grid; grid-template-columns:repeat(auto-fill,minmax(26px,1fr));
                gap:3px; }
  .pg { aspect-ratio:1; border-radius:4px; display:flex; align-items:center;
        justify-content:center; font-size:9px; color:#0b0f16; cursor:default; }
  input,button { background:#0d1320; color:var(--fg); border:1px solid var(--line);
                 border-radius:7px; padding:7px 10px; font:inherit; }
  button { cursor:pointer; } button:hover { border-color:var(--accent); }
  .row { display:flex; gap:8px; flex-wrap:wrap; align-items:center; }
  .bar { height:14px; border-radius:3px; background:var(--accent); }
  .node { border:1px solid var(--line); border-radius:7px; padding:6px 9px;
          display:inline-block; background:#0d1320; font-size:12px; margin:3px; }
  .node.leaf { border-color:var(--green); }
  .level { padding:6px 0; border-bottom:1px dashed var(--line); }
  .level:last-child { border-bottom:none; }
  .path { color:var(--amber); font-weight:600; }
  .big { font-size:22px; font-weight:700; }
  canvas { width:100%; height:200px; background:#0d1320; border-radius:8px; }
  .ok{color:var(--green);} .warn{color:var(--amber);} .bad{color:var(--red);}
  code { background:#0d1320; padding:1px 5px; border-radius:4px; }
</style>
</head>
<body>
<header>
  <h1>buoykv 检视器</h1>
  <span class="muted" id="cmp"></span>
  <span class="muted" id="updated"></span>
  <span class="row" style="margin-left:auto">
    <label class="muted">刷新
      <input id="interval" type="number" value="2" min="1" max="60" style="width:64px"> 秒
    </label>
    <button onclick="refreshAll()">立即刷新</button>
  </span>
</header>
<main>
  <section class="card">
    <h2>根与版本</h2>
    <div class="kv" id="roots"></div>
  </section>

  <section class="card">
    <h2>页总览（在用 / 空闲 / 待释放）</h2>
    <div class="kv" id="pageSummary"></div>
    <div class="grid-pages" id="pageGrid" style="margin-top:12px"></div>
    <div class="row muted" style="margin-top:10px;font-size:11.5px">
      <span class="tag t-meta">meta</span><span class="tag t-tree">在用树页</span>
      <span class="tag t-freelist">清单页</span><span class="tag t-free">空闲可复用</span>
      <span class="tag t-pending">待释放(有读者)</span><span class="tag t-orphan">孤儿</span>
    </div>
  </section>

  <section class="card">
    <h2>读者与各自版本</h2>
    <div class="scroll"><table id="readers"><thead>
      <tr><th>读者</th><th>版本 txid</th><th>根页</th></tr></thead><tbody></tbody></table></div>
  </section>

  <section class="card">
    <h2>提交历史（改了哪些键 / 写了哪些页 / 释放哪些页）</h2>
    <div class="scroll"><table id="history"><thead><tr>
      <th>txid</th><th>改动键</th><th>新写页</th><th>释放页</th><th>树高</th>
      <th>根前→后</th></tr></thead><tbody></tbody></table></div>
  </section>

  <section class="card">
    <h2>按键定位：现在在哪一页、根到叶经过哪些页</h2>
    <div class="row">
      <input id="locateKey" placeholder="输入键，如 sensor/007">
      <button onclick="doLocate()">定位</button>
    </div>
    <div id="locateOut" style="margin-top:12px"></div>
  </section>

  <section class="card">
    <h2>前缀计数（O(树高)，不遍历键）</h2>
    <div class="row">
      <input id="prefixKey" placeholder="前缀，如 sensor/">
      <button onclick="doPrefix()">计数</button>
    </div>
    <div id="prefixOut" style="margin-top:12px"></div>
  </section>

  <section class="card">
    <h2>叶子页填充率分布</h2>
    <div id="fillBars"></div>
    <div class="scroll" style="margin-top:10px"><table id="fillTable"><thead>
      <tr><th>叶子页</th><th>键数</th><th>已用字节</th><th>填充率</th></tr>
      </thead><tbody></tbody></table></div>
  </section>

  <section class="card" style="grid-column:1/-1">
    <h2>整棵树分层结构（每个节点的键数一目了然）</h2>
    <div id="tree"></div>
  </section>

  <section class="card" style="grid-column:1/-1">
    <h2>读吞吐随读者数增长（每秒读次数）</h2>
    <div class="row">
      <label class="muted">最大读者 <input id="tpReaders" type="number" value="32" style="width:70px"></label>
      <label class="muted">每档采样 <input id="tpMs" type="number" value="300" style="width:80px"> ms</label>
      <button onclick="doThroughput()">测量</button>
      <span id="tpNote" class="muted"></span>
    </div>
    <canvas id="tpCanvas" style="margin-top:12px"></canvas>
  </section>
</main>

<script>
const $ = s => document.querySelector(s);
const clsName = {meta:"meta",tree:"在用",freelist:"清单",free:"空闲",pending:"待释放",orphan:"孤儿",corrupt:"损坏"};
const tagCls  = {meta:"t-meta",tree:"t-tree",freelist:"t-freelist",free:"t-free",
                 pending:"t-pending",orphan:"t-orphan",corrupt:"t-corrupt"};

async function getJSON(u){ const r = await fetch(u); if(!r.ok) throw new Error(await r.text()); return r.json(); }
function esc(s){ return String(s).map?String(s):String(s).replace(/[&<>]/g,c=>({'&':'&amp;','<':'&lt;','>':'&gt;'}[c])); }
function shortList(a,n=8){ if(!a||!a.length) return '<span class="muted">—</span>';
  const head=a.slice(0,n).map(x=>'<code>'+esc(typeof x==='object'?JSON.stringify(x):x)+'</code>').join(' ');
  return head+(a.length>n?' <span class="muted">…+'+(a.length-n)+'</span>':''); }

async function refreshState(){
  const s = await getJSON('/api/state');
  $('#cmp').textContent = '比较器: ' + s.comparator;
  $('#updated').textContent = '更新于 ' + new Date().toLocaleTimeString();
  $('#roots').innerHTML = [
    ['当前根页', s.current_root], ['当前版本 txid', s.current_txid],
    ['上一个根页', s.prev_root || '—'], ['上一版本 txid', s.prev_txid || '—'],
    ['树高', s.tree_height], ['键总数', s.key_count],
    ['累计提交', s.commits], ['累计写页 / 释放页', s.pages_written+' / '+s.pages_freed],
  ].map(([k,v])=>'<div class="k">'+k+'</div><div>'+v+'</div>').join('');

  const count = {meta:0,tree:0,freelist:0,free:0,pending:0,orphan:0,corrupt:0};
  s.pages.forEach(p=>count[p.class]++);
  $('#pageSummary').innerHTML = [
    ['文件总页数', s.total_pages], ['在用树页', count.tree],
    ['空闲可复用', count.free], ['待释放(读者钉住)', count.pending],
    ['清单自身页', count.freelist], ['孤儿/损坏', (count.orphan+count.corrupt)],
  ].map(([k,v])=>'<div class="k">'+k+'</div><div>'+v+'</div>').join('');

  $('#pageGrid').innerHTML = s.pages.map(p=>
    '<div class="pg '+tagCls[p.class]+'" title="页 '+p.id+' · '+clsName[p.class]+
      (p.pending_tx?(' · tx'+p.pending_tx):'')+(p.in_prev_root?' · 属上一根':'')+'">'+p.id+'</div>').join('');

  const rb = $('#readers tbody');
  if(!s.readers.length){ rb.innerHTML='<tr><td colspan="3" class="muted">当前没有读者</td></tr>'; }
  else { rb.innerHTML = s.readers.map(r=>
    '<tr><td>读者#'+r.id+'</td><td>v'+r.txid+'</td><td>'+r.root+'</td></tr>').join(''); }
}

async function refreshHistory(){
  const h = await getJSON('/api/history');
  $('#history tbody').innerHTML = h.length? h.map(c=>
    '<tr><td>'+c.txid+'</td><td>'+shortList(c.changed_keys.map(b=>bytesToStr(b)))+
    '</td><td>'+shortList(c.new_pages)+'</td><td>'+shortList(c.freed_pages)+
    '</td><td>'+c.height_before+'→'+c.height_after+'</td><td>'+c.root_before+'→'+c.root_after+'</td></tr>').join('')
    : '<tr><td colspan="6" class="muted">暂无提交</td></tr>';
}
// JSON 里字节数组是 base64 字符串，简单转可读文本。
function bytesToStr(b){ try{ return decodeURIComponent(escape(atob(b))); }catch(e){ return b; } }

async function refreshLeaves(){
  const d = await getJSON('/api/leaves');
  const max = Math.max(1,...d.buckets);
  $('#fillBars').innerHTML = d.buckets.map((n,i)=>
    '<div class="row" style="margin:3px 0"><span class="muted" style="width:64px">'+
    (i*10)+'-'+(i*10+10)+'%</span><div class="bar" style="width:'+
    (n/max*220)+'px;background:'+barColor(i)+'"></div><span class="muted">'+n+' 个叶子</span></div>').join('');
  $('#fillTable tbody').innerHTML = d.leaves.map(l=>
    '<tr><td>'+l.id+'</td><td>'+l.keys+'</td><td>'+l.used_bytes+'</td><td>'+
    (l.fill_ratio*100).toFixed(1)+'%</td></tr>').join('');
}
function barColor(i){ return ['#f06c6c','#f08c5a','#f0b452','#d8c45a','#a8d160',
  '#7fd16a','#46d188','#46c1b0','#5aa2ff','#b58cff'][i]; }

async function refreshTree(){
  const t = await getJSON('/api/tree');
  let depth=0; const levels=[];
  (function walk(n,d){ levels[d]=levels[d]||[];
    levels[d].push('<span class="node '+(n.is_leaf?'leaf':'')+'">页'+n.id+
      (n.is_leaf?(' · '+n.keys+'键'):(' · '+n.keys+'分隔键'))+'</span>');
    (n.children||[]).forEach(c=>walk(c,d+1)); })(t);
  $('#tree').innerHTML = levels.map((nodes,i)=>
    '<div class="level"><span class="muted">第 '+(i+1)+' 层：</span>'+nodes.join('')+'</div>').join('');
}

async function doLocate(){
  const k = $('#locateKey').value;
  if(!k) return;
  const r = await getJSON('/api/locate?key='+encodeURIComponent(k));
  $('#locateOut').innerHTML =
    '<div>键 <code>'+esc(k)+'</code> '+(r.found?'<span class="ok">存在</span>':'<span class="warn">不存在（指向应在的叶子）</span>')+'</div>'+
    '<div style="margin-top:8px">所在叶子页：<span class="path">'+r.leaf+'</span></div>'+
    '<div style="margin-top:6px">根→叶路径：<span class="path">'+r.path.join(' → ')+'</span>（共 '+r.path.length+' 页）</div>';
}

async function doPrefix(){
  const p = $('#prefixKey').value;
  const r = await getJSON('/api/prefix?prefix='+encodeURIComponent(p));
  const match = r.count===r.scan_count;
  $('#prefixOut').innerHTML =
    '<div class="big">'+r.count+'</div><div class="muted">前缀 <code>'+esc(p)+'</code> 下的键数</div>'+
    '<div style="margin-top:8px">逐键扫描对照：'+r.scan_count+
      ' — '+(match?'<span class="ok">两者相等 ✓</span>':'<span class="bad">不一致 ✗</span>')+'</div>';
}

async function doThroughput(){
  const n=$('#tpReaders').value, ms=$('#tpMs').value;
  $('#tpNote').textContent='测量中…';
  const pts = await getJSON('/api/throughput?readers='+n+'&ms='+ms);
  $('#tpNote').textContent = pts.length? '完成':'库为空，无法测量';
  drawThroughput(pts);
}
function drawThroughput(pts){
  const c=$('#tpCanvas'), dpr=window.devicePixelRatio||1;
  c.width=c.clientWidth*dpr; c.height=200*dpr; const x=c.getContext('2d'); x.scale(dpr,dpr);
  const W=c.clientWidth,H=200,pad=36; x.clearRect(0,0,W,H);
  if(!pts.length) return;
  const maxY=Math.max(...pts.map(p=>p.per_second)), maxX=pts[pts.length-1].readers;
  x.strokeStyle='#28344c'; x.beginPath();
  for(let i=0;i<=4;i++){ const y=pad+(H-2*pad)*i/4; x.moveTo(pad,y); x.lineTo(W-pad,y); } x.stroke();
  x.strokeStyle='#5aa2ff'; x.lineWidth=2; x.beginPath();
  pts.forEach((p,i)=>{ const X=pad+(W-2*pad)*p.readers/maxX;
    const Y=H-pad-(H-2*pad)*p.per_second/maxY; i?x.lineTo(X,Y):x.moveTo(X,Y); }); x.stroke();
  x.fillStyle='#5aa2ff';
  pts.forEach(p=>{ const X=pad+(W-2*pad)*p.readers/maxX, Y=H-pad-(H-2*pad)*p.per_second/maxY;
    x.beginPath(); x.arc(X,Y,3,0,7); x.fill(); });
  x.fillStyle='#8a97ab'; x.font='11px monospace';
  x.fillText('0',6,H-pad); x.fillText(Math.round(maxY)+' /s',6,pad);
  x.fillText('读者数',W-52,H-8);
}

let timer=null;
async function refreshAll(){
  try{ await Promise.all([refreshState(),refreshHistory(),refreshLeaves(),refreshTree()]); }
  catch(e){ $('#updated').innerHTML='<span class="bad">'+esc(e.message)+'</span>'; }
}
$('#interval').addEventListener('change',()=>{ clearInterval(timer);
  timer=setInterval(refreshAll, Math.max(1,+$('#interval').value)*1000); });
refreshAll(); timer=setInterval(refreshAll,2000);
</script>
</body>
</html>`
