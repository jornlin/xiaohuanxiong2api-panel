'use strict';
/* ── 状态 ─────────────────────────────────────────────────────────── */
/* 密钥放 localStorage，**不是** sessionStorage：sessionStorage 是「每标签页一份、关掉就没」，
   于是每次重开面板都要重输一次——这正是「前端无法本地存储 api_key」的根因。
   WB 仓同处也是 localStorage（LS_KEY），这里对齐。
   注意副作用：面板若经公网隧道访问，这串密钥会长期留在本机浏览器里——「登出」负责清干净。 */
const LS_KEY = 'tw2a_key', LS_THEME = 'tw2a_theme';
/* 密钥的唯一事实源 = localStorage（照 WB 仓：不设模块级缓存，用到就现读）。
   两个存取器保留 try/catch：浏览器禁用存储时 getItem/setItem 会抛 SecurityError，
   不能让它把每次请求带崩（原来散在各处的 try/catch 集中到这里）。
   ponytail: 存储介质必须是 localStorage 不是 sessionStorage，见 LS_KEY 处注释。 */
function storedKey() {
  try { return localStorage.getItem(LS_KEY) || ''; } catch (e) { return ''; }
}
function saveKey(v) {
  try { localStorage.setItem(LS_KEY, v); } catch (e) {}
}
function clearKey() {
  // 两个 store 都清：修复前写进 sessionStorage 的那份遗留值也要带走，登出不留痕。
  try { localStorage.removeItem(LS_KEY); } catch (e) {}
  try { sessionStorage.removeItem(LS_KEY); } catch (e) {}
}
let theme = localStorage.getItem(LS_THEME) || 'auto';   // auto | light | dark
let view = 'accounts';
let cfgLoaded = null;
let overviewData = null; // 最近一次 overview（分页/排序重渲染用）
// 刷新全部积分任务（服务端串行队列的快照）+ 本页轮询定时器。
// 任务本身在服务端跑，刷新页面/切视图都不影响它；回到账号页时 balanceFollow() 会重新接管。
let balJob = null;
let balTimer = null;
// balTick 每秒本地重画进度条：只为了让「已等 N 秒」实时走动。
// 不重发请求——上游状态仍由 1s 轮询取，本地只更新相对时间。
let balTick = null;
let logPin = true, logCh = 'all', loginID = '', loginTimer = null, pollFails = 0, refTimer = null;
let usageHours = 72;                   // 账号池用量列窗口，由 overview 的 usage_hours 同步
let ready = false;                       // 认证探测通过后才允许拉数据，避免把 401 当加载失败刷 toast

const $ = id => document.getElementById(id);

/* ── 通用分页 / 列排序（所有长列表共用，交互与 Loomy 面板一致）──────
   台账/账号本来都在内存里，分页不是为了少取，而是别把几百行一次塞进 DOM。
   状态按 key 分开存，每页条数记 localStorage；筛选变化回到第一页。 */
const PG = {}, PG_TOTAL = {}, PG_RENDER = {}, LAST = {};
const PG_SIZES = [10, 20, 50, 100, 200];
const PG_DEFAULT = 20;

function pgState(key, total) {
  let st = PG[key];
  if (!st) {
    let size = PG_DEFAULT;
    try {
      const saved = Number(localStorage.getItem('pg.size.' + key));
      if (PG_SIZES.indexOf(saved) >= 0) size = saved;
    } catch (e) { /* 隐私模式忽略 */ }
    st = PG[key] = { page: 0, size: size, sig: null };
  }
  const pages = Math.max(1, Math.ceil(total / st.size));
  if (st.page > pages - 1) st.page = pages - 1;
  if (st.page < 0) st.page = 0;
  return st;
}
// 筛选条件变了就翻回第一页：否则「第 5 页」在结果只剩 2 条时会显示空表。
function pgSig(key, sig) {
  if (!PG[key]) pgState(key, 0);
  const s = PG[key];
  if (s.sig !== sig) { s.sig = sig; s.page = 0; }
}
function pgBtn(key, d, label, dis, on) {
  return '<button class="pg-btn' + (on ? ' on' : '') + '" data-pg="' + key + '" data-d="' + d + '"' +
    (dis ? ' disabled' : '') + '>' + label + '</button>';
}
function pgHtml(key, total, st) {
  const pages = Math.max(1, Math.ceil(total / st.size));
  const cur = st.page;
  let nav = '';
  if (pages > 1) {
    const nums = [];
    if (pages <= 7) {
      for (let i = 0; i < pages; i++) nums.push(i);
    } else {
      const keep = {};
      [0, pages - 1, cur - 1, cur, cur + 1].forEach(i => { if (i >= 0 && i < pages) keep[i] = 1; });
      const arr = Object.keys(keep).map(Number).sort((a, b) => a - b);
      for (let i = 0; i < arr.length; i++) {
        if (i && arr[i] - arr[i - 1] > 1) nums.push(-1);
        nums.push(arr[i]);
      }
    }
    nav = pgBtn(key, 'prev', '‹ 上一页', cur === 0) +
      nums.map(i => i < 0 ? '<span class="pg-gap">…</span>' : pgBtn(key, i, String(i + 1), false, i === cur)).join('') +
      pgBtn(key, 'next', '下一页 ›', cur >= pages - 1);
  }
  const sizeOpts = PG_SIZES.map(n =>
    '<option value="' + n + '"' + (n === st.size ? ' selected' : '') + '>' + n + ' 条/页</option>').join('');
  return '<div class="pg">' + nav +
    '<span class="pg-info">共 ' + total + ' 条' + (pages > 1 ? ' · 第 ' + (cur + 1) + '/' + pages + ' 页' : '') + '</span>' +
    '<select class="pg-size" data-pgsize="' + key + '">' + sizeOpts + '</select></div>';
}
// 分页条挂在滚动容器（.tbl-wrap）之外：宽表横向滚动时分页条不会跟着滚出视野。
function pgFoot(tbId, key, total, st) {
  const tb = $(tbId);
  if (!tb) return;
  const table = tb.closest('table');
  const wrap = table && table.closest('.tbl-wrap');
  const anchor = wrap || table || tb;
  let bar = document.getElementById('pg-' + key);
  if (total === 0) {
    if (bar && bar.parentElement) bar.parentElement.removeChild(bar);
    return;
  }
  if (!bar) {
    bar = document.createElement('div');
    bar.id = 'pg-' + key;
    bar.className = 'pg-bar';
    anchor.parentElement.insertBefore(bar, anchor.nextSibling);
  }
  bar.innerHTML = pgHtml(key, total, st);
}
function pgApply(tbId, key, list) {
  const st = pgState(key, list.length);
  PG_TOTAL[key] = list.length;
  const start = st.page * st.size;
  pgFoot(tbId, key, list.length, st);
  return list.slice(start, start + st.size);
}

/* 列排序：点表头切升/降序；DESC_FIRST 里的列首次点击从大到小。 */
const SORT = {};
const DESC_FIRST = new Set(['credits', 'ok', 'err_total', 'inflight', 'usage', 'last', 'pw',
  'latency', 'tokens', 'invitees', 'granted', 'remaining', 'reqs']);
function sortState(key, defField, defDir) {
  if (!SORT[key]) SORT[key] = { field: defField, dir: defDir };
  return SORT[key];
}
function sortApply(key, rows, getters, defField, defDir) {
  const st = sortState(key, defField, defDir);
  const g = getters[st.field] || getters[defField];
  const out = rows.slice();
  out.sort((a, b) => {
    const va = g(a), vb = g(b);
    if (va === vb) return 0;
    return (va < vb ? -1 : 1) * st.dir;
  });
  return out;
}
function sortMark(tbId, key) {
  const tb = $(tbId);
  const table = tb && tb.closest('table');
  const st = SORT[key];
  if (!table || !st) return;
  table.querySelectorAll('th[data-sort]').forEach(th => {
    const on = th.dataset.sort === st.field;
    th.classList.toggle('sorted', on);
    if (on) th.dataset.dir = st.dir > 0 ? 'asc' : 'desc';
    else th.removeAttribute('data-dir');
  });
}
// 点空白处收起所有 <details> 操作菜单（原生 details 默认不会自己关）。
document.addEventListener('click', ev => {
  document.querySelectorAll('details.menu[open]').forEach(d => {
    if (!d.contains(ev.target)) d.open = false;
  });
  const mb = ev.target.closest('.menu-pop > button');
  if (mb) {
    const d = mb.closest('details.menu');
    if (d) setTimeout(() => { d.open = false; }, 0);
  }
});
document.addEventListener('click', ev => {
  const th = ev.target.closest('th[data-sort]');
  if (th) {
    const table = th.closest('table');
    const key = table && table.dataset.sortkey;
    if (!key) return;
    const st = sortState(key, th.dataset.sort, 1);
    const field = th.dataset.sort;
    if (st.field === field) st.dir = -st.dir;
    else { st.field = field; st.dir = DESC_FIRST.has(field) ? -1 : 1; }
    if (PG[key]) PG[key].page = 0;
    if (PG_RENDER[key]) PG_RENDER[key]();
    return;
  }
  const b = ev.target.closest('button[data-pg]');
  if (b) {
    const key = b.dataset.pg, st = PG[key];
    if (!st) return;
    const d = b.dataset.d;
    if (d === 'prev') st.page = Math.max(0, st.page - 1);
    else if (d === 'next') st.page++;
    else st.page = Number(d) || 0;
    if (PG_RENDER[key]) PG_RENDER[key]();
  }
});
document.addEventListener('change', ev => {
  const s = ev.target.closest('select[data-pgsize]');
  if (!s) return;
  const key = s.dataset.pgsize, st = PG[key];
  if (!st) return;
  st.size = Number(s.value) || PG_DEFAULT;
  st.page = 0;
  try { localStorage.setItem('pg.size.' + key, String(st.size)); } catch (e) { /* 隐私模式 */ }
  if (PG_RENDER[key]) PG_RENDER[key]();
});

/* ── 主题 ─────────────────────────────────────────────────────────── */
/* 两态翻转（浅/深），首次访问跟随系统偏好；点击总是切换可见外观，符合直觉。 */
function effTheme() {
  return theme === 'auto' ? (matchMedia('(prefers-color-scheme: light)').matches ? 'light' : 'dark') : theme;
}
function applyTheme() {
  const eff = effTheme();
  document.documentElement.dataset.theme = eff;
  $('icoTheme').innerHTML = eff === 'light'
    ? '<circle cx="8" cy="8" r="3"/><path d="M8 1v2M8 13v2M1 8h2M13 8h2M3.2 3.2l1.4 1.4M11.4 11.4l1.4 1.4M12.8 3.2l-1.4 1.4M4.6 11.4l-1.4 1.4"/>'
    : '<path d="M13.2 9.6A5.6 5.6 0 0 1 6.4 2.8a5.6 5.6 0 1 0 6.8 6.8z"/>';
  $('btnTheme').title = eff === 'light' ? '切换到深色' : '切换到浅色';
}

/* ── 手机抽屉导航（≤760px）─────────────────────────────────────────
   本脚本在 <head> 加载（DOM 未就绪），故：元素惰性查询 + 点击事件委托。 */
function navSet(open) {
  const navEl = document.querySelector('.nav'), scrim = document.getElementById('navScrim');
  if (!navEl || !scrim) return;
  navEl.classList.toggle('open', open);
  scrim.classList.toggle('on', open);
  document.body.classList.toggle('nav-open', open);
  const btn = document.getElementById('btnNav');
  if (btn) btn.setAttribute('aria-expanded', String(open));
}
document.addEventListener('click', e => {
  const t = e.target;
  if (!(t && t.closest)) return;
  if (t.closest('#btnNav')) {
    const n = document.querySelector('.nav');
    navSet(!!(n && !n.classList.contains('open')));
  } else if (t.closest('#navScrim')) {
    navSet(false);
  }
});
addEventListener('keydown', e => {
  if (e.key !== 'Escape') return;
  navSet(false);
  const pv = $('proxySettingsVeil');
  if (pv && pv.classList.contains('on')) closeProxySettings();
});

/* ── 请求 ─────────────────────────────────────────────────────────── */
async function api(path, opts = {}) {
  const h = Object.assign({}, opts.headers || {});
  const sent = storedKey();               // 本次实际发出的密钥（快照）
  if (sent) h['Authorization'] = 'Bearer ' + sent;
  if (opts.body) h['Content-Type'] = 'application/json';
  const r = await fetch('/panel/api/' + path, Object.assign({}, opts, { headers: h }));
  if (r.status === 401) {
    // 后台轮询发出时还没密钥，这次 401 回来时密钥已填好——不能把弹窗再盖上去。
    if (sent === storedKey()) openKey();
    throw new Error('密钥无效或未填写');
  }
  const d = await r.json().catch(() => ({}));
  if (!r.ok) throw new Error(d.error || ('HTTP ' + r.status));
  return d;
}
/* copyText：把文字复制到剪贴板，返回是否成功。
   面板常常跑在 http://（非安全上下文）上，这时 navigator.clipboard 是 undefined ——
   以前两个「复制」按钮都只 catch 一下就完事，点了跟没点一样（用户看到"复制失败"）。
   这里退回 execCommand('copy')：先 select 一个只读输入框（或临时 textarea）再执行。 */
async function copyText(text, inputEl) {
  if (!text) return false;
  if (window.isSecureContext && navigator.clipboard) {
    try { await navigator.clipboard.writeText(text); return true; } catch (e) { /* 落到下面 */ }
  }
  let tmp = null, el = inputEl;
  try {
    if (!el) {
      tmp = el = document.createElement('textarea');
      el.value = text;
      el.setAttribute('readonly', '');
      el.style.cssText = 'position:fixed;top:-1000px;opacity:0';
      document.body.appendChild(el);
    }
    el.focus();
    el.select();
    if (el.setSelectionRange) el.setSelectionRange(0, text.length);
    return document.execCommand('copy');
  } catch (e) {
    return false;
  } finally {
    if (tmp) tmp.remove();
  }
}

function toast(msg, cls) {
  const el = document.createElement('div');
  el.className = 'tst ' + (cls || '');
  el.textContent = msg;
  $('toasts').appendChild(el);
  setTimeout(() => el.remove(), 3600);
}
// esc 文本/属性双安全转义。不能只用 div.innerHTML（它转义 <>& 但不转义引号），
// 否则字符串拼进 HTML 属性（如 title="..."）时引号可闭合属性并注入事件处理器。
// 显式替换 5 个字符：& < > " '（& 必须最先，避免二次转义）。
function esc(s) {
  return String(s == null ? '' : s)
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;');
}
function tag(cls, text, title) {
  return '<span class="tag ' + cls + '"' + (title ? ' title="' + esc(title) + '"' : '') + '>' + esc(text) + '</span>';
}

/* ── 密钥门 ───────────────────────────────────────────────────────── */
function openKey() {
  const v = $('keyVeil');
  if (v.classList.contains('on')) return;
  $('keyErr').hidden = true;
  v.classList.add('on');
  setTimeout(() => $('keyInput').focus(), 60);
}
async function submitKey() {
  const v = $('keyInput').value.trim();
  if (!v) return;
  saveKey(v);
  try {
    await api('overview');                // 认证探测成功才关弹窗
    $('keyErr').hidden = true;
    $('keyVeil').classList.remove('on');
    start();
  } catch (e) {
    $('keyErr').hidden = false;
  }
}

/* ── 路由 ─────────────────────────────────────────────────────────── */
const TITLES = { accounts: '账号池', invites: '邀请', challenge: '打卡挑战', models: '模型', usage: '用量', config: '配置', logs: '运行日志', proxy: '代理池' };
function go(v) {
  navSet(false);
  view = v;
  document.querySelectorAll('.view').forEach(s => s.hidden = s.id !== 'view-' + v);
  document.querySelectorAll('.nav a').forEach(a => a.classList.toggle('on', a.dataset.view === v));
  $('ttl').textContent = TITLES[v];
  if (!ready) return;                    // 认证探测通过后 start() 会再调一次
  if (v === 'accounts') { loadOverview(true); balanceFollow(); batchFollow(); }
  if (v === 'invites') loadInvites();
  if (v === 'challenge') {
    loadChallenge();
    if (chalRwSub === 'rewards') loadChallengeRewards(false);
    if (chalRwSub === 'shop') loadChallengeShop(false);
    chalTaskPoll().then(j => {
      if (j && j.running) {
        if (String(j.action || '').startsWith('shop:')) { shopTaskStartPoll(); renderShopBar(j); }
        else chalTaskStartPoll();
      }
    });
  }
  if (v === 'models' && !$('mdBody').children.length) loadModels();
  if (v === 'usage') loadUsage(true);
  if (v === 'config') loadConfig();
  if (v === 'logs') loadLogs();
  if (v === 'proxy') loadProxy();
}

/* ── 账号池 ───────────────────────────────────────────────────────── */
// 额度口径：上游两套计费体系字段不同名、不可换算（国内积分 / 国际美元）。
//   isUSD(a) true  → 看 used_usd / limit_usd（国际按量计费，credits 恒 0）
//   isUSD(a) false → 看 credits / credits_total（国内积分）
// 未标口径的老数据一律当积分，零回归。
// isUSD 账号是不是美元计费。
//
// 认两个键名是**故意的**：overview（pool.Status）发 credit_unit，「额度构成」接口历史上发过
// unit。两个名字指同一个概念，漏认一个的后果是美元号被判成积分号 → 整张卡显示 0
// （就是用户截图里那个 0，而且静默、不报错）。这里容错 + 接口侧已统一成 credit_unit。
function isUSD(a) {
  return !!(a && (a.credit_unit === 'usd' || a.unit === 'usd'));
}

// fmtUSD 美元金额。国际版 Free plan 是「$1 免费额度」这种量级，已用量实测 $0.00059：
// 固定 2 位小数会把已用显示成 0.00，所以最多给到 6 位、去掉多余尾零，最少保 2 位。
function fmtUSD(v) {
  const n = Number(v);
  if (!Number.isFinite(n)) return '$—';
  const s = n.toFixed(6).replace(/0+$/, '');
  if (s.endsWith('.')) return '$' + n.toFixed(2);
  return '$' + (s.includes('.') && s.split('.')[1].length >= 2 ? s : n.toFixed(2));
}

// usdRemain 剩余美元。
function usdRemain(a) {
  return Math.max(0, Number(a && a.limit_usd || 0) - Number(a && a.used_usd || 0));
}

// credTitle 额度列提示：解释数字是什么、以及「0」是什么。
function credTitle(a) {
  if (isUSD(a)) {
    const limit = Number(a.limit_usd || 0), used = Number(a.used_usd || 0);
    return '国际版按量计费（美元）：已用 ' + fmtUSD(used) + ' / 额度 ' + fmtUSD(limit) +
      '。上游 is_dollar_usage_billing=true，积分字段（credits_limit）恒 0，' +
      '所以这一列不能按积分读——免费号是 $1 免费额度，不是无限。';
  }
  const daily = (a.daily_points != null) ? Number(a.daily_points) : Number(a.daily || 0);
  const frozen = a.topup_frozen ? Number(a.frozen_topup || a.topup || 0) : 0;
  const fromBills = a.daily_points != null || a.permanent_points != null;
  const perm = fromBills
    ? Number(a.permanent_points || 0)
    : Math.max(0, Number(a.monthly || 0) + Number(a.reward || 0) + Number(a.topup || 0) - frozen);
  const total = Number(a.credits || 0);
  let tip = '剩余（上游积分）';
  if (a.credits_total && a.credits_total !== total) tip = '剩余 / 总额（上游积分包）';
  if (daily || perm) {
    tip += '；每日/限时 ' + fmtNum(daily) + ' · 永久 ' + fmtNum(perm) +
      (a.buckets_exact === false ? '（无权威拆分，永久为合并估算）' : '');
    // 今日已用只在「今天发放额确实观测到」时给：v1 balance 不含该字段，
    // 拿 0 当已知会把「没观测到」显示成「今天没发」。
    if (a.daily_today_known) {
      const today = Number(a.daily_today || 0);
      tip += '；今日已发每日 ' + fmtNum(today) + ' · 已用 ' +
        fmtNum(Math.max(0, today - daily));
    }
  }
  if (a.chargeable_known && Number(a.chargeable || 0) < total) {
    tip += '；可扣费 ' + fmtNum(a.chargeable) + '（锁定 ' + fmtNum(total - Number(a.chargeable || 0)) + '）';
  }
  if (frozen > 0) tip += '；充值积分已冻结 ' + fmtNum(frozen) + '，不计入可花费余额';
  if (a.enterprise_reserved) tip += '；企业额度保留中';
  if (a.owner_mismatch) tip += '；⚠ 余额归属与本地账号不一致（owner_id=' + (a.owner_id || '?') + '），疑似凭证串号';
  return tip;
}

// expCellRich 账号池「到期」列（原「积分到期提醒」表并入）：
// 第一行日期 + 相对天数标签，第二行「该日到期 X 分」（只算每日批次；奖励/充值不会过期）。
// 数据全部来自 /overview 的账号快照，零额外上游请求。
function expCellRich(a) {
  a = a || {};
  // 优先用 bills 算出的每日积分最早到期时刻（daily_expire_at，毫秒）；
  // 它比池子里的 expire（旧口径、常缺）准确，且直接对应「7 天有效期」。
  const fromBills = Number(a.daily_expire_at || 0) > 0;
  const unix = fromBills ? Math.floor(Number(a.daily_expire_at) / 1000) : Number(a.expire || 0);
  if (!unix) return '<span style="color:var(--ink-3)">—</span>';
  const d = new Date(unix * 1000);
  const days = Math.round((unix * 1000 - Date.now()) / 86400000);
  const md = (d.getMonth() + 1) + '-' + String(d.getDate()).padStart(2, '0');
  const remain = Number(a.credits || 0);
  // 只有确实拿到「该日会作废的每日批次额」才显示金额。v1 流水 403 时 expire_credits
  // 恒 0，用总余额兜底会把「全部积分都那天到期」这个假数写到每一行上。
  const ec = fromBills ? Number(a.daily_points || 0) : Number(a.expire_credits || 0);
  const expiring = ec > 0 ? Math.min(ec, remain) : 0;
  let s = '<div class="num">' + md;
  if (days < 0) s += ' ' + tag('bad', '已过期');
  else if (days <= 3) s += ' ' + tag('warn', days === 0 ? '今天' : '剩 ' + days + ' 天');
  s += '</div>';
  if (expiring > 0) s += '<div class="id" title="该日会作废的每日批次积分（上游按失效先后扣减）">到期 ' + fmtNum(expiring) + ' 分</div>';
  return s;
}

/* 用量列：与用量视图同源（近 usageHours 小时的台账汇总）。无调用记录时不显示假零——
   「0 次」会被读成「调过但失败了，这个号有问题」。 */
function usageCell(u) {
  const none = '<td class="num usage-cell" title="近 ' + usageHours + ' 小时没有调用记录">' +
    '<span style="color:var(--ink-3)">—</span></td>';
  if (!u || !u.requests) return none;
  // token 一律走 fmtTok 换算单位（5.3m/84.3M）：裸千分位数字在窄列里读不出量级。
  const tok = u.total_tokens ? fmtShortTok(u.total_tokens).replace(/\.0([MBk])/, '$1') : '—';
  const rate = fmtRate(u.avg_tokens_per_second).replace(' tok/s', '/s');
  const title = '近 ' + usageHours + ' 小时：' + fmtNum(u.requests) + ' 次调用' +
    (u.errors ? '（失败 ' + fmtNum(u.errors) + '）' : '') +
    ' / ' + tok + ' tok / 平均延迟 ' + fmtMs(u.avg_latency_ms) +
    ' / ' + fmtRate(u.avg_tokens_per_second);
  const t = esc(title);
  // 一行紧凑排布（此前是 4 个带底色的胶囊，横向吃掉 259px，把操作列挤出视口）。
  return '<td class="num usage-cell" title="' + t + '">' +
    '<span class="us-line" aria-label="' + t + '">' +
    '<b class="c-cnt">' + fmtNum(u.requests) + '</b><em>次</em>' +
    '<b class="c-tok">' + tok + '</b><em>tok</em>' +
    '<b class="c-lat">' + fmtMs(u.avg_latency_ms) + '</b>' +
    '<b class="c-rate">' + rate + '</b>' +
    '</span></td>';
}

/* 相对时间（「最近成功」列）。Go 的零值时间会序列化成 0001-01-01，按"没记录"处理。 */
function ago(t) {
  if (!t) return '—';
  const d = new Date(t);
  if (isNaN(d) || d.getFullYear() < 2000) return '—';
  const s = Math.floor((Date.now() - d) / 1000);
  if (s < 60) return '刚刚';
  const m = Math.floor(s / 60);
  if (m < 60) return m + ' 分钟前';
  const h = Math.floor(m / 60);
  return h < 24 ? h + ' 小时前' : Math.floor(h / 24) + ' 天前';
}

// leftDur 把剩余毫秒格式化成「1 小时 12 分 / 8 分 / 42 秒」；<=0 返回空串。
function leftDur(ms) {
  if (!ms || ms <= 0) return '';
  const s = Math.ceil(ms / 1000);
  if (s < 60) return s + ' 秒';
  const m = Math.floor(s / 60);
  if (m < 60) return m + ' 分' + (s % 60 ? ' ' + (s % 60) + ' 秒' : '');
  const h = Math.floor(m / 60);
  const rm = m % 60;
  return h + ' 小时' + (rm ? ' ' + rm + ' 分' : '');
}
// coolUntilText 冷却截止时刻的本地时间「HH:MM」（当天不写日期，否则写 MM-DD HH:MM）。
function coolUntilText(iso) {
  const d = new Date(iso);
  if (!iso || isNaN(d)) return '';
  const now = new Date();
  const hm = String(d.getHours()).padStart(2, '0') + ':' + String(d.getMinutes()).padStart(2, '0');
  const sameDay = d.getFullYear() === now.getFullYear() && d.getMonth() === now.getMonth() && d.getDate() === now.getDate();
  if (sameDay) return hm;
  return String(d.getMonth() + 1).padStart(2, '0') + '-' + String(d.getDate()).padStart(2, '0') + ' ' + hm;
}
// coolInfo 把帐号冷却信息拼成一行：原因 + 剩余时长 + 解除时刻 + 连续风控档位。
function coolInfo(a) {
  if (!a.cooling) return '';
  const REASON_LABEL = { risk_lock: '风控冷却', model_restricted: '模型服务受限' };
  const parts = [];
  if (a.reason) parts.push(REASON_LABEL[a.reason] || a.reason);
  const ms = a.until ? (new Date(a.until).getTime() - Date.now()) : 0;
  if (ms > 0) {
    parts.push('剩余 ' + leftDur(ms));
    parts.push(coolUntilText(a.until) + ' 解除');
  }
  if (typeof a.risk_streak === 'number' && a.risk_streak > 0 && a.reason === 'risk_lock') {
    parts.push('连续风控第 ' + a.risk_streak + ' 档');
  }
  if (typeof a.restricted_streak === 'number' && a.restricted_streak > 0 && a.reason === 'model_restricted') {
    parts.push('连续受限第 ' + a.restricted_streak + ' 次');
  }
  return parts.join(' · ');
}

// uid → 任务状态。只在用户点「新手任务」后填充（只读 GET，零额度消耗）。
let taskState = {};

// 任务 key → 中文名（与上游 key 对齐；上游 /tasks 只回 key + status）。
const TASK_NAME = {
  register_pack: '新人注册礼包', desktop_login: '桌面端礼包', mobile_login: '移动端礼包',
  active_7d: '活跃 7 天', first_payment: '首次付费'
};

// taskTags 把一次任务状态渲染成行内标记。
//
// 「礼包到底领没领到」不能靠余额猜：移动端那 3000 曾静悄悄没领到，账面上只是
// 一个对不上的数字。这里按上游实际下发的项算完成度，缺项（活跃/付费要满足条件
// 才出现）不补空、不冒充未完成。
function taskTags(t) {
  if (!t || t.error) return '';
  const all = (t.new_user_tasks || []).concat(t.invitee_tasks || []);
  if (!all.length) return tag('mute', '任务状态空', '上游未下发任何任务项');
  const done = all.filter(x => x.status === 'completed').length;
  const detail = all.map(x => (TASK_NAME[x.key] || x.key) + '：' + x.status +
    (x.points ? '（' + x.points + ' 分）' : '')).join('\n');
  const out = [tag(done === all.length ? 'mute' : 'warn', '新手任务 ' + done + '/' + all.length, detail)];
  const pending = all.filter(x => (x.key === 'desktop_login' || x.key === 'mobile_login') && x.status !== 'completed');
  if (pending.length) out.push(tag('warn', pending.map(x => TASK_NAME[x.key]).join('/') + '未领'));
  return out.join(' ');
}

const ACC_SORT = {
  nick: a => (a.nickname || a.uid || '').toLowerCase(),
  status: a => (a.disabled ? 2 : (a.cooling ? 1 : 0)),
  credits: a => Number(a.credits || 0),
  expire: a => Number(a.expire || 0),
  token: a => Number(a.token_expires_at || 0),
  err: a => Number(a.err_count || 0),
  ok: a => Number(a.success_count || 0),
  inflight: a => Number(a.in_flight || 0),
  usage: a => Number((a.usage && a.usage.total_tokens) || 0),
  last: a => a.last_success || '',
  pw: a => (a.password_mismatch ? 2 : (a.has_password ? 1 : 0)),
};

// 账号筛选：搜索（昵称/手机号/UID）+ 状态 + 到期，三种条件叠加。
// 「到期筛选」把原「积分到期提醒」表的用途收进账号池——按 7/30 天内到期筛出该先看的号。
function accFiltered(list) {
  const q = ($('accQ') ? $('accQ').value.trim().toLowerCase() : '');
  const st = $('accStatus') ? $('accStatus').value : 'all';
  const f = $('accExpFilter') ? $('accExpFilter').value : 'all';
  const now = Date.now();
  return list.filter(a => {
    if (q) {
      const hay = ((a.nickname || '') + ' ' + (a.phone || '') + ' ' + a.uid + (a.preferred ? ' 优先' : '')).toLowerCase();
      if (!hay.includes(q)) return false;
    }
    if (st === 'ok' && (a.disabled || a.cooling)) return false;
    if (st === 'cool' && !a.cooling) return false;
    if (st === 'disabled' && !a.disabled) return false;
    if (st === 'mismatch' && !a.password_mismatch) return false;
    if (st === 'preferred' && !a.preferred) return false;
    if (f === 'all') return true;
    const u = Number(a.expire || 0);
    if (f === 'none') return !u;
    if (!u) return false;
    const days = Math.round((u * 1000 - now) / 86400000);
    if (f === 'expired') return days < 0;
    if (f === '7') return days >= 0 && days <= 7;
    if (f === '30') return days >= 0 && days <= 30;
    return true;
  });
}

// credCell2 账号池积分列：主数字是「可用合计」，下行给出每日/永久构成条与拆分。
// 与 Loomy 面板同口径——每日额度当天会作废，永久积分不会；混成一个数就看不出该先花谁。
function credCell2(a) {
  a = a || {};
  if (isUSD(a)) {
    const limit = Number(a.limit_usd || 0);
    return '<div class="n">' + esc(fmtUSD(usdRemain(a))) +
      (limit > 0 ? '<span class="tot">/' + esc(fmtUSD(limit)) + '</span>' : '') + '</div>';
  }
  if (a.credits_known === false) {
    return '<div class="n" title="余额接口暂不可用；积分/礼包到账以积分流水为准">—</div>';
  }
  // 优先用 bills 流水算出的可靠拆分（daily_points/permanent_points）：
  // v1 balance 的分类桶从 2026-11-19 起对 Bearer 令牌 403，那些字段恒 0。
  const fromBills = a.daily_points != null || a.permanent_points != null;
  const daily = fromBills ? Number(a.daily_points || 0) : Number(a.daily || 0);
  const frozen = a.topup_frozen ? Number(a.frozen_topup || a.topup || 0) : 0;
  const perm = fromBills
    ? Number(a.permanent_points || 0)
    : Math.max(0, Number(a.monthly || 0) + Number(a.reward || 0) + Number(a.topup || 0) - frozen);
  const total = Number(a.credits || 0);
  const denom = daily + perm;
  // 分母只在确实有「总额」时显示：国内积分把 Total 写成 Remain 会让每行都出现
  // 「47528/47528」这种假比例（修复前就是这样）。
  const totalStr = (a.credits_total && a.credits_total !== total)
    ? '<span class="tot">/' + fmtNum(a.credits_total) + '</span>' : '';
  let out = '<div class="n">' + fmtNum(total) + totalStr + '</div>';
  const notes = [];
  if (denom > 0) {
    const wd = Math.max(0, Math.min(100, Math.round(daily / denom * 100)));
    out += '<div class="mix"><i class="d" style="width:' + wd + '%"></i>' +
      '<i class="p" style="width:' + (100 - wd) + '%"></i></div>' +
      '<div class="sub">每日 ' + fmtNum(daily) + ' · 永久 ' + fmtNum(perm) + '</div>';
    if (!fromBills && a.buckets_exact === false) notes.push('拆分估算');
  }
  if (frozen > 0) notes.push('充值冻结 ' + fmtNum(frozen));
  if (a.chargeable_known && Number(a.chargeable || 0) < total) {
    notes.push('可扣费 ' + fmtNum(a.chargeable));
  }
  if (a.owner_mismatch) notes.push('⚠ 串号');
  if (notes.length) out += '<div class="sub warn" style="color:var(--warn)">' + esc(notes.join(' · ')) + '</div>';
  return out;
}

// pwCell 账号行「密码」列：已保存密码显示掩码 + 眼睛图标（点开按需拉取明文）；
// 未保存密码显示「未设置」+ 铅笔图标（点开填写该账号已有密码，会先校验有效性）。
const ICON_EYE = '<svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"><path d="M2 12s3.5-7 10-7 10 7 10 7-3.5 7-10 7S2 12 2 12z"/><circle cx="12" cy="12" r="3"/></svg>';
const ICON_EYE_OFF = '<svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"><path d="M17.94 17.94A10.9 10.9 0 0 1 12 19c-6.5 0-10-7-10-7a20.3 20.3 0 0 1 5.06-5.94"/><path d="M9.9 4.24A10.9 10.9 0 0 1 12 5c6.5 0 10 7 10 7a20.3 20.3 0 0 1-3.17 4.19"/><path d="M14.12 14.12a3 3 0 1 1-4.24-4.24"/><path d="M2 2l20 20"/></svg>';
const ICON_PENCIL = '<svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"><path d="M12 20h9"/><path d="M16.5 3.5a2.12 2.12 0 0 1 3 3L7 19l-4 1 1-4L16.5 3.5z"/></svg>';
const ICON_SET = '<svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"><circle cx="12" cy="12" r="3"/><path d="M19.4 15a1.65 1.65 0 0 0 .33 1.82l.06.06a2 2 0 1 1-2.83 2.83l-.06-.06a1.65 1.65 0 0 0-1.82-.33 1.65 1.65 0 0 0-1 1.51V21a2 2 0 0 1-4 0v-.09A1.65 1.65 0 0 0 9 19.4a1.65 1.65 0 0 0-1.82.33l-.06.06a2 2 0 1 1-2.83-2.83l.06-.06a1.65 1.65 0 0 0 .33-1.82 1.65 1.65 0 0 0-1.51-1H3a2 2 0 0 1 0-4h.09A1.65 1.65 0 0 0 4.6 9a1.65 1.65 0 0 0-.33-1.82l-.06-.06a2 2 0 1 1 2.83-2.83l.06.06a1.65 1.65 0 0 0 1.82.33H9a1.65 1.65 0 0 0 1-1.51V3a2 2 0 0 1 4 0v.09a1.65 1.65 0 0 0 1 1.51 1.65 1.65 0 0 0 1.82-.33l.06-.06a2 2 0 1 1 2.83 2.83l-.06.06a1.65 1.65 0 0 0-.33 1.82V9a1.65 1.65 0 0 0 1.51 1H21a2 2 0 0 1 0 4h-.09a1.65 1.65 0 0 0-1.51 1z"/></svg>';
// 已展开的密码（uid → 明文）与已展开标记：overview 每 5 秒重渲染一次账号表，
// 展开状态必须放在模块级，否则刚点开的小眼睛 5 秒内就被重置回 ••••••。
const PW_SHOWN = {};
const PW_CACHE = {};
function pwCell(a) {
  const uid = String(a.uid);
  // 密码续期时上游返回了不同账号：密码大概率已被改/号被换绑，必须在列表里一眼看出。
  // 保留眼睛（能看旧密码）和「重新填写」，打红标 + 整行原因 tooltip。
  const mismatch = a.password_mismatch || '';
  const mismatchAt = a.password_mismatch_at
    ? '（' + new Date(a.password_mismatch_at).toLocaleString('zh-CN', { hour12: false }) + '）' : '';
  if (mismatch) {
    const shown = !!PW_SHOWN[uid];
    return '<span class="pw-bad" title="密码不一致' + esc(mismatchAt) + '：' + esc(mismatch) + '。请重新填写该账号当前密码，或重新登录替换凭证。">⚠ 密码不一致</span>' +
      '<button class="iconbtn" data-a="show-password" data-u="' + esc(uid) + '" title="' + (shown ? '隐藏旧密码' : '查看旧密码') + '">' + (shown ? ICON_EYE_OFF : ICON_EYE) + '</button>' +
      '<button class="iconbtn" data-a="password" data-u="' + esc(uid) + '" title="重新填写该账号当前密码（先用密码登录校验有效性）">' + ICON_PENCIL + '</button>' +
      (shown ? '<span class="pw-text" data-pwtext="' + esc(uid) + '">' + esc(PW_CACHE[uid] || '••••••') + '</span>' : '');
  }
  if (a.has_password) {
    const shown = !!PW_SHOWN[uid];
    return '<span class="pw-text" data-pwtext="' + esc(uid) + '">' + (shown ? esc(PW_CACHE[uid] || '••••••') : '••••••') + '</span>' +
      '<button class="iconbtn" data-a="show-password" data-u="' + esc(uid) + '" title="' + (shown ? '隐藏密码' : '查看密码') + '">' + (shown ? ICON_EYE_OFF : ICON_EYE) + '</button>';
  }
  return '<span class="tag mute">未设置</span>' +
    '<button class="iconbtn" data-a="auto-password" data-u="' + esc(uid) + '" title="一键设置：自动生成随机密码 → 设密码 → 密码登录续期 → 保存，无需手填">' + ICON_SET + '</button>';
}

function renderAccounts(list) {
  const tb = $('accBody');
  if (!list.length) {
    tb.innerHTML = '<tr><td colspan="14"><div class="empty"><div class="big">账号池是空的</div>' +
      '点击右上角「添加账号」：用<strong>微信扫码</strong>最省事（不用装客户端、也不用复制任何东西），' +
      '也可以切到 refreshToken 页粘贴一条凭证</div></td></tr>';
    return;
  }
  const filtered = accFiltered(list);
  pgSig('acc', ['accQ', 'accStatus', 'accExpFilter'].map(id => $(id) ? $(id).value : '').join('|'));
  const cnt = $('accCount');
  if (cnt) cnt.textContent = filtered.length === list.length ? list.length + ' 个账号' : filtered.length + ' / ' + list.length + ' 个账号';
  if (!filtered.length) {
    tb.innerHTML = '<tr><td colspan="14"><div class="empty">当前搜索 / 筛选条件没有匹配的账号</div></td></tr>';
    return;
  }
  const rows = sortApply('acc', filtered, ACC_SORT, 'credits', -1);
  LAST.acc = rows;
  const page = pgApply('accBody', 'acc', rows);
  sortMark('accBody', 'acc');
  tb.innerHTML = page.map(a => {
    const uid = String(a.uid);
    const cls = a.disabled ? 'off' : (a.cooling ? 'cool' : '');
    const st = [];
    if (a.disabled) {
      const reason = String(a.reason || '').trim();
      st.push(tag('bad', '已禁用', reason));
      if (reason) st.push('<div class="dis-reason" title="' + esc(reason) + '">' + esc(reason) + '</div>');
    }
    else if (a.cooling) {
      const left = leftDur(a.until ? new Date(a.until).getTime() - Date.now() : 0);
      const ended = a.until && new Date(a.until).getTime() <= Date.now();
      st.push(tag('warn', (left ? '冷却 ' + left : (ended ? '冷却到期' : '冷却中')), coolInfo(a)));
      if (a.until && !ended) st.push(tag('mute', coolUntilText(a.until) + ' 解除', coolInfo(a)));
    }
    else st.push(tag('ok', '可用'));
    // 设备异常只是提示（上游 trusted_device=suspicious），实测不影响 LLM 请求、不跳过选号。
    if (a.device_untrusted) st.push(tag('warn', '设备异常', '上游 trusted_device=suspicious（device_session_mismatch）：仅提示，不影响 LLM 请求与选号；网页端重新登录并重新导入后点「设备体检」可清除'));
    if (a.preferred) st.push(tag('accent', '优先消耗', '已标记「优先消耗」：新请求优先打到这些账号，直到它们不可用或积分耗尽'));
    // 今日每日积分领取状态：来自 setting_info.daily_point_claim（余额刷新时更新，claims_at 当天有效）。
    if (!a.disabled && a.claim_known === true) {
      if (a.claimed_today === true) st.push(tag('mute', '积分已领'));
      else if (a.claimable === true) st.push(tag('ok', '可领积分'));
    }
    if (!a.disabled && taskState[uid]) st.push(taskTags(taskState[uid]));
    // 常用操作直接摆在操作栏；低频 / 危险动作留在 ⋯ 菜单里。
    const acts = [
      // 整轮串行刷新期间禁用单号刷新：两条请求叠在一起正是要避免的「并发打上游」。
      '<button class="xs" data-a="balance" data-u="' + esc(uid) + '"' +
        ((balJob && balJob.running) ? ' disabled title="全池刷新进行中，结束后再单独刷新"' : '') +
        '>刷新</button>',
      (a.preferred
        ? '<button class="xs ghost" data-a="unprefer" data-u="' + esc(uid) + '" title="取消优先消耗标记">取消优先</button>'
        : '<button class="xs ghost" data-a="prefer" data-u="' + esc(uid) + '" title="标记为优先消耗：新请求优先打到该号，尽快把积分花完">优先</button>'),
      '<button class="xs ghost" data-a="refresh" data-u="' + esc(uid) + '" title="单号刷 token（只动这一个号）">刷 token</button>',
      (a.has_password
        ? '<button class="xs ghost" data-a="renew-password" data-u="' + esc(uid) + '" title="用已保存的密码登录，换一张新的 30 天 IAM token">密码续期</button>'
        : '<button class="xs ghost" data-a="set-password" data-u="' + esc(uid) + '" title="给该账号设一个随机密码并立即密码登录续期（30 天）">设密码续期</button>'),
      '<button class="xs ghost" data-a="device-rotate" data-u="' + esc(uid) + '" title="更换设备 ID：生成新的 UUID 并落盘">换设备ID</button>',
    ];
    if (a.cooling) acts.push('<button class="xs ghost" data-a="probe" data-u="' + esc(uid) + '" title="单号测活：发一次最小 chat 探活请求（消耗极少量积分）：恢复则解除冷却，仍 200109 继续冷却，仍 200114 冷却到期后再命中自动禁用">测活</button>');
    if (a.cooling) acts.push('<button class="xs ghost" data-a="clear-cooldown" data-u="' + esc(uid) + '">解除冷却</button>');
    acts.push(a.disabled
      ? '<button class="xs ghost" data-a="enable" data-u="' + esc(uid) + '" title="重新启用该账号，让它参与选号">启用</button>'
      : '<button class="xs ghost danger" data-a="disable" data-u="' + esc(uid) + '" title="禁用后该账号不再参与选号">禁用</button>');
    const more = [
      ((!a.disabled || (a.reason || '').startsWith('200114')) ? '<button class="xs ghost" data-a="probe" data-u="' + esc(uid) + '" title="单号测活：发一次最小 chat 探活请求，判断凭证是否可用（消耗极少量积分）；200114 自动禁用的号测活通过会自动重新启用">测活</button>' : ''),
      '<button class="xs ghost" data-a="grants" data-u="' + esc(uid) + '">领新手礼包</button>',
      (a.has_password
        ? '<button class="xs ghost" data-a="change-password" data-u="' + esc(uid) + '" title="用已保存的旧密码改成新的随机密码并立即续期（PUT /api/iam/v1/account/password/old）">改密码</button>'
        : '<button class="xs ghost" data-a="auto-password" data-u="' + esc(uid) + '" title="自动初始化登录密码（随机密码 → 设密码 → 立即密码登录换新票 → 保存），与入池自动设密码同一条链路">自动设密码</button>'),
      '<button class="xs ghost" data-a="password" data-u="' + esc(uid) + '" title="该账号之前已设过密码：填写原密码（会先用密码登录校验有效性，成功后保存并续期）">填写密码</button>',
      '<button class="xs ghost" data-a="cred" data-u="' + esc(uid) + '">查看凭证</button>',
      '<div class="menu-sep"></div>',
      '<button class="xs ghost danger" data-a="remove" data-u="' + esc(uid) + '">移除账号</button>',
    ];
    return '<tr class="' + cls + '" data-uid="' + esc(uid) + '">' +
      '<td class="mark" aria-hidden="true"><i></i></td>' +
      '<td class="who"><div class="wtxt"><div class="nm">' + (a.realm !== 'cn' ? '<span class="tag mute">国际</span> ' : '') + esc(a.nickname || uid) + '</div>' +
        '<div class="id">' + (a.phone ? esc(a.phone) + ' · ' : '') + esc(uid) + '</div></div></td>' +
      '<td>' + st.join(' ') + '</td>' +
      '<td class="cred2" title="' + esc(credTitle(a)) + '">' + credCell2(a) + '</td>' +
      '<td>' + expCellRich(a) + '</td>' +
      '<td class="num" style="color:var(--ink-3)">' + (a.token_expires_at ? esc(expCellText(a.token_expires_at)) : '—') + '</td>' +
      usageCell(a.usage) +
      '<td class="num">' + (a.in_flight || 0) + '</td>' +
      '<td class="num" title="累计成功 / 失败（自记录起）">' + (a.success_count || 0) +
        ' <span style="color:var(--ink-3)">/</span> <span style="color:var(--bad)">' + (a.err_total || 0) + '</span></td>' +
      '<td class="num"' + (a.err_count ? ' style="color:var(--bad)"' : ' style="color:var(--ink-3)"') + '>' + (a.err_count || 0) + '</td>' +
      '<td><span class="dev" title="' + esc(a.device_id || '未分配') + '">' + esc((a.device_id || '—').slice(0, 8)) + '</span></td>' +
      '<td class="num" style="color:var(--ink-3)">' + ago(a.last_success) + '</td>' +
      '<td class="pwcell" style="white-space:nowrap">' + pwCell(a) + '</td>' +
      '<td class="c-acts"><div class="acts">' +
        acts.join('') +
        '<details class="menu rowmenu"><summary class="xs more">⋯</summary><div class="menu-pop">' +
          more.join('') + '</div></details>' +
      '</div></td></tr>';
  }).join('');
}
PG_RENDER.acc = () => renderAccounts((overviewData && overviewData.accounts) || []);

// expCellText 纯文本到期（展开行里用）。上游这两类时间戳单位不统一：
// 积分到期是 Unix 秒，access_token 到期历史上有毫秒（1797060088000），按量级归一。
function expCellText(ts) {
  const ms = Number(ts) > 1e12 ? Number(ts) : Number(ts) * 1000;
  const d = new Date(ms);
  if (isNaN(d)) return '—';
  const days = Math.round((ms - Date.now()) / 86400000);
  const md = (d.getMonth() + 1) + '-' + String(d.getDate()).padStart(2, '0') + ' ' +
    String(d.getHours()).padStart(2, '0') + ':' + String(d.getMinutes()).padStart(2, '0');
  return md + (days < 0 ? '（已过期）' : days <= 3 ? '（剩 ' + days + ' 天）' : '');
}

// renderExpiry 积分到期提醒：按「最近到期日」给每号一行，回答「哪天会作废多少、
// 想用完得日均消耗多少」。数据只用 overview 已经带回来的 credits / expire，
// 不额外打上游——这一步是纯本地汇总。
// 美元计费账号（国际版，credits 恒 0）不入表：两个单位不可换算。
// renderExpiry 积分到期汇总。明细已经并入账号池「到期」列（日期/剩余天数/该日到期积分），
// 这里只报「临近到期的规模」，不再单独维护一张表。
function renderExpiry(list) {
  const rows = [];
  for (const a of (list || [])) {
    if (isUSD(a)) continue;
    const remain = Number(a.credits || 0);
    const exp = Number(a.expire || 0);
    const ec = Number(a.expire_credits || 0);
    if (!exp || remain <= 0) continue;
    // 没有 expire_credits 时不拿 total 冒充「该日到期额」（见 expCellRich 的说明）。
    const expiring = ec > 0 ? Math.min(ec, remain) : 0;
    const days = Math.max(0, Math.round((exp * 1000 - Date.now()) / 86400000));
    rows.push({ exp, days, expiring: Math.min(expiring, remain) });
  }
  const within7 = rows.filter(r => r.days <= 7);
  const total7 = within7.reduce((s, r) => s + r.expiring, 0);
  const totalAll = rows.reduce((s, r) => s + r.expiring, 0);
  const el = $('expNote');
  if (!el) return;
  el.textContent = rows.length
    ? (within7.length
      ? within7.length + ' 个号 7 天内到期' +
        (total7 > 0 ? ' ' + fmtNum(total7) + ' 分' : '（到期金额明细暂不可用）')
      : '暂无 7 天内到期')
    : '暂无到期信息';
  el.title = rows.length
    ? '全部到期批次合计 ' + fmtNum(totalAll) + ' 分（上游按失效先后 FEFO 扣减）'
    : '积分流水里没有未过期的每日发放批次，或余额已为 0';
}

/* ── 通用批量任务进度条（2026-12-19）─────────────────────────────
   后端所有「全部/批量」操作都改成了后台任务（internal/panel/progtask.go），启动即返回，
   进度由 /panel/api/progress 轮询（overview 里也带一份 batch_jobs）。
   这里统一画：每个 kind 一条进度条，当前号 / 完成数 / 成功失败跳过 / 中止按钮 / 用时。
   刷新页面或切视图回来后，进入账号页会拉一次进度，仍在跑的任务自动继续显示。 */
let batchJobs = {};          // kind → job（最近一次快照；含已结束带 ended_at 的）
let batchTimer = null;       // 1s 轮询定时器（有任务在跑才起）
let batchEndedShown = {};    // kind → 已提示过结束的那一轮 started_at（防重复 toast）
const BATCH_ZONES = {
  keepalive:  { label: '全部保活', hint: '逐号刷新 token，不花积分' },
  renew:      { label: '全池密码续期', hint: '已保存密码的号密码登录续期；未保存的设随机密码并续期' },
  change:     { label: '批量改密码', hint: '已保存密码的号用旧密码改成新随机密码并立即续期（未保存密码的号需先设密码）' },
  profiles:   { label: '补全手机号', hint: '缺手机号/邀请归因的号逐个查 user_info' },
  tasks:      { label: '新手任务查询', hint: '逐号只读查新手任务进度（零额度消耗）' },
  probe:      { label: '批量测活', hint: '对冷却中的账号发最小探活请求，判断是否恢复' },
  rescue:     { label: '复测禁用', hint: '对 200114 自动禁用的账号发最小探活请求，恢复则重新启用' },
  deviceaudit:{ label: '设备体检', hint: '逐号查 user_info 的 trusted_device 状态' },
  grants:     { label: '领新手礼包', hint: '逐号领一次性新手礼包（桌面端 + 移动端各 3000）' },
};

function batchEl(kind) { return $('bb-' + kind); }

// batchJobHtml：一条进度条的 DOM（复用 .bal-bar 样式）。初始隐藏的容器每次重建。
function batchRowHtml(kind, job) {
  const z = BATCH_ZONES[kind] || { label: kind, hint: '' };
  return '<div class="bal-bar" id="bb-' + esc(kind) + '" data-kind="' + esc(kind) + '" hidden>' +
    '<i class="bal-fill" id="bbfill-' + esc(kind) + '"></i>' +
    '<span class="bal-dot" aria-hidden="true"></span>' +
    '<span class="bal-kind">' + esc(z.label) + '</span>' +
    '<span class="bal-txt" id="bbtxt-' + esc(kind) + '"></span>' +
    '<span class="grow"></span>' +
    '<span class="bal-num" id="bbnum-' + esc(kind) + '"></span>' +
    '<button class="xs ghost" data-batch-stop="' + esc(kind) + '" title="中止：当前这个号跑完就停，不再取下一个">中止</button>' +
    '</div>' +
    '<details class="bb-manual" id="bbman-' + esc(kind) + '" hidden><summary class="xs"></summary>' +
    '<ul class="bb-manual-list" id="bbmanlist-' + esc(kind) + '"></ul></details>';
}

function batchRenderAll() {
  const box = $('batchBars');
  if (!box) return;
  const isShop = j => String(j && j.action || '').startsWith('shop:');
  const kinds = Object.keys(batchJobs).filter(k => batchJobs[k]);
  // 只展示「运行中」或「2 分钟内刚结束」的；更早的不占位（避免进度条永久堆积）。
  const now = Date.now();
  const show = kinds.filter(k => {
    const j = batchJobs[k];
    if (j.running) return true;
    if (!j.ended_at) return false;
    const t = Date.parse(j.ended_at);
    return !isNaN(t) && now - t < 120000;
  });
  if (!show.length) {
    box.hidden = true;
    box.innerHTML = '';
    box.dataset.sig = '';
    return;
  }
  box.hidden = false;
  // 重建容器（按固定顺序），再逐条填状态。重建只为结构正确，状态填充见下。
  const order = ['keepalive','renew','change','profiles','tasks','grants','probe','rescue','deviceaudit'];
  const sorted = show.slice().sort((a, b) => {
    const ia = order.indexOf(a), ib = order.indexOf(b);
    return (ia < 0 ? 99 : ia) - (ib < 0 ? 99 : ib);
  });
  const want = sorted.map(k => batchRowHtml(k, batchJobs[k])).join('');
  if (box.dataset.sig !== sorted.join(',')) {
    box.innerHTML = want;
    box.dataset.sig = sorted.join(',');
  }
  for (const k of sorted) batchRenderOne(k, batchJobs[k]);
}

function batchRenderOne(kind, job) {
  const el = batchEl(kind);
  if (!el) return;
  el.hidden = false;
  const z = BATCH_ZONES[kind] || { label: kind, hint: '' };
  const total = Number(job.total || 0), done = Number(job.done || 0);
  const ok = Number(job.ok || 0), failed = Number(job.failed || 0), skipped = Number(job.skipped || 0);
  const pct = total > 0 ? Math.min(100, Math.round(done / total * 100)) : (job.running ? 0 : 100);
  const fill = $('bbfill-' + kind);
  if (fill) fill.style.width = pct + '%';
  el.classList.toggle('done', !job.running && !job.aborted);
  el.classList.toggle('err', !job.running && !!job.aborted);
  const stopBtn = el.querySelector('[data-batch-stop]');
  if (stopBtn) stopBtn.hidden = !job.running;
  let txt;
  if (job.running) {
    const cur = job.current ? String(job.current).split(' · ')[0] : '';
    const at = job.current_at ? Date.parse(job.current_at) : 0;
    const waited = at ? Math.round((Date.now() - at) / 1000) : 0;
    txt = '正在处理 <b>' + esc(cur || '…') + '</b>' + (cur && waited >= 4 ? '（已等 ' + waited + ' 秒）' : '');
    if (job.last) txt += ' · ' + esc(job.last);
  } else if (job.aborted) {
    txt = '已中止：' + esc(job.aborted);
  } else {
    const secs = job.started_at && job.ended_at
      ? fmtDur(Date.parse(job.ended_at) - Date.parse(job.started_at)) : '';
    txt = esc(z.label) + '完成 · 用时 ' + esc(secs);
    if (job.updated) txt += ' · 补全 ' + job.updated + ' 个';
    if (job.password_set) txt += ' · ' + (kind === 'change' ? '改密成功 ' : '新设密码 ') + job.password_set + ' 个';
    if (job.suspicious) txt += ' · <span style="color:var(--bad)">设备异常 ' + job.suspicious + ' 个</span>';
    if (job.manual && job.manual.length) txt += ' · <span style="color:var(--warn)">需人工 ' + job.manual.length + ' 个（点下方展开名单）</span>';
    if (job.last) txt += ' · ' + esc(job.last);
  }
  const t = $('bbtxt-' + kind);
  if (t) t.innerHTML = txt;
  // 需人工名单：manualDetails 带上原因直接展示；以前只有 console.log，面板上看不到。
  const man = $('bbman-' + kind), manList = $('bbmanlist-' + kind);
  if (man && manList) {
    const uids = Array.isArray(job.manual) ? job.manual : [];
    man.hidden = !(!job.running && uids.length);
    if (!man.hidden) {
      const det = job.manual_details || {};
      const labelOf = u => {
        const acc = ((overviewData && overviewData.accounts) || []).find(x => String(x.uid) === String(u));
        return (acc && acc.nickname && acc.nickname !== u) ? acc.nickname + ' · ' + u : String(u);
      };
      man.querySelector('summary').textContent = '需人工处理 ' + uids.length + ' 个（展开查看）';
      manList.innerHTML = uids.map(u =>
        '<li data-uid="' + esc(u) + '" title="在账号列表中查看该号">' + esc(labelOf(u)) +
        ' <em>' + esc(det[u] || '') + '</em>' +
        '<button class="xs ghost" type="button" data-a="acc-focus" data-u="' + esc(u) + '">定位</button></li>'
      ).join('');
    } else {
      manList.innerHTML = '';
    }
  }
  const n = $('bbnum-' + kind);
  if (n) n.innerHTML = done + ' / ' + total +
    (ok ? ' <span class="s">成功 ' + ok + '</span>' : '') +
    (skipped ? ' <span class="s">跳过 ' + skipped + '</span>' : '') +
    (failed ? ' <span class="f">失败 ' + failed + '</span>' : '');
}

// accFocusUID 点「需人工」名单的定位：把筛选切回全部状态并把搜索框设为该 uid（便于在表里找到）。
function accFocusUID(uid) {
  if (!uid) return;
  const q = $('accQ'), st = $('accStatus');
  if (st) st.value = 'all';
  if (q) q.value = uid;
  renderAccounts((overviewData && overviewData.accounts) || []);
  const row = document.querySelector('#accBody tr[data-uid="' + CSS.escape(uid) + '"]');
  if (row) { row.scrollIntoView({ block: 'center', behavior: 'smooth' }); row.classList.add('focus-flash');
    setTimeout(() => row.classList.remove('focus-flash'), 1600); }
  else toast('当前列表里没找到 ' + uid + '（可能不在本页或已移除）', 'err');
}

// batchApply：收到一批 job 快照（来自 /progress 或 overview.batch_jobs）。
function batchApply(jobs) {
  if (!jobs || typeof jobs !== 'object') return;
  let anyRunning = false;
  for (const k of Object.keys(jobs)) {
    const prev = batchJobs[k];
    const j = jobs[k];
    if (!j) continue;
    // 同一轮任务的旧快照保护：overview 每 5s 拉一次、可能比 /progress 慢半拍，
    // 不能让「上一帧 running=true」覆盖掉已经拿到的「running=false + ended_at」。
    const prevStarted = prev ? (prev.started_at || '') : null;
    const curStarted = j.started_at || '';
    if (prev && prevStarted === curStarted && !prev.running && j.running && prev.ended_at) {
      // 旧快照回退，忽略这一帧；但任务其实在跑，轮询不能停。
      anyRunning = true;
      continue;
    }
    // 刚结束（上一帧 running → 这一帧 running=false 且有 ended_at）：弹一次 toast。
    if (prev && prev.running && !j.running && j.ended_at) {
      const key = k + '|' + curStarted;
      if (batchEndedShown[key] !== true) {
        batchEndedShown[key] = true;
        batchTaskFinished(k, j);
      }
    }
    if (j.running) anyRunning = true;
    batchJobs[k] = j;
  }
  batchRenderAll();
  if (anyRunning) startBatchPoll();
}

// batchTaskFinished：某类批量任务刚结束（running→false）时的一次性收尾。
function batchTaskFinished(kind, j) {
  const label = (BATCH_ZONES[kind] || {}).label || kind;
  // 新手任务：把逐号结果写回行上的「新手任务 n/m」标记（与原同步按钮同口径）。
  // overview 的摘要不带 Results（防首屏 JSON 膨胀）→ 这里补拉一次完整快照。
  if (kind === 'tasks') {
    const finish = rows => {
      taskState = {};
      for (const r of rows) taskState[String(r.uid)] = r;
      const failed = rows.filter(r => r.error).length;
      const tasksOf = r => (r.new_user_tasks || []).concat(r.invitee_tasks || []);
      const done = rows.reduce((n, r) => n + tasksOf(r).filter(x => x.status === 'completed').length, 0);
      const total = rows.reduce((n, r) => n + tasksOf(r).length, 0);
      const parts = ['已领 ' + done + '/' + total];
      if (failed) parts.push('查询失败 ' + failed);
      const inv = rows[0] && rows[0].invite;
      if (inv && inv.code) {
        parts.push('邀请码 ' + inv.code + '（已邀 ' + (inv.registered_invitees || 0) +
          ' 人，每邀一位 +' + (inv.register_reward_points || 0) + ' 分）');
      }
      toast('新手任务查询结束：' + parts.join(' · '), failed ? 'err' : 'ok');
      // loadOverview 会把 accNote 重写回鉴权说明，所以先刷表再写结果。
      loadOverview(true).then(() => { $('accNote').textContent = '新手任务：' + parts.join(' · '); });
    };
    if (Array.isArray(j.results) && j.results.length) { finish(j.results); return; }
    api('progress').then(d => {
      const full = d.jobs && d.jobs.tasks;
      if (full && Array.isArray(full.results)) { batchJobs.tasks = full; finish(full.results); }
      else finish([]);
    }).catch(() => finish([]));
    return;
  }
  // 需人工的号列出来（密码续期/自动设密码：上游已设过密码、缺手机号、过期等）。
  // 名单与原因已画在进度条下方的可展开列表里（bbman-<kind>），不再只说「控制台已列出」。
  if (j.manual && j.manual.length) {
    console.log(label + ' 需人工处理的账号：', j.manual, j.manual_details || {});
    toast(label + '：有 ' + j.manual.length + ' 个账号需人工处理（见进度条下方「需人工」名单）',
      j.failed ? 'err' : 'ok');
  } else {
    toast(label + '结束：成功 ' + (j.ok || 0) + ' · 失败 ' + (j.failed || 0) +
      (j.skipped ? ' · 跳过 ' + j.skipped : '') +
      (j.suspicious ? ' · 设备异常 ' + j.suspicious : '') +
      (j.aborted ? '（已中止）' : ''), j.aborted || j.failed ? 'err' : 'ok');
  }
  if (view === 'accounts') loadOverview(true);
}

async function batchProgressTick() {
  let d;
  try { d = await api('progress'); } catch (e) { return; }
  batchApply(d.jobs || {});
  const any = Object.values(batchJobs).some(j => j && j.running);
  if (!any) stopBatchPoll();
}

function startBatchPoll() {
  if (!batchTimer) batchTimer = setInterval(batchProgressTick, 1000);
}
function stopBatchPoll() {
  if (batchTimer) { clearInterval(batchTimer); batchTimer = null; }
}
async function batchFollow() {
  // 进入账号页时接管：拉一次全部任务快照，仍在跑的自动开始轮询。
  try {
    const d = await api('progress');
    batchApply(d.jobs || {});
  } catch (e) {}
  const any = Object.values(batchJobs).some(j => j && j.running);
  if (any) startBatchPoll();
}

async function batchStop(kind) {
  try {
    const d = await api('progress/' + encodeURIComponent(kind) + '/stop', { method: 'POST', body: '{}' });
    if (d.job) { batchJobs[kind] = d.job; batchRenderAll(); }
  } catch (e) { toast(e.message, 'err'); }
}

// startBatch：通用启动器。POST 指定路径后拿到 {job}，登记该 kind 并开始轮询。
async function startBatch(kind, path, body, okMsg, confirmMsg) {
  if (confirmMsg && !confirm(confirmMsg)) return null;
  const cur = batchJobs[kind];
  if (cur && cur.running) {
    toast((BATCH_ZONES[kind] || {}).label + ' 已经在跑（' + (cur.done || 0) + '/' + (cur.total || 0) + '），进度见账号表上方', 'err');
    return cur;
  }
  try {
    const d = await api(path, { method: 'POST', body: body || '{}' });
    if (d.job) {
      if (!d.job.kind) d.job.kind = kind;
      if (!d.job.running) {
        if (!d.job.started_at && !d.job.ended_at) {
          // 没有需要处理的账号（服务端直接返回空任务快照）。
          toast((BATCH_ZONES[kind] || {}).label + '：没有需要处理的账号' +
            (d.job.skipped ? '（跳过 ' + d.job.skipped + ' 个）' : ''), 'ok');
          return d.job;
        }
        // 上一轮刚被中止、当前号请求还没返回（服务端收尾期）：这次启动被拒，提示稍后再试。
        toast((BATCH_ZONES[kind] || {}).label + ' 上一轮还在收尾，请稍后再试', 'err');
        batchJobs[kind] = d.job;
        batchRenderAll();
        return d.job;
      }
      batchJobs[kind] = d.job;
      batchRenderAll();
      startBatchPoll();
      if (okMsg) toast(okMsg(d.job), 'ok');
      return d.job;
    }
    return d;
  } catch (e) { toast(e.message, 'err'); return null; }
}

/* ── 刷新全部积分：进度条 + 轮询 ─────────────────────────────
   服务端是串行队列（一个号跑完随机等 1~2s 再下一个），前端只负责「看」：
   1s 轮询一次 /balance/status，把当前号、完成数、失败数画出来。
   结束时再拉一次 overview——积分/到期列这时才更新，用户全程不用手动刷页。 */
function fmtDur(ms) {
  const s = Math.max(0, Math.round(ms / 1000));
  return s >= 60 ? Math.floor(s / 60) + ' 分 ' + (s % 60) + ' 秒' : s + ' 秒';
}

function balRender(job) {
  balJob = job;
  const bar = $('balBar');
  if (!bar) return;
  if (!job || (!job.running && !job.ended_at)) {
    // 从没跑过（或服务重启后状态已清）：整条隐藏，不占位。
    bar.hidden = true;
    $('btnBalanceAll').disabled = false;
    balRowRefresh();
    return;
  }
  bar.hidden = false;
  const total = Number(job.total || 0);
  const done = Number(job.done || 0);
  const ok = Number(job.ok || 0);
  const failed = Number(job.failed || 0);
  const pct = total > 0 ? Math.min(100, Math.round(done / total * 100)) : (job.running ? 0 : 100);
  $('balFill').style.width = pct + '%';
  bar.classList.toggle('done', !job.running && !job.aborted);
  bar.classList.toggle('err', !job.running && !!job.aborted);
  let txt;
  if (job.running) {
    // 当前号显示「已等 N 秒」：卡住时用户能看出来，而不是干等。
    const cur = job.current ? String(job.current).split(' · ')[0] : '';
    const at = job.current_at ? Date.parse(job.current_at) : 0;
    const waited = at ? Math.round((Date.now() - at) / 1000) : 0;
    txt = '正在刷新 <b>' + esc(cur || '…') + '</b>' + (cur && waited >= 3 ? '（已等 ' + waited + ' 秒）' : '');
    if (job.error) txt += ' · <span style="color:var(--bad)">上次失败：' + esc(job.error) + '</span>';
  } else if (job.aborted) {
    txt = '已中止：' + esc(job.aborted);
  } else {
    const secs = job.started_at && job.ended_at
      ? fmtDur(Date.parse(job.ended_at) - Date.parse(job.started_at)) : '';
    txt = '刷新完成 · 用时 ' + esc(secs) +
      (job.error ? ' · <span style="color:var(--bad)">' + esc(job.error) + '</span>' : '');
  }
  $('balTxt').innerHTML = txt;
  $('balNum').innerHTML = done + ' / ' + total +
    (failed ? ' <span class="f">失败 ' + failed + '</span>' : '') +
    (ok ? ' <span class="s">成功 ' + ok + '</span>' : '') +
    (job.skipped ? ' <span class="s">跳过 ' + job.skipped + '</span>' : '');
  // 当前节奏：并发 + 间隔区间。并发 > 1 用警示色——它不是默认的保守形态。
  const paceEl = $('balPace');
  if (paceEl) {
    const c = Number(job.concurrency || 1);
    const lo = Number(job.gap_min_sec || 0);
    const hi = Number(job.gap_max_sec || 0);
    const gap = lo === hi ? lo + 's' : lo + '~' + hi + 's';
    paceEl.textContent = '并发 ' + c + ' · 间隔 ' + gap;
    paceEl.classList.toggle('fast', c > 1);
    paceEl.title = c > 1
      ? '同时刷新 ' + c + ' 个账号（设置页 schedule.balance_refresh.concurrency）。并发越高越容易触发频率风控'
      : '严格串行：一次只刷 1 个账号，号间随机等 ' + gap;
  }
  $('btnBalStop').hidden = !job.running;
  $('btnBalanceAll').disabled = !!job.running;
  balRowRefresh();
}

// balRowRefresh 重画账号表，让「正在刷新的那一行」带上标记。
// 空闲时整体重渲染（表格打开着「⋯」菜单也不会被打断）；运行中只做局部标记——
// 每秒重建一次整表会把用户展开的行菜单关掉。
function balRowRefresh() {
  if (balJob && balJob.running) { balMarkRow(); return; }
  if (overviewData) renderAccounts(overviewData.accounts || []);
}

// balMarkRow 给当前正在刷新的那一行加 .balrun（左侧色条换成强调色并呼吸），
// 并在状态列前插一枚「刷新中」标签。全表只有一行，一眼能找到。
function balMarkRow() {
  const tb = $('accBody');
  if (!tb) return;
  tb.querySelectorAll('tr.balrun').forEach(tr => {
    tr.classList.remove('balrun');
    const t = tr.querySelector('.balrun-tag');
    if (t) t.remove();
  });
  const cur = (balJob && balJob.current) ? String(balJob.current) : '';
  const uid = cur.includes(' · ') ? cur.split(' · ').pop() : '';
  if (!uid) return;
  const tr = tb.querySelector('tr[data-uid="' + cssEscape(uid) + '"]');
  if (!tr) return; // 当前号不在本页（分页或筛选掉），就不标
  tr.classList.add('balrun');
  // 状态列按表头文字定位，不写下标：表格有隐藏列（首列色条 aria-hidden），
  // 下标写死过一次，标签就跑到「积分」列去了（2026-12-13 实测）。
  const st = balStatusCell(tr);
  if (st && !st.querySelector('.balrun-tag')) {
    const sp = document.createElement('span');
    sp.className = 'balrun-tag tag';
    sp.textContent = '刷新中';
    st.insertBefore(sp, st.firstChild);
  }
}

// balStatusCell 找这一行的「状态」单元格：用同一张表的表头索引，复杂表格也不会错位。
function balStatusCell(tr) {
  const table = tr.closest('table');
  if (!table) return null;
  const idx = Array.prototype.findIndex.call(table.tHead ? table.tHead.rows[0].cells : [],
    th => (th.textContent || '').trim() === '状态');
  return idx >= 0 ? tr.children[idx] : null;
}

// cssEscape：UID 来自上游，可能含引号，不能直接拼进属性选择器。
function cssEscape(v) {
  return (window.CSS && CSS.escape) ? CSS.escape(v) : String(v).replace(/["\\\]]/g, '\\$&');
}

// balPoll 单次拉状态。settle=1 让服务端在两次轮询之间「当前号已完成」时补发一次，
// 按钮响应更快，但不会额外增加请求频率。
async function balPoll() {
  let d;
  try { d = await api('balance/status?settle=1'); } catch (e) { return null; }
  const job = d.job || {};
  const wasRunning = !!(balJob && balJob.running);
  balRender(job);
  if (!job.running) {
    stopBalPoll();
    if (wasRunning) {
      // 这一轮刚结束：整体重画表格（积分/到期列）+ 阶段汇报。
      toast('积分刷新结束：成功 ' + (job.ok || 0) + ' · 失败 ' + (job.failed || 0) +
        (job.skipped ? ' · 跳过 ' + job.skipped : '') + (job.aborted ? '（已中止）' : ''),
        job.aborted ? 'err' : 'ok');
      loadOverview(true);
    }
  }
  return job;
}

function startBalPoll() {
  if (!balTick) balTick = setInterval(() => { if (balJob && balJob.running) balRender(balJob); }, 1000);
  if (!balTimer) balTimer = setInterval(balPoll, 1000);
}

function stopBalPoll() {
  if (balTimer) { clearInterval(balTimer); balTimer = null; }
  if (balTick) { clearInterval(balTick); balTick = null; }
}

// balanceFollow 接管服务端已经在跑的任务（首次进页面、切回账号页、刷新页面之后）。
// 没有在跑的任务时也会拉一次，拿到上一轮的结果（服务端保留到下次启动），
// 让用户看到「上次刷新完成于几点、失败了几个」。
async function balanceFollow() {
  const job = await balPoll();
  if (job && job.running) startBalPoll();
}

// startBalanceAll 点「刷新积分」：启动（或接管）全池串行刷新。
async function startBalanceAll() {
  if (balJob && balJob.running) {
    toast('刷新已经在跑（' + balJob.done + '/' + balJob.total + '），进度见账号表上方', 'err');
    return;
  }
  try {
    const d = await api('balance', { method: 'POST', body: '{}' });
    balRender(d.job || {});
    if ((d.job || {}).running) {
      startBalPoll();
      toast('已开始串行刷新（号间 1~2 秒随机间隔），进度见账号表上方', 'ok');
    }
  } catch (e) { toast(e.message, 'err'); }
}

async function stopBalanceAll() {
  try {
    const d = await api('balance/stop', { method: 'POST', body: '{}' });
    balRender(d.job || {});
    stopBalPoll();
    loadOverview(true);
  } catch (e) { toast(e.message, 'err'); }
}

async function loadOverview(quiet) {
  try {
    const d = await api('overview');
    overviewData = d;
    const list = d.accounts || [];
    if (d.usage_hours) usageHours = d.usage_hours;
    $('sTotal').textContent = d.total;
    $('sHealthy').textContent = d.healthy;
    $('sCooling').textContent = d.cooling;
    $('sDisabled').textContent = d.disabled;
    const cSum = list.reduce((s, a) => s + (isUSD(a) ? 0 : (a.credits || 0)), 0);
    const cTot = list.reduce((s, a) => s + (isUSD(a) ? 0 : (a.credits_total || 0)), 0);
    // 合计卡只放「可用」：总额是历史发放量，混在同一行会被窄格截断成 950,921/9…
    $('sCredits').textContent = fmtNum(cSum);
    $('sCredits').parentElement.title = cTot
      ? '可用 ' + fmtNum(cSum) + ' / 历史发放总额 ' + fmtNum(cTot) : '可用积分合计';
    // 每日/永久两桶（v1 或 setting_info+流水推算）：顶部直接看「还能花多少每日额度」。
    // 「今日已发/已用」要流水才能算；v1 balance 不含该字段时这是未知，不是 0。
    const dtKnown = Number(d.daily_today_known || 0) > 0;
    $('sDaily').textContent = fmtNum(d.daily_balance || 0);
    $('sDaily').title = dtKnown
      ? '今日已发 ' + fmtNum(d.daily_today_granted || 0) + ' · 今日已用 ' + fmtNum(d.daily_used_today || 0)
      : '每日余额已拿到；今日发放额未观测（v1 balance 不含该字段，需积分流水）';
    $('sDailyUsed').textContent = dtKnown ? fmtNum(d.daily_used_today || 0) : '—';
    $('sDailyUsed').title = dtKnown ? '今日已用（发放额 - 每日剩余）' : '未观测：v1 余额接口不返回今日发放额';
    $('sPermanent').textContent = fmtNum(d.permanent_balance || 0);
    // 构成条：每日 vs 永久（只看池内快照，不猜）。
    const mix = $('ovMix');
    if (mix) {
      const dl = Math.max(0, Number(d.daily_balance || 0));
      const pm = Math.max(0, Number(d.permanent_balance || 0));
      const sum = dl + pm;
      const w = sum > 0 ? Math.round(dl / sum * 100) : 0;
      mix.querySelector('.d').style.width = w + '%';
      mix.querySelector('.p').style.width = (sum > 0 ? 100 - w : 0) + '%';
      mix.title = sum > 0
        ? '每日赠送 ' + fmtNum(dl) + '（' + w + '%） · 永久 ' + fmtNum(pm) + '（' + (100 - w) + '%）'
        : '暂无积分快照';
    }
    // 国际版额度是美元，单独一张卡，不并进「积分合计」——两个口径不可换算，
    // 相加只会得到一个既不是积分也不是美元的假数。没有美元账号就整卡隐藏。
    const usdAccounts = list.filter(isUSD);
    const usdLimit = usdAccounts.reduce((s, a) => s + Number(a.limit_usd || 0), 0);
    const usdUsed = usdAccounts.reduce((s, a) => s + Number(a.used_usd || 0), 0);
    const usdBox = $('sCreditsUsdBox');
    if (usdBox) {
      usdBox.hidden = usdAccounts.length === 0;
      if (usdAccounts.length) {
        $('sCreditsUsd').textContent = fmtUSD(Math.max(0, usdLimit - usdUsed)) + '/' + fmtUSD(usdLimit);
        usdBox.title = usdAccounts.length + ' 个国际账号（按量计费，美元）· 已用 ' + fmtUSD(usdUsed);
      }
    }
    // 排程现状：只报下一次（时点是本地小时）。「已关」与「未排」都显示 —。
    const sch = d.schedule || {};
    $('sSchedule').textContent = sch.keepalive_next
      ? new Date(sch.keepalive_next).toTimeString().slice(0, 5) : (sch.keepalive_enabled === false ? '已关' : '—');
    $('sSchedule').parentElement.title = '保活 ' + (sch.keepalive_enabled ? (sch.keepalive_hours || []).join('/') + ' 时' : '已关') +
      (sch.balance_interval_sec ? ' · 余额每 ' + Math.round(sch.balance_interval_sec / 60) + ' 分' : '');
    $('navSub').textContent = 'v' + d.version;
    $('navVer').textContent = 'v' + d.version;
    $('navState').textContent = d.healthy > 0 ? '服务正常' : (d.total ? '无可用账号' : '待添加账号');
    $('navPulse').className = 'pulse' + (d.healthy > 0 ? '' : (d.total ? ' warn' : ' bad'));
    // 空密钥 + 绑全接口 = 面板对全网开放（不是「本机免鉴权」），这里必须分开说。
    let accNote = d.auth_required
      ? '已启用密钥鉴权'
      : (d.auth_scope === 'open' ? '⚠ 免密钥访问（已绑全接口）' : '本机免鉴权');
    // v1 明细接口 403 熔断中：余额改由工作台 setting_info 提供（官方网页同款口径）。
    if (d.quota_blocked) accNote += ' · v1 明细接口受限，余额取自工作台 setting_info';
    // 优先消耗组：只让用户知道当前有优先号在吃掉全部新流量（「每日优先」此时让位）。
    const prefList = list.filter(a => a.preferred);
    if (prefList.length) {
      const prefSpendable = prefList.filter(a => !a.disabled && !a.cooling).length;
      accNote += ' · 优先消耗 ' + prefList.length + ' 个' + (prefSpendable ? '' : '（当前均不可用，已回落普通策略）');
    }
    $('accNote').textContent = accNote;
    const up = Math.floor(d.uptime_sec || 0);
    $('subMeta').textContent = '运行 ' + (up >= 86400 ? Math.floor(up / 86400) + ' 天 ' : '') +
      Math.floor(up % 86400 / 3600) + ' 时 ' + Math.floor(up % 3600 / 60) + ' 分';
    renderExpiry(list);
    renderAccounts(list);
    // 表格刚从服务端重画过：如果刷新任务在跑，进度条与当前行标记立刻跟上
    // （首屏、切回账号页、5s 轮询重画都走这里）。
    if (balJob) balRender(balJob);
    if (d.batch_jobs) batchApply(d.batch_jobs);
  } catch (e) { if (!quiet) toast(e.message, 'err'); }
}

/* ── 模型 ─────────────────────────────────────────────────────────── */
/* 思考列：上游这条接口**没有** low/medium/high 档位列表（2026-09 实测 15 个官方模型：
   kimi 三兄弟给 model_extra_config.Thinking.Type=enabled，Doubao 三条给 reasoning_effort_config={"support_thinking":false}，
   其余 12 条两个字段都没有；顶层再无其它 effort/thinking 键）。
   所以不编档位：有什么说什么，原值塞进 title，什么都没有就明说「上游未给」。 */
function thinkCell(m) {
  const raw = [];
  if (m.thinking) raw.push('thinking=' + m.thinking);
  if (m.reasoning_effort_config) raw.push(m.reasoning_effort_config);
  if (!raw.length) {
    return '<span class="tag mute" title="上游没给思考字段，也没有 low/medium/high 档位列表">上游未给</span>';
  }
  const sw = m.reasoning_effort_config ? switchLabel(m.reasoning_effort_config) : '';
  // 长文案（support_thinking 那句每行都一样）只进 title：一列 92 行重复同一句话是纯噪音。
  const tip = '上游原值：' + raw.join(' · ') + (sw ? ' · ' + sw : '');
  // 档位（medium/HIGH/low）与开关（enabled/disabled）是两回事：照原值显示，不互相换算。
  const t = String(m.thinking || '');
  const label = t === 'enabled' ? '思考：开' : t === 'disabled' ? '思考：关' : t;
  // 只有开关没有档位（26 条 thinking 缺省 + support_thinking=false）：上游明确说不能思考，
  // 就照实标一句；形状不认识时留破折号，不猜。
  if (!label) {
    if (sw.indexOf('不支持') === 0) return '<span class="tag mute" title="' + esc(tip) + '">不支持思考</span>';
    return '<span style="color:var(--ink-3)" title="' + esc(tip) + '">—</span>';
  }
  return '<span class="tag ' + (t === 'disabled' ? 'mute' : 'ok') +
    '" title="' + esc(tip) + '">' + esc(label) + '</span>';
}
/* support_thinking:true/false → 支持/不支持；形状不认识就原样显示，不猜。
   上游哪天在这段 JSON 里加了档位列表之类的其它键，就把它原样补在后面，别被这个标签吞掉。 */
function switchLabel(cfg) {
  const m = /"support_thinking"\s*:\s*(true|false)/.exec(cfg);
  if (!m) return cfg;
  const label = (m[1] === 'true' ? '支持' : '不支持') + '（support_thinking=' + m[1] + '）';
  const rest = cfg.replace(/"support_thinking"\s*:\s*(?:true|false)\s*,?/, '').replace(/^\{\s*|\s*\}$/g, '').trim();
  return rest ? label + ' ' + cfg : label;
}

/* ── 模型筛选/排序/搜索（抄自 WorkBuddy 面板，字段按 TRAE 载荷裁到实有项）─────
   模型目录一次拉全（十几条），筛选与排序全部在前端完成：改条件零延迟，也不会
   因为调一次筛选就打一次上游——/panel/api/models 是直连上游的实时查询，很贵。
   条件之间是 AND；每个条件为空即不参与判定。 */
let mdAll = [];
let mdFilter = { q: '', realm: '', fn: '', sort: 'default' };
// 通道（function）展示名：小浣熊只有 raccoon 一个上游。
const FN_LABEL = { raccoon: 'Raccoon' };
function fnLabel(fn) { return FN_LABEL[fn] || fn || '—'; }
// mdSearchText 参与关键字搜索的字段（ID / 展示名 / 能力）。
function mdSearchText(m) {
  return [m.id, m.name, m.capability, mdCaps(m).map(c => c[1]).join(' ')].filter(Boolean).join(' ').toLowerCase();
}
// mdMatch 单个模型是否满足全部筛选条件。
function mdMatch(m, f) {
  f = f || mdFilter;
  if (f.q) {
    const text = mdSearchText(m);
    // 空格分词后逐个匹配：多关键词是 AND，便于「cn work」这类组合查询。
    for (const kw of f.q.toLowerCase().split(/\s+/).filter(Boolean)) {
      if (!text.includes(kw)) return false;
    }
  }
  if (f.realm && !String(m.id || '').startsWith(f.realm + ':')) return false;
  if (f.fn && m.function !== f.fn) return false;
  return true;
}
// mdSortList 按当前排序条件返回新数组（不改动入参，保持上游原始顺序可回溯）。
function mdSortList(list, f) {
  f = f || mdFilter;
  const out = list.slice();
  const num = v => { const n = Number(v || 0); return Number.isFinite(n) ? n : 0; };
  if (f.sort === 'context') out.sort((a, b) => num(b.context_length) - num(a.context_length));
  else if (f.sort === 'output') out.sort((a, b) => num(b.max_output_tokens) - num(a.max_output_tokens));
  else if (f.sort === 'name') out.sort((a, b) => String(a.id || '').localeCompare(String(b.id || '')));
  return out;
}
// mdCaps 能力胶囊（挂在模型名下那排）：渲染与搜索共用一份定义，
// 否则搜「视觉」搜不到——那一列已经不显示上游枚举了。
function mdCaps(m) {
  const out = [];
  // 限免排最前：它是「现在白用」的强信号，比推理/视觉更值得先看到。
  if (m.billing_status === 'limited_free') out.push(['free', '限免', m.free_note || '限时免费']);
  if (m.capability === 'reasoning_model') out.push(['ok', '推理']);
  if (m.supports_image) out.push(['warn', '视觉']);
  if (m.max) out.push(['mute', 'Max 上下文']);
  if (m.legacy) out.push(['warn', '上代', m.legacy_reason || '客户端已隐藏，本仓仍放行']);
  return out;
}
// mdRowHtml 单个模型行（纯渲染，便于独立测试）。
// 能力/状态做成胶囊挂在模型名下（照 WorkBuddy 的位置）：一列上游枚举（reasoning_model）
// 每行都长一样，读不出差别；拆成能扫的胶囊才有信息量。
function mdRowHtml(m) {
  const tip = m.name ? ' title="' + esc(m.name) + '"' : '';
  const caps = mdCaps(m);
  const capHtml = caps.length ? '<div class="id" style="margin-top:3px;white-space:normal">' +
    caps.map(c => tag(c[0], c[1], c[2])).join(' ') + '</div>' : '';
  return '<tr><td class="mark" aria-hidden="true"><i></i></td>' +
    '<td class="who"' + tip + '><div class="nm">' + esc(m.id) + '</div>' +
    (m.name ? '<div class="id">' + esc(m.name) + '</div>' : '') + capHtml + '</td>' +
    '<td>' + thinkCell(m) + '</td>' +
    '<td>' + tag('mute', fnLabel(m.function)) + '</td>' +
    // 倍率：上游基准积分倍率（客户端选择器同源）。没有就是上游没给，显示 — 而不是编一个数。
    // 0 是「限免」的合法值，不能用真值判断（否则限免行会掉成 —）。
    '<td class="num">' + (m.credit_rate != null
      ? '<b>' + m.credit_rate.toFixed(2) + '×</b>' +
        (m.credit_rate === 0 && m.base_credits ? ' <s style="opacity:.45">' + esc(m.base_credits) + '</s>' : '')
      : '—') + '</td>' +
    '<td class="num"' + (m.context_length_max ? ' title="声明口径 max ' + fmtNum(m.context_length_max) + '（本列显示的是 __dev 实际请求口径）"' : '') + '>' +
      (m.context_length ? Math.round(m.context_length / 1000) + 'K' : '—') + '</td>' +
    '<td class="num">' + (m.max_output_tokens ? Math.round(m.max_output_tokens / 1000) + 'K' : '—') + '</td></tr>';
}
function renderModels() {
  const tb = $('mdBody');
  const list = mdSortList(mdAll.filter(m => mdMatch(m)));
  pgSig('md', [mdFilter.q, mdFilter.fn, mdFilter.sort].join('|'));
  const page = pgApply('mdBody', 'md', list);
  if (!list.length) {
    tb.innerHTML = '<tr><td colspan="6"><div class="empty">' +
      (mdAll.length ? '没有符合当前筛选条件的模型' : '上游未返回模型') + '</div></td></tr>';
  } else {
    tb.innerHTML = page.map(m => mdRowHtml(m)).join('');
  }
  const filtered = list.length !== mdAll.length;
  $('mdCount').textContent = !mdAll.length ? ''
    : filtered ? '命中 ' + list.length + ' / ' + mdAll.length + ' 个模型'
      : mdAll.length + ' 个模型';
  $('mdCount').className = filtered ? 'note src-off' : 'note';
}
PG_RENDER.md = renderModels;
function resetModelFilter() {
  mdFilter = { q: '', realm: '', fn: '', sort: 'default' };
  $('mdQ').value = ''; $('mdFn').value = ''; $('mdSort').value = 'default';
  // mdRealm 下拉随「地区」一起注释掉了：只有一个域，无从筛。有元素才重置（保留恢复能力）。
  if ($('mdRealm')) $('mdRealm').value = '';
  renderModels();
}
async function loadModels() {
  const tb = $('mdBody');
  tb.innerHTML = '<tr><td colspan="6"><div class="empty">正在向上游查询…</div></td></tr>';
  try {
    const d = await api('models');
    mdAll = d.data || [];
    if (!mdAll.length) {
      $('mdCount').textContent = '';
      $('mdNote').textContent = '上游未返回模型';
      renderModels();
      return;
    }
    $('mdNote').textContent = '实时查询上游 · 路由层缓存 1 小时';
    renderModels();
  } catch (e) {
    mdAll = [];
    tb.innerHTML = '<tr><td colspan="6"><div class="empty">' + esc(e.message) + '</div></td></tr>';
    $('mdCount').textContent = '';
    $('mdNote').textContent = '查询失败';
  }
}

/* ── 时间范围控件 + 请求记录（抄自 WorkBuddy 面板，逐字对齐）───────────────────
   搬的是整块：请求记录卡（指标行 + 筛选栏 + 10 列表）+ 时间范围控件。两仓的 CSS 同源
   （WB 那 344 条选择器本仓全有），所以 HTML/类名可以原样用，不需要配样式。
   数据侧本仓已就绪：/panel/api/request_logs 返回 metrics+entries，筛选参数与归档读盘
   共用 reqlog.Filter（见 internal/panel/panel.go）。 */
/* ── 时间范围控件（用量 / 请求记录共用）────────────────────────────────
   预设项：今天 / 近 24 小时 / 近 3 天 / 近 7 天 / 近 30 天 / 全部历史 / 自定义。

   为什么区间一律由前端算好再发：
     - 「今天」必须是**浏览器本地时区**的 00:00 起。服务端时区未必与浏览器一致
       （容器常挂 TZ=Asia/Shanghai，而浏览器可能在任何时区），让服务端算"今天"
       会在跨时区时切错日子。
     - 「自定义」本来就是用户挑的具体时刻，没有任何服务端推导空间。

   滚动预设（近 N 小时/天）则保留 hours 参数：服务端按整点对齐的滚动窗口与旧
   行为逐位一致，前端自己减 N 小时会多算/少算一个边界桶。 */
const TRANGE_PRESETS = [
  ['today', '今天'],
  ['24', '近 24 小时'],
  ['72', '近 3 天'],
  ['168', '近 7 天'],
  ['720', '近 30 天'],
  ['0', '全部历史'],
  ['custom', '自定义…'],
];
const TRANGE_DEFAULT = '72';
const trangeStates = new Map(); // hostId → { preset, from: Date|null, to: Date|null }

// dtLocalValue / dtLocalParse 与 <input type=datetime-local> 的取值格式互转
// （YYYY-MM-DDTHH:mm，本地时区；ES 里"带时间的日期串"按本地解析，正是我们要的）。
function dtLocalValue(d) {
  const p = n => String(n).padStart(2, '0');
  return d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate()) + 'T' +
    p(d.getHours()) + ':' + p(d.getMinutes());
}
function dtLocalParse(s) {
  if (!s) return null;
  const d = new Date(s);
  return isNaN(d.getTime()) ? null : d;
}

// trangeMidnight 今天 00:00（本地时区）。
function trangeMidnight() {
  const d = new Date();
  d.setHours(0, 0, 0, 0);
  return d;
}

function trangeState(id) {
  if (!trangeStates.has(id)) {
    // 「自定义」的初始值给一段有意义的默认：今天 00:00 → 现在。
    trangeStates.set(id, { preset: TRANGE_DEFAULT, from: trangeMidnight(), to: new Date() });
  }
  return trangeStates.get(id);
}

// trangeRender 画出控件骨架（幂等：重复调用会保留当前状态）。
function trangeRender(id) {
  const host = $(id);
  if (!host) return;
  const st = trangeState(id);
  const custom = st.preset === 'custom';
  host.innerHTML =
    '<select class="tr-preset" aria-label="时间范围">' +
    TRANGE_PRESETS.map(([v, label]) =>
      '<option value="' + v + '"' + (v === st.preset ? ' selected' : '') + '>' + esc(label) + '</option>').join('') +
    '</select>' +
    '<span class="tr-custom"' + (custom ? '' : ' hidden') + '>' +
    '<input type="datetime-local" class="tr-from" value="' + esc(st.from ? dtLocalValue(st.from) : '') + '" aria-label="起始时间">' +
    '<span class="tr-sep">→</span>' +
    '<input type="datetime-local" class="tr-to" value="' + esc(st.to ? dtLocalValue(st.to) : '') + '" aria-label="结束时间">' +
    '</span>';
  const preset = host.querySelector('.tr-preset');
  if (preset) preset.onchange = () => {
    st.preset = preset.value;
    // 从别的预设切到自定义时，把区间重置为"今天 00:00 → 现在"，
    // 免得用户上次留下的半年区间被无声沿用。
    if (st.preset === 'custom' && (!st.from || !st.to)) { st.from = trangeMidnight(); st.to = new Date(); }
    trangeRender(id);
    trangeEmit(id);
  };
  const fromEl = host.querySelector('.tr-from');
  const toEl = host.querySelector('.tr-to');
  const readCustom = () => {
    st.from = dtLocalParse(fromEl.value);
    st.to = dtLocalParse(toEl.value);
    // 起止颠倒就地标红（不静默纠正：用户可能正输到一半）。
    const bad = st.from && st.to && st.from > st.to;
    fromEl.classList.toggle('tr-bad', !!bad);
    toEl.classList.toggle('tr-bad', !!bad);
    if (bad) return;
    trangeEmit(id);
  };
  if (fromEl) fromEl.onchange = readCustom;
  if (toEl) toEl.onchange = readCustom;
}

const trangeHandlers = new Map();
// trangeBind 渲染控件并登记变化回调。**不**在绑定时触发回调：各视图的首次加载
// 由 go() 统一驱动，这里再触发一次会让打开页面时打两遍接口。
function trangeBind(id, onChange, preset) {
  trangeHandlers.set(id, onChange);
  if (preset) trangeState(id).preset = preset;
  trangeRender(id);
}
function trangeEmit(id) {
  const fn = trangeHandlers.get(id);
  if (fn) fn();
}

// trangeQuery 把当前选择翻译成查询参数：一律发 from/to（归档是线性日志，前端算区间更直观）。
// 「全部历史」不发任何参数。
// （原来还带一个 rolling 参数走 hours 分支，但唯一的调用点永远传 false —— 死开关，已删。）
function trangeQuery(id) {
  const st = trangeState(id);
  const q = new URLSearchParams();
  const sec = d => Math.floor(d.getTime() / 1000);
  if (st.preset === 'custom') {
    if (st.from) q.set('from', sec(st.from));
    if (st.to) q.set('to', sec(st.to));
    return q;
  }
  if (st.preset === 'today') {
    q.set('from', sec(trangeMidnight()));
    return q;
  }
  if (st.preset === '0') return q;
  q.set('from', sec(new Date(Date.now() - Number(st.preset) * 3600 * 1000)));
  return q;
}

function fmtMs(ms) {
  ms = Number(ms || 0);
  if (!ms) return '—';
  if (ms >= 1000) return (ms / 1000).toFixed(2) + 's';
  return Math.round(ms) + 'ms';
}

function fmtBytes(bytes) {
  const n = Number(bytes || 0);
  if (n < 1024) return n + ' B';
  if (n < 1024 * 1024) return (n / 1024).toFixed(1) + ' KB';
  return (n / 1024 / 1024).toFixed(1) + ' MB';
}

function trimFixed(s) {
  if (!String(s).includes('.')) return String(s);
  return String(s).replace(/0+$/, '').replace(/\.$/, '');
}

function cacheRateText(hit, miss) {
  const h = Number(hit || 0), m = Number(miss || 0), total = h + m;
  if (!total) return '—';
  return String(Math.round(h / total * 1000) / 10) + '%';
}

function usStat(v, k, cls) {
  return '<div class="stat ' + (cls || '') + '"><div class="v">' + esc(v) +
         '</div><div class="k">' + esc(k) + '</div></div>';
}

function renderRequestMetrics(m, entries) {
  m = m || {};
  const a = m.archive || {};
  // 与用量/邀请页同一套 .kpi 卡片（此前用的是另一种 .stat 条，两个页面像两套系统）。
  $('reqStats').innerHTML =
    usKpi(fmtTok(m.completed), '已完成', 'c-accent') +
    usKpi(m.success_rate == null ? '—' : Number(m.success_rate).toFixed(1) + '%', '完成成功率', 'c-ok') +
    usKpi(m.http_success_rate == null ? '—' : Number(m.http_success_rate).toFixed(1) + '%', 'HTTP 成功率', 'c-soft') +
    usKpi(fmtMs(m.avg_duration_ms), '平均耗时', 'c-soft') +
    usKpi(String(m.in_flight || 0), '进行中', (m.in_flight ? 'c-warn' : 'c-mute')) +
    usKpi(fmtTok(a.files), '归档文件', 'c-mute');
  $('reqNote').textContent = a.enabled
    ? 'JSONL 归档 ' + fmtBytes(a.bytes) + (a.dropped_writes ? ' · 丢弃 ' + a.dropped_writes + ' 条' : '') +
      (a.last_error ? ' · 错误：' + a.last_error : '')
    : '仅内存指标，JSONL 归档已关闭';

  reqEntries = entries || [];
  renderRequestTable();
}

function reqMatch(e, f) {
  f = f || reqFilter;
  if (f.outcome && String(e && e.outcome || '') !== f.outcome) return false;
  const att = Number(e && e.attempts || 0);
  if (f.retried === 'yes' && att < 2) return false;
  if (f.retried === 'no' && att >= 2) return false;
  const proxied = !!(e && (e.proxied || e.proxy || (Array.isArray(e && e.trail) && e.trail.some(a => a && a.proxy))));
  if (f.proxied === 'yes' && !proxied) return false;
  if (f.proxied === 'no' && proxied) return false;
  if (f.q) {
    let trailText = '';
    if (Array.isArray(e && e.trail)) {
      trailText = e.trail.map(a => [a.account, a.kind, a.msg].filter(Boolean).join(' ')).join(' ');
    }
    const text = [e && e.client_ip, e && e.user_agent, e && e.model, e && e.account, e && e.request_id, e && e.proxy, trailText]
      .filter(Boolean).join(' ').toLowerCase();
    for (const kw of f.q.toLowerCase().split(/\s+/).filter(Boolean)) {
      if (!text.includes(kw)) return false;
    }
  }
  return true;
}

function reqOutcomeTag(e) {
  const outcome = String(e && e.outcome || '');
  const label = { success: '成功', http_error: 'HTTP 错误', stream_error: '流错误', interrupted: '中断' }[outcome] || outcome || '—';
  const cls = outcome === 'success' ? 'ok'
    : outcome === 'interrupted' ? 'warn'
    : outcome ? 'bad' : 'mute';
  return '<span class="tag ' + cls + '">' + esc(String(e && e.status || '—') + ' ' + label) + '</span>';
}

// reqProxyCell 显示本次请求走代理还是直连，代理时展示实际出口 IP（换号按轨迹显示最近 IP）。
function reqProxyCell(e) {
  if (!e) return '<span class="muted">—</span>';
  const isP = !!(e.proxied || e.proxy || (Array.isArray(e.trail) && e.trail.some(a => a && a.proxy)));
  if (!isP) return '<span class="tag mute">直连</span>';
  const addr = e.proxy || (Array.isArray(e.trail) ? (e.trail.slice().reverse().find(a => a && a.proxy) || {}).proxy : '') || '';
  const proxes = Array.isArray(e.trail) ? e.trail.map(a => a && a.proxy).filter(Boolean) : [];
  const uniq = Array.from(new Set(proxes));
  const title = uniq.length > 1 ? ('尝试过的代理: ' + uniq.join(', ')) : (addr || '代理');
  return '<span class="tag ok" title="' + esc(title) + '">代理</span>' +
    (addr ? ' <span class="clip ip" title="' + esc(title) + '">' + esc(addr) + '</span>' : '');
}

function reqTokenCell(e) {
  const total = Number(e && e.total_tokens || 0) ||
    (Number(e && e.prompt_tokens || 0) + Number(e && e.completion_tokens || 0));
  return total ? fmtTok(total) : '—';
}

function reqCreditCell(e) {
  if (!e) return '<span class="muted">—</span>';
  if (!e.credit_known) {
    // 上游扣费流水滞后 1~3 分钟：这段时间里确实扣了，但金额还没落账。
    // 分两种说法——「会扣但还没到账」和「这次没有可计价产出（如失败请求）」。
    const total = Number(e.total_tokens || 0) || (Number(e.prompt_tokens || 0) + Number(e.completion_tokens || 0));
    return total
      ? '<span class="muted" title="上游扣费流水滞后 1~3 分钟落账，刷新本页即按流水回填">待对账</span>'
      : '<span class="muted">—</span>';
  }
  // credit_known 为真时 credit 缺省就是 0（后端 omitempty 会把 0 省掉，别显示成「—」）。
  const v = Number(e.credit == null ? 0 : e.credit);
  if (!Number.isFinite(v)) return '<span class="muted">—</span>';
  // 上游对一次对话固定扣 2 分（实测与 token/倍率无关），0 分即限免模型不产生流水。
  return trimFixed(v.toFixed(2)) + (v === 0 ? '<span class="muted" title="限免模型：本次未产生扣费"> 免</span>' : '');
}

// 工具面：声明了却没调用 → 标黄。两个数缺一都判不出来，所以只在声明数有值时显示。
function reqToolCell(e) {
  const declared = Number(e && e.tools_declared || 0);
  if (!declared) return '<span class="muted">—</span>';
  const called = Number(e && e.tool_calls || 0);
  const text = esc(declared + ' / ' + called);
  return called ? text : '<span class="tag warn" title="声明了工具但一次没调用">' + text + '</span>';
}

const REQ_SORT = {
  time: e => e.time || '',
  status: e => Number(e.status || 0),
  attempts: e => Number(e.attempts || 0),
  duration: e => Number(e.duration_ms || 0),
  tokens: e => Number(e.total_tokens || (Number(e.prompt_tokens || 0) + Number(e.completion_tokens || 0))),
  credit: e => Number(e.credit || 0),
};

function renderRequestTable() {
  const list = reqEntries.filter(e => reqMatch(e));
  const tb = $('reqBody');
  if (!tb) return;
  pgSig('req', [(reqFilter.q || ''), (reqFilter.outcome || ''), (reqFilter.retried || ''), (reqFilter.proxied || '')].join('|'));
  const sorted = sortApply('req', list, REQ_SORT, 'time', -1);
  const page = pgApply('reqBody', 'req', sorted);
  sortMark('reqBody', 'req');
  tb.innerHTML = page.map(e => {
    const when = e && e.time ? new Date(e.time).toLocaleTimeString('zh-CN', { hour12: false }) : '—';
    const ip = e && e.client_ip ? e.client_ip : '';
    const ua = e && e.user_agent ? e.user_agent : '';
    const rid = e && e.request_id ? e.request_id : '';
    return '<tr title="' + esc(requestLogText(e)) + '">' +
      '<td class="num">' + esc(when) + '</td>' +
      '<td>' + reqOutcomeTag(e) + '</td>' +
      '<td class="num">' + (Number(e && e.attempts || 0) > 1
        ? '<span class="tag warn" title="换号重试 ' + (e.attempts - 1) + ' 次">' + esc(String(e.attempts) + ' 次') + '</span>'
        : (e && e.attempts ? esc(String(e.attempts)) : '<span class="muted">—</span>')) + '</td>' +
      '<td><span class="clip" title="' + esc(e && e.model || '') + '">' + esc(e && e.model || '—') + '</span></td>' +
      '<td>' + esc(e && e.account || '—') + '</td>' +
      '<td class="num">' + reqToolCell(e) + '</td>' +
      '<td>' + reqProxyCell(e) + '</td>' +
      '<td>' + (ip ? '<span class="clip ip" title="' + esc(ip) + '">' + esc(ip) + '</span>' : '<span class="muted">—</span>') + '</td>' +
      '<td>' + (ua ? '<span class="clip" title="' + esc(ua) + '">' + esc(ua) + '</span>' : '<span class="muted">—</span>') + '</td>' +
      '<td class="num">' + fmtMs(e && e.duration_ms) + '</td>' +
      '<td class="num">' + reqTokenCell(e) + '</td>' +
      '<td class="num">' + reqCreditCell(e) + '</td>' +
      '<td>' + (rid ? '<span class="clip rid" title="' + esc(rid) + '">' + esc(rid) + '</span>' : '<span class="muted">—</span>') + '</td>' +
      '</tr>';
  }).join('') || '<tr><td colspan="13" class="empty">' +
      (reqEntries.length ? '没有符合当前筛选条件的请求记录' : '暂无请求记录') + '</td></tr>';

  const filtered = list.length !== reqEntries.length;
  // 归档里的旧条目没有来源字段（该功能上线前写入）：这时提示开关/历史原因，
  // 而不是让人以为筛选坏了。
  const hasSource = reqEntries.some(e => e && (e.client_ip || e.user_agent));
  $('reqCount').textContent = !reqEntries.length ? ''
    : (filtered ? '命中 ' + list.length + ' / ' + reqEntries.length + ' 条' : reqEntries.length + ' 条') +
      (hasSource ? '' : ' · 来源未记录');
  $('reqCount').className = (filtered || !hasSource) ? 'note src-off' : 'note';
}
PG_RENDER.req = renderRequestTable;

function requestLogText(e) {
  const when = e && e.time ? new Date(e.time).toLocaleTimeString('zh-CN', { hour12: false }) : '—';
  const outcomeLabel = { success: '成功', http_error: 'HTTP 错误', stream_error: '流错误', interrupted: '中断' };
  const token = Number(e && e.total_tokens || 0) ||
    (Number(e && e.prompt_tokens || 0) + Number(e && e.completion_tokens || 0));
  let credit = 'credit —';
  if (e && e.credit_known) {
    const value = Number(e.credit);
    if (Number.isFinite(value)) credit = String(Number(value.toFixed(2))) + ' credit';
  }
  return [
    when,
    String(e && e.status || '—') + ' ' + (outcomeLabel[e && e.outcome] || (e && e.outcome) || '—'),
    (e && e.attempts > 1 ? '尝试 ' + e.attempts + ' 次' : ''),
    e && e.model || '—',
    e && e.account || '—',
    (function(){ const isP = !!(e && (e.proxied || e.proxy || (Array.isArray(e && e.trail) && e.trail.some(a => a && a.proxy)))); return isP ? ('代理 ' + ((e && e.proxy) || '?')) : '直连'; })(),
    e && e.client_ip || '—',
    e && e.user_agent || '—',
    fmtMs(e && e.duration_ms),
    fmtTok(token) + ' tok',
    credit,
    cacheRateText(e && e.cache_hit_tokens, e && e.cache_miss_tokens) === '—' ? '' : '命中 ' + cacheRateText(e && e.cache_hit_tokens, e && e.cache_miss_tokens),
    e && e.request_id || '—',
  ].filter(Boolean).join(' | ') +
    (Array.isArray(e && e.trail) && e.trail.length
      ? ' || ' + e.trail.map((a, i) =>
          '#' + (i + 1) + ' ' + [a.account, a.proxy || '', a.status ? 'HTTP ' + a.status : '', a.kind, a.ms ? a.ms + 'ms' : '', a.msg]
            .filter(Boolean).join(' ')).join(' → ')
      : '');
}

/* 请求记录筛选控件（与 WB 同款：搜索防抖 150ms——最多 1000 行重渲染，不必每键一次）。 */
let reqQTimer = null;
let reqFilter = { q: '', outcome: '', retried: '', proxied: '' };
let reqEntries = [];
function bindRequestLogControls() {
  if ($('reqQ')) $('reqQ').oninput = () => {
    clearTimeout(reqQTimer);
    reqQTimer = setTimeout(() => { reqFilter.q = $('reqQ').value.trim(); renderRequestTable(); }, 150);
  };
  if ($('reqOutcome')) $('reqOutcome').onchange = () => {
    reqFilter.outcome = $('reqOutcome').value;
    loadLogs();
  };
  if ($('reqRetried')) $('reqRetried').onchange = () => {
    reqFilter.retried = $('reqRetried').value;
    loadLogs();
  };
  if ($('reqProxied')) $('reqProxied').onchange = () => {
    reqFilter.proxied = $('reqProxied').value;
    loadLogs();
  };
  if ($('reqLimit')) $('reqLimit').onchange = loadLogs;
  if ($('btnReqReload')) $('btnReqReload').onclick = loadLogs;
  // 时间范围默认「全部历史」：请求记录的历史行为就是"取最近 N 条"，默认收窄会让
  // 打开页面时看到的条数凭空变少。
  if ($('reqRange')) trangeBind('reqRange', loadLogs, '0');
}

/* ── 日志（频道：全部/任务/对话/系统）─────────────────────────────── */
// logsBusy 防重叠：轮询与手动刷新撞在一起时，上一次没回来就跳过这一轮。
let logsBusy = false;
let logsTick = 0;
// loadLogs(withRequests=false) 只刷运行日志文本，不碰请求记录。
// 后台轮询走这条：请求记录是归档全量读，没必要每 5 秒拉一次。
let proxyConfigLoaded = false;
let proxyCfg = null;
let proxyFormSnap = '';
// fmtDur 秒数 → 人类可读（1h 12m / 8m 42s）
function fmtSec(sec) {
  sec = Math.max(0, Math.round(sec));
  if (sec < 60) return sec + 's';
  const m = Math.floor(sec / 60);
  if (m < 60) return m + 'm' + (sec % 60 ? ' ' + (sec % 60) + 's' : '');
  return Math.floor(m / 60) + 'h' + (m % 60 ? ' ' + (m % 60) + 'm' : '');
}
function fmtTok(n) {
  n = Number(n) || 0;
  if (n >= 1e9) return (n / 1e9).toFixed(2) + 'B';
  if (n >= 1e6) return (n / 1e6).toFixed(2) + 'M';
  if (n >= 1e3) return (n / 1e3).toFixed(1) + 'K';
  return String(n);
}
function proxyProviderLabel(p) {
  if (p === 'kuaidaili') return '快代理';
  if (!p || p === 'none') return '未配置';
  return String(p);
}
// proxyCalcHint：把「直连容量 → 单 IP 槽位 → 需要几个 IP」的关联关系可视化。
function proxyCalcHint() {
  const f = $('proxyForm');
  if (!f) return;
  const v = n => { const el = f.elements[n]; if (!el) return 0; const x = Number(el.value); return isFinite(x) ? x : 0; };
  const dc = Math.max(0, v('proxy_direct_max_concurrency'));
  const ic = Math.max(1, v('proxy_ip_capacity_concurrency') || 15);
  const max = Math.max(0, v('proxy_max_ips'));
  const simEl = $('proxySimConc');
  const sim = Math.max(0, simEl ? (Number(simEl.value) || 0) : 40);
  const over = Math.max(0, sim - dc);
  const rawNeed = Math.ceil(over / ic);
  const need = (max > 0 && rawNeed > max) ? max : rawNeed;
  const set = (id, text) => { const el = $(id); if (el) el.textContent = text; };
  set('calcDirect', String(dc));
  set('calcOver', String(over));
  set('calcIps', String(need));
  const note = $('proxyCalcNote');
  if (note) {
    note.textContent = (max > 0 && rawNeed > max)
      ? '模拟并发 ' + sim + ' 时理论需要 ' + rawNeed + ' 个 IP，已按「最大 IP 数 ' + max + '」封顶；超出承载的并发会回落直连。'
      : '并发 ≤ ' + dc + ' 时不新增 IP（无活跃 IP 时直连）；超出部分每 ' + ic + ' 并发槽位需要 1 个 IP（只按并发扩容，不限制 token/分钟）。';
  }
  const ttl = v('proxy_ttl_seconds');
  const ttlHint = $('proxyTtlHint');
  if (ttlHint) ttlHint.textContent = ttl > 0 ? (ttl + ' 秒 = ' + fmtSec(ttl)) : '按默认 7200 秒（2 小时）';
  const chk = v('proxy_check_interval_seconds');
  const chkHint = $('proxyCheckHint');
  if (chkHint) chkHint.textContent = chk > 0
    ? ('每 ' + fmtSec(chk) + ' 主动验活一次；失败标记不健康（连续 2 次确认不可用才自动释放）')
    : '0 = 关闭主动验活（仅请求失败触发定向验活，连续失败确认不可用才释放）';
}
// proxyFormState：表单当前值快照，用来判断设置弹层是否有未保存修改。
function proxyFormState() {
  const f = $('proxyForm');
  if (!f) return '';
  const out = {};
  for (const [name] of Object.entries(PROXY_MAP)) {
    const el = f.elements[name];
    if (!el) continue;
    out[name] = el.type === 'checkbox' ? (el.checked ? '1' : '0') : el.value;
  }
  return JSON.stringify(out);
}
// renderProxyPolicy：运行页顶部的策略摘要 chips，不打开设置也能看清当前配置。
function renderProxyPolicy(cfg) {
  const box = $('proxyPolicy');
  if (!box) return;
  const px = (cfg && cfg.proxy) || {};
  const dc = Number(px.direct_max_concurrency) || 0;
  const ic = Number(px.ip_capacity_concurrency) || 15;
  const max = Number(px.max_ips) || 0;
  const ttl = Number(px.ttl_seconds) || 0;
  const chk = Number(px.check_interval_seconds) || 0;
  const chips = [
    '供应商 <b>' + esc(proxyProviderLabel(px.provider)) + '</b>',
    '直连 ≤ <b>' + dc + '</b> 并发',
    '单 IP <b>' + ic + '</b> 并发',
    max > 0 ? ('最多 <b>' + max + '</b> IP') : 'IP 数 <b>不限</b>',
    'TTL <b>' + (ttl > 0 ? fmtSec(ttl) : '默认') + '</b>',
    chk > 0 ? ('验活 <b>' + fmtSec(chk) + '</b>') : '验活 <b>关闭</b>',
    px.fallback_direct === false ? '失效 <b>不回退</b>' : '失效 <b>回退直连</b>',
  ];
  box.innerHTML = chips.map(c => '<span class="pchip">' + c + '</span>').join('');
}
async function refreshProxyBalance() {
  const btn = $('btnProxyBalance');
  if (btn) btn.disabled = true;
  try {
    const d = await api('proxy/balance', { method: 'POST', body: '{}' });
    if (d.ok) toast('余额已刷新', 'ok');
    else toast('余额刷新失败：' + (d.error || '未知错误'), 'err');
    if (d.snapshot) {
      // 不重新拉一整页，直接复用渲染前把 snapshot 交给 loadProxy 正常路径。
      await loadProxy();
    }
  } catch (e) { toast('余额刷新失败：' + e.message, 'err'); }
  finally { if (btn) btn.disabled = false; }
}
async function loadProxy() {
  try {
    if (!proxyConfigLoaded) {
      const cd = await api('config');
      proxyCfg = cd.config || {};
      fillProxyForm(proxyCfg);
      proxyConfigLoaded = true;
    }
    renderProxyPolicy(proxyCfg);
    const d = await api('proxy/status');
    const now = Date.now();
    const px = (proxyCfg && proxyCfg.proxy) || {};
    const enabled = !!d.enabled;
    const dot = $('proxyDot'), tag = $('proxyStateTag');
    if (dot) dot.classList.toggle('on', enabled);
    if (tag) {
      tag.className = 'tag ' + (enabled ? 'ok' : (px.enabled ? 'warn' : 'mute'));
      tag.textContent = enabled ? '运行中' : (px.enabled ? '未生效' : '未启用');
    }
    if ($('proxyDesc')) $('proxyDesc').textContent = enabled
      ? '并发低于直连容量时不新增 IP（无活跃 IP 时直连）；已有 IP 在 TTL 内继续复用并优先走代理；共享并发槽位，不绑定账号；仅到期验活确认不可用、人工释放或自测连续失败才释放。'
      : '未启用：全部请求走原生直连。点击右上角「代理设置」开启并填写快代理凭据。';
    const box = $('proxyStats');
    const tb = $('proxyBody');
    const evTb = $('proxyEventBody');
    if (!enabled) {
      if (box) box.innerHTML = '<div class="proxy-empty-hero" style="grid-column:1/-1"><b>代理池未启用</b> · 当前全部请求走原生直连。点击右上角「代理设置」即可开启。</div>';
      if (tb) tb.innerHTML = '<tr><td colspan="14"><div class="empty"><div class="big">代理池未启用</div>开启后会在这里显示活跃代理 IP</div></td></tr>';
      if ($('proxyStatusNote')) $('proxyStatusNote').textContent = '—';
    } else {
      const snap = d.snapshot || {};
      const st = snap.stats || {};
      const ips = snap.ips || [];
      const load = snap.load || {};
      const conc = Number(load.concurrency) || 0;
      const needed = Number(load.needed_ips) || 0;
      const usedSlots = Number(load.used_slots) || 0;
      const totalSlots = Number(load.total_slots) || 0;
      const balNote = st.balance_error ? (' · 余额查询失败：' + st.balance_error) : '';
      if ($('proxyStatusNote')) $('proxyStatusNote').textContent =
        (ips.length
          ? (ips.length + ' 个活跃 IP · 当前并发 ' + conc + ' · 需要 ' + needed + ' 个')
          : ('低峰直连中 · 当前并发 ' + conc + (st.last_error ? ' · 最近错误：' + st.last_error : ''))) + balNote;
      if (box) {
        const kpis = [
          { k: '活跃 IP', v: st.active_ips || 0, s: '当前需要 ' + needed + ' 个', c: 'c-accent' },
          { k: '当前并发', v: conc, s: '槽位 ' + usedSlots + ' / ' + totalSlots + ' · 直连阈值 ' + (Number(px.direct_max_concurrency) || 0), c: 'c-soft' },
          { k: '累计获取', v: st.total_acquired || 0, s: '余额 ' + (st.balance >= 0 ? st.balance : '—') + ' · 提取量 ' + (st.fetch_balance >= 0 ? st.fetch_balance : '—'), c: 'c-soft' },
          { k: '请求 / 失败', v: (st.total_requests || 0) + ' / ' + (st.total_fail || 0), s: '风控命中 ' + (st.total_risk_locks || 0), c: (st.total_fail > 0 || st.total_risk_locks > 0) ? 'c-warn' : 'c-ok' },
        ];
        box.innerHTML = kpis.map(x => '<div class="kpi ' + x.c + '"><div class="k">' + esc(x.k) + '</div><div class="v">' + esc(String(x.v)) + '</div><div class="s">' + esc(x.s) + '</div></div>').join('') +
          (Number(load.isolated_ips) > 0
            ? '<div class="kpi c-warn" style="grid-column:1/-1"><div class="k">故障熔断隔离</div><div class="v">' + esc(String(load.isolated_ips)) + '</div><div class="s">隔离期内不分配该 IP，到期后自动恢复候选并重新探测（不是释放）</div></div>'
            : '');
      }
      if (tb) {
        tb.innerHTML = ips.length ? ips.map(ip => {
          const fmt = t => t ? new Date(t).toLocaleString('zh-CN', { hour12: false }) : '—';
          const exp = ip.expires_at ? new Date(ip.expires_at).getTime() : 0;
          const acq = ip.acquired_at ? new Date(ip.acquired_at).getTime() : 0;
          const leftMs = exp ? Math.max(0, exp - now) : 0;
          const totalMs = (exp && acq && exp > acq) ? (exp - acq) : ((Number(px.ttl_seconds) || 7200) * 1000);
          const pct = Math.max(0, Math.min(100, totalMs ? (leftMs / totalMs * 100) : 0));
          const barCls = pct < 15 ? 'bad' : (pct < 35 ? 'warn' : '');
          const left = exp ? fmtSec(leftMs / 1000) : '—';
          const stateLabel = { active: '活跃', expired: '已到期', released: '已释放' }[ip.state] || ip.state || '活跃';
          const stateCls = ip.state === 'active' ? 'ok' : 'mute';
          const accts = (ip.recent_accounts || []).length ? ((ip.recent_accounts || []).length + ' 个') : '—';
          return '<tr><td class="mark" aria-hidden="true"><i></i></td>' +
            '<td style="font-family:var(--mono)">' + esc(ip.addr) + '</td>' +
            '<td><span class="tag ' + stateCls + '">' + esc(stateLabel) + '</span></td>' +
            '<td>' + (ip.isolated
              ? '<span class="tag warn" title="请求失败熔断隔离，' + esc(fmt(ip.unhealthy_until)) + ' 后自动恢复候选并重新探测">隔离中</span>'
              : (ip.healthy === false
                ? '<span class="tag bad" title="主动验活连续失败 ' + (ip.health_fail_streak || 0) + ' 次">不健康' + (ip.health_fail_streak ? '（连续 ' + ip.health_fail_streak + ' 次）' : '') + '</span>'
                : (ip.last_check_at
                  ? '<span class="tag ok" title="上次自测：' + esc(fmt(ip.last_check_at)) + '">通过</span>'
                  : '<span class="tag mute">未自测</span>'))) + '</td>' +
            '<td class="num">' + (ip.in_flight || 0) + ' / ' + (Number(px.ip_capacity_concurrency) || 15) + '</td>' +
            '<td><div class="proxy-rem" title="有效期来源：' + esc({provider:'快代理 getdpsvalidtime',ttl:'兜底 TTL',verified:'到期验活延长'}[ip.expire_source] || '未知') + '"><span class="t">' + esc(left) + '</span><div class="bar ' + barCls + '"><i style="width:' + pct.toFixed(0) + '%"></i></div></div></td>' +
            '<td>' + esc(fmt(ip.expires_at)) + '</td>' +
            '<td class="num">' + (ip.requests || 0) + '</td><td class="num">' + (ip.success || 0) + '</td>' +
            '<td class="num">' + (ip.fail || 0) + '</td><td class="num">' + (ip.risk_locks || 0) + '</td>' +
            '<td class="num" title="' + (ip.tokens || 0) + '">' + esc(fmtTok(ip.tokens)) + '</td>' +
            '<td title="' + esc((ip.recent_accounts || []).join(', ')) + '">' + esc(accts) + '</td>' +
            '<td><button class="xs ghost" data-proxy-release="' + esc(ip.addr) + '">释放</button></td></tr>';
        }).join('') : '<tr><td colspan="14"><div class="empty"><div class="big">当前没有活跃代理 IP</div>低峰直连中，并发超过直连容量时会自动提取</div></td></tr>';
      }
    }
    // 生命周期记录：JSONL 解析成表格（最新在上），解析失败的行忽略。
    const ev = await api('proxy/events?lines=100').catch(() => ({ events: [] }));
    if ($('proxyLogNote')) {
      const p = ev.path || '';
      $('proxyLogNote').textContent = p ? p.split('/').pop() : '—';
      $('proxyLogNote').title = p;
    }
    if (evTb) {
      const evMeta = {
        acquire: ['ok', '提取'], expire: ['mute', '到期'], release: ['warn', '释放'], unhealthy: ['warn', '自测不健康'], extend: ['ok', '验活延长'],
        isolate: ['warn', '失败熔断'], unisolate: ['ok', '解除隔离'], recover: ['ok', '验活恢复'],
      };
      const rows = [];
      for (const line of (ev.events || [])) {
        try { rows.push(JSON.parse(line)); } catch (_) { /* 忽略半截行 */ }
      }
      rows.reverse();
      evTb.innerHTML = rows.length ? rows.map(x => {
        const meta = evMeta[x.event] || ['mute', x.event || '事件'];
        const t = x.time ? new Date(x.time) : null;
        const ts = t ? t.toLocaleString('zh-CN', { month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false }) : '—';
        const acq = x.acquired ? new Date(x.acquired).getTime() : 0;
        const dur = (x.event !== 'acquire' && t && acq) ? fmtSec(Math.max(0, (t.getTime() - acq) / 1000)) : '—';
        const accts = (x.accounts || []).length ? ((x.accounts || []).length + ' 个') : '—';
        return '<tr><td class="mark" aria-hidden="true"><i></i></td>' +
          '<td style="white-space:nowrap">' + esc(ts) + '</td>' +
          '<td><span class="tag ' + meta[0] + '">' + esc(meta[1]) + '</span></td>' +
          '<td style="font-family:var(--mono)">' + esc(x.addr || '—') + '</td>' +
          '<td class="num">' + esc(dur) + '</td>' +
          '<td class="num">' + (x.requests || 0) + '</td><td class="num">' + (x.success || 0) + '</td>' +
          '<td class="num">' + (x.fail || 0) + '</td><td class="num">' + (x.risk_locks || 0) + '</td>' +
          '<td class="num" title="' + (x.tokens || 0) + '">' + esc(fmtTok(x.tokens)) + '</td>' +
          '<td title="' + esc((x.accounts || []).join(', ')) + '">' + esc(accts) + '</td></tr>';
      }).join('') : '<tr><td colspan="11"><div class="proxy-ev-empty">暂无生命周期记录（提取、失败熔断隔离、解除隔离、到期、释放都会记录在这里）</div></td></tr>';
    }
  } catch (e) {
    if ($('proxyStatusNote')) $('proxyStatusNote').textContent = '读取失败：' + e.message;
  }
}

function fillProxyForm(cfg) {
  const f = $('proxyForm');
  if (!f) return;
  const px = (cfg && cfg.proxy) || {};
  for (const [name, prop] of Object.entries(PROXY_MAP)) {
    const el = f.elements[name];
    if (!el) continue;
    const v = px[prop];
    if (el.type === 'checkbox') el.checked = !!v;
    else if (BOOL_FIELDS.includes(name)) el.value = v ? 'true' : 'false';
    else el.value = v == null ? '' : v;
  }
  proxyCalcHint();
}
function collectProxyConfig() {
  const f = $('proxyForm');
  const out = {};
  for (const [name, prop] of Object.entries(PROXY_MAP)) {
    const el = f.elements[name];
    if (!el) continue;
    if (el.type === 'checkbox') { out[prop] = !!el.checked; continue; }
    const raw = el.value.trim();
    if (raw === '') { out[prop] = ''; continue; }
    if (BOOL_FIELDS.includes(name)) out[prop] = raw === 'true';
    else if (el.type === 'number') out[prop] = Number(raw);
    else out[prop] = raw;
  }
  return out;
}
async function openProxySettings() {
  try {
    const cd = await api('config');
    proxyCfg = cd.config || {};
    proxyConfigLoaded = true;
    fillProxyForm(proxyCfg);
    renderProxyPolicy(proxyCfg);
  } catch (e) { toast('读取配置失败：' + e.message, 'err'); return; }
  proxyFormSnap = proxyFormState();
  if ($('proxyCfgNote')) $('proxyCfgNote').textContent = '修改后点击「保存设置」，热生效';
  $('proxySettingsVeil').classList.add('on');
  setTimeout(() => {
    const el = $('proxyForm').elements['proxy_provider'];
    if (el) el.focus();
  }, 60);
}
function proxySettingsDirty() {
  const veil = $('proxySettingsVeil');
  return !!(veil && veil.classList.contains('on') && proxyFormState() !== proxyFormSnap);
}
function closeProxySettings(force) {
  if (!force && proxySettingsDirty() && !confirm('代理池设置有未保存的修改，确定放弃？')) return;
  $('proxySettingsVeil').classList.remove('on');
}
async function saveProxyConfig() {
  const btn = $('btnProxySave');
  if (btn) btn.disabled = true;
  try {
    const d = await api('config');
    const cfg = d.config || {};
    const next = Object.assign({}, cfg, { proxy: Object.assign({}, cfg.proxy || {}, collectProxyConfig()) });
    const r = await api('config', { method: 'POST', body: JSON.stringify(next) });
    proxyConfigLoaded = false;
    proxyCfg = next;
    renderProxyPolicy(proxyCfg);
    fillProxyForm(proxyCfg);
    const restart = (r.restart_required || []).filter(x => String(x).startsWith('proxy'));
    if ($('proxyCfgNote')) {
      $('proxyCfgNote').textContent = restart.length
        ? ('已保存，需重启生效：' + restart.join('、'))
        : '已保存，热生效';
    }
    toast(restart.length ? '代理池配置已保存，部分项需重启生效' : '代理池设置已保存', 'ok');
    proxyFormSnap = proxyFormState();
    if (!restart.length) closeProxySettings(true);
    loadProxy();
  } catch (e) { toast('保存失败：' + e.message, 'err'); }
  finally { if (btn) btn.disabled = false; }
}

async function loadLogs(withRequests) {
  if (logsBusy) return;
  logsBusy = true;
  const withReq = withRequests !== false;
  const box = $('logBox');
  const atEnd = box.scrollTop + box.clientHeight >= box.scrollHeight - 24;
  const limit = ($('reqLimit') && $('reqLimit').value) || 100;
  // 时间范围由归档侧过滤（不是前端筛已拉取的条目）：区间落在更早的时间段时，
  // 「最近 N 条」里根本不会有那些记录，只能让服务端按时间取。
  // 筛选条件（结果/重试/线路）同样下推服务端：跨归档按代理筛选时，只在已拉取的
  // 最近 N 条里过滤会漏掉更早的走代理请求。
  const rq = trangeQuery('reqRange');
  rq.set('limit', limit);
  if (reqFilter.outcome) rq.set('outcome', reqFilter.outcome);
  if (reqFilter.retried) rq.set('retried', reqFilter.retried);
  if (reqFilter.proxied) rq.set('proxied', reqFilter.proxied);
  try {
    const [d, requestRows] = await Promise.all([
      api('logs'),
      withReq ? api('request_logs?' + rq.toString()).catch(() => ({ metrics: {}, entries: [] })) : Promise.resolve(null),
    ]);
    // 条目一律用服务端这一次返回的 entries：本仓 /panel/api/request_logs 在归档关闭时
    // 会**自己**回落到进程内最近事件并按同一套条件筛选（见 internal/panel/panel.go）。
    // 与 WB 面板唯一的差别就在这里——WB 的后端在归档关闭时不回落（回空），所以它必须
    // 自己改读 metrics.recent；本仓读了就会把筛选条件之外的请求显示出来。
    if (requestRows) {
      renderRequestMetrics(requestRows.metrics || {}, requestRows.entries || []);
    }
    const all = d.entries || [];
    const entries = all.filter(e => logCh === 'all' || e.ch === logCh);
    box.innerHTML = entries.length
      ? entries.map(e => {
        const lvl = /error|失败|错误/.test(e.text) ? ' e' : /warn|冷却|熔断/.test(e.text) ? ' w' : '';
        const ts = e.ts ? new Date(e.ts).toLocaleTimeString('zh-CN', { hour12: false }) : '';
        const ch = logCh === 'all'
          ? '<i class="lch c-' + esc(e.ch) + '">' + esc({ task: '任务', chat: '对话', sys: '系统' }[e.ch] || e.ch) + '</i>'
          : '';
        return '<span class="ln' + lvl + '">' + ch + esc(ts + ' ' + e.text) + '</span>';
      }).join('')
      : '<span style="color:var(--ink-3)">暂无日志</span>';
    if (logPin && atEnd) box.scrollTop = box.scrollHeight;
    const counts = {};
    for (const e of all) counts[e.ch] = (counts[e.ch] || 0) + 1;
    $('logNote').textContent = logCh === 'all'
      ? '任务 ' + (counts.task || 0) + ' · 对话 ' + (counts.chat || 0) + ' · 系统 ' + (counts.sys || 0)
      : ({ task: '任务', chat: '对话', sys: '系统' }[logCh] || logCh) + ' ' + entries.length + ' 行';
  } catch (e) { /* 概览已提示 */ }
  finally { logsBusy = false; }
}

/* ── 用量 ─────────────────────────────────────────────────────────── */
/* 口径：窗口（hours）是**唯一**筛选，卡片汇总/按模型/按账号/时序全部按它聚合，切窗口
   时所有数字一起变。失败尝试也计入请求数——重试放大正是靠这一列才在面板里看得见。
   这里只放网关自己记的调用用量；积分余额是上游查询值，不进这张表混算。 */
let usHours = '72';

function fmtNum(n) { return Number(n || 0).toLocaleString('en-US'); }
/* 延迟一律走 fmtMs（≥1000ms 换算成秒）：fmtLat 曾经只给裸毫秒——「74700 ms」
   这种数在表里读不出量级，与 token 列同一个毛病。 */
function fmtRate(v) { return v > 0 ? (v >= 100 ? Math.round(v) : v.toFixed(1)) + ' tok/s' : '—'; }

/* usPct 占比文案（0 值不显示 "0.0%"，直接 —，避免一行全是零）。 */
/* fmtCredits 估算积分：小值（一次小请求）保留到 4 位才看得见，大值砍到 2 位。
   0 / 缺值显示 —：0 积分与「这个模型没收录单价」在界面上不该混淆，后者带 title。 */
function fmtCredits(v) {
  const n = Number(v || 0);
  if (!Number.isFinite(n) || n === 0) return '<span style="color:var(--ink-3)" title="没有可计价的调用，或该模型未收录单价">—</span>';
  const s = n >= 10 ? n.toFixed(2) : n >= 0.01 ? n.toFixed(3) : n.toFixed(4);
  return s.replace(/\.?0+$/, '');
}

function usPct(part, total) {
  const t = Number(total || 0);
  if (!t) return '—';
  return (Number(part || 0) / t * 100).toFixed(1) + '%';
}

/* usKpi 用量页的指标卡。比账号池的 .stat 多两样：语义色轨（cls）与副标题（sub，
   放「占比 / 均速率」这类解释性数字）；bar 是卡片内的构成条 HTML，只有需要时才传。 */
function usKpi(v, k, cls, sub, bar) {
  return '<div class="kpi ' + (cls || '') + '">' +
    '<div class="k">' + esc(k) + '</div>' +
    '<div class="v">' + esc(v) + '</div>' +
    (bar || '') +
    (sub ? '<div class="s">' + esc(sub) + '</div>' : '') +
    '</div>';
}

/* usMixBar prompt/completion 占比条。宽度按百分比而不是固定像素：表列宽随窗口变化。 */
function usMixBar(prompt, completion, total) {
  const t = Number(total || 0);
  if (!t) return '';
  const pp = Math.max(0, Math.min(100, Number(prompt || 0) / t * 100));
  const pc = Math.max(0, Math.min(100, Number(completion || 0) / t * 100));
  return '<span class="us-mix" title="prompt ' + pp.toFixed(1) + '% · completion ' + pc.toFixed(1) + '%">' +
    '<i class="p" style="width:' + pp.toFixed(2) + '%"></i>' +
    '<i class="c" style="width:' + pc.toFixed(2) + '%"></i>' +
    '</span>';
}

/* fmtHit 缓存命中率单元格。口径与图表一致：hit / prompt，且**只在有样本的桶上算**。
   上游没报（cache_samples=0）时显示 —，不拿 0 当 0%——「没观测到」不是「全未命中」。 */
function fmtHit(a) {
  const s = Number((a && a.cache_samples) || 0);
  const pt = Number((a && a.prompt_tokens) || 0);
  if (!s || !pt) return '<span style="color:var(--ink-3)" title="上游没报缓存字段（无样本）">—</span>';
  const hit = Number((a && a.cache_hit_tokens) || 0);
  const r = Math.max(0, Math.min(1, hit / pt)) * 100;
  return '<span title="命中 ' + fmtNum(hit) + ' / 输入 ' + fmtNum(pt) + '（' + s + ' 个样本）">' +
    r.toFixed(1) + '%</span>';
}

/* 用量明细：账号 / 模型两个维度共用一张表 + 页内切换（TRAE 只有这两维，没有 WB 的「按域」）。 */
const US_DIMS = {
  account: { key: 'by_account', title: '账号', withPerf: true },
  model: { key: 'by_model', title: '模型', withPerf: false },
};
const US_DIM_TABS = [['account', '按账号'], ['model', '按模型']];

// usSortRows 按当前排序字段降序（默认合计 Token，最大者最相关）。
function usSortRows(rows, sort) {
  const out = rows.slice();
  const num = v => { const n = Number(v || 0); return Number.isFinite(n) ? n : 0; };
  const val = a => sort === 'requests' ? num(a.requests)
    : sort === 'errors' ? num(a.errors)
      : sort === 'latency' ? num(a.avg_latency_ms)
        : num(a.total_tokens);
  out.sort((a, b) => val(b) - val(a));
  return out;
}

function usDimHead(dim) {
  const m = US_DIMS[dim] || US_DIMS.account;
  return '<tr><th class="mark" aria-hidden="true"></th><th>' + esc(m.title) + '</th>' +
    '<th class="num">请求</th><th class="num">失败</th>' +
    '<th class="num">输入 tok</th><th class="num">输出 tok</th><th class="num">合计</th>' +
    '<th class="num">缓存命中率</th>' +
    '<th class="num" title="按官方计费公式推算：输入/输出/缓存命中 token × 各自单价（积分/百万）。' +
    '上游 token_usage 帧里没有积分字段，所以这是估算，不是回报值；未收录单价的模型不计入。">' +
    '积分≈</th>' +
    (m.withPerf ? '<th class="num">均延迟</th><th class="num">均速率</th>' : '') +
    '</tr>';
}

/* usTabsHtml 维度切换按钮（带条数徽标）。整段 innerHTML 重写而不是逐个改 class：
   容器的 click 监听是委托式的，换掉子节点不会丢事件。 */
function usTabsHtml(dims, active, counts) {
  return dims.map(([k, label]) => {
    const n = counts ? counts[k] : null;
    return '<button data-dim="' + k + '"' + (k === active ? ' class="on"' : '') + '>' +
      esc(label) + (n == null ? '' : '<span class="cnt">' + n + '</span>') + '</button>';
  }).join('');
}

/* usRow 一行。withPerf 控制延迟/速率两列；列开关显式传入，避免调用方改动后与表头错列。 */
function usRow(name, sub, a, withPerf) {
  return '<tr><td class="mark" aria-hidden="true"></td>' +
    '<td>' + esc(name) + (sub ? '<div class="note">' + esc(sub) + '</div>' : '') + '</td>' +
    '<td class="num">' + fmtTok(a.requests) + '</td>' +
    '<td class="num">' + (a.errors ? '<span style="color:var(--warn)">' + fmtTok(a.errors) + '</span>' : '—') + '</td>' +
    '<td class="num">' + fmtTok(a.prompt_tokens) + '</td>' +
    '<td class="num">' + fmtTok(a.completion_tokens) + '</td>' +
    '<td class="num">' + fmtTok(a.total_tokens) +
    usMixBar(a.prompt_tokens, a.completion_tokens, a.total_tokens) + '</td>' +
    '<td class="num">' + fmtHit(a) + '</td>' +
    '<td class="num">' + fmtCredits(a.credits) + '</td>' +
    (withPerf
      ? '<td class="num">' + fmtMs(a.avg_latency_ms) + '</td>' +
        '<td class="num">' + fmtRate(a.avg_tokens_per_second) + '</td>'
      : '') +
    '</tr>';
}
function usEmpty(tb, cols, msg) {
  tb.innerHTML = '<tr><td colspan="' + cols + '"><div class="empty">' + esc(msg) + '</div></td></tr>';
}

/* ── 用量时序图（抄自 WorkBuddy 面板那张 SVG，砍掉缓存命中率线）────────────
   纯 SVG 手写，不引图表库：面板通篇零第三方依赖。
   三个函数都保持**纯函数**（只吃参数、只返字符串），源码里有一条 node 断言测试盯着它们。 */

/* 解析时间片标签："2026-09-25T15"（小时桶）/ "2026-09-25"（日桶）。
   手写而不用 Date.parse：缺分钟的时刻（"…T15"）在部分引擎里直接 NaN，
   而 NaN 会传染整张图。返回 null 让调用方丢掉这个点。 */
function usagePointTime(t) {
  const m = /^(\d{4})-(\d{2})-(\d{2})(?:T(\d{2}))?$/.exec(String(t || ''));
  if (!m) return null;
  // 标签用匹配到的**字符串**（保住前导零），数值只在算 ms 时转换。
  const mo = m[2], d = m[3], h = m[4] || null;
  return {
    ms: Date.UTC(+m[1], +m[2] - 1, +m[3], h ? +h : 0), // 只用来算横向相对位置，不做时区换算
    label: h ? mo + '-' + d + ' ' + h + ':00' : mo + '-' + d,
  };
}

/* token 数的紧凑格式：1234 → 1.2k、1200000 → 1.20M（两位小数保留精度）。
   请求记录 / 用量页仍在用；0403462 清理积分页时把它当死代码误删，导致
   renderRequestMetrics 抛 ReferenceError、请求记录页永远空白。 */
function fmtTok(n) {
  n = Number(n || 0);
  if (n >= 1e9) return (n / 1e9).toFixed(2) + 'B';
  if (n >= 1e6) return (n / 1e6).toFixed(2) + 'M';
  if (n >= 1e3) return (n / 1e3).toFixed(1) + 'k';
  return String(n);
}

/* 坐标轴刻度用的紧凑数字：1234 → 1.2k、1200000 → 1.2M。 */
function fmtShortTok(v) {
  if (v >= 1e6) return (v / 1e6).toFixed(1) + 'M';
  if (v >= 1e3) return (v / 1e3).toFixed(v >= 1e4 ? 0 : 1) + 'k';
  return String(Math.round(v));
}

/* 堆叠柱：输入在下、输出在上；命中率折线（有缓存数据的片才画）；三条网格线 + 首/中/尾刻度。 */
function usageChartSVG(series) {
  const pts = [];
  for (const p of series || []) {
    const t = usagePointTime(p && p.t);
    if (!t) continue;
    const pt = Number(p.prompt_tokens || 0), ct = Number(p.completion_tokens || 0);
    const hit = Number(p.cache_hit_tokens || 0), samples = Number(p.cache_samples || 0);
    pts.push({
      ms: t.ms, label: t.label, pt, ct, tt: Number(p.total_tokens || 0) || pt + ct,
      // 命中率只在「确实观测到缓存字段」的片上算；上游没报就是 null，线在那里断开——
      // 0% 命中与「没观测到」是两件事（同 WB 面板的口径）。
      rate: samples > 0 && pt > 0 ? Math.min(1, hit / pt) : null,
    });
  }
  if (!pts.length) return '<div class="us-empty">这个窗口内还没有调用。</div>';

  const W = 760, H = 180, PL = 46, PR = 12, PT = 12, PB = 28;
  const iw = W - PL - PR, ih = H - PT - PB;
  const t0 = pts[0].ms, span = Math.max(1, pts[pts.length - 1].ms - t0);
  const max = Math.max(1, ...pts.map(p => p.tt));
  const x = ms => PL + (ms - t0) / span * iw;
  const y = v => PT + ih - (v / max) * ih;

  // 柱宽取「最小真实间隔」的 70%，夹在 2~26px：窗口拉到 30 天会变细但看得见。
  let gap = span;
  for (let i = 1; i < pts.length; i++) gap = Math.min(gap, pts[i].ms - pts[i - 1].ms);
  const bw = Math.max(2, Math.min(26, (gap / span) * iw * 0.7));

  let grid = '';
  for (let g = 0; g <= 2; g++) {
    const yy = y(max * g / 2);
    grid += '<line class="ax" x1="' + PL + '" x2="' + (W - PR) + '" y1="' + yy.toFixed(1) +
      '" y2="' + yy.toFixed(1) + '"/><text class="lbl" x="' + (PL - 6) + '" y="' + (yy + 3).toFixed(1) +
      '" text-anchor="end">' + fmtShortTok(max * g / 2) + '</text>';
  }

  let bars = '';
  for (const p of pts) {
    // 夹进绘图区：首尾柱子的半个柱宽会探出 PL / W-PR，压在 y 轴刻度或右边界上。
    const bx = Math.min(W - PR - bw, Math.max(PL, x(p.ms) - bw / 2)).toFixed(1);
    const hp = (p.pt / max) * ih, hc = (p.ct / max) * ih;
    if (hp > 0) {
      bars += '<rect class="bar-p" x="' + bx + '" y="' + y(p.pt).toFixed(1) + '" width="' + bw.toFixed(1) +
        '" height="' + hp.toFixed(1) + '" rx="1.5"/>';
    }
    if (hc > 0) {
      // 中间留 1px 缝：同色堆叠时分不出哪段是输入哪段是输出
      bars += '<rect class="bar-c" x="' + bx + '" y="' + (y(p.tt) + 1).toFixed(1) + '" width="' + bw.toFixed(1) +
        '" height="' + Math.max(0, hc - 1).toFixed(1) + '" rx="1.5"/>';
    }
  }

  let axis = '<line class="ax" x1="' + PL + '" x2="' + (W - PR) + '" y1="' + (PT + ih) + '" y2="' + (PT + ih) + '"/>';
  for (const m of [pts[0], pts[Math.floor(pts.length / 2)], pts[pts.length - 1]]) {
    axis += '<text class="lbl" x="' + x(m.ms).toFixed(1) + '" y="' + (PT + ih + 16) +
      '" text-anchor="middle">' + m.label + '</text>';
  }

  // 命中率折线：0% 贴基线、100% 贴顶线；空档处断开成多段。单点不成线，但仍给个圆点。
  let hit = '', seg = [];
  const flush = () => {
    if (seg.length > 1) hit += '<polyline class="hitline" points="' + seg.join(' ') + '"/>';
    seg = [];
  };
  for (const p of pts) {
    if (p.rate === null) {
      flush();
      continue;
    }
    const cx = x(p.ms).toFixed(1), cy = (PT + ih - p.rate * ih).toFixed(1);
    seg.push(cx + ',' + cy);
    hit += '<circle class="hitdot" cx="' + cx + '" cy="' + cy + '" r="2"><title>缓存命中率 ' +
      Math.round(p.rate * 100) + '%</title></circle>';
  }
  flush();

  return '<svg viewBox="0 0 ' + W + ' ' + H + '" role="img" aria-label="token 时序">' +
    grid + bars + hit + axis + '</svg>';
}

function renderUsageChart(series) {
  const host = $('usChart');
  if (!host) return;
  host.innerHTML = usageChartSVG(series);
  $('usChartNote').textContent = (series || []).length
    ? '堆叠柱：输入 + 输出，共 ' + series.length + ' 个时间片' : '';
}

/* renderUsageDim 用量明细（账号/模型维度切换 + 排序），数据一次拉全，切换零请求。 */
let usDim = 'account', usSort = 'total', usageData = null;
function renderUsageDim() {
  const d = usageData || {};
  const m = US_DIMS[usDim] || US_DIMS.account;
  const rows = usSortRows(d[m.key] || [], usSort);
  $('usDimTabs').innerHTML = usTabsHtml(US_DIM_TABS, usDim, {
    account: (d.by_account || []).length,
    model: (d.by_model || []).length,
  });
  $('usDimHead').innerHTML = usDimHead(usDim);
  pgSig('us', usDim + '|' + usSort);
  const page = pgApply('usDimBody', 'us', rows);
  $('usDimBody').innerHTML = page.map(x =>
    usRow(usDim === 'account' ? (x.extra || String(x.key || '').slice(0, 8)) : x.key,
      usDim === 'account' ? String(x.key || '').slice(0, 8) : '',
      x, m.withPerf)
  ).join('') || '<tr><td colspan="' + (m.withPerf ? 11 : 9) + '"><div class="empty">这个窗口内还没有调用</div></td></tr>';
  $('usDimNote').textContent = rows.length + ' 行 · 请求数含失败尝试';
}
PG_RENDER.us = renderUsageDim;

function renderUsage(d) {
  usageData = d || {};
  const t = usageData.totals || {};
  const total = Number(t.total_tokens || 0);
  const pt = Number(t.prompt_tokens || 0);
  const ct = Number(t.completion_tokens || 0);
  const reqs = Number(t.requests || 0);
  const errs = Number(t.errors || 0);
  const okRate = reqs ? (reqs - errs) / reqs * 100 : null;
  // 构成条要的是合法 CSS 宽度，usPct 在无样本时返回 "—"，不能直接拼进 style。
  const pctW = (part) => total ? Math.max(0, Math.min(100, Number(part || 0) / total * 100)).toFixed(2) + '%' : '0%';
  // 六张卡：主指标用强调色，completion 用成功色（与图表里的绿柱呼应），
  // 失败/延迟只在有值时上语义色——全绿全黄的仪表盘等于没有重点。
  $('usStats').innerHTML =
    usKpi(fmtTok(reqs), '请求数', 'c-accent', errs ? '其中失败 ' + fmtNum(errs) + ' 次' : '全部成功') +
    usKpi(fmtTok(total), '总 token', 'c-accent',
      '输入 ' + usPct(pt, total) + ' · 输出 ' + usPct(ct, total),
      '<div class="kbar"><i style="width:' + pctW(pt) + ';background:var(--accent)"></i>' +
      '<i style="width:' + pctW(ct) + ';background:var(--ok)"></i></div>') +
    usKpi(fmtTok(pt), '输入 token', 'c-soft', '占比 ' + usPct(pt, total)) +
    usKpi(fmtTok(ct), '输出 token', 'c-ok', '占比 ' + usPct(ct, total)) +
    usKpi(String(errs), '失败尝试', errs ? 'c-warn' : 'c-mute',
      okRate == null ? '—' : (errs ? '成功率 ' + okRate.toFixed(1) + '%' : '成功率 100%')) +
    usKpi(fmtMs(t.avg_latency_ms), '平均延迟', 'c-soft',
      t.avg_tokens_per_second ? '吐字 ' + fmtRate(t.avg_tokens_per_second) : '无速率样本') +
    usKpi(fmtCredits(t.credits).replace(/<[^>]+>/g, ''), '估算积分', 'c-warn',
      '按官方单价推算，不是上游回报值');

  // 卡片、明细表与时序图全部按所选窗口统计（切窗口数字随之变化）。
  const win = usHours === '0' ? '全部历史' : '近 ' + usHours + ' 小时'
    + (usHours === '168' ? '（7 天）' : usHours === '720' ? '（30 天）' : '');
  const note = win + ' · ' + fmtNum(usageData.buckets) + ' 个分桶' +
    (usageData.since ? ' · 数据自 ' + String(usageData.since).replace('T', ' ') : '') +
    (usageData.file_bytes ? ' · 文件 ' + (usageData.file_bytes / 1024).toFixed(1) + ' KB' : '');
  $('usNote').textContent = note;
  $('usNote').title = note; // 窄屏单行截断时靠悬停看全

  renderUsageDim();

  // 按小时：同一份 series（窗口与卡片一致），列口径与 WB 的「按小时」一致（TRAE 无逐请求积分）。
  const series = usageData.series || [];
  if (series.length) {
    // 时段标签走 usagePointTime（图表同一套）：直接塞分桶键会显示成 "2026-10-03T14"。
    $('usSeriesBody').innerHTML = series.map(p => usRow(
      (usagePointTime(p.t) || {}).label || p.t, p.scope === 'day' ? '日' : '小时', p)).join('');
  } else usEmpty($('usSeriesBody'), 9, '这个窗口内还没有调用');
  $('usSeriesNote').textContent = usHours === '0' ? '全部历史（含折叠日桶）' : '按小时分片';
  renderUsageChart(series);
}

async function loadUsage(quiet) {
  try {
    const d = await api('usage?hours=' + encodeURIComponent(usHours));
    renderUsage(d);
  } catch (e) {
    if (!quiet) toast('读取用量失败：' + e.message, 'err');
  }
}

/* ── 配置 ─────────────────────────────────────────────────────────── */
const CFG_MAP = {
  // 服务
  listen: ['listen'], auth_dir: ['auth_dir'], state_file: ['state_file'],
  // 排程（整段改动需重启）
  keepalive_hours: ['schedule', 'keepalive_hours'],
  keepalive_enabled: ['schedule', 'keepalive_enabled'],
  balance_refresh_enabled: ['schedule', 'balance_refresh_enabled'],
  balance_refresh_minutes: ['schedule', 'balance_refresh_minutes'],
  balance_refresh_concurrency: ['schedule', 'balance_refresh', 'concurrency'],
  balance_refresh_gap_min: ['schedule', 'balance_refresh', 'gap_min_seconds'],
  balance_refresh_gap_max: ['schedule', 'balance_refresh', 'gap_max_seconds'],
  // 冷却与熔断
  plan_credit: ['cooldown', 'plan_credit'], soft_rate: ['cooldown', 'soft_rate'],
  soft_rate_max: ['cooldown', 'soft_rate_max'],
  breaker_threshold: ['pool', 'breaker_threshold'], breaker_cooldown: ['pool', 'breaker_cooldown'],
  breaker_cooldown_max: ['pool', 'breaker_cooldown_max'],
  degrade_threshold: ['pool', 'degrade_threshold'], degrade_cooldown: ['pool', 'degrade_cooldown'],
  degrade_cooldown_max: ['pool', 'degrade_cooldown_max'],
  // 选号
  max_in_flight: ['pool', 'max_in_flight'], idle_weight_per_hour: ['pool', 'idle_weight_per_hour'],
  idle_weight_max: ['pool', 'idle_weight_max'], expiring_soon: ['pool', 'expiring_soon'],
  prefer_daily_quota: ['pool', 'prefer_daily_quota'], daily_tail_points: ['pool', 'daily_tail_points'],
  max_tokens_per_min: ['pool', 'max_tokens_per_min'],
  // 日志
  request_client_info: ['logging', 'request_client_info'],
  // 会话粘性 / 提示词 / 上游
  session_sticky_enabled: ['session_sticky', 'enabled'], session_sticky_ttl: ['session_sticky', 'ttl'],
  session_sticky_gc_interval: ['session_sticky', 'gc_interval'],
  prompt_mode: ['prompt', 'mode'], prompt_file: ['prompt', 'file'],
  default_model: ['default_model'], timeout_seconds: ['upstream', 'timeout_seconds'],
  api_key: ['api_key'],
  header_timeout_seconds: ['upstream', 'header_timeout_seconds'],
  idle_timeout_seconds: ['upstream', 'idle_timeout_seconds'],
  user_agent: ['upstream', 'user_agent'], client_version: ['upstream', 'client_version'],
  // 上游基址（留空 = 内置：推理 xiaohuanxiong.com/api/web/llm/v2 / 鉴权 …/auth/v1 / 积分 …/points/v1）
  llm_base: ['upstream', 'llm_base'], auth_base: ['upstream', 'auth_base'],
  points_base: ['upstream', 'points_base'], origin: ['upstream', 'origin'],
};
// ARRAY_FIELDS 逗号分隔提交成 JSON 数组（后端是 []int）；BOOL_FIELDS 用 select 的
// "true"/"false" 提交成 JSON 布尔——直接把字符串塞进 json 会让后端 Unmarshal 失败。
const ARRAY_FIELDS = ['keepalive_hours'];
const BOOL_FIELDS = ['keepalive_enabled', 'balance_refresh_enabled', 'session_sticky_enabled',
  'proxy_enabled', 'proxy_fallback_direct'];
function dig(obj, path) { return path.reduce((o, k) => (o == null ? undefined : o[k]), obj); }
function put(obj, path, val) {
  let o = obj;
  for (let i = 0; i < path.length - 1; i++) {
    if (typeof o[path[i]] !== 'object' || o[path[i]] === null) o[path[i]] = {};
    o = o[path[i]];
  }
  o[path[path.length - 1]] = val;
}
/* Go 时长字段即时校验：非空必须是 ParseDuration 语法（30m / 2h / 600s / 1h30m）。
   与后端 config.go normalize() 的 time.ParseDuration 同口径，脏值就地标红，
   不再等到保存被拒。 */
const DURATION_RE = /^(\d+(\.\d+)?(ns|us|µs|ms|s|m|h))+$/;
const DURATION_FIELDS = ['plan_credit', 'soft_rate', 'soft_rate_max', 'breaker_cooldown',
  'breaker_cooldown_max', 'degrade_cooldown', 'degrade_cooldown_max',
  'session_sticky_ttl', 'session_sticky_gc_interval', 'expiring_soon'];
const DURATION_TIP = '格式应为 Go 时长：30m / 2h / 600s / 1h30m';
function markDurationFields() {
  for (const name of DURATION_FIELDS) {
    const el = $('cfgForm').elements[name];
    if (!el) continue;
    const v = el.value.trim();
    const bad = v !== '' && !DURATION_RE.test(v);
    el.classList.toggle('invalid', bad);
    el.title = bad ? DURATION_TIP : '';
  }
}

async function loadConfig() {
  try {
    const d = await api('config');
    cfgLoaded = d.config;
    $('cfgPath').textContent = d.path || '';
    const f = $('cfgForm');
    for (const [name, path] of Object.entries(CFG_MAP)) {
      const el = f.elements[name];
      if (!el) continue;
      const v = dig(cfgLoaded, path);
      if (el.type === 'checkbox') el.checked = !!v;
      else if (Array.isArray(v)) el.value = v.join(', ');
      else if (BOOL_FIELDS.includes(name)) el.value = v ? 'true' : 'false';
      else el.value = v == null ? '' : v;
    }
    markDurationFields();
    $('cfgNote').textContent = '';
  } catch (e) { toast('读取配置失败：' + e.message, 'err'); }
}
function collectConfig() {
  const f = $('cfgForm');
  for (const [name, path] of Object.entries(CFG_MAP)) {
    const el = f.elements[name];
    if (!el) continue;
    // 复选框必须按 checked 提交（照 WB 面板）：el.value 恒为 "on"，用值判断会把「勾上」
    // 也写成 false；而且不勾时 value 非空，会绕过下面「空 = 沿用现值」的判断，
    // 于是开关永远存成 false —— 这正是 TRAE 原先没有 checkbox 分支时的坑。
    if (el.type === 'checkbox') { put(cfgLoaded, path, !!el.checked); continue; }
    const raw = el.value.trim();
    // api_key 例外：空也要提交（清空 = 关鉴权）；其他字段留空表示"沿用现值"。
    if (name === 'api_key') { put(cfgLoaded, path, raw); continue; }
    if (raw === '') continue;                       // 空 = 沿用现值
    if (ARRAY_FIELDS.includes(name)) {
      put(cfgLoaded, path, raw.split(/[,，\s]+/).filter(Boolean).map(Number));
    } else if (BOOL_FIELDS.includes(name)) {
      put(cfgLoaded, path, raw === 'true');
    } else {
      put(cfgLoaded, path, el.type === 'number' ? Number(raw) : raw);
    }
  }
  return cfgLoaded;
}

// 代理池配置字段（在「代理池」页独立保存，只合并 proxy 段，不碰其它配置）
const PROXY_MAP = {
  proxy_enabled: 'enabled', proxy_provider: 'provider',
  proxy_secret_id: 'secret_id', proxy_secret_key: 'secret_key',
  proxy_order_id: 'order_id', proxy_username: 'username',
  proxy_password: 'password',
  proxy_direct_max_concurrency: 'direct_max_concurrency',
  proxy_ip_capacity_concurrency: 'ip_capacity_concurrency',
  proxy_max_ips: 'max_ips', proxy_ttl_seconds: 'ttl_seconds',
  proxy_check_interval_seconds: 'check_interval_seconds',
  proxy_probe_url: 'probe_url',
  proxy_fallback_direct: 'fallback_direct',
};

/* ── 添加账号（浏览器授权：官方页把 code 打到面板 /auth/callback，轮询收号）───── */
// 地区：链接按地区切域（国内 www.trae.cn / 国际 www.trae.ai）。回调自带 OAuth host，
// 所以换票那步不用再选一次——面板按 host 自动落 domain/apiHost。
// 小浣熊目前只有国内版：地区单选已在 index.html 注释掉，这里固定 cn。
// 官方出国际版客户端后，把弹窗里的 .realm-row 放开、恢复下面那行 onchange 即可。
let addRealm = 'cn';
let addTab = 'browser';

// switchAddTab 主按钮跟着 tab 走：一屏只有一个「加入」，避免两个并列主 CTA 抢焦点。
function switchAddTab(tab) {
  document.querySelectorAll('#addTabs .tab').forEach(b => b.classList.toggle('on', b.dataset.tab === tab));
  $('addTabQr').hidden = tab !== 'qr';
  $('addTabSms').hidden = tab !== 'sms';
  $('addTabBrowser').hidden = tab !== 'browser';
  $('addTabToken').hidden = tab !== 'token';
  $('addTabJson').hidden = tab !== 'json';
  $('btnRefreshLogin').hidden = tab !== 'token';
  $('btnSmsLogin').hidden = tab !== 'sms';
  $('btnJsonImport').hidden = tab !== 'json';
  if (tab === 'qr' && !qrStarted) startQrLogin();
  if (tab === 'sms') {
    if (!smsNationsLoaded) loadSmsNations();
    if (!smsInvitesLoaded) loadSmsInvites();
  }
}

// ---------------------------------------------------------------- 手机号 + 验证码

// 区号只在第一次切到该 tab 时拉一次（上游拉不到就用服务端内置兜底表）。
let smsNationsLoaded = false;
let smsCountdown = null;

async function loadSmsNations() {
  smsNationsLoaded = true;
  const sel = $('smsNation');
  try {
    const d = await api('login/sms/nations');
    sel.innerHTML = (d.nations || []).map(n =>
      '<option value="' + esc(n.code) + '">' + esc(n.name) + ' +' + esc(n.code) + '</option>').join('');
  } catch (e) {
    // 区号表拉不到不该挡住登录：内置一条最常用的。
    sel.innerHTML = '<option value="86">中国大陆 +86</option>';
  }
}

// 邀请码列表：拼"带 invite_code 的注册链接"。奖励记在邀请人账上，所以码必须取自池里的账号。
let smsInvitesLoaded = false;

async function loadSmsInvites() {
  smsInvitesLoaded = true;
  const sel = $('smsInvite');
  try {
    const d = await api('invites');
    const rows = (d.accounts || []).filter(r => r.code);
    if (!rows.length) {
      sel.innerHTML = '<option value="">（池里没有可用邀请码：先把邀请人账号加进来）</option>';
      $('smsInviteUrl').value = '';
      return;
    }
    // 默认随机挑一个：多号池时避免每次都灌同一个邀请人（和你脚本里的做法一致）
    const pick = rows[Math.floor(Math.random() * rows.length)];
    sel.innerHTML = rows.map(r =>
      '<option value="' + esc(r.code) + '"' + (r.code === pick.code ? ' selected' : '') + '>' +
      esc(r.nickname || r.uid) + ' · 已邀 ' + (r.registered_invitees || 0) + ' 人 · ' +
      esc(r.code.slice(0, 8)) + '… · 每邀 +' + (r.register_reward_points || 0) + '</option>').join('');
    // 上游下发活动/规则提示时（marketing_text）在邀请区显示一行；没有活动就隐藏。
    const mt = rows.map(r => (r.marketing_text || '').trim()).find(Boolean) || '';
    const mtEl = $('smsInviteMarketing');
    if (mtEl) {
      mtEl.hidden = !mt;
      mtEl.textContent = mt ? '官方活动：' + mt : '';
    }
    syncInviteUrl();
  } catch (e) {
    sel.innerHTML = '<option value="">（拉取失败：' + esc(e.message) + '）</option>';
  }
}

// 注册链接：官方注册入口 + invite_code（前端就是这么拼的：/register 页面从 query 取 invite_code）
function syncInviteUrl() {
  const code = $('smsInvite').value;
  // 官方「邀请好友」分享链接的真实形态（2026-11-19 抓包）：
  // https://xiaohuanxiong.com/events/refer?code=<邀请码>&utm_source=friend_invitation_action
  // 之前拼的 /register?invite_code=… 不是官方入口，邀请关系可能不被上游认。
  $('smsInviteUrl').value = code
    ? 'https://xiaohuanxiong.com/events/refer?code=' + encodeURIComponent(code) +
      '&utm_source=friend_invitation_action'
    : '';
}

/* ── 邀请记录（只读）──────────────────────────────────────────────── */
// 数据来自官网「赚取积分」页同款端点 /points/v1/invite-records（20 条/页）。
// 阶段 key 与官网一致：register / desktop_login / active_7d / first_payment
// （没有 mobile_login —— 移动端礼包只发新用户，不进邀请人奖励）。
let inviteUID = '';
let inviteOffset = 0;
let inviteTotal = 0;

const INVITE_STAGES = [
  ['register', '注册'],
  ['desktop_login', '桌面'],
  ['active_7d', '活跃7天'],
  ['first_payment', '首付'],
];

function inviteStageTags(stages) {
  const st = stages || {};
  return INVITE_STAGES.map(([key, label]) => {
    const s = (st[key] || {}).status || '';
    if (s === 'completed') return tag('ok', label, label + '：已完成');
    if (s === 'risk_revoked') return tag('bad', label, label + '：风控撤销');
    if (s === 'not_eligible') return tag('mute', label, label + '：无资格');
    return tag('mute', label, label + '：未完成');
  }).join(' ');
}

function inviteDate(s) {
  // 上游给 ISO 时间（带时区）；列表只显示上海时区日期，与官网一致。
  const d = new Date(s);
  if (!s || Number.isNaN(d.getTime())) return '—';
  return d.toLocaleDateString('zh-CN', { timeZone: 'Asia/Shanghai' });
}

/* ── 邀请页：汇总 + 逐号绑定状态/邀请码/官方链接 ─────────────────── */
let invitesData = null;
let invitesAt = 0;
let invitesLoading = false;
// 邀请码/已邀进度不会随便变：前端缓存 5 分钟，切换视图不重复打上游；
// 手动「刷新」/补绑成功才强制重取（后端还有 60 秒缓存兜底）。
const INVITES_TTL = 5 * 60 * 1000;

async function loadInvites(force) {
  if (!force && invitesData && Date.now() - invitesAt < INVITES_TTL) {
    renderInvites();
    return;
  }
  if (invitesLoading) return;
  invitesLoading = true;
  $('invBody').innerHTML = '<tr><td colspan="7"><div class="empty">加载中…（逐号查询上游邀请码，约需数秒；60 秒内命中缓存）</div></td></tr>';
  try {
    invitesData = await api('invites' + (force ? '?force=1' : ''));
    invitesAt = Date.now();
    renderInvites();
  } catch (e) {
    $('invBody').innerHTML = '<tr><td colspan="7"><div class="empty">' + esc(e.message) + '</div></td></tr>';
  } finally {
    invitesLoading = false;
  }
}

function invRows() {
  const all = (invitesData && invitesData.accounts) || [];
  const f = $('invFilter') ? $('invFilter').value : 'all';
  return all.filter(a => {
    if (f === 'invited') return (a.registered_invitees || 0) > 0;
    if (f === 'no_invitee') return !(a.registered_invitees || 0);
    return true;
  });
}

const INV_SORT = {
  nick: a => (a.nickname || a.uid || '').toLowerCase(),
  code: a => a.code || '',
  invitees: a => Number(a.registered_invitees || 0),
  granted: a => Number(a.granted_points || 0),
  remaining: a => Number(a.remaining_reward_invitees || 0),
};

function renderInvites() {
  const s = (invitesData && invitesData.summary) || {};
  $('invNote').textContent = '共 ' + (s.accounts || 0) + ' 个号 · 有邀请码 ' + (s.with_code || 0) +
    ' · 已邀 ' + (s.invited_total || 0) + ' 人 · 已发 ' + fmtNum(s.granted_total || 0) + ' 分' +
    ' · 邀请只在注册时生效';
  $('invStats').innerHTML =
    usKpi(String(s.invited_total || 0), '已邀请人数', 'c-accent') +
    usKpi(fmtNum(s.granted_total || 0), '邀请已发积分', 'c-ok') +
    usKpi(String(s.slots_left || 0), '剩余奖励名额', 'c-soft') +
    usKpi(String(s.with_code || 0) + ' / ' + String(s.accounts || 0), '有邀请码 / 账号');
  const filtered = invRows();
  pgSig('inv', $('invFilter') ? $('invFilter').value : 'all');
  const rows = sortApply('inv', filtered, INV_SORT, 'invitees', -1);
  LAST.inv = rows;
  const page = pgApply('invBody', 'inv', rows);
  sortMark('invBody', 'inv');
  if (!rows.length) {
    $('invBody').innerHTML = '<tr><td colspan="7"><div class="empty">没有匹配的账号</div></td></tr>';
    return;
  }
  $('invBody').innerHTML = page.map(a => {
    const who = '<div class="nm">' + esc(a.nickname || a.uid) + '</div>' +
      '<div class="id">' + (a.phone ? esc(a.phone) + ' · ' : '') + esc(a.uid) + '</div>';
    const link = a.link
      ? '<div class="urlrow" style="gap:6px"><input readonly value="' + esc(a.link) + '" ' +
        'style="min-width:240px;max-width:360px;font-size:12px">' +
        '<button class="xs" data-copy="' + esc(a.link) + '">复制</button></div>'
      : '<span class="hint">—</span>';
    return '<tr>' +
      '<td>' + who + '</td>' +
      '<td>' + (a.code ? '<span class="mono">' + esc(a.code) + '</span>' : '<span class="hint">—</span>') + '</td>' +
      '<td class="num">' + (a.registered_invitees || 0) + '</td>' +
      '<td class="num">' + fmtNum(a.granted_points || 0) + '</td>' +
      '<td class="num">' + (a.remaining_reward_invitees != null ? a.remaining_reward_invitees : '—') + '</td>' +
      '<td>' + link + '</td>' +
      '<td class="c-acts"><button class="xs ghost" data-rec="' + esc(a.uid) + '">记录</button></td>' +
      '</tr>';
  }).join('');
}
PG_RENDER.inv = renderInvites;

// preferUID 指定要查看的邀请人（邀请页每行的「记录」按钮传当前账号）。
async function openInviteRecords(preferUID) {
  $('inviteVeil').classList.add('on');
  const sel = $('inviteWho');
  sel.innerHTML = '<option value="">加载中…</option>';
  $('inviteBody').innerHTML = '<tr><td colspan="6"><div class="empty">加载中…</div></td></tr>';
  try {
    const d = await api('invites');
    const rows = (d.accounts || []).filter(r => r.code);
    if (!rows.length) {
      sel.innerHTML = '<option value="">（池里没有可用邀请码）</option>';
      $('inviteBody').innerHTML = '<tr><td colspan="6"><div class="empty">池里没有可用邀请码：先把邀请人账号加进来</div></td></tr>';
      return;
    }
    // 指定了 uid 就用它；否则沿用上次选中的账号；没有就取第一个。
    const keep = preferUID || inviteUID;
    sel.innerHTML = rows.map(r =>
      '<option value="' + esc(r.uid) + '">' + esc(r.nickname || r.uid) +
      ' · 已邀 ' + (r.registered_invitees || 0) + ' 人</option>').join('');
    inviteUID = rows.some(r => r.uid === keep) ? keep : rows[0].uid;
    sel.value = inviteUID;
    inviteOffset = 0;
    await loadInviteRecords();
  } catch (e) {
    sel.innerHTML = '<option value="">（拉取失败）</option>';
    $('inviteBody').innerHTML = '<tr><td colspan="6"><div class="empty">' + esc(e.message) + '</div></td></tr>';
  }
}

async function loadInviteRecords() {
  if (!inviteUID) return;
  $('inviteBody').innerHTML = '<tr><td colspan="6"><div class="empty">加载中…</div></td></tr>';
  try {
    const d = await api('invite_records?uid=' + encodeURIComponent(inviteUID) + '&offset=' + inviteOffset);
    const items = d.items || [];
    inviteTotal = (d.paging && d.paging.total) || 0;
    if (!items.length) {
      $('inviteBody').innerHTML = '<tr><td colspan="6"><div class="empty"><div class="big">还没有邀请记录</div>' +
        '好友通过你的邀请链接注册后会出现在这里（任务完成后积分由系统自动发放）</div></td></tr>';
    } else {
      $('inviteBody').innerHTML = items.map(it => {
        const eligible = it.inviter_reward_eligible
          ? tag('ok', '计入名额', '在 20 位奖励名额内')
          : tag('mute', '超出名额', '仍可建立邀请关系，但不再给邀请人发奖励');
        return '<tr>' +
          '<td>' + esc(it.masked_user || '—') + '</td>' +
          '<td>' + esc(inviteDate(it.registered_at)) + '</td>' +
          '<td class="num">' + (it.active_days || 0) + '/3</td>' +
          '<td class="efs">' + inviteStageTags(it.stages) + '</td>' +
          '<td class="num">' + fmtNum(it.granted_points || 0) + '</td>' +
          '<td>' + eligible + '</td>' +
          '</tr>';
      }).join('');
    }
    const from = inviteTotal ? inviteOffset + 1 : 0;
    const to = Math.min(inviteOffset + 20, inviteTotal);
    $('invitePage').textContent = inviteTotal
      ? ('第 ' + from + '–' + to + ' 条 / 共 ' + inviteTotal + ' 条')
      : '共 0 条';
    $('btnInvitePrev').disabled = inviteOffset <= 0;
    $('btnInviteNext').disabled = inviteOffset + 20 >= inviteTotal;
  } catch (e) {
    $('inviteBody').innerHTML = '<tr><td colspan="6"><div class="empty">' + esc(e.message) + '</div></td></tr>';
    $('invitePage').textContent = '';
  }
}

/* ── 21 天打卡挑战（2026-winter） ──────────────────────────────────────
   全池概览：/panel/api/challenge（服务端 3 分钟缓存，逐号查社区接口）
   单号明细与动作：/panel/api/accounts/{uid}/challenge[/draw|/claim-rewards|/makeup|/checkin|/records]
   活动规则同意：无独立入口，打卡（单号/批量）时服务端自动同意（每号一次，永久有效）
   批量任务：/panel/api/challenge/task/{start,status,stop}（服务端串行队列，见 challenge_task.go）

   **列表默认读本地缓存，不再每次进页面都同步上游**：全池概览要逐号打 3 个社区接口
   （144 个号约 20~40 秒、且每次都留下上游请求痕迹）。现在：
     - 有本地缓存 → 直接渲染，note 显示「缓存 · HH:MM」
     - 没有缓存（首次） → 拉一次
     - 只有点「刷新」/ 批量任务结束后才强制同步 */
let chalData = null;
let chalAt = 0;
let chalLoading = false;
let chalUID = '';
const CHAL_CACHE_KEY = 'xhx.challenge.v1';

// chalCacheLoad / chalCacheSave 本地缓存全池概览（localStorage，刷新页面后仍可直接渲染）。
function chalCacheLoad() {
  if (chalData) return;
  try {
    const raw = localStorage.getItem(CHAL_CACHE_KEY);
    if (!raw) return;
    const v = JSON.parse(raw);
    if (!(v && v.data && v.at)) return;
    // 跨天缓存作废：缓存里的「今日已打卡」是昨天的状态，不能拿来当今天显示。
    const bjToday = new Date(Date.now() + 8 * 3600 * 1000).toISOString().slice(0, 10);
    if (v.data.today && v.data.today !== bjToday) return;
    chalData = v.data; chalAt = v.at;
  } catch (e) { /* 缓存损坏当没有 */ }
}
function chalCacheSave() {
  try {
    localStorage.setItem(CHAL_CACHE_KEY, JSON.stringify({ at: chalAt, data: chalData }));
  } catch (e) { /* 隐私模式 / 超配额：缓存失败不影响功能 */ }
}

async function loadChallenge(force) {
  chalCacheLoad();
  if (!force) {
    // 默认只用缓存：没有缓存才自动拉一次（首次进入）。
    if (chalData) { renderChallenge(); return; }
  }
  if (chalLoading) return;
  chalLoading = true;
  $('chalBody').innerHTML = '<tr><td colspan="9"><div class="empty">加载中…（逐号查询社区活动接口，约需数十秒）</div></td></tr>';
  try {
    chalData = await api('challenge' + (force ? '?force=1' : ''));
    chalAt = Date.now();
    chalCacheSave();
    renderChallenge();
  } catch (e) {
    $('chalBody').innerHTML = '<tr><td colspan="9"><div class="empty">' + esc(e.message) + '</div></td></tr>';
  } finally {
    chalLoading = false;
  }
}

// chalFilter 当前筛选（tabs 切换写入）。搜索词实时过滤昵称/手机号/UID。
let chalFilter = 'all';

function chalRows() {
  const all = (chalData && chalData.accounts) || [];
  const q = ($('chalQ') ? $('chalQ').value : '').trim().toLowerCase();
  return all.filter(a => {
    if (a.error) return false;
    if (q) {
      const hay = ((a.nickname || '') + ' ' + (a.phone || '') + ' ' + a.uid).toLowerCase();
      if (!hay.includes(q)) return false;
    }
    if (chalFilter === 'checked') return a.today_status === 'checked';
    if (chalFilter === 'pending') return a.today_status !== 'checked';
    if (chalFilter === 'reward') return (a.rewards_available || 0) > 0;
    if (chalFilter === 'draw') return !!(a.assets && a.assets.draw_count > 0);
    return true;
  });
}

// chalSetTab 切换筛选 tab 并重渲染（同时刷新计数徽标）。
function chalSetTab(f) {
  chalFilter = f;
  document.querySelectorAll('#chalTabs button').forEach(b => b.classList.toggle('on', b.dataset.f === f));
  if (PG.chal) PG.chal.page = 0;
  renderChallenge();
}

const CHAL_SORT = {
  nick: a => (a.nickname || a.uid || '').toLowerCase(),
  today: a => (a.today_status === 'checked' ? 1 : 0),
  days: a => (a.assets ? a.assets.total_checkin_days : 0),
  consec: a => (a.assets ? a.assets.current_cycle_consecutive_days : 0),
  draws: a => (a.assets ? a.assets.draw_count : 0),
  nuts: a => (a.assets ? a.assets.nut_balance : 0),
  rewards: a => (a.rewards_available || 0),
  lottery: a => a.last_lottery || '',
};

function chalTodayTag(st) {
  if (st === 'checked') return '<span class="today-dot ok" title="今日已完成有效打卡"><i></i>已打卡</span>';
  if (st === 'today') return '<span class="today-dot warn" title="今日还没完成指定案例"><i></i>待打卡</span>';
  return '<span class="today-dot off" title="今日任务未开放或日历未返回"><i></i>—</span>';
}

function chalRewardsCell(r) {
  const rws = r.rewards || [];
  if (!rws.length) return '<span class="hint">—</span>';
  if (r.rewards_available > 0) return tag('ok', '可领 ' + r.rewards_available, '有已达成的阶段奖励可领取');
  const claimed = rws.filter(x => x.claimed).length;
  if (claimed) return tag('mute', '已领 ' + claimed + '/' + rws.length, '阶段奖励领取进度');
  return '<span class="hint">未达标</span>';
}

function renderChallenge() {
  const s = (chalData && chalData.summary) || {};
  const accounts = (chalData && chalData.accounts) || [];
  const cacheAt = chalAt ? new Date(chalAt) : null;
  const hhmm = d => String(d.getHours()).padStart(2, '0') + ':' + String(d.getMinutes()).padStart(2, '0');
  $('chalNote').textContent = (cacheAt ? '缓存 ' + hhmm(cacheAt) + ' · ' : '') + '点「刷新」同步上游';
  $('chalNote').title = '活动 ' + ((chalData && chalData.activity) || '2026-winter') +
    (chalData && chalData.today ? ' · ' + chalData.today : '') +
    (cacheAt ? ' · 数据缓存于 ' + cacheAt.toLocaleString('zh-CN') : '');

  // 今日进度主卡：已打卡/总数 + 进度条
  const total = Number(s.accounts || 0);
  const done = Number(s.checked_today || 0);
  const pct = total > 0 ? Math.round(done / total * 100) : 0;
  const left = Math.max(0, total - done);
  $('chalProgress').innerHTML =
    '<div class="t">今日打卡进度</div>' +
    (total === 0
      ? '<div class="v">—</div><div class="s"><span>暂无账号数据，点「刷新」同步</span></div>'
      : '<div class="v">' + done + '<small> / ' + total + '</small></div>' +
        '<div class="pbar"><i style="width:' + pct + '%"></i></div>' +
        '<div class="s"><span>完成 <b>' + pct + '%</b></span>' +
          (left ? '<span>待打卡 <b style="color:var(--warn)">' + left + '</b></span>'
                : '<span style="color:var(--ok)">全部完成</span>') +
        '</div>');

  // 指标卡：抽奖次数 / 坚果 / 可领阶段奖 / 已领阶段奖
  $('chalStats').innerHTML =
    usKpi(String(s.draws_total || 0), '可用抽奖次数', 'c-accent', '每日打卡 +1 · 邀请 · 投稿') +
    usKpi(fmtNum(s.nuts_total || 0), '坚果合计', 'c-soft', '抽奖获得') +
    usKpi(String(s.rewards_available || 0), '可领阶段奖励', (s.rewards_available ? 'c-warn' : 'c-mute'), '3/7/14/21 天档位') +
    usKpi(String(s.rewards_claimed || 0), '已领阶段奖励', 'c-soft', '每档限领一次');

  // 阶段奖励档位：统计全池有多少号达到该档（total_checkin_days >= days）
  const pub = (chalData && chalData.public_rewards) || [];
  const daysList = accounts.map(a => (a.assets ? (a.assets.total_checkin_days || 0) : 0));
  $('chalStages').innerHTML = pub.map(rw => {
    const reached = daysList.filter(d => d >= rw.days).length;
    const doneN = accounts.filter(a => (a.rewards || []).some(x => x.id === rw.id && x.claimed)).length;
    const cls = doneN > 0 ? 'done' : (reached > 0 ? 'reached' : '');
    return '<div class="chal-stage ' + cls + '" title="累计打卡满 ' + rw.days + ' 天可领（每档限领一次，不要求连续）">' +
      '<div class="d">' + rw.days + '<small>天</small></div>' +
      '<div><div class="n">' + esc(rw.prize_name) + '</div>' +
      '<div class="m">' + (reached ? '<b>' + reached + '</b> 个号已达' : '暂无账号达到') +
      (doneN ? ' · 已领 ' + doneN : '') + (rw.sold_out ? ' · 已领完' : '') + '</div></div></div>';
  }).join('');

  // 筛选 tab 计数
  const cnt = {
    all: accounts.filter(a => !a.error).length,
    pending: accounts.filter(a => !a.error && a.today_status !== 'checked').length,
    checked: accounts.filter(a => !a.error && a.today_status === 'checked').length,
    reward: accounts.filter(a => !a.error && (a.rewards_available || 0) > 0).length,
    draw: accounts.filter(a => !a.error && a.assets && a.assets.draw_count > 0).length,
  };
  $('chalCntAll').textContent = cnt.all;
  $('chalCntPending').textContent = cnt.pending;
  $('chalCntChecked').textContent = cnt.checked;
  $('chalCntReward').textContent = cnt.reward;
  $('chalCntDraw').textContent = cnt.draw;
  document.querySelectorAll('#chalTabs button').forEach(b => b.classList.toggle('on', b.dataset.f === chalFilter));

  const filtered = chalRows();
  pgSig('chal', chalFilter + '|' + ($('chalQ') ? $('chalQ').value : ''));
  const rows = sortApply('chal', filtered, CHAL_SORT, 'today', -1);
  LAST.chal = rows;
  const page = pgApply('chalBody', 'chal', rows);
  sortMark('chalBody', 'chal');
  if (!rows.length) {
    // 搜索词在当前 tab 无结果时，提示其他 tab 的匹配数并给一键清除（避免误以为"没这个号"）。
    const q = ($('chalQ') ? $('chalQ').value : '').trim().toLowerCase();
    let hint = '没有匹配的账号（换个筛选或搜索词）';
    if (q) {
      const inAll = accounts.filter(a => !a.error &&
        ((a.nickname || '') + ' ' + (a.phone || '') + ' ' + a.uid).toLowerCase().includes(q));
      if (inAll.length) {
        hint = '当前「' + ({ all: '全部', pending: '待打卡', checked: '已打卡', reward: '可领奖励', draw: '有抽奖' }[chalFilter] || chalFilter) +
          '」下无匹配；全部账号中有 <b>' + inAll.length + '</b> 个匹配。';
      }
    }
    $('chalBody').innerHTML = '<tr><td colspan="9"><div class="empty">' +
      (accounts.length ? hint + '<div style="margin-top:10px">' +
        '<button class="xs" data-chalreset="1">清除筛选与搜索</button></div>'
        : '还没有账号数据，点「刷新」同步') + '</div></td></tr>';
    return;
  }
  $('chalBody').innerHTML = page.map(a => {
    const who = '<div class="nm">' + esc(a.nickname || a.uid) + '</div>' +
      '<div class="id">' + (a.phone ? esc(a.phone) + ' · ' : '') + esc(a.uid) + '</div>';
    const as = a.assets || {};
    const days = as.total_checkin_days || 0;
    const consec = as.current_cycle_consecutive_days || 0;
    const draws = as.draw_count || 0;
    const nuts = as.nut_balance || 0;
    const pct = Math.min(100, Math.round(days / 21 * 100));
    const acts = [];
    if (a.today_status !== 'checked') {
      acts.push('<button class="xs act-primary" data-ca="checkin" data-u="' + esc(a.uid) +
        '" title="服务端完成今日打卡（首次自动同意规则）：发今日案例 prompt 生成一次">打卡</button>');
    }
    if (draws > 0) acts.push('<button class="xs" data-ca="draw" data-u="' + esc(a.uid) + '" title="消耗 1 次机会抽奖">抽奖' + (draws > 1 ? ' ×' + draws : '') + '</button>');
    if ((a.rewards_available || 0) > 0) acts.push('<button class="xs" data-ca="claim" data-u="' + esc(a.uid) + '" title="领取已达成的阶段奖励">领奖</button>');
    acts.push('<button class="xs ghost" data-ca="detail" data-u="' + esc(a.uid) + '" title="日历 / 阶段奖励 / 抽奖与奖励记录">详情</button>');
    return '<tr' + (a.today_status === 'checked' ? ' class="chal-done"' : '') + '>' +
      '<td>' + who + '</td>' +
      '<td>' + chalTodayTag(a.today_status) + '</td>' +
      '<td class="days-cell" title="累计 ' + days + ' / 21 天">' +
        '<div class="n">' + days + ' / 21</div>' +
        '<div class="bar"><i style="width:' + pct + '%"></i></div></td>' +
      '<td class="num">' + consec + '</td>' +
      '<td class="num">' + draws + '</td>' +
      '<td class="num">' + fmtNum(nuts) + '</td>' +
      '<td>' + chalRewardsCell(a) + '</td>' +
      '<td>' + (a.last_lottery ? esc(a.last_lottery) : '<span class="hint">—</span>') + '</td>' +
      '<td class="c-acts">' + acts.join(' ') + '</td>' +
      '</tr>';
  }).join('');
}
PG_RENDER.chal = renderChallenge;

/* ── 打卡挑战 · 奖励汇总（全池抽奖 + 阶段奖励台账）────────────────────
   数据来自 GET challenge/rewards（服务端并发拉全池 lottery-records + reward-orders，
   3 分钟缓存 + 前端 localStorage 缓存）。与账号列表共用「刷新」按钮与缓存时间。 */
let chalRwData = null, chalRwAt = 0, chalRwLoading = false, chalRwFilter = 'all', chalRwSub = 'list';
const CHAL_RW_CACHE_KEY = 'xhx.challenge.rewards.v1';

function chalRwCacheLoad() {
  try {
    const raw = localStorage.getItem(CHAL_RW_CACHE_KEY);
    if (!raw) return;
    const v = JSON.parse(raw);
    if (!(v && v.data && v.at)) return;
    const bjToday = new Date(Date.now() + 8 * 3600 * 1000).toISOString().slice(0, 10);
    if (v.data.today && v.data.today !== bjToday) return;
    chalRwData = v.data; chalRwAt = v.at;
  } catch (e) { /* 缓存损坏当没有 */ }
}
function chalRwCacheSave() {
  try { localStorage.setItem(CHAL_RW_CACHE_KEY, JSON.stringify({ at: chalRwAt, data: chalRwData })); } catch (e) {}
}
async function loadChallengeRewards(force) {
  chalRwCacheLoad();
  if (!force && chalRwData) { renderChallengeRewards(); return; }
  if (chalRwLoading) return;
  chalRwLoading = true;
  $('chalRwBody').innerHTML = '<tr><td colspan="6"><div class="empty">加载中…（逐号拉取抽奖记录与奖励单，约需数十秒）</div></td></tr>';
  try {
    chalRwData = await api('challenge/rewards' + (force ? '?force=1' : ''));
    chalRwAt = Date.now();
    chalRwCacheSave();
    renderChallengeRewards();
  } catch (e) {
    $('chalRwBody').innerHTML = '<tr><td colspan="6"><div class="empty">' + esc(e.message) + '</div></td></tr>';
  } finally { chalRwLoading = false; }
}

// chalRwSetSub 切换二级页签（账号列表 / 奖励汇总）
function chalRwSetSub(sub) {
  chalRwSub = sub;
  document.querySelectorAll('#chalSubTabs button').forEach(b => b.classList.toggle('on', b.dataset.sub === sub));
  $('chalPaneList').hidden = sub !== 'list';
  $('chalPaneRewards').hidden = sub !== 'rewards';
  $('chalPaneShop').hidden = sub !== 'shop';
  if (sub === 'rewards') loadChallengeRewards(false);
  if (sub === 'shop') { loadChallengeShop(false); shopTaskPoll(); }
}

// 奖品类型标签
function chalPrizeTypeTag(t) {
  if (t === 'nut') return tag('ok', '坚果');
  if (t === 'virtual' || t === 'coupon') return tag('free', '虚拟券');
  if (t === 'physical') return tag('warn', '实物');
  return t ? tag('mute', t) : '<span class="hint">—</span>';
}
// 来源标签
function chalSourceTag(s, label) {
  const lb = label || ({ lottery: '抽奖获得', checkin: '阶段奖励', stage: '阶段奖励', shop: '商店兑换' }[s] || s || '—');
  return s === 'lottery' ? tag('ok', lb) : tag('free', lb);
}
// 金额/数量文本（坚果数量）
function chalNutCount(name) {
  const m = /[×x]\s*(\d+)/.exec(name || '');
  return m ? Number(m[1]) : 0;
}
function fmtChalTime(iso) {
  if (!iso) return '—';
  const t = Date.parse(iso);
  if (!t) return String(iso).replace('T', ' ').slice(0, 16);
  const d = new Date(t);
  const p = n => String(n).padStart(2, '0');
  return (d.getMonth() + 1 + '-' + p(d.getDate()) + ' ' + p(d.getHours()) + ':' + p(d.getMinutes()));
}

const CHAL_RW_SORT = {
  prize: a => (a.prize_name || '').toLowerCase(),
  type: a => a.prize_type || '',
  source: a => a.source || '',
  account: a => ((a.nickname || '') + ' ' + a.uid).toLowerCase(),
  time: a => a.obtained_at || '',
  code: a => (a.redeem_code || a.logistics_no || ''),
};

function chalRwRows() {
  const d = chalRwData || {};
  const items = d.items || [];
  const q = ($('chalRwQ') ? $('chalRwQ').value : '').trim().toLowerCase();
  return items.filter(it => {
    if (q) {
      const hay = ((it.prize_name || '') + ' ' + (it.nickname || '') + ' ' + it.uid + ' ' +
        (it.phone || '') + ' ' + (it.redeem_code || '') + ' ' + (it.prize_code || '')).toLowerCase();
      if (!hay.includes(q)) return false;
    }
    if (chalRwFilter === 'lottery') return it.source === 'lottery';
    if (chalRwFilter === 'stage') return it.source_label === '阶段奖励' || ['stage', 'checkin', 'stage_reward', 'checkin_reward'].includes(it.source);
    if (chalRwFilter === 'virtual') return it.prize_type === 'virtual' || it.prize_type === 'coupon';
    if (chalRwFilter === 'physical') return it.prize_type === 'physical';
    return true;
  });
}

function renderChallengeRewards() {
  const d = chalRwData || {};
  const s = d.summary || {};
  const items = d.items || [];
  const prizes = d.prizes || [];
  const cacheAt = chalRwAt ? new Date(chalRwAt) : null;
  const hhmm = dt => String(dt.getHours()).padStart(2, '0') + ':' + String(dt.getMinutes()).padStart(2, '0');
  const cntEl = $('chalSubRewardsCnt');
  if (cntEl) cntEl.textContent = items.length;
  if ($('chalNote')) $('chalNote').textContent = (cacheAt ? '缓存 ' + hhmm(cacheAt) + ' · ' : '') + '点「刷新」同步上游';

  // 主卡：奖励总数 + 来源构成
  const lt = s.lottery_count || 0, stg = s.stage_count || 0, tot = Math.max(1, lt + stg);
  $('chalRwProgress').innerHTML =
    '<div class="t">全池奖励台账（抽奖 + 阶段奖励）</div>' +
    '<div class="v">' + (items.length || 0) + '<small> 条记录 · ' + (s.accounts_with || 0) + ' 个账号</small></div>' +
    '<div class="pbar"><i style="width:' + Math.round(lt / tot * 100) + '%"></i></div>' +
    '<div class="s"><span>抽奖 <b>' + lt + '</b></span><span>阶段奖励 <b>' + stg + '</b></span>' +
      '<span>虚拟券 <b>' + (s.redeem_left || 0) + ' 张可用</b></span>' +
      (d.errors && Object.keys(d.errors).length ? '<span style="color:var(--warn)" title="' +
        esc('整号拉取失败（明细里没有这些号的数据）：' + Object.keys(d.errors).map(u => {
          const a = ((chalData && chalData.accounts) || []).find(x => x.uid === u);
          return (a && a.nickname ? a.nickname + '(' + u + ')' : u);
        }).join('、')) + '">拉取失败 ' + Object.keys(d.errors).length + ' 号</span>' : '') +
      (d.partials && Object.keys(d.partials).length ? '<span style="color:var(--ink-3)" title="奖励单缺失、已用抽奖记录兜底（无兑换码/物流）">奖励单缺失 ' + Object.keys(d.partials).length + ' 号</span>' : '') +
    '</div>';

  // 指标卡
  $('chalRwStats').innerHTML =
    usKpi(String(lt), '抽奖所得', 'c-accent', '转盘抽奖记录') +
    usKpi(String(stg), '阶段奖励', 'c-soft', '3/7/14/21 天档位') +
    usKpi(fmtNum(s.nut_total || 0), '坚果合计', 'c-soft', '按奖品数量汇总') +
    usKpi(String(s.virtual_count || 0), '虚拟券', (s.redeem_left ? 'c-warn' : 'c-soft'), (s.redeem_left || 0) + ' 张未过期');

  // 奖品聚合卡（按奖品）：显示出现次数 + 账号数 + 坚果数
  $('chalRwPrizes').innerHTML = prizes.map(p => {
    const nut = p.nut_total ? ' · ' + fmtNum(p.nut_total) + ' 坚果' : '';
    const src = (p.lottery_count ? '抽奖 ' + p.lottery_count : '') + (p.stage_count ? (p.lottery_count ? ' · ' : '') + '阶段 ' + p.stage_count : '');
    return '<div class="chal-prize" title="' + esc(p.prize_name + ' · ' + (src || '—') + ' · 最近 ' + fmtChalTime(p.last_at)) + '">' +
      (p.image_url ? '<img src="' + esc(p.image_url) + '" alt="" loading="lazy" data-prize-img="1">'
        : '<span class="ph">' + esc((p.prize_name || '?').slice(0, 1)) + '</span>') +
      '<div style="min-width:0"><div class="n">' + esc(p.prize_name) + '</div>' +
      '<div class="m"><b>×' + p.count + '</b><span>' + p.accounts + ' 个号</span>' +
      (src ? '<span class="sub">' + esc(src) + '</span>' : '') + (nut ? '<span class="sub">' + esc(nut) + '</span>' : '') + '</div></div></div>';
  }).join('') || '<div class="empty" style="grid-column:1/-1">暂无奖品记录</div>';

  // 筛选 counting
  const cnt = {
    all: items.length,
    lottery: items.filter(i => i.source === 'lottery').length,
    stage: items.filter(i => i.source_label === '阶段奖励' || ['stage', 'checkin', 'stage_reward', 'checkin_reward'].includes(i.source)).length,
    virtual: items.filter(i => i.prize_type === 'virtual' || i.prize_type === 'coupon').length,
    physical: items.filter(i => i.prize_type === 'physical').length,
  };
  $('chalRwCntAll').textContent = cnt.all;
  $('chalRwCntLottery').textContent = cnt.lottery;
  $('chalRwCntStage').textContent = cnt.stage;
  $('chalRwCntVirtual').textContent = cnt.virtual;
  $('chalRwCntPhysical').textContent = cnt.physical;
  document.querySelectorAll('#chalRwTabs button').forEach(b => b.classList.toggle('on', b.dataset.rf === chalRwFilter));

  const filtered = chalRwRows();
  // chalRw 表格用固定布局，排序字段与 CHAL_RW_SORT 对应
  pgSig('chalRw', chalRwFilter + '|' + ($('chalRwQ') ? $('chalRwQ').value : ''));
  const rows = sortApply('chalRw', filtered, CHAL_RW_SORT, 'time', -1);
  LAST.chalRw = rows;
  const page = pgApply('chalRwBody', 'chalRw', rows);
  sortMark('chalRwBody', 'chalRw');
  if (!rows.length) {
    const q = ($('chalRwQ') ? $('chalRwQ').value : '').trim();
    $('chalRwBody').innerHTML = '<tr><td colspan="6"><div class="empty">' +
      (items.length ? '没有匹配的奖励记录（换个筛选或搜索词）' : '还没有奖励记录（抽奖或达成阶段奖励后会出现在这里）') +
      (q || chalRwFilter !== 'all' ? '<div style="margin-top:10px"><button class="xs" data-rwreset="1">清除筛选与搜索</button></div>' : '') +
      '</div></td></tr>';
    return;
  }
  const now = Date.now();
  $('chalRwBody').innerHTML = page.map(it => {
    const exp = it.redeem_expire_at && Date.parse(it.redeem_expire_at) < now;
    let codeCell = '';
    if (it.redeem_code) {
      codeCell = '<span class="code' + (exp ? ' exp' : '') + '">' + esc(it.redeem_code) +
        '<button data-copy="' + esc(it.redeem_code) + '" title="复制兑换码">复制</button></span>' +
        (it.redeem_expire_at ? '<div class="sub' + (exp ? ' exp' : '') + '">' +
          (exp ? '已过期 ' : '有效至 ') + fmtChalTime(it.redeem_expire_at) + '</div>' : '');
    } else if (it.logistics_no) {
      codeCell = '<span class="code">' + esc(it.logistics_no) + '</span>' +
        (it.logistics_company ? '<div class="sub">' + esc(it.logistics_company) + '</div>' : '');
    } else if (it.prize_type === 'physical') {
      codeCell = it.address_filled ? '<span class="sub">已填收货地址</span>' : '<span class="sub" style="color:var(--warn)">未填收货地址</span>';
    } else {
      codeCell = '<span class="hint">—</span>';
    }
    return '<tr>' +
      '<td><div class="pn">' + esc(it.prize_name || '—') + '</div>' +
        (it.days ? '<div class="sub">满 ' + it.days + ' 天档</div>' : '') + '</td>' +
      '<td>' + chalPrizeTypeTag(it.prize_type) + '</td>' +
      '<td>' + chalSourceTag(it.source, it.source_label) + '</td>' +
      '<td><div class="nm">' + esc(it.nickname || it.uid) + '</div><div class="id">' + esc(it.uid) + '</div></td>' +
      '<td class="tm">' + esc(fmtChalTime(it.obtained_at)) + '</td>' +
      '<td>' + codeCell + '</td>' +
      '</tr>';
  }).join('');
}
PG_RENDER.chalRw = renderChallengeRewards;

/* ── 打卡挑战 · 兑换商店（坚果兑换商品）────────────────────────────────
   数据：GET challenge/shop（服务端并发拉全池 /shop/items，含每号 item_status，3 分钟缓存）。
   兑换：单号 POST accounts/{uid}/challenge/shop/exchange；批量 POST challenge/shop/task/start，
   复用 /challenge/task/status 轮询（action=shop:<item_code>）。 */
let shopData = null, shopAt = 0, shopLoading = false, shopSub = 'list';
let shopPick = null; // 当前选号弹窗的商品（含 UI 状态）
let shopTimer = null, shopJobSnap = null;
const SHOP_CACHE_KEY = 'xhx.challenge.shop.v1';

function shopCacheLoad() {
  try {
    const raw = localStorage.getItem(SHOP_CACHE_KEY);
    if (!raw) return;
    const v = JSON.parse(raw);
    if (!(v && v.data && v.at)) return;
    const bjToday = new Date(Date.now() + 8 * 3600 * 1000).toISOString().slice(0, 10);
    if (v.data.today && v.data.today !== bjToday) return;
    shopData = v.data; shopAt = v.at;
  } catch (e) { /* 缓存损坏当没有 */ }
}
function shopCacheSave() {
  try { localStorage.setItem(SHOP_CACHE_KEY, JSON.stringify({ at: shopAt, data: shopData })); } catch (e) {}
}
async function loadChallengeShop(force) {
  shopCacheLoad();
  if (!force && shopData) { renderChallengeShop(); return; }
  if (shopLoading) return;
  shopLoading = true;
  $('chalShopGrid').innerHTML = '<div class="empty" style="grid-column:1/-1">加载中…（逐号拉取商品可兑换状态，约需数十秒）</div>';
  try {
    shopData = await api('challenge/shop' + (force ? '?force=1' : ''));
    shopAt = Date.now();
    shopCacheSave();
    renderChallengeShop();
  } catch (e) {
    $('chalShopGrid').innerHTML = '<div class="empty" style="grid-column:1/-1">' + esc(e.message) + '</div>';
  } finally { shopLoading = false; }
}

// shopItemStatusLabel 商品 item_status → 中文标签
function shopItemStatusLabel(st) {
  return ({ available: '可兑换', insufficient_nuts: '坚果不足', limit_reached: '已达上限', sold_out: '已售罄', login_required: '未登录', ended: '已结束' }[st] || st || '—');
}

function renderChallengeShop() {
  const d = shopData || {};
  const items = d.items || [];
  const cacheAt = shopAt ? new Date(shopAt) : null;
  const hhmm = dt => String(dt.getHours()).padStart(2, '0') + ':' + String(dt.getMinutes()).padStart(2, '0');
  const nt = $('chalShopNote');
  if (nt) nt.textContent = (cacheAt ? '缓存 ' + hhmm(cacheAt) + ' · ' : '') + '点「刷新」同步上游';
  $('chalShopErr').textContent = d.ok === false ? ('加载失败：' + (d.error || '')) : '';
  $('chalShopNuts').innerHTML = '全池坚果合计 <b>' + fmtNum(d.nuts_total || 0) + '</b>' + (d.accounts ? ' · ' + d.accounts + ' 个号' : '');
  if (!items.length) {
    $('chalShopGrid').innerHTML = '<div class="empty" style="grid-column:1/-1">' +
      (d.ok === false ? esc(d.error || '加载失败') : '暂无商品数据，点「刷新」同步') + '</div>';
    return;
  }
  $('chalShopGrid').innerHTML = items.map(it => {
    const avail = it.available_accounts || 0;
    const off = it.stock_remaining <= 0 || it.item_status === 'sold_out' || it.item_status === 'ended' || avail <= 0;
    const cat = it.category_label || it.category || '';
    const ptype = it.good_type === 'physical' ? '实物' : '虚拟';
    const m = '<div class="m"><b>' + it.nut_price + ' 坚果</b><span>' + esc(cat) + '</span><span>限 ' + it.per_user_limit + ' 次/号</span><span>库存 ' + fmtNum(it.stock_remaining) + '</span><span>' + ptype + '</span></div>';
    return '<div class="chal-shop-item' + (off && it.item_status !== 'available' ? ' off' : '') + '">' +
      '<div class="row1">' +
      (it.image_url ? '<img src="' + esc(it.image_url) + '" alt="" loading="lazy" data-prize-img="1">' : '<span class="ph">' + esc((it.name || '?').slice(0, 1)) + '</span>') +
      '<div style="min-width:0"><div class="n" title="' + esc(it.name + ' · ' + (it.item_code || '')) + '">' + esc(it.name) + '</div>' + m + '</div>' +
      '</div>' +
      '<div class="row2"><span class="okn' + (avail ? '' : ' zero') + '">可兑换 <b>' + avail + '</b> 个号' +
      (avail < (d.accounts || 0) ? '<span class="hint">（其余坚果不足 / 已达上限 / 售罄）</span>' : '') + '</span>' +
      (avail > 0
        ? '<button class="xs act-primary" data-shop-buy="' + esc(it.item_code) + '">选择账号兑换</button>'
        : '<button class="xs" disabled>暂无可兑换账号</button>') +
      '</div></div>';
  }).join('');

  // 如果商店弹窗开着且选号列表显示的商品还在，刷新其数据
  if (shopPick && $('shopVeil').classList.contains('on')) renderShopPick();
}

/* 选号弹窗：列出该商品逐号状态，可勾选可兑换账号、选每号次数 */
function openShopPick(code) {
  const d = shopData || {};
  const it = (d.items || []).find(x => x.item_code === code);
  if (!it) { toast('商品不存在', 'err'); return; }
  shopPick = {
    item: it,
    qty: 1,
    selected: new Set((it.accounts || []).filter(r => r.item_status === 'available' && r.nut_balance >= it.nut_price).map(r => r.uid)),
  };
  $('shopDlgName').textContent = it.name;
  $('shopDlgSub').textContent = it.item_code + ' · ' + (it.category_label || it.category || '') + ' · ' + it.nut_price + ' 坚果/次 · 每号限 ' + it.per_user_limit + ' 次 · 库存 ' + it.stock_remaining;
  // 数量下拉 1..min(per_user_limit, 10)
  const maxQ = Math.min(Number(it.per_user_limit) || 1, 10);
  let opt = '';
  for (let q = 1; q <= maxQ; q++) opt += '<option value="' + q + '">' + q + '</option>';
  $('shopQty').innerHTML = opt;
  $('shopQty').value = '1';
  $('shopQtyHint').textContent = '每号最多 ' + maxQ + ' 次（= 每人限购）';
  $('shopVeil').classList.add('on');
  renderShopPick();
}

function renderShopPick() {
  const sp = shopPick;
  if (!sp) return;
  const it = sp.item;
  const rows = (it.accounts || []);
  const qty = sp.qty;
  const payable = rows.filter(r => sp.selected.has(r.uid)).length;
  $('shopDlgOrder').innerHTML = '单价 <b>' + it.nut_price + '</b> 坚果 × 每号 <b>' + qty + '</b> 次 · 已选 <b>' + payable + '</b> 个号 · 预计消耗 <b>' + fmtNum(payable * qty * it.nut_price) + '</b> 坚果';
  $('shopSelCount').textContent = '已选 ' + payable + ' / ' + rows.length + ' 个号';
  $('shopAcctList').innerHTML = rows.map(r => {
    const can = r.item_status === 'available' && r.nut_balance >= it.nut_price;
    const on = sp.selected.has(r.uid);
    const stTxt = r.item_status === 'available'
      ? (r.nut_balance >= it.nut_price ? '可兑换' : '坚果不足')
      : shopItemStatusLabel(r.item_status);
    return '<label class="shop-acct' + (can ? '' : ' dis') + '" title="' + esc(r.nickname + ' · ' + r.uid + ' · 坚果 ' + r.nut_balance + (r.error ? ' · ' + r.error : '')) + '">' +
      '<input type="checkbox" data-shop-uid="' + esc(r.uid) + '"' + (on ? ' checked' : '') + (can ? '' : ' disabled') + '>' +
      '<span class="who">' + esc(r.nickname || r.uid) + '<small>' + esc(r.uid) + '</small></span>' +
      '<span class="st ' + (can ? 'ok' : 'no') + '">' + esc(stTxt) + ' · 坚果 ' + fmtNum(r.nut_balance) + '</span>' +
      '</label>';
  }).join('') || '<div class="empty">没有账号数据</div>';
  // 提示：已选账号里坚果是否够（按剩次数）
  $('shopDlgPay').innerHTML = payable
    ? '将兑换 <b>' + payable * qty + '</b> 次 · 消耗 <b>' + fmtNum(payable * qty * it.nut_price) + '</b> 坚果'
    : '<span class="warn">请先勾选要兑换的账号</span>';
  const goBtn = $('btnShopGo');
  goBtn.disabled = payable === 0;
  goBtn.textContent = payable > 1 ? '批量兑换 ' + payable + ' 个号' : '确认兑换';
}

async function shopConfirm() {
  const sp = shopPick;
  if (!sp) return;
  const uids = [...sp.selected];
  if (!uids.length) return;
  const it = sp.item;
  const qty = sp.qty;
  const tip = '确认兑换「' + it.name + '」？\n\n' + uids.length + ' 个账号 × 每号 ' + qty + ' 次 = ' + (uids.length * qty) + ' 次\n预计消耗 ' + fmtNum(uids.length * qty * it.nut_price) + ' 坚果（兑换后不可撤销）';
  if (!confirm(tip)) return;
  const btn = $('btnShopGo');
  btn.disabled = true;
  try {
    if (uids.length === 1) {
      // 单号：直接走单号接口（支持 quantity）
      const r = await api('accounts/' + encodeURIComponent(uids[0]) + '/challenge/shop/exchange', {
        method: 'POST', body: JSON.stringify({ item_code: it.item_code, quantity: qty }),
      });
      if (r.ok) {
        toast('兑换成功 ' + (r.exchanged || 0) + ' 次（订单 ' + ((r.orders || []).join(', ') || '—') + '）', 'ok');
        $('shopVeil').classList.remove('on');
        shopPick = null;
      } else {
        toast('兑换失败：' + (r.error || '未知'), 'err');
      }
      await loadChallengeShop(true);
      renderShopPick();
    } else {
      // 批量：启动后台串行任务，进度看商店页顶部进度条
      const r = await api('challenge/shop/task/start', {
        method: 'POST', body: JSON.stringify({ item_code: it.item_code, quantity: qty, uids }),
      });
      const job = r.job || {};
      $('shopVeil').classList.remove('on');
      shopPick = null;
      if (!String(job.action || '').startsWith('shop:')) {
        // 已有其它批量任务（打卡/抽奖）在跑：不启动兑换，提示稍后再试
        toast('已有批量任务在运行（' + (job.action || '') + ' ' + (job.done || 0) + '/' + (job.total || 0) + '），请先等它结束', 'err');
        return;
      }
      if (!job.total) {
        toast('没有可兑换的账号（快照已更新，请重试）', 'err');
        await loadChallengeShop(true);
        return;
      }
      shopJobSnap = job;
      renderShopBar(job);
      shopTaskStartPoll();
      toast('已开始批量兑换「' + it.name + '」：' + job.total + ' 个号', 'ok');
    }
  } catch (e) { toast(e.message, 'err'); }
  finally { if (btn) btn.disabled = false; }
}

/* 批量兑换进度条（复用 /challenge/task/status 轮询） */
function renderShopBar(job) {
  const bar = $('shopBar');
  if (!bar) return;
  if (!job || (!job.running && !job.ended_at)) {
    bar.hidden = true;
    return;
  }
  bar.hidden = false;
  const total = Number(job.total || 0), done = Number(job.done || 0);
  const ok = Number(job.ok || 0), failed = Number(job.failed || 0), skipped = Number(job.skipped || 0);
  const pct = total > 0 ? Math.min(100, Math.round(done / total * 100)) : (job.running ? 0 : 100);
  $('shopFill').style.width = pct + '%';
  bar.classList.toggle('done', !job.running && !job.aborted);
  bar.classList.toggle('err', !job.running && !!job.aborted);
  const label = String(job.action || '').replace('shop:', '');
  let txt;
  if (job.running) {
    const cur = job.current ? String(job.current).split(' · ')[0] : '';
    txt = '正在批量兑换 ' + esc(label) + ' <b>' + esc(cur || '…') + '</b>';
    if (job.last) txt += ' · ' + esc(job.last);
  } else if (job.aborted) {
    txt = '已中止：' + esc(job.aborted);
  } else {
    txt = '批量兑换完成' + (job.last ? ' · ' + esc(job.last) : '');
  }
  $('shopBarTxt').innerHTML = txt;
  $('shopNum').innerHTML = done + ' / ' + total +
    (ok ? ' <span class="s">成功 ' + ok + '</span>' : '') +
    (skipped ? ' <span class="s">跳过 ' + skipped + '</span>' : '') +
    (failed ? ' <span class="f">失败 ' + failed + '</span>' : '');
  const pace = $('shopPace');
  if (pace) pace.textContent = '串行 · 间隔 ' + (job.gap_min_sec || 0) + '~' + (job.gap_max_sec || 0) + 's';
  $('btnShopStop').hidden = !job.running;
}

async function shopTaskPoll() {
  let d;
  try { d = await api('challenge/task/status'); } catch (e) { return null; }
  const job = d.job || {};
  if (!String(job.action || '').startsWith('shop:')) {
    // 非商店任务：交给 chal 模块渲染，停掉自己的轮询
    if (shopTimer) { clearInterval(shopTimer); shopTimer = null; }
    renderShopBar(null);
    return job;
  }
  const wasRunning = !!(shopJobSnap && shopJobSnap.running);
  shopJobSnap = job;
  renderShopBar(job);
  if (!job.running && wasRunning) {
    if (shopTimer) { clearInterval(shopTimer); shopTimer = null; }
    if (String(job.action || '').startsWith('shop:')) {
      toast('批量兑换结束：成功 ' + (job.ok || 0) + ' · 跳过 ' + (job.skipped || 0) + ' · 失败 ' + (job.failed || 0) +
        (job.aborted ? '（已中止）' : ''), job.aborted || job.failed ? 'err' : 'ok');
      loadChallengeShop(true);
      loadChallenge(true);
      if (chalRwSub === 'rewards') loadChallengeRewards(true);
    }
  }
  return job;
}
function shopTaskStartPoll() {
  if (chalTimer) { clearInterval(chalTimer); chalTimer = null; }
  if (!shopTimer) shopTimer = setInterval(shopTaskPoll, 1000);
}

async function shopTaskStop() {
  try {
    const d = await api('challenge/task/stop', { method: 'POST', body: '{}' });
    renderShopBar(d.job || {});
  } catch (e) { toast(e.message, 'err'); }
}
// CSP 禁止内联 onerror：奖品图加载失败时在事件委托里替换为字母占位块
document.addEventListener('error', ev => {
  const img = ev.target;
  if (img && img.tagName === 'IMG' && img.dataset && img.dataset.prizeImg) {
    const ph = document.createElement('span');
    ph.className = 'ph';
    ph.textContent = (img.alt || '?').slice(0, 1) || '?';
    if (img.parentNode) img.parentNode.replaceChild(ph, img);
  }
}, true);

// openChallengeDetail 单号详情：汇总 chips + 本周日历 + 阶段奖励 + 抽奖/奖励记录
async function openChallengeDetail(uid) {
  chalUID = uid;
  const row = ((chalData && chalData.accounts) || []).find(a => a.uid === uid);
  $('chalWho').textContent = row ? (row.nickname || uid) : uid;
  $('chalWhoSub').textContent = row ? ((row.phone ? row.phone + ' · ' : '') + uid) : uid;
  $('btnChalDetailCheckin').hidden = true;
  $('btnChalDetailDraw').hidden = true;
  $('chalStubbornBox').hidden = true; // 普通详情：不展示顽固失败列表
  $('chalSummary').innerHTML = '<div class="empty" style="padding:16px">加载中…</div>';
  $('chalCal').innerHTML = ''; $('chalRewards').innerHTML = ''; $('chalCalHint').textContent = '';
  $('chalLottHint').textContent = '';
  $('chalLottBody').innerHTML = '<tr><td colspan="2"><div class="empty">加载中…</div></td></tr>';
  $('chalOrdersBody').innerHTML = '<tr><td colspan="3"><div class="empty">加载中…</div></td></tr>';
  $('chalVeil').classList.add('on');
  try {
    const d = await api('accounts/' + encodeURIComponent(uid) + '/challenge');
    if (chalUID !== uid) return;
    renderChallengeDetail(uid, d);
  } catch (e) {
    $('chalSummary').innerHTML = '<div class="empty">' + esc(e.message) + '</div>';
  }
}

function renderChallengeDetail(uid, d) {
  const as = d.assets || {};
  const today = d.today_date || '';
  const cal = d.calendar || {};

  // 汇总 chips：今日状态放最前（最常看），其余按重要性
  const chips = [];
  chips.push('<div class="chal-chip ' + (d.today_status === 'checked' ? 'hi' : '') + '">今日<b>' +
    (d.today_status === 'checked' ? '<span class="chal-tag-ok">已打卡</span>'
      : '<span class="chal-tag-warn">待打卡</span>') + '</b></div>');
  chips.push('<div class="chal-chip">累计<b>' + (as.total_checkin_days || 0) + '/21</b></div>');
  chips.push('<div class="chal-chip">本周连打<b>' + (as.current_cycle_consecutive_days || 0) + '</b></div>');
  chips.push('<div class="chal-chip ' + ((as.draw_count || 0) > 0 ? 'hi' : '') + '">可抽奖<b>' + (as.draw_count || 0) + '</b></div>');
  chips.push('<div class="chal-chip">坚果<b>' + fmtNum(as.nut_balance || 0) + '</b></div>');
  chips.push('<div class="chal-chip">补卡额度<b>' + (as.remaining_makeup_quota || 0) + '</b></div>');
  $('chalSummary').innerHTML = chips.join('');

  // 弹窗头部动作：未打卡显示「立即打卡」，有抽奖次数显示「抽奖」
  const ci = $('btnChalDetailCheckin'), dr = $('btnChalDetailDraw');
  ci.hidden = d.today_status === 'checked';
  dr.hidden = (as.draw_count || 0) <= 0;
  ci.dataset.u = uid; dr.dataset.u = uid;

  // 本周日历：取包含今天（或最近的已开始）的那个周期
  let cyc = null;
  for (const cy of (cal.cycles || [])) {
    if ((cy.days || []).some(dy => dy.date <= today)) cyc = cy;
  }
  cyc = cyc || (cal.cycles || [])[0] || { days: [] };
  $('chalCalHint').textContent = (cyc.cycle_start ? cyc.cycle_start.slice(5) + ' ~ ' + cyc.cycle_end.slice(5) + ' · ' : '') +
    '补卡 ' + (cyc.makeup_used || 0) + '/' + (cyc.makeup_limit || 0);
  $('chalCal').innerHTML = (cyc.days || []).map(dy => {
    const isChecked = dy.status === 'checked_auto' || dy.status === 'checked_makeup';
    const isToday = dy.date === today;
    const cls = [isChecked ? 'checked' : '', isToday ? 'today' : '',
      dy.status === 'missed' ? 'missed' : '', dy.date > today ? 'future' : ''].filter(Boolean).join(' ');
    const lbl = dy.status === 'checked_auto' ? '已打' : dy.status === 'checked_makeup' ? '补打'
      : isToday ? '今日' : dy.status === 'missed' ? '漏打' : dy.date > today ? '未到' : '—';
    return '<div class="chal-day ' + cls + '" title="' + esc(dy.date + ' · ' + dy.status) + '">' +
      '<div class="d">' + esc(dy.date.slice(5)) + '</div><div class="s">' + lbl + '</div></div>';
  }).join('') || '<div class="empty">无日历数据</div>';

  // 阶段奖励：每档一行，已领/可领高亮
  const rws = d.rewards || [];
  $('chalRewards').innerHTML = rws.map(rw => {
    const canClaim = rw.available && !rw.claimed && !rw.sold_out;
    const cls = rw.claimed ? 'ok' : (canClaim ? 'warn' : '');
    const st = rw.claimed ? tag('ok', '已领取')
      : rw.sold_out ? tag('mute', '已领完')
      : canClaim ? tag('warn', '可领取')
      : tag('mute', '未达标');
    const btn = canClaim
      ? '<button class="xs act-primary" data-ca="claim" data-u="' + esc(uid) + '" data-rid="' + rw.id + '">领取</button>' : '';
    return '<div class="chal-row ' + cls + '">' +
      '<div class="d">' + rw.days + '</div>' +
      '<span class="nm">' + esc(rw.prize_name) + '</span>' +
      '<span class="meta">' + esc(rw.prize_type === 'physical' ? '实物' : rw.prize_type === 'nut' ? '坚果' : '虚拟') + '</span>' +
      st + btn + '</div>';
  }).join('') || '<div class="empty">无阶段奖励</div>';

  // 抽奖记录 / 我的奖励
  const recs = d.lottery_records || [];
  $('chalLottHint').textContent = recs.length ? '共 ' + (d.lottery_total || recs.length) + ' 条' : '';
  $('chalLottBody').innerHTML = recs.length ? recs.map(r =>
    '<tr><td>' + esc(r.prize_name) + '</td><td class="mono">' + esc((r.created_at || '').replace('T', ' ').slice(0, 16)) + '</td></tr>').join('')
    : '<tr><td colspan="2"><div class="empty">暂无抽奖记录</div></td></tr>';

  const orders = d.reward_orders || [];
  $('chalOrdersBody').innerHTML = orders.length ? orders.map(o =>
    '<tr><td>' + esc(o.prize_name || o.prize_code || '—') + '</td>' +
    '<td>' + esc(o.source_type || '—') + '</td>' +
    '<td class="mono">' + esc((o.created_at || '').replace('T', ' ').slice(0, 16)) + '</td></tr>').join('')
    : '<tr><td colspan="3"><div class="empty">暂无奖励</div></td></tr>';
}

// chalAction 动作按钮统一入口（打卡 / 抽奖 / 领阶段奖）
// 活动规则同意不需要单独入口：服务端 ChallengeCheckin 会在未同意时自动同意（每号一次，永久有效）。
async function chalAction(a, uid, rid) {
  const u = encodeURIComponent(uid);
  try {
    if (a === 'draw') {
      if (!confirm('消耗 1 次机会抽奖（不可撤销）？')) return;
      const r = await api('accounts/' + u + '/challenge/draw', { method: 'POST', body: '{}' });
      const d = r.draw || {};
      toast('抽奖成功：' + (d.prize_name || '?') + '（剩余 ' + (d.draw_count || 0) + ' 次，坚果 ' + (d.nut_balance || 0) + '）', 'ok');
    } else if (a === 'checkin') {
      if (!confirm('服务端完成今日打卡（首次打卡会自动同意活动规则）：用当日案例 prompt 生成一次对话（当日首轮通常免积分，已用掉首轮则可能扣积分）。确认打卡？')) return;
      toast('打卡中：登记 turn → 生成回复 → 等服务端确认…', 'ok');
      const r = await api('accounts/' + u + '/challenge/checkin', { method: 'POST', body: '{}' });
      const res = r.result || {};
      if (r.ok) {
        const msg = res.status === 'already_checked' ? '今日已打卡（无需重复）'
          : '打卡成功' + (res.receipt_id ? '（凭证 ' + res.receipt_id + '）' : '');
        toast(msg, 'ok');
      } else {
        toast('打卡未成功：' + (r.error || res.error || res.status || '未知'), 'err');
      }
    } else if (a === 'claim') {
      const r = await api('accounts/' + u + '/challenge/claim-rewards', {
        method: 'POST', body: JSON.stringify(rid ? { reward_id: Number(rid) } : {}),
      });
      if (r.ok) {
        const names = (r.claimed || []).map(x => x.days + '天 ' + x.prize_name).join('、');
        toast(names ? '已领取：' + names : '没有可领取的阶段奖励', 'ok');
      } else {
        toast('领取失败：' + (r.error || '未知'), 'err');
      }
    }
    await loadChallenge(true);
    if (chalUID === uid && $('chalVeil').classList.contains('on')) openChallengeDetail(uid);
  } catch (e) { toast(e.message, 'err'); }
}

/* ── 打卡挑战：批量打卡 / 批量抽奖（服务端串行任务 + 进度条）─────────
   服务端串行跑，号间随机间隔（打卡 3~6s，抽奖 1.5~3s）；失败号记入重试队列，本轮继续跑完。
   前端只负责「看」：1 秒轮询 /challenge/task/status 画进度条；结束后强制刷新一次概览。
   入口分三个，杜绝「个别坏号一直失败 → 按钮永远显示重试 → 想跑全量点不了」：
     · 批量打卡（primary，恒可用）：始终全量扫描今日未打卡，不理会重试队列；
     · 重试失败 N：只跑可自动重试的失败号（冷却中、顽固号已排除，点它不会被锁死）；
     · 顽固失败 M：连续失败达阈值的号，只展示不自动跑，逐个手动处理。 */
let chalJob = null;
let chalTimer = null;

// chalSummary：把任务快照渲染成顶部失败队列的摘要条（始终展示，不依赖任务快照的 ended_at）。
function chalSummaryRender(job) {
  const box = $('chalRetryBox');
  if (!box) return;
  const retry = Number(job.retry_left || 0);
  const cool = Number(job.retry_cooldown || 0);
  const stub = Number(job.retry_stubborn || 0);
  const pending = Number(job.pending_count || 0);
  const haveRows = job.have_rows === true;
  if (retry + cool + stub === 0) {
    box.hidden = true;
    return;
  }
  box.hidden = false;
  const parts = [];
  if (retry > 0) parts.push('重试失败 <b>' + retry + '</b>');
  if (cool > 0) parts.push('冷却中 <b>' + cool + '</b>（3 小时后自动解除）');
  if (stub > 0) parts.push('顽固失败 <b>' + stub + '</b>（自动重试已停，需手动处理）');
  box.innerHTML =
    '<span class="chips">' + parts.join('</span><span class="chips">') + '</span>' +
    '<span class="grow"></span>' +
    '<span class="bal-pace" title="今日未打卡账号数（按概览快照）">待打卡 ' + (haveRows ? pending : '—') + '</span>';
  $('btnChalRetry').hidden = retry === 0;
  $('btnChalRetry').disabled = job.running === true;
  $('btnChalRetry').textContent = '重试失败 ' + retry;
}

function chalTaskRender(job) {
  chalJob = job;
  const bar = $('chalBar');
  if (!bar) return;
  // 按钮三件套在两种状态下都渲染：空闲 / 任务已结束（快照带 ended_at）。
  const idle = !job || (!job.running && !job.ended_at);
  const running = !!(job && job.running);
  $('btnChalCheckinAll').disabled = running;
  $('btnChalDrawAll').disabled = running;
  $('btnChalClaimAll').disabled = running;
  if (idle) {
    bar.hidden = true;
    const b0 = $('btnChalCheckinAll');
    if (b0) {
      b0.textContent = '批量打卡';
      b0.title = '串行给今日未打卡的账号打卡（号间随机 3~6 秒，防限流/风控；始终全量扫描，不受失败队列影响）';
    }
  } else {
    bar.hidden = false;
  }
  // 顶部摘要条 + 「重试失败 N」按钮：任务运行中也展示（retry 按钮禁用）。
  chalSummaryRender(job);
  if (bar.hidden) return;
  const retryLeft = Number(job.retry_left || 0);
  const retryTag = Number(job.prev_failed || 0) > 0
    ? ' · 重试上次失败 <b>' + Number(job.prev_failed) + '</b> 个' : '';
  const total = Number(job.total || 0), done = Number(job.done || 0);
  const ok = Number(job.ok || 0), failed = Number(job.failed || 0), skipped = Number(job.skipped || 0);
  const pct = total > 0 ? Math.min(100, Math.round(done / total * 100)) : (job.running ? 0 : 100);
  $('chalFill').style.width = pct + '%';
  bar.classList.toggle('done', !job.running && !job.aborted);
  bar.classList.toggle('err', !job.running && !!job.aborted);
  const shopTask = String(job.action || '').startsWith('shop:');
  const label = shopTask ? '兑换' : (job.action === 'draw' ? '抽奖' : (job.action === 'claim' ? '领奖' : '打卡'));
  let txt;
  if (job.running) {
    const cur = job.current ? String(job.current).split(' · ')[0] : '';
    const at = job.current_at ? Date.parse(job.current_at) : 0;
    const waited = at ? Math.round((Date.now() - at) / 1000) : 0;
    txt = '正在批量' + label + ' <b>' + esc(cur || '…') + '</b>' + (cur && waited >= 6 ? '（已等 ' + waited + ' 秒）' : '');
    if (job.last) txt += ' · ' + esc(job.last);
  } else if (job.aborted) {
    txt = '已中止：' + esc(job.aborted);
  } else {
    txt = '批量' + label + '完成' + (job.last ? ' · ' + esc(job.last) : '');
  }
  if (retryTag) txt += retryTag;
  $('chalBarTxt').innerHTML = txt;
  $('chalNum').innerHTML = done + ' / ' + total +
    (ok ? ' <span class="s">成功 ' + ok + '</span>' : '') +
    (skipped ? ' <span class="s">跳过 ' + skipped + '</span>' : '') +
    (failed ? ' <span class="f">失败 ' + failed + '</span>' : '');
  const paceEl = $('chalPace');
  if (paceEl) {
    const lo = Number(job.gap_min_sec || 0), hi = Number(job.gap_max_sec || 0);
    const gap = lo === hi ? lo + 's' : lo + '~' + hi + 's';
    paceEl.textContent = '串行 · 间隔 ' + gap;
    paceEl.title = '一次只跑 1 个账号，号间随机等 ' + gap + '；失败号记入重试队列（风控号冷却 3 小时后重试），本轮继续跑完不中途停止';
  }
  $('btnChalStop').hidden = !job.running;
}

async function chalTaskPoll() {
  let d;
  try { d = await api('challenge/task/status'); } catch (e) { return null; }
  const job = d.job || {};
  if (String(job.action || '').startsWith('shop:')) {
    // 商店批量兑换任务：由 shop 模块接管（进度条在商店页）
    shopJobSnap = job;
    renderShopBar(job);
    if (job.running) shopTaskStartPoll();
    return job;
  }
  const wasRunning = !!(chalJob && chalJob.running);
  chalTaskRender(job);
  if (!job.running) {
    if (chalTimer) { clearInterval(chalTimer); chalTimer = null; }
    if (wasRunning) {
      toast('批量' + (String(job.action || '').startsWith('shop:') ? '兑换' : (job.action === 'draw' ? '抽奖' : (job.action === 'claim' ? '领奖' : '打卡'))) + '结束：成功 ' + (job.ok || 0) +
        ' · 跳过 ' + (job.skipped || 0) + ' · 失败 ' + (job.failed || 0) +
        (job.aborted ? '（已中止）' : ''), job.aborted || job.failed ? 'err' : 'ok');
      loadChallenge(true); // 任务改动了服务端状态，强制同步一次
    }
    // 任务结束后若仍有顽固失败号，弹提示引导手动处理（不自动锁死重试队列）。
    if (!job.running && Number(job.retry_stubborn || 0) > 0) {
      showChalStubborn(job);
    }
  }
  return job;
}

function chalTaskStartPoll() {
  if (!chalTimer) chalTimer = setInterval(chalTaskPoll, 1000);
}

// 顽固失败提示弹层：列出连续失败达阈值的账号与最近失败原因，逐个跳详情处理。
function showChalStubborn(job) {
  const list = job.stubborn || [];
  if (!list.length) return;
  const veil = $('chalVeil');
  const box = $('chalStubbornBox');
  if (!veil || !box) return;
  box.hidden = false;
  const rows = list.map(x =>
    '<div class="chal-stub-row">' +
    '<div class="chal-stub-who">' + esc(x.label || x.uid) +
    '<span class="mono">' + esc(x.uid) + '</span></div>' +
    '<div class="chal-stub-err">' + esc(x.error || '未知') +
    '<span class="hint">连续失败 ' + (x.streak || 0) + ' 次' +
    (x.cooldown ? ' · 冷却中' : '') + '</span></div>' +
    '<button class="xs" data-stub-uid="' + esc(x.uid) + '">处理</button>' +
    '</div>').join('');
  box.innerHTML =
    '<div class="t">有 ' + list.length + ' 个账号连续打卡失败，已停止自动重试（避免一直卡在这几个号上）</div>' +
    '<div class="chal-stub-list">' + rows + '</div>' +
    '<div class="chal-stub-foot">可逐个点「处理」看详情手动打卡，或在上方用「批量打卡」跑今日未打卡的账号。</div>';
  veil.classList.add('on');
}

async function chalTaskStart(action, mode) {
  if (chalJob && chalJob.running) {
    toast('批量任务已经在跑（' + chalJob.done + '/' + chalJob.total + '）', 'err');
    return;
  }
  if (shopJobSnap && shopJobSnap.running) {
    toast('兑换批量任务在跑（' + shopJobSnap.done + '/' + shopJobSnap.total + '），等它结束再操作', 'err');
    return;
  }
  const label = action === 'draw' ? '抽奖' : (action === 'claim' ? '领奖' : '打卡');
  const tip = action === 'draw'
    ? '批量抽奖：串行抽掉所有账号的可用抽奖次数（每次间隔 1.5~3 秒）。确认开始？'
    : (action === 'claim'
      ? '批量领奖：串行给所有有可领阶段奖励的账号领奖（每号一次，号间 1.5~3 秒；已领的自动跳过）。确认开始？'
      : (mode === 'retry'
        ? '重试失败账号：只重试当前可自动重试的失败账号（风控冷却中、连续失败达阈值的顽固号已排除）。确认开始？'
        : '批量打卡：串行给今日未打卡的账号打卡（每号一次模型生成，号间 3~6 秒；始终全量扫描，不受失败队列影响；瞬时失败自动重试 1 次）。确认开始？'));
  if (!confirm(tip)) return;
  try {
    const d = await api('challenge/task/start', { method: 'POST', body: JSON.stringify({ action, mode: mode || 'all' }) });
    chalTaskRender(d.job || {});
    if ((d.job || {}).running) {
      chalTaskStartPoll();
      toast('已开始批量' + label + '，进度见列表上方', 'ok');
    }
  } catch (e) { toast(e.message, 'err'); }
}

async function chalTaskStop() {
  try {
    const d = await api('challenge/task/stop', { method: 'POST', body: '{}' });
    chalTaskRender(d.job || {});
    if (chalTimer) { clearInterval(chalTimer); chalTimer = null; }
    loadChallenge(true);
  } catch (e) { toast(e.message, 'err'); }
}

// sendSmsCode 发验证码：成功后按上游惯例倒计时 60 秒，避免连点触发风控。
async function sendSmsCode() {
  const phone = $('smsPhone').value.trim();
  if (!phone) { toast('先填手机号', 'err'); return; }
  const btn = $('btnSmsSend');
  btn.disabled = true;
  try {
    await api('login/sms/send', { method: 'POST', body: JSON.stringify({ nation_code: $('smsNation').value, phone }) });
    toast('验证码已发送', 'ok');
    let left = 60;
    btn.textContent = left + 's';
    smsCountdown = setInterval(() => {
      left -= 1;
      btn.textContent = left > 0 ? left + 's' : '发送验证码';
      if (left <= 0) { clearInterval(smsCountdown); smsCountdown = null; btn.disabled = false; }
    }, 1000);
  } catch (e) {
    // 上游要滑块回执（或其它原因）时把原话展示出来——取码那条路已经写在面板提示里，
    // 别再往错误信息后面缀一句重复的话。
    $('addErr').hidden = false;
    $('addErr').textContent = e.message;
    btn.disabled = false;
  }
}

// loginBySms 用验证码登录并把账号入池。
async function loginBySms() {
  const phone = $('smsPhone').value.trim(), code = $('smsCode').value.trim();
  if (!phone || !code) { toast('先填手机号和验证码', 'err'); return; }
  const btn = $('btnSmsLogin');
  btn.disabled = true;
  try {
    const invite = $('smsInvite') ? $('smsInvite').value : '';
    const d = await api('login/sms', {
      method: 'POST',
      body: JSON.stringify({ nation_code: $('smsNation').value, phone, sms_code: code, invite_code: invite })
    });
    toast('已加入：' + (d.nickname || d.uid) +
      (invite ? '（邀请码 ' + invite.slice(0, 8) + '… 已随本次注册提交）' : '（未带邀请码）'), 'ok');
    if (d.warn) setTimeout(() => toast(d.warn, 'err'), 300);   // 错开一条，别两条叠一起
    loadSmsInvites();   // 刷新邀请进度：涨了就说明这次注册算到了邀请人头上
    $('addVeil').classList.remove('on');
    $('smsCode').value = '';
    loadOverview(true);
  } catch (e) {
    $('addErr').hidden = false;
    $('addErr').textContent = e.message;
  } finally { btn.disabled = false; }
}


// startQrLogin 开一次扫码会话：拿会话 id 与二维码，之后靠 poll 收号。
// 二维码图走 /panel/api/login/qr.png（服务端画，不依赖 CDN，内网也能用）。
let qrStarted = false;
// pngToDataUrl 把二维码 PNG 转成 data URL（<img> 没法带鉴权头，见 startQrLogin）。
async function pngToDataUrl(blob) {
  const bytes = new Uint8Array(await blob.arrayBuffer());
  let bin = '';
  const CHUNK = 0x8000; // 分块拼，别用 apply 一次塞几万个参数（会爆栈）
  for (let i = 0; i < bytes.length; i += CHUNK) {
    bin += String.fromCharCode.apply(null, bytes.subarray(i, i + CHUNK));
  }
  return 'data:image/png;base64,' + btoa(bin);
}
async function startQrLogin() {
  qrStarted = true;
  stopLoginPoll();
  $('qrLoad').hidden = false;
  $('qrReady').hidden = true;
  setQrStatus('正在生成二维码', '');
  try {
    const d = await api('login/qr/start', { method: 'POST', body: '{}' });
    loginID = d.id;
    // <img src> 自己发的请求带不上 Authorization（面板接口要密钥），所以先带鉴权
    // fetch 成字节再转 data URL 挂上去。不用 blob: —— 实测某些 Chromium 环境里
    // <img src="blob:…"> 直接 onerror（同一份字节 createImageBitmap 却能解），
    // data: 到处都行；二维码 ~1KB，转一次的开销可以忽略。
    const kr = await fetch(d.png, {
      headers: storedKey() ? { Authorization: 'Bearer ' + storedKey() } : {},
    });
    if (!kr.ok) throw new Error('二维码加载失败（HTTP ' + kr.status + '）');
    $('qrImg').src = await pngToDataUrl(await kr.blob());
    $('qrLoad').hidden = true;
    $('qrReady').hidden = false;
    setQrStatus('等待扫码', '');
    pollFails = 0;
    loginTimer = setInterval(pollLogin, 2500); // 与上游二维码状态机同节拍
  } catch (e) {
    $('qrLoad').hidden = true;
    $('addErr').hidden = false;
    $('addErr').textContent = e.message;
  }
}
function setQrStatus(text, cls) {
  const el = $('qrStatus');
  if (!el) return;
  el.textContent = text;
  el.className = 'qrstatus' + (cls ? ' ' + cls : '');
}

function openAdd() {
  loginID = '';
  stopLoginPoll();
  qrStarted = false;
  addTab = 'qr'; // 扫码是首选：不依赖回调地址，手机扫也能完成
  switchAddTab(addTab);
  $('addLoad').hidden = false;
  $('addReady').hidden = true;
  $('addErr').hidden = true;
  $('btnCopyUrl').hidden = true;
  $('btnOpenUrl').hidden = true;
  $('addRefreshToken').value = '';
  $('addVeil').classList.add('on');
  api('login/start', { method: 'POST', body: JSON.stringify({ realm: addRealm }) }).then(d => {
    loginID = d.id;
    $('addUrl').value = d.url;   // 现在是个只读 input：可选中、可复制（http 下 clipboard API 不可用）
    $('addUrl').title = d.url; // 单行截断，悬停看全
    $('addLoad').hidden = true;
    $('addReady').hidden = false;
    $('btnCopyUrl').hidden = false;
    $('btnOpenUrl').hidden = false;
    $('addCallbackUrl').value = '';
    // manual：当前页面不是从 127.0.0.1 打开的（局域网 IP / 域名 / 服务器），
    // 官方页那条 127.0.0.1 回调浏览器到不了，只能靠粘贴链接回填。
    const tip = $('addManualTip');
    tip.hidden = !d.manual;
    if (d.manual) {
      tip.textContent = '注意：你正通过非本机地址访问面板（' + location.host +
        '），官方授权页只会把授权码打到 127.0.0.1:' + (d.callback_port || '?') +
        '。登录完成后请把浏览器地址栏那条链接粘到下面提交。';
    }
    switchAddTab(addTab);
    // 授权页一打开就开始问：用户在任何时候完成授权，下一次轮询就收号（不用再点按钮）。
    pollFails = 0;
    loginTimer = setInterval(pollLogin, 3000);
  }).catch(e => {
    $('addLoad').hidden = true;
    $('addErr').hidden = false;
    $('addErr').textContent = e.message;
  });
}

// refreshToken 直登：把一条 refreshToken 直接换成凭证（后端复用换票→取信息→落盘的同一路）。
async function refreshLogin() {
  const rt = $('addRefreshToken').value.trim();
  if (!rt) { toast('先填一条 refreshToken', 'err'); return; }
  const btn = $('btnRefreshLogin');
  btn.disabled = true;
  try {
    const d = await api('login/refresh', { method: 'POST', body: JSON.stringify({ refresh_token: rt, realm: addRealm }) });
    toast('已加入：' + (d.nickname || d.uid), 'ok');
    $('addVeil').classList.remove('on');
    loadOverview(true);
  } catch (e) {
    $('addErr').hidden = false;
    $('addErr').textContent = e.message;
  } finally { btn.disabled = false; }
}

// jsonImport 导入客户端导出的账号 JSON：多选文件会拼成数组，连同文本框里粘贴的一起提交。
// 服务端 /panel/api/accounts/json-import 原样落盘全部字段（密码/设备/注册资料/邀请归因/积分快照/原始导出）并直接入池。
async function jsonImport() {
  const fileEl = $('jsonImportFiles');
  const textEl = $('jsonImportText');
  const resEl = $('jsonImportResult');
  const btn = $('btnJsonImport');
  const parts = [];
  const files = (fileEl && fileEl.files) ? Array.from(fileEl.files) : [];
  for (const f of files) {
    const txt = await f.text();
    if (!txt || !txt.trim()) continue;
    // 去掉 BOM：导出文件有时带 UTF-8 BOM，JSON.parse 会失败。
    parts.push(txt.replace(/^\uFEFF/, '').trim());
  }
  const pasted = (textEl && textEl.value || '').trim();
  if (pasted) parts.push(pasted);
  if (!parts.length) { toast('先选择 JSON 文件或粘贴账号 JSON', 'err'); return; }
  // 单份/数组/包对象/换行多份都由服务端解析；这里把多份包成数组。
  let payload;
  if (parts.length === 1) {
    payload = parts[0];
  } else {
    payload = '[' + parts.join(',') + ']';
  }
  btn.disabled = true;
  if (resEl) { resEl.hidden = true; resEl.className = 'state'; resEl.textContent = ''; }
  try {
    const d = await api('accounts/json-import', { method: 'POST', body: payload });
    const imp = d.imported || 0, fail = d.failed || 0, skip = d.skipped || 0;
    const msg = '已导入 ' + imp + (skip ? ' · 跳过 ' + skip : '') + (fail ? ' · 失败 ' + fail : '') +
      ((d.errors && d.errors.length) ? '（' + d.errors.join('；') + '）' : '');
    if (resEl) {
      resEl.hidden = false;
      resEl.className = 'state ' + (fail ? 'err' : 'ok');
      resEl.textContent = msg;
    }
    toast(msg, fail ? 'err' : 'ok');
    if (imp > 0) {
      $('addVeil').classList.remove('on');
      loadOverview(true);
    }
  } catch (e) {
    if (resEl) { resEl.hidden = false; resEl.className = 'state err'; resEl.textContent = e.message; }
    toast(e.message, 'err');
  } finally { btn.disabled = false; }
}

// submitCallback 提交人工粘贴的授权链接（跨机部署的唯一入口，与环回回调等价）。
async function submitCallback() {
  const raw = $('addCallbackUrl').value.trim();
  if (!raw) { toast('先粘贴回调链接', 'err'); return; }
  const btn = $('btnSubmitCallback');
  btn.disabled = true;
  try {
    const d = await api('login/code', { method: 'POST', body: JSON.stringify({ url: raw }) });
    if (d.action === 'session') {
      // 服务端已收下授权码，但换票暂时没完成（网络抖动/已有轮询在飞）：交回会话继续轮询。
      // 关键是用服务端回报的 state 覆盖 loginID —— 页面刷新过或重开过「添加账号」时，
      // 前端手里的 loginID 可能已经换成了别的会话，轮询它会永远等不到结果。
      // （正常情况下服务端会同步换票并直接回 action=imported，走不到这里。）
      if (d.id) loginID = d.id;
      if (!loginTimer) loginTimer = setInterval(pollLogin, 3000);
      toast(d.duplicate ? '这条链接已经提交过了，服务端正在换票…' : '授权码已收到，正在换票…', 'ok');
      $('addErr').hidden = true;
      // 立刻问一次，别等下一个 3s tick。
      await pollLogin();
      return;
    }
    toast('已加入：' + (d.nickname || d.uid) + (d.duplicate ? '（这条链接此前已提交过）' : ''), 'ok');
    $('addVeil').classList.remove('on');
    loginID = '';
    stopLoginPoll();
    loadOverview(true);
  } catch (e) {
    $('addErr').hidden = false;
    $('addErr').textContent = e.message;
  } finally { btn.disabled = false; }
}

function stopLoginPoll() { if (loginTimer) { clearInterval(loginTimer); loginTimer = null; } }

// pollLogin 每 3s 问一次授权结果。连续失败不立刻放弃：OAuth 可能已在浏览器侧完成，
// 停掉轮询账号就永远不入池。
const POLL_MAX_FAILS = 20;
async function pollLogin() {
  // 以前这里静默 return：页面刷新过（loginID 清空）时轮询什么也不做，用户看到的是
  // 「提交了没反应」。服务端现在会主动换票，但轮询兜底也要把这种情况说清楚。
  if (!loginID) {
    $('addErr').hidden = false;
    $('addErr').textContent = '登录会话已丢失（页面刷新过？）：请回面板重新点「添加账号」发起登录';
    return;
  }
  try {
    const d = await api('login/poll?id=' + encodeURIComponent(loginID));
    pollFails = 0;
    if (!d.done) {
      // 扫码路径没有回调事件，界面靠这次轮询的附带信息说「已扫待确认」。
      if (d.qr_status) setQrStatus(d.qr_status, d.qr_status === '已扫码，请在手机上确认' ? 'warn' : '');
      return;
    }
    stopLoginPoll();
    toast('已加入：' + (d.nickname || d.uid), 'ok');
    $('addVeil').classList.remove('on');
    loginID = '';
    loadOverview(true);
  } catch (e) {
    if (e.status === 404 || e.status === 410) {
      stopLoginPoll();
      $('addErr').hidden = false;
      // 服务端现在会区分「授权码已失效（链接提交过两次）」和「会话过期」，
      // 原样展示它的话——两者处置不同，笼统说一句过期会让人白试。
      $('addErr').textContent = e.message || '登录会话已过期，请关闭后重新添加';
      return;
    }
    if (++pollFails >= POLL_MAX_FAILS) {
      stopLoginPoll();
      $('addErr').hidden = false;
      $('addErr').textContent = '连续 ' + POLL_MAX_FAILS + ' 次查询失败，已停止轮询：' + e.message +
        '（授权可能已完成，可关闭后重新添加）';
      return;
    }
    $('addErr').hidden = false;
    $('addErr').textContent = '网络中断，自动重试中（' + pollFails + '/' + POLL_MAX_FAILS + '）：' + e.message;
  }
}

/* ── 启动 ─────────────────────────────────────────────────────────── */
function start() {
  ready = true;
  // 首屏补一次 overview：导航底部状态、版本号与账号快照都靠它；
  // 此前只有账号池视图会拉，直接落到「运行日志」时会一直显示「连接中」。
  if (view !== 'accounts') loadOverview(true);
  go(view);                              // 认证已通过，加载当前视图
  batchFollow();                         // 刷新页面后接管仍在跑的批量任务进度条
  if (refTimer) clearInterval(refTimer);
  refTimer = setInterval(() => {
    if (document.hidden) return;
    if (view === 'accounts') loadOverview(true);
    if (view === 'usage') loadUsage(true);
    // 运行日志 15 秒刷一次（只刷新文本）；请求记录只在进入页面/手动刷新时取，
    // 否则每 5 秒重读一遍归档 + 重渲染两张表，页面会一直发卡。
    if (view === 'logs' && (++logsTick % 3 === 0)) loadLogs(false);
    if (view === 'proxy') loadProxy();
    if (view !== 'logs') logsTick = 0;
  }, 5000);
}

function boot() {
  applyTheme();

  $('btnTheme').onclick = () => {
    theme = effTheme() === 'light' ? 'dark' : 'light';
    localStorage.setItem(LS_THEME, theme);
    applyTheme();
  };
  $('btnRefresh').onclick = () => {
    if (view === 'accounts') loadOverview();
    if (view === 'challenge') loadChallenge(true);
    if (view === 'models') loadModels();
    if (view === 'usage') loadUsage();
    if (view === 'config') loadConfig();
    if (view === 'logs') loadLogs();
    if (view === 'proxy') loadProxy();
  };
  $('btnAdd').onclick = openAdd;
  // 登出：API-key 门没有服务端半边（withAuth 只是 Bearer 比对，无会话/无 cookie），
  // 所以「登出」就是本浏览器不再保留密钥——清掉 + 重载（重载同时清掉 5s 轮询与已渲染的行）。
  $('btnLogout').onclick = () => {
    if (!confirm('登出将清除本浏览器保存的密钥；持有密钥的人仍可调用接口。确认登出？')) return;
    clearKey();
    location.reload();
  };
  document.querySelectorAll('#addTabs .tab').forEach(b => {
    b.onclick = () => { addTab = b.dataset.tab; switchAddTab(addTab); };
  });
  // 换地区就换一条链接，免得拿国内链接登国际号。
  // 地区单选当前被注释（只有国内版），这条绑定拿到的是空集合，保持不动以便恢复。
  document.querySelectorAll('#addVeil input[name="addRealm"]').forEach(r => {
    r.onchange = () => { addRealm = r.value; openAdd(); };
  });
  $('btnAddClose').onclick = () => {
    stopLoginPoll();
    loginID = '';
    qrStarted = false;
    $('addVeil').classList.remove('on');
  };
  $('btnSubmitCallback').onclick = submitCallback;
  $('btnQrRefresh').onclick = () => { qrStarted = false; startQrLogin(); };
  // 回车即提交，省一次点击（粘贴完习惯性敲回车）。
  $('addCallbackUrl').addEventListener('keydown', e => { if (e.key === 'Enter') submitCallback(); });
  // 注意必须是 async：里面 await 了 copyText。漏写 async 会让整个 app.js 解析失败
  // （面板是 go:embed 的，没有构建期校验，浏览器里才会炸）。
  $('btnCopyUrl').onclick = async () => {
    const url = $('addUrl').value || $('addUrl').textContent;
    if (await copyText(url, $('addUrl'))) toast('授权链接已复制', 'ok');
    else toast('复制没成功：链接已选中，按 ⌘C / Ctrl+C 复制', 'err');
  };
  // 新标签页打开：点击是用户手势，弹窗拦截不挡；noopener 不给新页面 window.opener 句柄。
  $('btnOpenUrl').onclick = () => {
    const url = $('addUrl').value || $('addUrl').textContent;
    if (!url) { toast('授权链接还没生成', 'err'); return; }
    window.open(url, '_blank', 'noopener');
  };
  $('btnRefreshLogin').onclick = refreshLogin;
  $('btnJsonImport').onclick = jsonImport;
  $('addRefreshToken').addEventListener('keydown', e => { if (e.key === 'Enter') refreshLogin(); });
  $('btnSmsSend').onclick = sendSmsCode;
  $('btnSmsLogin').onclick = loginBySms;
  // 官方登录页：发码要过它的人机校验，这是唯一能拿到验证码的地方。
  // 从「手机验证码」跳到「授权页登录」：那条路是"整条登录都在用户浏览器里完成"，
  // 只把回调链接交回面板，不存在跨上下文提交被拒的问题。
  $('btnSmsGoAuthorize').onclick = () => { switchAddTab('browser'); };
  $('btnSmsInviteRefresh').onclick = loadSmsInvites;
  $('smsInvite').onchange = syncInviteUrl;
  $('btnSmsCopyInvite').onclick = async () => {
    const url = $('smsInviteUrl').value;
    if (!url) { toast('先选一个邀请码', 'err'); return; }
    if (await copyText(url, $('smsInviteUrl'))) toast('注册链接已复制，去浏览器里打开它发码', 'ok');
    else toast('复制没成功：链接已选中，按 ⌘C / Ctrl+C 复制', 'err');
  };
  $('btnSmsOpenInvite').onclick = () => {
    const url = $('smsInviteUrl').value;
    if (!url) { toast('先选一个邀请码', 'err'); return; }
    window.open(url, '_blank', 'noopener');
  };
  // 回车即登录（验证码填完习惯性敲回车），与回调链接那条一致。
  $('smsCode').addEventListener('keydown', e => { if (e.key === 'Enter') loginBySms(); });
  $('btnKey').onclick = submitKey;
  $('keyInput').addEventListener('keydown', e => { if (e.key === 'Enter') submitKey(); });
  // 配置页 API 密钥默认打码；「显示」只切 input 类型，不改值。
  const apiKeyInput = document.querySelector('#cfgForm input[name=api_key]');
  const apiKeyEye = $('btnApiKeyEye');
  if (apiKeyInput && apiKeyEye) apiKeyEye.onclick = () => {
    const show = apiKeyInput.type === 'password';
    apiKeyInput.type = show ? 'text' : 'password';
    apiKeyEye.textContent = show ? '隐藏' : '显示';
  };

  document.querySelectorAll('.nav a').forEach(a => a.onclick = e => {
    e.preventDefault();
    go(a.dataset.view);
    history.replaceState(null, '', '#' + a.dataset.view);
  });

/* 礼包领取结果如实回报：新到账 / 已领过 / 失败三档分开说。
   「已领过」是上游的幂等回执（granted:false），不是错误——混在一起会让人以为没领到。
   移动端那 3000 曾因为挂在每日领取成功路径上一直没领，这里必须一眼看出这次到底领到什么。 */
function grantsMsg(gs) {
  const name = g => TASK_NAME[g.key] || g.key;
  const who = g => (g.uid ? g.uid + ' ' : '') + name(g);
  const got = gs.filter(g => g.granted && !g.error);
  const had = gs.filter(g => !g.granted && !g.error);
  const bad = gs.filter(g => g.error);
  const parts = [];
  if (got.length) parts.push('新到账 ' + got.length + ' 笔（各 3000 分）：' + got.map(who).join('、'));
  if (had.length) parts.push('已领过 ' + had.length + ' 笔');
  if (bad.length) parts.push('失败 ' + bad.length + ' 笔：' + bad.map(g => who(g) + ' — ' + g.error).join('；'));
  return parts.length ? parts.join('；') : '没有可领礼包的账号（账号池为空或都已禁用）';
}

  // 「刷新积分」= 串行队列（服务端一个一个刷、号间 1~2s 随机间隔）。
  // 进度在账号表上方而不在弹窗里：它要跑几分钟，而用户此刻正在看这张表。
  $('btnBalanceAll').onclick = () => startBalanceAll();
  if ($('btnProbeCooling')) $('btnProbeCooling').onclick = () => startBatch('probe', 'accounts/probe', '{}',
    j => '批量测活开始（逐号探活，间隔 1.5~2.5 秒，进度见账号表上方）',
    '批量测活：对当前冷却中的风控/模型受限账号逐个发一次最小 chat 请求（消耗极少量积分）。\n' +
    '200109 风控号提前探测可能加重上游风控，建议接近冷却到期时使用。\n' +
    '恢复则解除冷却；仍被风控（200109）继续冷却；仍受限（200114）冷却到期后再命中将自动禁用。继续？');
  if ($('btnReprobeDisabled')) $('btnReprobeDisabled').onclick = () => startBatch('rescue', 'accounts/probe', '{"include_disabled":true}',
    j => '复测禁用开始（逐号探活 200114 自动禁用账号，间隔 1.5~2.5 秒，进度见账号表上方）',
    '复测禁用：对 200114 自动禁用的账号逐个发一次最小 chat 请求（消耗极少量积分）。\n' +
    'chat 通过则自动重新启用；仍 200114 保持禁用。\n' +
    '实测 200114 多为账号级限制、数天内不会自行恢复，建议低频复测（如每天一次）。继续？');
  if ($('btnDeviceAudit')) $('btnDeviceAudit').onclick = () => startBatch('deviceaudit', 'accounts/device-audit', '{}',
    j => '设备体检开始（逐号查 user_info，号间 0.3 秒，进度见账号表上方）',
    '设备体检：逐号查询 user_info 的 trusted_device 状态（只读，不消耗积分）。\n' +
    'suspicious（device_session_mismatch）的账号会标记「设备异常」（仅提示，不影响请求）；bound/unbound 会清除旧标记。\n' +
    '用于网页端重新登录并重新导入凭证后刷新设备状态。继续？');
  // 每日积分需在官网手动领取（阿里云人机验证无法自动化），这里给个直达入口。
  if ($('btnOpenClaimSite')) $('btnOpenClaimSite').onclick = () => window.open('https://xiaohuanxiong.com/account/usage?lang=zh', '_blank', 'noopener');
  // 通用批量进度条的「中止」按钮（#batchBars 内，动态生成 → 事件委托）。
  $('batchBars').addEventListener('click', ev => {
    const fb = ev.target.closest('button[data-a="acc-focus"]');
    if (fb) { ev.stopPropagation(); accFocusUID(fb.dataset.u); return; }
    const b = ev.target.closest('button[data-batch-stop]');
    if (!b) return;
    const kind = b.dataset.batchStop;
    const label = (BATCH_ZONES[kind] || {}).label || kind;
    if (!confirm('中止「' + label + '」？\n当前这个号跑完就停，已处理的保留结果。')) return;
    batchStop(kind);
  });
  $('btnBalStop').onclick = () => {
    if (confirm('中止刷新全部积分？\n已刷新的账号保留结果，剩下的不再请求。')) stopBalanceAll();
  };
  const runRenewAll = () => startBatch('renew', 'accounts/renew-all', '{}',
    j => '全池密码续期开始（逐号串行，进度见账号表上方）',
    '批量设密码 / 续期：已保存密码的号直接密码登录续期；未设密码且 token 仍有效的号自动设随机密码并立即续期；已设过密码/已过期的号会列出等手动填密码。继续？');
  $('btnRenewAll').onclick = runRenewAll;
  if ($('btnSetPasswords')) $('btnSetPasswords').onclick = runRenewAll;
  if ($('btnChangePasswords')) $('btnChangePasswords').onclick = () => startBatch('change', 'accounts/change-all-passwords', '{}',
    j => '批量改密码开始（逐号串行，进度见账号表上方）',
    '批量改密码：对已保存密码的账号用旧密码改成新的随机密码并立即密码登录续期；未保存密码/已过期/旧密码失效/需验证码的号会列出来等人工处理。继续？');
  $('btnKeepalive').onclick = () => startBatch('keepalive', 'keepalive', '{}',
    j => '全部保活开始（逐号刷新 token，不花积分；进度见账号表上方）',
    '全部保活：对全池未禁用账号逐个刷新 token（不花积分，号间随机 0.15~0.35 秒）。继续？');
  // 导入凭证：粘贴「登录回调链接」或「凭证 JSON」，服务端按首字符分派，与「添加账号」同管线。
  $('btnImport').onclick = async () => {
    const txt = prompt('粘贴「登录回调链接」或「凭证 JSON」：');
    if (!txt || !txt.trim()) return;
    try {
      const d = await api('accounts/import', { method: 'POST', body: txt.trim() });
      toast(d.action === 'skipped_existing_newer'
        ? '已存在更新的凭证，未覆盖' : '已导入 ' + (d.nickname || d.uid), 'ok');
    } catch (e) { toast(e.message, 'err'); }
    loadOverview(true);
  };
  // 领一次性新手礼包（全池）：桌面端 + 移动端各 3000 分。领过的号上游回「已领过」，
  // 不是失败——所以「新到账 / 已领过 / 失败」三档分开报，别把幂等回执说成错误。
  $('btnGrants').onclick = () => startBatch('grants', 'grants', '{}',
    j => '领新手礼包开始（逐号串行，号间 3~6 秒，进度见账号表上方）',
    '领新手礼包：逐号领一次性新手礼包（桌面端 + 移动端各 3000 分；领过的号上游回「已领过」，不算失败）。继续？');
  // 新手任务状态：只读查一次（零额度消耗），结果落在行上的「新手任务 n/m」标记里。
  $('btnTasks').onclick = async () => {
    const j = await startBatch('tasks', 'tasks', '{}',
      j => '新手任务查询开始（逐号只读，进度见账号表上方）',
      '新手任务查询：逐号只读查新手任务进度与邀请码（零额度消耗，号间 0.25~0.45 秒）。继续？');
    if (!j) return;
  };
  // 邀请记录（只读）：选邀请人账号 → 按 20 条/页翻页。
  $('btnInviteRecords').onclick = openInviteRecords;
  // 批量补全手机号（授权码入池的号没有 loginid）。
  $('btnProfiles').onclick = () => startBatch('profiles', 'profiles/sync', '{}',
    j => '补全手机号开始（逐号查 user_info，号间 1.5 秒，进度见账号表上方）',
    '补全手机号：对缺少手机号或缺邀请归因的账号逐个查 user_info 补全（只读；号间 1.5 秒避免风控）。继续？');
  // 账号池筛选：搜索防抖 120ms；状态下拉/到期下拉即时；三者叠加，筛完自动回第一页。
  let accQTimer = null;
  $('accQ').addEventListener('input', () => {
    clearTimeout(accQTimer);
    accQTimer = setTimeout(() => renderAccounts((overviewData && overviewData.accounts) || []), 120);
  });
  $('accStatus').onchange = () => renderAccounts((overviewData && overviewData.accounts) || []);
  $('accExpFilter').onchange = () => renderAccounts((overviewData && overviewData.accounts) || []);
  $('btnAccReset').onclick = () => {
    $('accQ').value = ''; $('accStatus').value = 'all'; $('accExpFilter').value = 'all';
    renderAccounts((overviewData && overviewData.accounts) || []);
  };
  // 邀请页：复制链接 / 查看邀请记录 / 筛选 / 刷新
  $('invBody').addEventListener('click', async ev => {
    const c = ev.target.closest('button[data-copy]');
    if (c) {
      const ok = await copyText(c.dataset.copy, null);
      toast(ok ? '邀请链接已复制' : '复制失败，请手动选择链接', ok ? 'ok' : 'err');
      return;
    }
    const r = ev.target.closest('button[data-rec]');
    if (r) openInviteRecords(r.dataset.rec);
  });
  $('invFilter').onchange = renderInvites;
  $('btnInvitesReload').onclick = () => loadInvites(true);
  $('btnInviteClose').onclick = () => $('inviteVeil').classList.remove('on');
  // 打卡挑战：筛选 tabs / 搜索 / 刷新 / 批量任务 / 详情弹窗
  $('chalTabs').addEventListener('click', ev => {
    const b = ev.target.closest('button[data-f]');
    if (b) chalSetTab(b.dataset.f);
  });
  let chalQTimer = null;
  $('chalQ').addEventListener('input', () => {
    clearTimeout(chalQTimer);
    chalQTimer = setTimeout(() => { if (PG.chal) PG.chal.page = 0; renderChallenge(); }, 140);
  });
  $('btnChalReload').onclick = () => {
    loadChallenge(true);
    if (chalRwSub === 'rewards') loadChallengeRewards(true);
    if (chalRwSub === 'shop') loadChallengeShop(true);
  };
  // 二级页签：账号列表 / 奖励汇总
  $('chalSubTabs').addEventListener('click', ev => {
    const b = ev.target.closest('button[data-sub]');
    if (b) chalRwSetSub(b.dataset.sub);
  });
  $('chalRwTabs').addEventListener('click', ev => {
    const b = ev.target.closest('button[data-rf]');
    if (!b) return;
    chalRwFilter = b.dataset.rf;
    if (PG.chalRw) PG.chalRw.page = 0;
    renderChallengeRewards();
  });
  let chalRwQTimer = null;
  $('chalRwQ').addEventListener('input', () => {
    clearTimeout(chalRwQTimer);
    chalRwQTimer = setTimeout(() => { if (PG.chalRw) PG.chalRw.page = 0; renderChallengeRewards(); }, 140);
  });
  $('chalRwBody').addEventListener('click', async ev => {
    if (ev.target.closest('button[data-rwreset]')) {
      if ($('chalRwQ')) $('chalRwQ').value = '';
      chalRwFilter = 'all';
      if (PG.chalRw) PG.chalRw.page = 0;
      renderChallengeRewards();
      return;
    }
    const b = ev.target.closest('button[data-copy]');
    if (!b) return;
    try {
      await navigator.clipboard.writeText(b.dataset.copy);
      toast('已复制兑换码 ' + b.dataset.copy, 'ok');
    } catch (e) { toast('复制失败：' + e.message, 'err'); }
  });
  $('btnChalRwCopy').onclick = async () => {
    const rows = (LAST.chalRw || []).filter(it => it.redeem_code);
    if (!rows.length) { toast('当前列表没有虚拟券兑换码', 'err'); return; }
    const txt = rows.map(it => (it.prize_name || '') + '\t' + (it.nickname || it.uid) + '\t' + it.redeem_code).join('\n');
    try {
      await navigator.clipboard.writeText(txt);
      toast('已复制 ' + rows.length + ' 个兑换码（每行：奖品 账号 兑换码）', 'ok');
    } catch (e) { toast('复制失败：' + e.message, 'err'); }
  };
  $('btnChalCheckinAll').onclick = () => chalTaskStart('checkin', 'all');
  $('btnChalDrawAll').onclick = () => chalTaskStart('draw');
  $('btnChalClaimAll').onclick = () => chalTaskStart('claim');
  $('btnChalStop').onclick = chalTaskStop;
  $('btnChalClose').onclick = () => $('chalVeil').classList.remove('on');
  // 顽固失败弹层：点「处理」跳该号详情，用户可手动打卡或查原因。
  $('chalStubbornBox').addEventListener('click', ev => {
    const b = ev.target.closest('button[data-stub-uid]');
    if (!b) return;
    const uid = b.dataset.stubUid;
    $('chalVeil').classList.remove('on');
    if (chalUID === uid) openChallengeDetail(uid);
    else { chalUID = uid; openChallengeDetail(uid); }
  });
  // 详情弹窗头部快捷动作（打卡 / 抽奖）
  $('btnChalDetailCheckin').onclick = async ev => {
    const b = ev.currentTarget; b.disabled = true;
    try { await chalAction('checkin', b.dataset.u); } finally { b.disabled = false; }
  };
  $('btnChalDetailDraw').onclick = async ev => {
    const b = ev.currentTarget; b.disabled = true;
    try { await chalAction('draw', b.dataset.u); } finally { b.disabled = false; }
  };
  $('chalBody').addEventListener('click', async ev => {
    if (ev.target.closest('button[data-chalreset]')) {
      if ($('chalQ')) $('chalQ').value = '';
      chalSetTab('all');
      return;
    }
    const b = ev.target.closest('button[data-ca]');
    if (!b) return;
    if (b.dataset.ca === 'detail') { openChallengeDetail(b.dataset.u); return; }
    b.disabled = true;
    try { await chalAction(b.dataset.ca, b.dataset.u, b.dataset.rid); }
    finally { b.disabled = false; }
  });
  $('chalRewards').addEventListener('click', async ev => {
    const b = ev.target.closest('button[data-ca]');
    if (!b) return;
    b.disabled = true;
    try { await chalAction(b.dataset.ca, b.dataset.u, b.dataset.rid); }
    finally { b.disabled = false; }
  });
  // 兑换商店：商品卡点击 → 选号弹窗；数量/勾选/确认/取消/批量中止
  $('chalShopGrid').addEventListener('click', ev => {
    const b = ev.target.closest('button[data-shop-buy]');
    if (b) openShopPick(b.dataset.shopBuy);
  });
  $('btnShopClose').onclick = $('btnShopCancel').onclick = () => $('shopVeil').classList.remove('on');
  $('shopQty').onchange = () => { if (shopPick) { shopPick.qty = Number($('shopQty').value) || 1; renderShopPick(); } };
  $('shopAcctList').addEventListener('change', ev => {
    const c = ev.target.closest('input[data-shop-uid]');
    if (!c || !shopPick) return;
    if (c.checked) shopPick.selected.add(c.dataset.shopUid); else shopPick.selected.delete(c.dataset.shopUid);
    renderShopPick();
  });
  $('btnShopSelAll').onclick = () => {
    if (!shopPick) return;
    shopPick.selected = new Set((shopPick.item.accounts || []).filter(r => r.item_status === 'available' && r.nut_balance >= shopPick.item.nut_price).map(r => r.uid));
    renderShopPick();
  };
  $('btnShopSelNone').onclick = () => { if (!shopPick) return; shopPick.selected.clear(); renderShopPick(); };
  $('btnShopGo').onclick = shopConfirm;
  $('btnShopStop').onclick = shopTaskStop;
  $('inviteWho').onchange = () => {
    inviteUID = $('inviteWho').value;
    inviteOffset = 0;
    loadInviteRecords();
  };
  $('btnInvitePrev').onclick = () => {
    if (inviteOffset >= 20) { inviteOffset -= 20; loadInviteRecords(); }
  };
  $('btnInviteNext').onclick = () => {
    if (inviteOffset + 20 < inviteTotal) { inviteOffset += 20; loadInviteRecords(); }
  };
  $('btnInviteRefresh').onclick = loadInviteRecords;
  $('accBody').addEventListener('click', async ev => {
    const b = ev.target.closest('button[data-a]');
    if (!b) return;
    const u = b.dataset.u, a = b.dataset.a;
    if (a === 'remove' && !confirm('移除账号将删除池状态与 auths/ 下的凭证文件，且不可恢复。确认移除？')) return;
    if (a === 'disable' && !confirm('禁用后该账号不再参与选号，需手动解冻才能恢复。确认禁用？')) return;
    if (a === 'enable' && !confirm('重新启用该账号，让它立刻参与选号？')) return;
    // 小眼睛：按需拉取并切换显示明文密码（不随 overview 轮询下发）。
    if (a === 'show-password') {
      const cell = b.parentElement && b.parentElement.querySelector('.pw-text');
      if (PW_SHOWN[u]) {
        delete PW_SHOWN[u]; delete PW_CACHE[u];
        if (cell) { cell.textContent = '••••••'; cell.title = ''; }
        b.title = '查看密码'; b.innerHTML = ICON_EYE;
        return;
      }
      b.disabled = true;
      try {
        const d = await api('accounts/' + encodeURIComponent(u) + '/password');
        PW_CACHE[u] = d.password || '（未保存）';
        PW_SHOWN[u] = true;
        if (cell) { cell.textContent = PW_CACHE[u]; cell.title = PW_CACHE[u]; }
        else if (b.parentElement) {
          // mismatch 行没有初始 .pw-text：动态插一个展示明文。
          const sp = document.createElement('span');
          sp.className = 'pw-text'; sp.dataset.pwtext = u;
          sp.textContent = PW_CACHE[u]; sp.title = PW_CACHE[u];
          b.parentElement.appendChild(sp);
        }
        b.title = '隐藏密码';
        b.innerHTML = ICON_EYE_OFF;
      } catch (e) { toast(e.message, 'err'); }
      finally { b.disabled = false; }
      return;
    }
    // 「填写密码」：该账号之前已设过密码时，手动输入原密码（服务端先用密码登录校验有效性）。
    if (a === 'password') {
      const pw = prompt('请输入该账号的登录密码（会先用密码登录校验有效性，成功即保存并续期）');
      if (!pw) return;
      b.disabled = true;
      try {
        const r = await api('accounts/' + encodeURIComponent(u) + '/password', { method: 'POST', body: JSON.stringify({ password: pw }) });
        toast('密码校验通过，已保存并续期' + (r.expires_at ? '，到期 ' + new Date(r.expires_at).toLocaleString() : ''), 'ok');
      } catch (e) { toast(e.message, 'err'); }
      finally { b.disabled = false; loadOverview(true); }
      return;
    }
    // 凭证预览是只读 GET（服务端只回 token 前缀与长度），不走下面那条 POST 通用路径。
    if (a === 'cred') {
      try {
        const d = await api('accounts/' + encodeURIComponent(u) + '/json');
        alert('盘上这份凭证（脱敏）：\n' + JSON.stringify(d, null, 2));
      } catch (e) { toast(e.message, 'err'); }
      return;
    }
    // 优先消耗：标记/取消后立刻落盘到 state.json。
    if (a === 'prefer' || a === 'unprefer') {
      b.disabled = true;
      try {
        const r = await api('accounts/' + encodeURIComponent(u) + '/' + a, { method: 'POST', body: '{}' });
        toast(a === 'prefer' ? '已设为优先消耗' : '已取消优先消耗', 'ok');
      } catch (e) { toast(e.message, 'err'); }
      finally { b.disabled = false; loadOverview(true); }
      return;
    }
    // 换设备ID：生成新的 UUID4 并落盘（旧设备 ID 作废，后续登录使用新设备身份）。
    if (a === 'device-rotate') {
      b.disabled = true;
      try {
        const r = await api('accounts/' + encodeURIComponent(u) + '/device/rotate', { method: 'POST', body: '{}' });
        toast('设备 ID 已更换为 ' + r.device_id, 'ok');
      } catch (e) { toast(e.message, 'err'); }
      finally { b.disabled = false; loadOverview(true); }
      return;
    }
    b.disabled = true;
    try {
      const r = await api('accounts/' + encodeURIComponent(u) + '/' + a, { method: 'POST', body: '{}' });
      if (a === 'grants') {
        const gs = r.grants || [];
        toast(grantsMsg(gs), gs.some(g => g.error) ? 'err' : 'ok');
      } else if (a === 'balance') {
        // 单号刷新：按账号自己的口径回报，美元号不能回一个 0 积分。
        const acc = r.account;
        toast('额度已刷新' + (acc
          ? (isUSD(acc)
            ? '，已用 ' + fmtUSD(acc.used_usd || 0) + ' / 额度 ' + fmtUSD(acc.limit_usd || 0)
            : '，可用 ' + acc.credits +
              (acc.credits_total && acc.credits_total !== acc.credits ? '/' + acc.credits_total : ''))
          : ''), 'ok');
      } else if (a === 'probe') toast(r.message || '测活完成', r.passed ? 'ok' : 'err');
      else if (a === 'clear-cooldown') toast('已解除冷却', 'ok');
      else if (a === 'refresh') toast('这个号的 token 已换新' + (r.expires_at
        ? '，到期 ' + new Date(r.expires_at * 1000).toLocaleString() : ''), 'ok');
      else if (a === 'set-password' || a === 'renew-password' || a === 'auto-password' || a === 'change-password') toast((a === 'set-password' ? '已设密码并续期' : a === 'auto-password' ? '已自动设密码并续期' : a === 'change-password' ? '密码已修改并续期，新密码：' + (r.password || '') : '密码续期成功') + (r.expires_at
        ? '，到期 ' + new Date(r.expires_at).toLocaleString() : ''), 'ok');
      else if (a === 'disable') toast('已禁用', 'ok');
      else if (a === 'enable') toast('已启用', 'ok');
      else toast('已移除', 'ok');
    } catch (e) { toast(e.message, 'err'); }
    finally {
      b.disabled = false;
      const dm = b.closest('details.menu');
      if (dm) dm.open = false;
      loadOverview(true);
    }
  });

  $('btnModels').onclick = loadModels;
  // 模型筛选控件：输入框防抖 120ms（长列表不必逐字符重排），下拉即时。
  let mdQTimer = null;
  $('mdQ').addEventListener('input', () => {
    clearTimeout(mdQTimer);
    mdQTimer = setTimeout(() => { mdFilter.q = $('mdQ').value.trim(); renderModels(); }, 120);
  });
  for (const [id, key] of [['mdRealm', 'realm'], ['mdFn', 'fn'], ['mdSort', 'sort']]) {
    const el = $(id);
    if (!el) continue;
    el.onchange = () => { mdFilter[key] = el.value; renderModels(); };
  }
  $('mdReset').onclick = resetModelFilter;

  $('btnUsageReload').onclick = () => loadUsage();
  $('usDimTabs').addEventListener('click', ev => {
    const b = ev.target.closest('button[data-dim]');
    if (!b) return;
    usDim = b.dataset.dim;
    renderUsageDim();
  });
  $('usSort').onchange = () => { usSort = $('usSort').value; renderUsageDim(); };
  $('usChips').addEventListener('click', ev => {
    const b = ev.target.closest('button[data-h]');
    if (!b) return;
    usHours = b.dataset.h;
    document.querySelectorAll('#usChips .chip').forEach(c => c.classList.toggle('on', c === b));
    loadUsage();
  });

  $('logChips').addEventListener('click', ev => {
    const b = ev.target.closest('button[data-ch]');
    if (!b) return;
    logCh = b.dataset.ch;
    document.querySelectorAll('#logChips .chip').forEach(c => c.classList.toggle('on', c === b));
    loadLogs();
  });
  $('btnLogPin').onclick = () => {
    logPin = !logPin;
    $('btnLogPin').textContent = '自动滚动：' + (logPin ? '开' : '关');
  };
  bindRequestLogControls();

  $('cfgForm').addEventListener('input', ev => {
    if (DURATION_FIELDS.includes(ev.target.name)) markDurationFields();
  });
  $('btnCfgReload').onclick = loadConfig;
  const prb = $('btnProxyReload'); if (prb) prb.onclick = loadProxy;
  if ($('btnProxyBalance')) $('btnProxyBalance').onclick = refreshProxyBalance;
  const bindProxyActions = (body, attr, path, okText, confirmText) => {
    if (!body) return;
    body.addEventListener('click', async ev => {
      const b = ev.target.closest('button[' + attr + ']');
      if (!b) return;
      const addr = b.getAttribute(attr);
      if (!confirm(confirmText(addr))) return;
      try {
        const d = await api(path, { method: 'POST', body: JSON.stringify({ addr }) });
        toast(d.ok ? okText(addr) : '操作失败（IP 不在状态）', d.ok ? 'ok' : 'err');
        loadProxy();
      } catch (e) { toast('操作失败：' + e.message, 'err'); }
    });
  };
  bindProxyActions($('proxyBody'), 'data-proxy-release', 'proxy/release', a => '已释放 ' + a, a => '确认释放代理 IP ' + a + '？释放后该 IP 立即停止承接新请求，在飞请求完成后退出。');
  if ($('btnProxySettings')) $('btnProxySettings').onclick = openProxySettings;
  if ($('btnProxySettingsClose')) $('btnProxySettingsClose').onclick = () => closeProxySettings();
  if ($('btnProxyCancel')) $('btnProxyCancel').onclick = () => closeProxySettings();
  if ($('proxySettingsVeil')) $('proxySettingsVeil').addEventListener('click', ev => {
    if (ev.target === $('proxySettingsVeil')) closeProxySettings();
  });
  const pf = $('proxyForm'); if (pf) {
    pf.addEventListener('submit', ev => { ev.preventDefault(); saveProxyConfig(); });
    pf.addEventListener('input', ev => {
      if (ev.target && ev.target.id === 'proxySimConc') ev.target.dataset.touched = '1';
      proxyCalcHint();
    });
    pf.addEventListener('change', () => proxyCalcHint());
  }
  $('cfgForm').addEventListener('submit', async ev => {
    ev.preventDefault();
    if (DURATION_FIELDS.some(n => $('cfgForm').elements[n].classList.contains('invalid'))) {
      toast('有时长字段格式不对，已标红', 'err');
      return;
    }
    const btn = $('btnCfgSave');
    btn.disabled = true;
    try {
      const d = await api('config', { method: 'POST', body: JSON.stringify(collectConfig()) });
      // 密钥改了：本页立刻换上新的，否则下一次轮询就 401 把钥匙门弹出来。
      const nk = cfgLoaded.api_key || '';
      if (nk !== storedKey()) saveKey(nk);
      const f = d.restart_required || [];
      $('cfgNote').textContent = f.length ? ('已保存。重启后生效：' + f.join('、')) : '已保存，全部字段已热生效。';
      toast('配置已保存', 'ok');
    } catch (e) { toast('保存失败：' + e.message, 'err'); }
    finally { btn.disabled = false; }
  });

  const h = (location.hash || '#accounts').slice(1);
  go(TITLES[h] ? h : 'accounts');

  // 启动探测：需要密钥时由 401 拉出密钥门（本机免鉴权则静默通过）。
  api('overview').then(() => start()).catch(e => {
    if (!String(e.message).includes('密钥')) toast(e.message, 'err');
  });
}

document.addEventListener('DOMContentLoaded', boot);
