'use strict';
/* ══════════════════════════════════════════════════════════════════════════
   SOPHTEAM2API · Code 池控制台前端
   视图：账号池（Code 池账号） · 模型（目录 + 模型重定向） · 请求日志 · 错误分布 · API 密钥。
   - 密钥只存本机（localStorage），请求时以 Bearer 发出；
   - GET 带超时与同路径防重入，POST 给长任务留足时间；
   - 401 一律弹密钥框，不静默重试；
   - 所有用户数据经 esc() 转义后再拼进 HTML。
   ══════════════════════════════════════════════════════════════════════════ */

const LS_KEY = 'st2api.key', LS_THEME = 'st2api.theme';
const $ = id => document.getElementById(id);

let theme = 'auto';            // auto | light | dark
let view = 'accounts';
let refreshing = false;

/* ── 主题 ─────────────────────────────────────────────────────────── */
try { theme = localStorage.getItem(LS_THEME) || 'auto'; } catch (e) { theme = 'auto'; }

function effTheme() {
  return theme === 'auto'
    ? (matchMedia('(prefers-color-scheme: light)').matches ? 'light' : 'dark')
    : theme;
}
function applyTheme() {
  const eff = effTheme();
  document.documentElement.dataset.theme = eff;
  const ico = $('icoTheme');
  if (ico) {
    ico.innerHTML = eff === 'light'
      ? '<circle cx="8" cy="8" r="3"/><path d="M8 1v2M8 13v2M1 8h2M13 8h2M3.2 3.2l1.4 1.4M11.4 11.4l1.4 1.4M12.8 3.2l-1.4 1.4M4.6 11.4l-1.4 1.4"/>'
      : '<path d="M13.2 9.6A5.6 5.6 0 0 1 6.4 2.8a5.6 5.6 0 1 0 6.8 6.8z"/>';
  }
  const btn = $('btnTheme');
  if (btn) btn.title = eff === 'light' ? '切换到深色' : '切换到浅色';
}
addEventListener('change', applyTheme);

/* ── 转义与格式化 ─────────────────────────────────────────────────── */
function esc(s) {
  return String(s == null ? '' : s)
    .replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;').replace(/'/g, '&#39;');
}
function fmt(n) {
  if (n == null || n === '' || isNaN(Number(n))) return '0';
  return Number(n).toLocaleString('en-US');
}
function money(n) {
  if (n == null || isNaN(Number(n))) return '-';
  return Number(n).toFixed(2);
}
function fmtTime(t) {
  if (!t) return '-';
  const d = new Date(t);
  if (isNaN(d.getTime()) || d.getFullYear() < 2000) return '-';
  return d.toLocaleString('zh-CN', { hour12: false });
}
// credits 是引擎侧小数（实测 0.002–0.2），保留 3 位足够；0 显示为 0
function fmtCredits(v) {
  const n = Number(v || 0);
  if (!n) return '0';
  return n >= 1 ? String(Math.round(n * 100) / 100) : String(Math.round(n * 1000) / 1000);
}

/* ── Toast ───────────────────────────────────────────────────────── */
function toast(msg, cls) {
  const box = $('toasts');
  if (!box) return;
  const el = document.createElement('div');
  el.className = 'tst ' + (cls || '');
  el.textContent = msg;
  box.appendChild(el);
  setTimeout(() => el.remove(), 4200);
}

/* ── 弹层 ─────────────────────────────────────────────────────────── */
let dlgOnClose = null;
function openDlg(title, hint, bodyHTML, footHTML) {
  $('dlgTitle').textContent = title || '';
  $('dlgHint').textContent = hint || '';
  $('dlgBody').innerHTML = bodyHTML || '';
  $('dlgFoot').innerHTML = footHTML || '<div class="grow"></div><button data-close>关闭</button>';
  $('veil').classList.add('on');
  document.querySelectorAll('#dlgFoot [data-close]').forEach(b => { b.onclick = closeDlg; });
  const first = $('dlgBody').querySelector('input,textarea,select');
  if (first) setTimeout(() => first.focus(), 30);
}
function closeDlg() {
  $('veil').classList.remove('on');
  $('dlgBody').innerHTML = '';
  $('dlgFoot').innerHTML = '';
  keyDlgOpen = false;      // 下次 401 仍可再弹
  if (dlgOnClose) { const f = dlgOnClose; dlgOnClose = null; f(); }
}
$('veil').addEventListener('click', e => { if (e.target === $('veil')) closeDlg(); });
addEventListener('keydown', e => { if (e.key === 'Escape' && $('veil').classList.contains('on')) closeDlg(); });

/* ── 密钥 ─────────────────────────────────────────────────────────── */
let keyDlgOpen = false;
function getKey() {
  try { return localStorage.getItem(LS_KEY) || ''; } catch (e) { return ''; }
}
function openKeyDlg(msg) {
  if (keyDlgOpen) return;   // 轮询可能并发多个 401，只弹一次
  keyDlgOpen = true;
  openDlg('管理密钥', msg || '面板数据接口需要 SOPHTEAM_ADMIN_KEY（与服务端 .env 一致）。密钥只保存在本机浏览器。',
    '<label class="fld"><span class="lb">admin 密钥</span>' +
    '<input id="keyInput" type="password" autocomplete="off" placeholder="粘贴密钥后回车"></label>' +
    '<div class="state" id="keyState"></div>',
    '<div class="grow"></div><button data-close>取消</button>' +
    '<button class="primary" id="keySave">保存并继续</button>');
  const input = $('keyInput');
  input.value = getKey();
  const save = () => {
    const v = input.value.trim();
    if (!v) { $('keyState').className = 'state err'; $('keyState').textContent = '密钥不能为空'; return; }
    try { localStorage.setItem(LS_KEY, v); } catch (e) {}
    $('keyState').className = 'state ok';
    $('keyState').textContent = '已保存，正在重新加载…';
    keyDlgOpen = false;
    closeDlg();
    loadView(view, true);
  };
  $('keySave').onclick = save;
  input.onkeydown = e => { if (e.key === 'Enter') save(); };
}

/* ── 请求 ─────────────────────────────────────────────────────────── */
const API_GET_TIMEOUT = 15000;
const API_POST_TIMEOUT = 300000;
const apiInflight = new Map();

/**
 * api(path, opts) —— 统一请求封装。
 * opts: {method, body, quiet, timeoutMs}
 * - quiet：失败不弹 toast（轮询 / 切视图用）
 * - GET 同路径在途时直接跳过本轮，避免旧响应覆盖新响应
 */
async function api(path, opts = {}) {
  const method = String(opts.method || 'GET').toUpperCase();
  const polling = method === 'GET';
  const timeoutMs = Number(opts.timeoutMs) > 0 ? Number(opts.timeoutMs)
    : (polling ? API_GET_TIMEOUT : API_POST_TIMEOUT);
  if (polling && apiInflight.has(path)) {
    const e = new Error('上一次请求仍在进行中');
    e.skipped = true;
    throw e;
  }
  const headers = Object.assign({}, opts.headers || {});
  const k = getKey();
  if (k) headers['Authorization'] = 'Bearer ' + k;
  if (opts.body) headers['Content-Type'] = 'application/json';

  const ctl = typeof AbortController === 'function' ? new AbortController() : null;
  let timer = null;
  if (ctl) timer = setTimeout(() => ctl.abort(), timeoutMs);
  if (polling) apiInflight.set(path, true);

  try {
    // 去掉调用方可能带的前导斜杠：'/panel/api//code/...' 会触发 Go ServeMux 的 307
    // 路径清理重定向，浏览器跟随重定向时可能丢掉 Authorization 头导致 401。
    const r = await fetch('/panel/api/' + String(path).replace(/^\/+/, ''), {
      method, headers, body: opts.body || undefined, signal: ctl ? ctl.signal : undefined,
    });
    if (r.status === 401) {
      openKeyDlg('密钥无效或未填写。');   // 不受 quiet 影响：没有密钥时所有视图都是空的
      const e = new Error('未授权');
      e.status = 401;
      throw e;
    }
    const d = await r.json().catch(() => ({}));
    if (!r.ok) {
      const e = new Error(d.error || ('HTTP ' + r.status));
      e.status = r.status; e.data = d;
      throw e;
    }
    return d;
  } catch (e) {
    if (e && e.name === 'AbortError') throw new Error('请求超时（' + Math.round(timeoutMs / 1000) + ' 秒无响应）');
    throw e;
  } finally {
    if (timer) clearTimeout(timer);
    if (polling) apiInflight.delete(path);
  }
}

/* ── 视图路由 ─────────────────────────────────────────────────────── */
const VIEWS = {
  accounts: { ttl: '账号池', meta: 'Code 池 · 多账号 SAT 凭证 · /code/v1 轮询选号，失败自动冷却换号', action: '添加账号' },
  models:   { ttl: '模型', meta: '引擎目录 · 倍率 · 窗口 · 实测', action: '刷新' },
  welfare:  { ttl: '福利中心', meta: '每日签到 · 领奖 · 提现到余额（500,000 tokens = ¥1）· 每天自动', action: '一键日常' },
  agent:    { ttl: 'Agent 通道', meta: 'SophTeam Agent · /agent/v1 · 信控额度（SOPHTEAM）· Web 会话 → 团队域 Agent', action: '刷新' },
  logs:     { ttl: '请求日志', meta: 'Code 通道请求明细 · 每次请求用了哪个账号', action: '刷新' },
  errors:   { ttl: '错误分布', meta: '上游原始错误 → 客户端看到的错误', action: '刷新' },
  keys:     { ttl: 'API 密钥', meta: '下游调用密钥（sk-…）· 调 /code/v1 · 一把 key 用整条 Code 池', action: '新建密钥' },
};

// agentPaused 服务端暂停 Agent 通道（SOPHTEAM_AGENT_ENABLED=false，healthz.agent.paused）：
// 隐藏导航与视图；直接访问 #agent 回落账号池。
let agentPaused = false;

// applyAgentPaused 按暂停状态隐藏 Agent 通道的侧栏入口与整个视图。
function applyAgentPaused() {
  const link = document.querySelector('.nav a[data-view="agent"]');
  if (link) { const li = link.closest('li'); if (li) li.hidden = true; }
  const sec = $('view-agent');
  if (sec) sec.hidden = true;
}

function showView(v) {
  if (v === 'agent' && agentPaused) v = 'accounts';
  if (!VIEWS[v]) v = 'accounts';
  view = v;
  document.querySelectorAll('.view').forEach(el => { el.hidden = el.id !== 'view-' + v; });
  document.querySelectorAll('.nav a').forEach(a => a.classList.toggle('on', a.dataset.view === v));
  const meta = VIEWS[v];
  $('ttl').textContent = meta.ttl;
  $('subMeta').textContent = meta.meta;
  $('btnAction').textContent = meta.action;
  if (location.hash.slice(1) !== v) history.replaceState(null, '', '#' + v);
  clearTimeout(logsTimer); logsTimer = null;
  clearTimeout(cpTimer); cpTimer = null;
  clearTimeout(welfareTimer); welfareTimer = null;
  loadView(v);
}

let pendingView = null;
async function loadView(v, force) {
  // 上一次加载还在跑时切换页签：记下最后一次意图，结束后补加载。
  if (refreshing && !force) { pendingView = v; return; }
  refreshing = true;
  try {
    if (v === 'accounts') await loadCodePool();
    else if (v === 'models') await loadModelsView(false);
    else if (v === 'welfare') await loadWelfare();
    else if (v === 'agent') await loadAgent();
    else if (v === 'logs') await loadLogs();
    else if (v === 'errors') await loadErrorStats();
    else if (v === 'keys') await loadKeys();
    setConn(true);
  } catch (e) {
    if (e && e.skipped) return;
    setConn(false);
    if (!(e && e.status === 401)) toast(e.message || '加载失败', 'err');
  } finally {
    refreshing = false;
    const next = pendingView;
    pendingView = null;
    if (next && next !== v) setTimeout(() => loadView(next, true), 0);
  }
}

function setConn(ok) {
  const p = $('navPulse'), s = $('navState');
  if (!p || !s) return;
  p.className = 'pulse' + (ok ? '' : ' bad');
  s.textContent = ok ? '已连接' : '连接异常';
}

/* ── Code 池（多账号 SAT 凭证） ──────────────────────────────────── */
let cpData = null;
let cpTimer = null;
const CP_INTERVAL = 10000;
let cpDelay = CP_INTERVAL;
let cpLoading = false, cpReload = false;

/* ── 模型目录（参考 xhx2api #models：表格 + 搜索/特征筛选/排序 + 实测）────
   数据源 GET /panel/api/code/models：每次调用都做一次 initialize 握手（不消耗额度），
   取引擎 available_models_update：value(别名) / displayName / priceFactor /
   maxInputTokens / maxOutputTokens / availableContextWindows / isDefault / scene。
   「实测」取自请求日志（最近 2000 条）：按模型统计成功中位耗时与失败次数。 */
let mdAll = [];
let mdLoadedAt = 0;
let mdFilter = { q: '', cap: '', sort: 'default' };
let mdStats = {};

function mdNorm(s) { return String(s == null ? '' : s).trim().toLowerCase(); }
function mdRateOf(m) { const n = Number(m && m.priceFactor); return isFinite(n) ? n : 999; }
function mdWindowMax(m) { const ws = (m && m.availableContextWindows) || []; return ws.length ? Math.max.apply(null, ws) : 0; }
function mdFmtLen(n) {
  n = Number(n || 0);
  if (!n) return '—';
  if (n >= 1000000) return (Math.round(n / 100000) / 10) + 'M';
  if (n >= 1000) return Math.round(n / 1000) + 'K';
  return String(n);
}
function mdRateText(v) { const n = Number(v); return isFinite(n) ? '×' + n : '—'; }
function mdMatch(m, f) {
  f = f || mdFilter;
  if (f.cap === 'default' && !m.isDefault) return false;
  if (f.cap === 'window1m' && mdWindowMax(m) < 1000000) return false;
  if (f.cap === 'cheap' && mdRateOf(m) > 0.5) return false;
  if (f.q) {
    const text = [m.value, m.displayName, m.scene].filter(Boolean).join(' ').toLowerCase();
    for (const kw of f.q.toLowerCase().split(/\s+/).filter(Boolean)) if (!text.includes(kw)) return false;
  }
  return true;
}
function mdSortList(list, f) {
  const arr = list.slice();
  if (!f || f.sort === 'default') return arr;
  if (f.sort === 'rate') return arr.sort((a, b) => mdRateOf(a) - mdRateOf(b) || String(a.value).localeCompare(String(b.value)));
  if (f.sort === 'context') return arr.sort((a, b) => (b.maxInputTokens || 0) - (a.maxInputTokens || 0));
  if (f.sort === 'output') return arr.sort((a, b) => (b.maxOutputTokens || 0) - (a.maxOutputTokens || 0));
  if (f.sort === 'name') return arr.sort((a, b) => String(a.value).localeCompare(String(b.value)));
  return arr;
}
function mdModelStats(m) {
  const keys = Array.from(new Set([mdNorm(m.value), mdNorm(m.displayName)].filter(Boolean)));
  let ok = 0, fail = 0, lats = [];
  for (const k of keys) {
    const s = mdStats[k];
    if (!s) continue;
    ok += s.ok || 0; fail += s.fail || 0;
    if (s.lats && s.lats.length) lats = lats.concat(s.lats);
  }
  lats.sort((a, b) => a - b);
  return { ok, fail, median: lats.length ? lats[Math.floor(lats.length / 2)] : 0 };
}
function mdRowHtml(m) {
  const tags = [];
  if (m.isDefault) tags.push('<span class="tag ok">默认</span>');
  if (mdWindowMax(m) >= 1000000) tags.push('<span class="tag mute" title="可用窗口档位含 1M">1M 窗口</span>');
  if (m.scene) tags.push('<span class="tag mute">' + esc(m.scene) + '</span>');
  let rate;
  if (m.priceFactor === 0) rate = '<span class="tag ok">免费</span>';
  else rate = '<span class="num">' + esc(mdRateText(m.priceFactor)) + '</span>' +
    (m.originPriceFactor && m.originPriceFactor !== m.priceFactor ? ' <s style="color:var(--ink-3)">' + esc(mdRateText(m.originPriceFactor)) + '</s>' : '');
  const wins = (m.availableContextWindows || []).map(mdFmtLen).join(' / ') || '—';
  const st = mdModelStats(m);
  const stats = [];
  if (st.median) stats.push('<span title="请求日志中该模型成功请求的中位耗时">' + fmt(st.median) + 'ms</span>');
  if (st.fail) stats.push('<span class="tag bad" title="请求日志中该模型的失败次数">失败 ' + fmt(st.fail) + '</span>');
  return '<tr>' +
    '<td class="mark" aria-hidden="true"><i></i></td>' +
    '<td class="who" title="' + esc(m.displayName || '') + '"><div class="nm"><span class="md-copy" data-copy="' + esc(m.value) + '" title="点击复制模型 ID">' + esc(m.value) + '</span></div>' +
      (m.displayName ? '<div class="id">' + esc(m.displayName) + '</div>' : '') + '</td>' +
    '<td class="num">' + rate + '</td>' +
    '<td class="tags-cell">' + (tags.join(' ') || '<span class="muted">—</span>') + '</td>' +
    '<td class="num">' + esc(wins) + '</td>' +
    '<td class="num">' + esc(mdFmtLen(m.maxInputTokens)) + '</td>' +
    '<td class="num">' + esc(mdFmtLen(m.maxOutputTokens)) + '</td>' +
    '<td class="num">' + (stats.join(' ') || '<span class="muted">—</span>') + '</td>' +
  '</tr>';
}
function renderModels() {
  const tb = $('mdBody');
  if (!tb) return;
  const filtered = mdSortList(mdAll.filter(m => mdMatch(m)), mdFilter);
  tb.innerHTML = filtered.length ? filtered.map(mdRowHtml).join('')
    : '<tr><td colspan="8"><div class="empty">' + (mdAll.length ? '没有符合当前筛选条件的模型' : '目录为空（未登录或引擎不可达？点「从引擎刷新」重试）') + '</div></td></tr>';
  if ($('mdNote')) {
    $('mdNote').textContent = mdLoadedAt ? '目录更新于 ' + fmtTime(mdLoadedAt) : '—';
  }
  if ($('mdCount')) {
    const on = !!(mdFilter.q || mdFilter.cap);
    $('mdCount').textContent = mdAll.length ? (on ? '命中 ' + filtered.length + ' / ' + mdAll.length + ' 个模型' : mdAll.length + ' 个模型') : '';
  }
}
async function loadModelStats() {
  try {
    const d = await api('/requests?limit=2000', { quiet: true });
    const entries = (d && d.entries) || [];
    const st = {};
    for (const e of entries) {
      const k = mdNorm(e.model);
      if (!k) continue;
      const o = st[k] || (st[k] = { lats: [], ok: 0, fail: 0 });
      if (e.status >= 200 && e.status < 400) {
        o.ok++;
        if (e.latency_ms > 0) o.lats.push(e.latency_ms);
      } else {
        o.fail++;
      }
    }
    mdStats = st;
  } catch (e) { /* 统计失败不影响目录展示 */ }
}
async function loadModelsView(force) {
  loadRedirects().catch(() => {});   // 重定向与模型目录同页，失败不拖垮目录
  if (!force && mdAll.length) { renderModels(); return; }
  const note = $('mdNote');
  if (note) note.textContent = '加载中…（initialize 握手约 3–10 秒）';
  try {
    const r = await api('/code/models', { timeoutMs: 60000, quiet: true });
    mdAll = r.models || [];
    mdLoadedAt = Date.now();
  } catch (e) {
    if (e.status !== 401) {
      if (note) note.textContent = '加载失败：' + (e.message || '');
      if (!mdAll.length) renderModels();
      toast(e.message || '模型目录加载失败', 'err');
    }
    return;
  }
  await loadModelStats();
  renderModels();
}

async function loadCodePool(afterChange = false) {
  if (view !== 'accounts' || document.hidden) return;
  if (cpLoading) {
    // 写操作可能晚于在途列表，完成后只补一次读取。
    if (afterChange) cpReload = true;
    return;
  }
  clearTimeout(cpTimer); cpTimer = null;
  cpLoading = true;
  let retry = true;
  try {
    const acc = await api('/code/accounts', { quiet: true });
    if (!Array.isArray(acc.accounts)) throw new Error('账号列表响应异常');
    cpDelay = CP_INTERVAL;
    if (view !== 'accounts' || document.hidden) return;
    cpData = acc;
    renderCodePool();
    setConn(true);
  } catch (e) {
    retry = e.status !== 401;
    cpDelay = retry ? Math.min(cpDelay * 2, 60000) : CP_INTERVAL;
    if (view === 'accounts') setConn(false);
    throw e;
  } finally {
    cpLoading = false;
    if (retry && view === 'accounts' && !document.hidden) {
      cpTimer = setTimeout(() => loadCodePool().catch(() => {}), cpReload ? 0 : cpDelay);
    }
    cpReload = false;
  }
}

function codePoolVisibility() {
  clearTimeout(cpTimer); cpTimer = null;
  if (!document.hidden && view === 'accounts' && !keyDlgOpen) loadCodePool().catch(() => {});
}

async function refreshCodeUsage() {
  const btn = $('cpUsage');
  if (btn.disabled) return;
  btn.disabled = true;
  btn.textContent = '查询中…';
  try {
    const r = await api('/code/accounts/usage', { method: 'POST', timeoutMs: 90000 });
    const failed = r.accounts.filter(a => a.quota_error).length;
    toast(failed ? '有 ' + failed + ' 个账号用量查询失败，详见用量列' : '已读取用量（缓存 60 秒）', failed ? 'err' : 'ok');
    await loadCodePool(true);
  } catch (e) {
    if (e.status !== 401) toast(e.message || '用量查询失败', 'err');
  } finally {
    btn.disabled = false;
    btn.textContent = '查询用量';
  }
}

function renderCodePool() {
  const st = cpData.stats || {};
  $('cpStats').innerHTML = [
    ['账号', fmt(st.total)], ['启用', fmt(st.enabled)],
    ['已登录', fmt(st.logged_in), st.logged_in ? 'good' : 'warn'],
    ['冷却', fmt(st.cooling), st.cooling ? 'warn' : ''],
    ['可用', fmt(st.available), st.available ? 'good' : 'warn'],
    ['可用号预付（已知 ' + fmt(st.available_prepaid_known) + ' 个' + (Number(st.available_prepaid_estimated) > 0 ? '，含 ' + fmt(st.available_prepaid_estimated) + ' 个按赠金近似' : '') + '）', st.available_prepaid_known ? '¥' + money(st.available_prepaid) : '—'],
    ['累计请求', fmt(st.requests)],
  ].map(([k, v, cls]) =>
    `<div class="stat ${cls || ''}"><div class="v">${esc(v)}</div><div class="k">${esc(k)}</div></div>`).join('');
  syncScheduleUi(cpData.schedule);
  renderCodePoolRows();
  renderCodePoolEvents();
}

// syncScheduleUi 把服务端调度策略（cpData.schedule）回填到「调度 / 批次」控件。
function syncScheduleUi(sch) {
  const sel = $('cpMode'), inp = $('cpBatch'), hint = $('cpSchedHint');
  if (!sel || !inp) return;
  const mode = (sch && sch.mode) || 'fill';
  const batch = (sch && sch.batch) || 1;
  if (document.activeElement !== sel) sel.value = mode;
  if (document.activeElement !== inp) inp.value = batch;
  if (hint) {
    hint.textContent = (mode === 'rr'
      ? '轮询：只在前 ' + batch + ' 个可用号里轮转'
      : (batch > 1 ? '紧着刷：只打第 1 个可用号（批次 ' + batch + ' 下其余号仅保留既有会话）' : '紧着刷：第 1 个号 402 冷却后自动换下一个'))
      + ' · 干净号优先 · 预付余额少的先刷';
  }
}

// saveSchedule 面板改「调度 / 批次」→ PATCH /code/schedule，立即生效并落盘。
async function saveSchedule() {
  const mode = $('cpMode').value;
  let batch = parseInt($('cpBatch').value, 10);
  if (!(batch >= 1)) batch = 1;
  try {
    const r = await api('/code/schedule', { method: 'PATCH', body: JSON.stringify({ mode: mode, batch: batch }) });
    const sch = (r && r.schedule) || { mode: mode, batch: batch };
    toast('调度已更新：' + (sch.mode === 'rr' ? '轮询' : '紧着刷') + ' · 批次 ' + sch.batch, 'ok');
    await loadCodePool(true);
  } catch (e) { if (e.status !== 401) toast(e.message || '调度设置失败', 'err'); }
}

/* ── 账号表排序 + 分页（纯前端：列表每次轮询全量下发，这里负责排序与分页） ─────
   - 点列头排序：升序 → 降序 → 回到池内顺序（三态循环），表头箭头指示方向（data-dir）。
   - 未知值（旧快照 prepaid=null）无论升降序都排最后；同值按池内顺序（稳定）。
   - 每页 20 / 50 / 100 / 全部；页码只在本次会话内保持（数据刷新不跳页），
     排序与每页条数存 localStorage（下次打开仍生效）。 */
const CP_PAGE_SIZES = [20, 50, 100, 0]; // 0 = 全部
const LS_CP_SORT = 'st2api.cpSort', LS_CP_PAGE = 'st2api.cpPageSize';
const cpSortKeys = {
  name:      { dir: 1,  val: a => String(a.label || a.id || '').toLowerCase() },
  logged:    { dir: 1,  val: a => (a.logged_in ? 1 : 0) },                        // 升序：未登录在前
  state:     { dir: 1,  val: a => (!a.enabled ? 3 : a.cooling ? 1 : !a.logged_in ? 2 : 0) }, // 可用→冷却→未登录→禁用
  balance:   { dir: 1,  val: a => Number(a.balance) || 0 },
  prepaid:   { dir: 1,  val: a => (a.prepaid == null ? null : Number(a.prepaid) || 0) }, // 升序 = 少→多（同调度先刷）
  requests:  { dir: -1, val: a => Number(a.requests) || 0 },
  last_used: { dir: -1, val: a => (a.last_used_at ? Date.parse(a.last_used_at) || 0 : 0) },
  expires:   { dir: 1,  val: a => (a.expires_at ? Date.parse(a.expires_at) || 0 : 0) },
};
let cpSort = { key: '', dir: 1 }; // key 为空 = 池内顺序（默认）
let cpPage = 1;
let cpPageSize = 20;

(function cpLoadPrefs() {
  try {
    const o = JSON.parse(localStorage.getItem(LS_CP_SORT) || 'null');
    if (o && typeof o.key === 'string' && Object.prototype.hasOwnProperty.call(cpSortKeys, o.key)) {
      cpSort = { key: o.key, dir: o.dir === -1 ? -1 : 1 };
    }
  } catch (e) { /* 首次使用 / 测试环境无存储 */ }
  try {
    const n = Number(localStorage.getItem(LS_CP_PAGE));
    if (CP_PAGE_SIZES.indexOf(n) >= 0) cpPageSize = n;
  } catch (e) {}
})();

// cpSortAccounts 按当前排序偏好返回排好的账号（不改原数组）。
function cpSortAccounts() {
  const list = ((cpData && cpData.accounts) || []).slice();
  const def = cpSortKeys[cpSort.key];
  if (!def) return list;
  const dir = cpSort.dir === -1 ? -1 : 1;
  return list
    .map((a, i) => ({ a, i }))
    .sort((x, y) => {
      const va = def.val(x.a), vb = def.val(y.a);
      const ma = va == null, mb = vb == null;
      if (ma !== mb) return ma ? 1 : -1;          // 未知值始终排最后
      if (!ma) {
        const c = (typeof va === 'number' && typeof vb === 'number')
          ? va - vb
          : String(va).localeCompare(String(vb), 'zh-CN', { numeric: true });
        if (c) return c * dir;
      }
      return x.i - y.i;                            // 同值按池内顺序（稳定）
    })
    .map(o => o.a);
}

// cpSyncSortHeaders 把当前排序状态同步到表头箭头（data-dir / aria-sort）。
function cpSyncSortHeaders() {
  const tbl = $('cpTable');
  if (!tbl) return;
  tbl.querySelectorAll('th[data-cpsort]').forEach(th => {
    if (cpSort.key !== th.getAttribute('data-cpsort')) {
      th.removeAttribute('data-dir');
      return;
    }
    th.setAttribute('data-dir', cpSort.dir === -1 ? '-1' : '1');
  });
}

// cpBindSortHeaders 绑定列头点击：同一列循环 升序 → 降序 → 池内顺序。
function cpBindSortHeaders() {
  const tbl = $('cpTable');
  if (!tbl) return;
  tbl.querySelectorAll('th[data-cpsort]').forEach(th => {
    th.onclick = () => {
      const key = th.getAttribute('data-cpsort');
      const def = cpSortKeys[key];
      if (!def) return;
      if (cpSort.key !== key) cpSort = { key: key, dir: def.dir };
      else if (cpSort.dir === def.dir) cpSort.dir = -cpSort.dir;
      else cpSort = { key: '', dir: 1 };
      cpPage = 1;
      try { localStorage.setItem(LS_CP_SORT, JSON.stringify(cpSort)); } catch (e) {}
      renderCodePoolRows();
    };
  });
}

// renderCodePager 渲染底部分页条：范围 / 总页数 / 每页条数 / 首页·上页·下页·末页。
function renderCodePager(total, start, shown, pages) {
  const box = $('cpPager');
  if (!box) return;
  if (!total) { box.innerHTML = ''; return; }
  const opts = CP_PAGE_SIZES.map(n =>
    `<option value="${n}"${n === cpPageSize ? ' selected' : ''}>${n === 0 ? '全部' : n + ' 条/页'}</option>`).join('');
  const atFirst = cpPage <= 1, atLast = cpPage >= pages;
  box.innerHTML =
    `<span>第 ${start + 1}–${start + shown} 个 / 共 ${fmt(total)} 个 · 第 ${cpPage} / ${pages} 页</span>` +
    `<span class="grow"></span>` +
    `<label>每页 <select id="cpPageSize" aria-label="每页显示条数">${opts}</select></label>` +
    `<button type="button" class="xs" data-cppage="first"${atFirst ? ' disabled' : ''}>« 首页</button>` +
    `<button type="button" class="xs" data-cppage="prev"${atFirst ? ' disabled' : ''}>‹ 上一页</button>` +
    `<button type="button" class="xs" data-cppage="next"${atLast ? ' disabled' : ''}>下一页 ›</button>` +
    `<button type="button" class="xs" data-cppage="last"${atLast ? ' disabled' : ''}>末页 »</button>`;
  box.querySelectorAll('[data-cppage]').forEach(b => {
    b.onclick = () => {
      const act = b.getAttribute('data-cppage');
      if (act === 'first') cpPage = 1;
      else if (act === 'prev') cpPage -= 1;
      else if (act === 'next') cpPage += 1;
      else if (act === 'last') cpPage = pages;
      renderCodePoolRows();
    };
  });
  const sel = box.querySelector('#cpPageSize');
  if (sel) sel.onchange = () => {
    const n = Number(sel.value);
    cpPageSize = CP_PAGE_SIZES.indexOf(n) >= 0 ? n : 20;
    cpPage = 1;
    try { localStorage.setItem(LS_CP_PAGE, String(cpPageSize)); } catch (e) {}
    renderCodePoolRows();
  };
}

function renderCodePoolRows() {
  const all = cpSortAccounts();
  const size = cpPageSize > 0 ? cpPageSize : Math.max(all.length, 1);
  const pages = Math.max(1, Math.ceil(all.length / size));
  if (cpPage > pages) cpPage = pages;
  if (cpPage < 1) cpPage = 1;
  const start = (cpPage - 1) * size;
  const rows = all.slice(start, start + size);
  $('cpRows').innerHTML = rows.map(a => {
    const cls = !a.enabled ? 'off' : (a.cooling ? 'cool' : '');
    return `<tr class="${cls}">
    <td class="mark"><i></i></td>
    <td class="who"><div class="nm">${a.in_window ? '<span class="tag ok" title="调度窗口排名，轮询按游标选号，已有会话优先沿用原账号">' + (a.window_rank ? '先刷 ' + esc(a.window_rank) : '调度中') + '</span> ' : ''}${esc(a.label || a.id)}${a.primary ? ' <span class="tag mute">主账号</span>' : ''}</div>
      <div class="id">${esc(a.id)}</div></td>
    <td>${a.logged_in ? '<span class="tag ok">已登录</span>' : '<span class="tag bad">未登录</span>'}</td>
    <td>${a.has_lease ? '<span class="tag ok">有</span>' : '<span class="tag mute">无</span>'}</td>
    <td>${!a.enabled ? '<span class="tag mute">已禁用</span>' : (a.cooling
      ? '<span class="tag warn" title="' + esc('连败 ' + (a.fail_streak || 1) + ' 次，上次错误：' + (a.last_error || '') + '（退避随连败次数指数增长，成功一次即清零）') + '">冷却至 ' + esc(fmtTime(a.cooldown_until)) + (a.fail_streak > 1 ? ' · 连败 ' + a.fail_streak : '') + '</span>'
      : !a.logged_in ? '<span class="tag mute">不可用</span>'
      : '<span class="tag ok" title="' + esc((a.fail_streak ? '曾连败 ' + a.fail_streak + ' 次，当前未冷却（连败号会排在干净号之后）' : '可用（干净号，调度优先）')) + '">可用</span>')}</td>
    <td style="font-size:12px">${quotaCell(a)}</td>
    <td style="font-size:12px">${prepaidCell(a)}</td>
    <td style="font-size:12px">${usageCell(a)}</td>
    <td class="num" title="${esc(a.last_error || '')}">${fmt(a.requests)} / <span style="color:${a.errors ? 'var(--bad)' : 'inherit'}">${fmt(a.errors)}</span></td>
    <td class="sub" style="font-size:11.5px">${a.last_used_at ? esc(fmtTime(a.last_used_at)) : '-'}</td>
    <td class="sub" style="font-size:11.5px">${a.expires_at ? esc(fmtTime(a.expires_at)) : '-'}</td>
    <td class="c-acts"><div class="acts">
      <button data-cpact="toggle" data-id="${esc(a.id)}" data-on="${a.enabled ? '0' : '1'}">${a.enabled ? '禁用' : '启用'}</button>
      <button data-cpact="reset" data-id="${esc(a.id)}">清冷却</button>
      <button data-cpact="quota" data-id="${esc(a.id)}">补额度</button>
      ${a.primary ? '' : `<button class="danger" data-cpact="del" data-id="${esc(a.id)}">删除</button>`}
    </div></td>
  </tr>`;
  }).join('') || '<tr><td colspan="12"><div class="empty"><div class="big">Code 池为空</div>点右上「添加账号」用 Web 会话换一份 code 凭证入池</div></td></tr>';
  $('cpRows').querySelectorAll('[data-cpact]').forEach(b => {
    b.onclick = () => codePoolAction(b.dataset.cpact, b.dataset.id, b.dataset.on === '1');
  });
  renderCodePager(all.length, start, rows.length, pages);
  cpSyncSortHeaders();
}

// quotaCell 额度列只展示「可用余额（含信控）」：Token Plan 的 credits（REWARD 2400/2400 等）
// 只有 stkp 密钥调 GLM-5.2 才用得到，与 Code 通道取 SAT 是两本账；放在号池看板会让人误以为
// 那是号还能刷的额度，所以不展示（接口字段保留，stkp 用量另查 /api/orgs/{id}/token-plan/account）。
function quotaCell(a) {
  const parts = [];
  if (a.balance != null && (a.balance || a.gift || a.credit_limit)) {
    parts.push('可用余额 ¥' + money(a.balance) + (a.credit_limit ? ' <span class="sub">含信控 ¥' + money(a.credit_limit) + '</span>' : ''));
  }
  if (!parts.length) {
    return a.quota_at ? '<span class="sub">-</span>' : '<span class="tag warn">待补额度</span>';
  }
  const age = a.quota_at ? snapAge(a.quota_at) : null;
  let at = '';
  if (age) {
    // auto：存了 Web 会话 refreshToken 且在调度窗口内（后台定时刷新余额）；
    // dormant：存了 refreshToken 但不在窗口内（休眠号，入窗后才会自动刷新）。
    const auto = !!(a.web_refresh && a.in_window);
    const dormant = !!(a.web_refresh && !a.in_window);
    let txt, bad = false, tip;
    if (auto && a.web_error) {
      bad = true;
      txt = '快照 ' + age.txt + ' · 自动刷新失败';
      tip = '已存 Web 会话 refreshToken（后台定时自动刷新余额）；最近一次失败：' + a.web_error +
        '。点「补额度」粘贴含 refreshToken 的整段 authorized-token 可重试/恢复';
    } else if (auto && age.stale) {
      bad = true;
      txt = '快照 ' + age.txt + ' · 自动刷新未生效';
      tip = '已存 Web 会话 refreshToken（后台定时自动刷新余额），但快照已超过 2 小时未更新：检查后台日志或重新粘贴会话';
    } else if (auto) {
      txt = '自动刷新 · 快照 ' + age.txt;
      tip = '已存 Web 会话 refreshToken：后台定时用 refreshToken 换新并查一次余额，自动更新快照（' + fmtTime(a.quota_at) + '）';
    } else if (dormant) {
      txt = '快照 ' + age.txt + ' · 入窗后自动刷新';
      tip = '已存 Web 会话 refreshToken；账号不在调度窗口（休眠不接流量），进入窗口后后台会自动刷新余额。快照时间 ' + fmtTime(a.quota_at);
    } else if (a.web_error) {
      bad = true;
      txt = '快照 ' + age.txt + ' · Web 会话失效';
      tip = 'Web 会话自动刷新已停用：' + a.web_error + '。点「补额度」粘贴含 refreshToken 的整段 authorized-token 可重新启用';
    } else {
      bad = age.stale;
      txt = '快照 ' + age.txt + (bad ? ' · 不自动更新' : '');
      tip = '额度是 Web 会话快照（' + fmtTime(a.quota_at) + '，' + age.txt + '），不随请求自动更新' + (bad ? '，已过期' : '') +
        '；粘贴含 refreshToken 的整段 authorized-token 可启用后台自动刷新；点「补额度」或顶部「批量补额度」刷新';
    }
    at = '<div class="sub" style="font-size:11px' + (bad ? ';color:var(--warn)' : '') + '" title="' + esc(tip) + '">' +
      esc(txt) + '</div>';
  }
  return parts.join('<br>') + at;
}

// snapAge 把快照时间换算成相对时长并标记是否过期（≥2h）。
// 余额来自 Web 会话快照（只有「补额度」或 402 才更新），不会随请求自动变化；
// 快照过期时必须让人一眼看出数字是旧的，否则会误以为「刷了几万次还没扣费」。
function snapAge(at) {
  const t = Date.parse(at || '');
  if (!t || isNaN(t)) return null;
  const mins = Math.max(0, Math.floor((Date.now() - t) / 60000));
  let txt;
  if (mins < 1) txt = '刚刚';
  else if (mins < 60) txt = mins + ' 分钟前';
  else if (mins < 48 * 60) txt = (mins / 60).toFixed(1) + ' 小时前';
  else txt = Math.floor(mins / 1440) + ' 天前';
  return { txt: txt, stale: mins >= 120 };
}

// prepaidCell：预付余额 = 充值余额 + 赠送余额（可用余额扣掉信控）。
// 租约 POST /runtime/leases 只看这一项：<=0 则取 SAT 恒 402 quota_exhausted。
function prepaidCell(a) {
  if (a.prepaid == null) {
    return a.quota_at
      ? '<span class="sub" title="旧快照没有预付余额字段：点该行「补额度」刷新">未知</span>'
      : '<span class="sub" title="尚未抓取额度快照">-</span>';
  }
  const v = Number(a.prepaid) || 0;
  if (v <= 0) {
    return '<span class="tag bad" title="充值 + 赠送为 0：租约准入不过，取 SAT 会 402 quota_exhausted">¥0 无预付</span>';
  }
  const gift = Number(a.gift) || 0;
  const recharge = Math.max(v - gift, 0);
  const age = a.quota_at ? snapAge(a.quota_at) : null;
  const auto = !!(a.web_refresh && a.in_window);
  const tip = age ? ' title="' + esc('快照于 ' + fmtTime(a.quota_at) + '（' + age.txt + '）' + (auto ? '，后台定时自动刷新' : '，不自动更新') + '；点「补额度」可立即刷新') + '"' : '';
  return '<b' + tip + '>¥' + money(v) + '</b><div class="sub" style="font-size:11px">充值 ' + money(recharge) + ' + 赠金 ' + money(gift) + '</div>';
}

function usageCell(a) {
  const at = a.usage_at ? '<div class="sub">查询于 ' + esc(fmtTime(a.usage_at)) + '</div>' : '';
  if (a.quota_error) return '<span class="tag warn" title="' + esc(a.quota_error) + '">查询失败</span>' + at;
  if (!a.daily_limit && !a.monthly_limit) return at ? '暂无用量' + at : '<span class="sub">未查询</span>';
  const daily = fmt(a.daily_used) + ' / ' + fmt(a.daily_limit);
  const monthly = fmt(a.monthly_used) + ' / ' + fmt(a.monthly_limit);
  const warn = a.daily_limit && a.daily_used >= a.daily_limit ? 'warn' : '';
  return '今日 ' + (warn ? '<span class="tag ' + warn + '">' + daily + '</span>' : daily) + '<br>本月 ' + monthly + at;
}

function renderCodePoolEvents() {
  const evs = (cpData && cpData.events) || [];
  const box = $('cpLog');
  if (!box) return;
  const color = { error: 'var(--bad)', warn: 'var(--warn)', info: 'var(--ink-2)' };
  box.innerHTML = evs.length
    ? evs.map(e => {
        const t = e.at ? new Date(e.at).toLocaleTimeString('zh-CN', { hour12: false }) : '';
        const tag = ({ pick: '选号', ok: '成功', fail: '失败', switch: '换号', schedule: '调度', exhausted: '无可用', add: '新增', remove: '删除', toggle: '启停', reset: '清冷却', keepalive: '保活' })[e.kind] || e.kind;
        return '<div style="margin:2px 0;color:' + (color[e.level] || 'var(--ink-2)') + '">' +
          '<span class="mono" style="color:var(--ink-3)">' + esc(t) + '</span> ' +
          '<b>[' + esc(tag) + ']</b> ' +
          (e.account_label || e.account_id ? esc(e.account_label || e.account_id) + ' · ' : '') + esc(e.message || '') + '</div>';
      }).join('')
    : '（暂无动态）';
  $('cpLogNote').textContent = evs.length ? '共 ' + evs.length + ' 条' : '';
}

async function codePoolAction(act, id, on) {
  try {
    if (act === 'toggle') {
      await api('/code/accounts/' + encodeURIComponent(id), { method: 'PATCH', body: JSON.stringify({ enabled: on }) });
    } else if (act === 'reset') {
      await api('/code/accounts/' + encodeURIComponent(id) + '/reset', { method: 'POST' });
    } else if (act === 'quota') {
      const raw = prompt('粘贴该账号的 Web 会话（整段 authorized-token cookie / JSON，或 access_token）以刷新额度：\n含 refreshToken 的整段会话会被保存，之后后台定时自动刷新余额。');
      if (!raw) return;
      // 原文交给服务端解析（parseWebAuth）：整段 cookie / JSON 才能带出 refreshToken。
      const r = await api('/code/accounts/' + encodeURIComponent(id) + '/quota', { method: 'POST', body: JSON.stringify({ access_token: raw.trim() }) });
      toast(r && r.web_refresh ? '额度已刷新 · 已保存 Web 会话（后台自动刷新已启用）' : '额度已刷新（只含 access_token，未启用自动刷新）', 'ok');
    } else if (act === 'del') {
      if (!confirm('从 Code 池删除该账号？')) return;
      await api('/code/accounts/' + encodeURIComponent(id), { method: 'DELETE' });
    }
    await loadCodePool(true);
  } catch (e) {
    if (e.status !== 401) toast(e.message || '操作失败', 'err');
  }
}

function openQuotaSync() {
  openDlg('批量补额度', '每行粘贴一个账号的 Web 会话（整段 cookie / authorized-token JSON / access_token 均可），按会话里的 userId 自动匹配 Code 池账号并刷新额度快照（可用余额 / 预付 / 信控）。整段 JSON 里的 refreshToken 会被保存：之后后台定时保活并自动刷新该账号余额（窗口内）。最多 50 行。',
    '<label class="fld"><span class="lb">Web 会话（每行一个）</span><textarea id="cpBatch" rows="6" placeholder="authorized-token=…&#10;authorized-token=…"></textarea></label>' +
    '<div class="state" id="cpBatchState"></div>',
    '<div class="grow"></div><button data-close>取消</button><button class="primary" id="cpBatchGo">开始补额度</button>');
  $('cpBatchGo').onclick = async () => {
    const text = ($('cpBatch').value || '').trim();
    const st = $('cpBatchState');
    if (!text) { st.className = 'state err'; st.textContent = '先粘贴至少一行会话'; return; }
    $('cpBatchGo').disabled = true; st.className = 'state'; st.textContent = '正在逐个查询…';
    try {
      const r = await api('/code/accounts/quota-sync', { method: 'POST', body: JSON.stringify({ text }), timeoutMs: 120000 });
      const rows = (r.results || []).map(x => (x.ok ? '✓ ' : '✗ ') + (x.label || x.user_id || '?') +
        (x.ok ? ('  可用余额 ¥' + money(x.balance) + (x.gift ? '（赠金 ¥' + money(x.gift) + '）' : '') + (x.web_saved ? '  [已存 refreshToken，后台自动刷新]' : '')) : ('  ' + (x.error || ''))));
      st.className = 'state ' + (r.updated ? 'ok' : 'err');
      st.style.whiteSpace = 'pre-wrap';
      st.textContent = '成功 ' + r.updated + ' / ' + r.total + '\n' + rows.join('\n');
      await loadCodePool(true);
    } catch (e) {
      if (e.status !== 401) { st.className = 'state err'; st.textContent = e.message || '批量补额度失败'; }
    } finally { if ($('cpBatchGo')) $('cpBatchGo').disabled = false; }
  };
}

function openAddCodeAccount() {
  openDlg('添加账号', '粘贴该账号的 Web 会话（整段 authorized-token cookie / JSON，或 access_token）→ 服务端自动走设备授权换 code 凭证并加入 Code 池（不覆盖主账号 SAT）。整段 JSON 里的 refreshToken 会被保存，之后后台定时保活并自动刷新余额快照。',
    '<label class="fld"><span class="lb">名称</span><input id="cpLabel" placeholder="例如 用户5314"></label>' +
    '<label class="fld"><span class="lb">Web 会话 / cookie</span><textarea id="cpToken" rows="3" placeholder="authorized-token={…} 整段 cookie（含 refreshToken 才能自动刷新余额）"></textarea></label>' +
    '<div class="state" id="cpState"></div>',
    '<div class="grow"></div><button data-close>取消</button><button class="primary" id="cpGo">生成并入池</button>');
  const say = (cls, t) => { const el = $('cpState'); if (!el) return; el.className = 'state' + (cls ? ' ' + cls : ''); el.textContent = t || ''; };
  $('cpGo').onclick = async () => {
    const raw = ($('cpToken').value || '').trim();
    if (!raw) { say('err', '先粘贴会话'); return; }
    // 原文交给服务端解析（parseWebAuth）：整段 cookie / JSON 才能带出 refreshToken。
    $('cpGo').disabled = true; say('', '申请设备码 → 会话确认 → 兑换凭证…');
    try {
      const r = await api('/code/accounts', { method: 'POST', body: JSON.stringify({ access_token: raw, label: ($('cpLabel').value || '').trim() }), timeoutMs: 90000 });
      say('ok', '已入池：' + ((r.account && r.account.label) || '') + '（' + ((r.account && r.account.id) || '') + '）' + (r.web_refresh ? ' · 已保存 refreshToken，后台自动刷新余额' : ' · 只含 access_token，未启用自动刷新'));
      await loadCodePool(true);
      setTimeout(closeDlg, 900);
    } catch (e) {
      if (e.status !== 401) {
        const d = e.data || {};
        say('err', (e.message || '入池失败') + (d.upstream ? '（上游 HTTP ' + d.upstream + '）' : '') + (d.hint ? ' · ' + d.hint : ''));
      }
    } finally { if ($('cpGo')) $('cpGo').disabled = false; }
  };
}

/* ── API 密钥（下游调用密钥 sk-…，用于调 /code/v1）──────────────────
   数据源 /panel/api/keys：服务端只存 sha256，明文仅在新建响应里返回一次；
   面板新建并启用的 key 可直接调 /code/v1（Authorization: Bearer / x-api-key），
   禁用或删除后下一个请求即 401。环境里的 LOCAL_KEY 是否可用由
   SOPHTEAM_CODE_ALLOW_LOCAL_KEY 决定（页面只展示，不参与校验）。 */
let keysData = null;

async function loadKeys() {
  keysData = await api('/keys', { quiet: true });
  const st = keysData.stats || {};
  const legacy = keysData.legacy_local_key || {};
  $('ckStats').innerHTML = [
    ['密钥', fmt(st.total)], ['启用', fmt(st.enabled), st.enabled ? 'good' : ''],
    ['累计请求', fmt(st.requests)],
    ['环境 key', legacy.configured ? '已配置' : '未配置', legacy.configured ? (legacy.allow_code ? 'good' : 'warn') : ''],
  ].map(([k, v, cls]) =>
    `<div class="stat ${cls || ''}"><div class="v">${esc(v)}</div><div class="k">${esc(k)}</div></div>`).join('');
  $('ckLegacy').textContent = legacy.configured
    ? ('环境里的 LOCAL_KEY（尾号 ' + (legacy.tail || '????') + '）：' +
      (legacy.allow_code
        ? '已开启 SOPHTEAM_CODE_ALLOW_LOCAL_KEY，可用于 /code/v1。'
        : '默认不能调 /code/v1（SOPHTEAM_CODE_ALLOW_LOCAL_KEY=false）；面板新建的 API 密钥不受影响。'))
    : '/code/v1 认 ADMIN_KEY 与下面启用的 API 密钥；环境未配置 SOPHTEAM_LOCAL_KEY。';
  renderKeyRows();
}

function renderKeyRows() {
  const rows = (keysData && keysData.keys) || [];
  $('ckRows').innerHTML = rows.map(k => `<tr class="${k.enabled ? '' : 'off'}">
    <td class="mark"><i></i></td>
    <td class="who"><div class="nm">${esc(k.name || k.id)}</div><div class="id">${esc(k.id)}</div></td>
    <td class="mono">sk-••••${esc(k.tail)}</td>
    <td>${k.enabled ? '<span class="tag ok">启用</span>' : '<span class="tag mute">已禁用</span>'}</td>
    <td class="num">${fmt(k.requests)}</td>
    <td class="sub" style="font-size:11.5px">${k.last_used_at ? esc(fmtTime(k.last_used_at)) : '-'}</td>
    <td class="sub" style="font-size:11.5px">${esc(fmtTime(k.created_at))}</td>
    <td class="sub" style="max-width:200px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap" title="${esc(k.note || '')}">${esc(k.note || '-')}</td>
    <td class="c-acts"><div class="acts">
      <button data-kact="toggle" data-id="${esc(k.id)}" data-on="${k.enabled ? '0' : '1'}">${k.enabled ? '禁用' : '启用'}</button>
      <button class="danger" data-kact="del" data-id="${esc(k.id)}">删除</button>
    </div></td>
  </tr>`).join('') || '<tr><td colspan="9"><div class="empty"><div class="big">还没有 API 密钥</div>点右上「新建密钥」生成一把 sk-…，调用 /code/v1 时放进 Authorization: Bearer</div></td></tr>';
  $('ckRows').querySelectorAll('[data-kact]').forEach(b => {
    b.onclick = () => keyAction(b.dataset.kact, b.dataset.id, b.dataset.on === '1');
  });
}

async function keyAction(act, id, on) {
  try {
    if (act === 'toggle') {
      await api('/keys/' + encodeURIComponent(id), { method: 'PATCH', body: JSON.stringify({ enabled: on }) });
      toast(on ? '已启用' : '已禁用（下一个请求立即失效）', 'ok');
    } else if (act === 'del') {
      if (!confirm('删除后这把 API 密钥立即失效，且不可恢复。继续？')) return;
      await api('/keys/' + encodeURIComponent(id), { method: 'DELETE' });
      toast('已删除', 'ok');
    }
    await loadKeys();
  } catch (e) {
    if (e.status !== 401) toast(e.message || '操作失败', 'err');
  }
}

function openCreateKey() {
  openDlg('新建 API 密钥', '明文只显示一次。这把 key 用来调 /code/v1/chat/completions，一个 key 用整条 Code 池，池内轮换与换号对调用方透明。',
    '<label class="fld"><span class="lb">名称</span><input id="ckName" placeholder="给谁用 / 用途"></label>' +
    '<label class="fld" style="margin-bottom:0"><span class="lb">备注</span><input id="ckNote" placeholder="可选"></label>' +
    '<div class="state" id="ckState"></div>',
    '<div class="grow"></div><button data-close>取消</button><button class="primary" id="ckGo">生成</button>');
  $('ckGo').onclick = async () => {
    const btn = $('ckGo');
    btn.disabled = true;
    try {
      const r = await api('/keys', { method: 'POST', body: JSON.stringify({ name: ($('ckName').value || '').trim(), note: ($('ckNote').value || '').trim() }) });
      showNewKey(r.token);
      await loadKeys();
    } catch (e) {
      if (e.status !== 401) { $('ckState').className = 'state err'; $('ckState').textContent = e.message || '生成失败'; }
    } finally { if ($('ckGo')) $('ckGo').disabled = false; }
  };
}

function showNewKey(token) {
  $('dlgBody').innerHTML = '<div class="state ok" style="margin-bottom:12px">已创建，请立即拷贝（只显示这一次）</div>' +
    '<label class="fld"><span class="lb">API 密钥</span><input id="ckOut" class="mono" readonly value="' + esc(token) + '"></label>' +
    '<div class="sub">用法：<code>Authorization: Bearer &lt;这把 key&gt;</code> 调 <code>/code/v1/chat/completions</code>（OpenAI SDK 的 base_url 填 <code>/code/v1</code>）。关闭后服务端只留 sha256，无法再查回明文。</div>';
  $('dlgFoot').innerHTML = '<div class="grow"></div><button data-close>关闭</button><button class="primary" id="ckCopy">复制</button>';
  document.querySelectorAll('#dlgFoot [data-close]').forEach(b => { b.onclick = closeDlg; });
  $('ckCopy').onclick = async () => {
    try { await navigator.clipboard.writeText(token); toast('已复制', 'ok'); }
    catch (e) { const el = $('ckOut'); if (el) { el.select(); document.execCommand && document.execCommand('copy'); } }
  };
  const out = $('ckOut'); if (out) setTimeout(() => out.select(), 60);
}

/* ── 请求日志（Code 通道） ───────────────────────────────────────── */
let logsData = null;
let logsQ = '';
let logsErrs = false;
let logsTimer = null;

async function loadLogs() {
  clearTimeout(logsTimer); logsTimer = null;
  try {
    const qs = new URLSearchParams({ limit: '200' });
    if (logsErrs) qs.set('errors', '1');
    logsData = await api('/requests?' + qs.toString(), { quiet: true });
    renderLogStats();
    renderLogTable();
  } finally {
    if (view === 'logs') logsTimer = setTimeout(() => { if (view === 'logs') loadLogs().catch(() => {}); }, 5000);
  }
}

function renderLogStats() {
  const s = (logsData && logsData.stats) || {};
  const cached = Number(s.cached_tokens || 0);
  const promptTok = Number(s.prompt_tokens || 0);
  const cachedRate = promptTok ? Math.round(cached / promptTok * 100) : 0;
  const items = [
    ['总请求', fmt(s.total)], ['成功', fmt(s.ok), 'good'], ['失败', fmt(s.failed), s.failed ? 'bad' : ''],
    ['平均延迟', fmt(s.avg_latency_ms) + 'ms'], ['Token', fmt(s.tokens)],
    ['缓存命中 tokens', cached ? fmt(cached) + ' · ' + cachedRate + '%' : '0', cached ? 'good' : ''],
    ['消耗 credits', fmtCredits(s.credits), s.credits ? 'warn' : ''],
  ];
  $('lgStats').innerHTML = items.map(([k, v, cls]) =>
    `<div class="stat ${cls || ''}"><div class="v">${esc(v)}</div><div class="k">${esc(k)}</div></div>`).join('');
}

function renderLogTable() {
  const all = (logsData && logsData.entries) || [];
  let rows = all;
  if (logsQ) {
    const q = logsQ.toLowerCase();
    rows = rows.filter(e => [e.model, e.account_label, e.account_id, e.error, e.path].join(' ').toLowerCase().includes(q));
  }
  $('lgNote').textContent = all.length ? ('最近 ' + all.length + ' 条中匹配 ' + rows.length + ' 条') : '';
  $('lgRows').innerHTML = rows.map(e => {
    const tok = (e.prompt_tokens || 0) + (e.output_tokens || 0);
    const cached = Number(e.cached_tokens || 0);
    const cacheRate = cached && e.prompt_tokens ? Math.round(cached / e.prompt_tokens * 100) : 0;
    const cacheCell = cached
      ? `<span title="缓存命中 ${fmt(cached)} / 输入 ${fmt(e.prompt_tokens || 0)} tokens">${fmt(cached)}<span class="sub"> (${cacheRate}%)</span></span>`
      : (e.prompt_tokens ? '<span class="sub" title="本轮未命中缓存（新会话首轮或历史前缀不可复用）">0</span>' : '-');
    const acct = e.account_label || e.account_id || '';
    return `<tr>
      <td class="mono" style="font-size:11.5px;white-space:nowrap">${esc(fmtTime(e.at))}</td>
      <td><div class="id mono" style="font-size:11px;color:var(--ink-3)">${esc(e.path || '')}${e.stream ? ' · 流式' : ''}</div></td>
      <td>${esc(e.model || '-')}</td>
      <td>${acct ? esc(acct) + (e.account_id ? `<div class="id mono" style="font-size:11px;color:var(--ink-3)" title="${esc(e.account_id)}">${esc(e.account_id)}</div>` : '') : '-'}</td>
      <td class="num">${esc(String(e.status || '-'))}</td>
      <td class="num">${fmt(e.latency_ms)}ms</td>
      <td class="num">${tok ? fmt(tok) : '-'}</td>
      <td class="num">${cacheCell}</td>
      <td class="num">${e.credits ? fmtCredits(e.credits) : '-'}</td>
      <td class="mono" style="max-width:240px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap" title="${esc(e.error || '')}">${e.error ? esc(e.error) : '-'}</td>
    </tr>`;
  }).join('') || '<tr><td colspan="10"><div class="empty"><div class="big">暂无请求明细</div>发一条 /code/v1 请求后这里会出现记录（内存保留最近 2000 条）</div></td></tr>';
}

/* ── 模型重定向（客户端模型名 → 引擎目录模型名，保存即生效）────────────
   数据源 GET/PUT /panel/api/redirects：规则单跳（左边 = 客户端调用名，右边 = 引擎目录
   里的模型名/别名），保存后下一个 /code/v1 请求即按新映射改写；重定向名会作为虚拟模型
   出现在 /code/v1/models（以及同样挂载的 /v1/models）供客户端发现。 */
let redirectsData = null;
let redirectRows = [];
let rdDirty = false;

async function loadRedirects() {
  redirectsData = await api('/redirects', { quiet: true });
  redirectRows = ((redirectsData && redirectsData.redirects) || [])
    .map(r => ({ from: (r && r.from) || '', to: (r && r.to) || '' }));
  rdDirty = false;
  renderRedirects();
}

function updateRdNote() {
  const saved = ((redirectsData && redirectsData.redirects) || []).length;
  let txt = saved + ' 条 · 已生效';
  if (rdDirty) txt += ' · 未保存';
  if ($('rdNote')) $('rdNote').textContent = txt;
}

function renderRedirects() {
  const models = (redirectsData && redirectsData.models) || [];
  const dl = $('rdModelList');
  if (dl) dl.innerHTML = models.map(id => `<option value="${esc(id)}"></option>`).join('');
  updateRdNote();
  renderRedirectRows();
  const err = redirectsData && redirectsData.models_error;
  const ebox = $('rdModelsErr');
  if (ebox) ebox.textContent = err ? '（引擎模型目录获取失败：' + err + '，可手填右侧模型名）' : '';
}

function renderRedirectRows(focusLast) {
  const box = $('rdRows');
  if (!box) return;
  if (!redirectRows.length) {
    box.innerHTML = '<div class="pad"><div class="sub">还没有重定向规则；点右上「+ 添加一行」开始。</div></div>';
    return;
  }
  box.innerHTML = '<div class="pad">' + redirectRows.map((r, i) => `
    <div class="rd-row" data-i="${i}">
      <input class="rd-from" placeholder="客户端调用的名字，如 glm-5.4" value="${esc(r.from)}" spellcheck="false" autocomplete="off" aria-label="客户端模型名">
      <span class="rd-arrow">→</span>
      <input class="rd-to" list="rdModelList" placeholder="引擎模型名，如 GLM-5.4（可从下拉选）" value="${esc(r.to)}" spellcheck="false" autocomplete="off" aria-label="引擎模型名">
      <button class="xs danger rd-del" type="button" title="删除这一行" aria-label="删除这一行">×</button>
    </div>`).join('') + '</div>';
  box.querySelectorAll('.rd-row').forEach(row => {
    const i = Number(row.dataset.i);
    const from = row.querySelector('.rd-from'), to = row.querySelector('.rd-to');
    const onKey = e => { if (e.key === 'Enter') { e.preventDefault(); saveRedirects(); } };
    from.oninput = () => { redirectRows[i].from = from.value; rdDirty = true; updateRdNote(); };
    to.oninput = () => { redirectRows[i].to = to.value; rdDirty = true; updateRdNote(); };
    from.onkeydown = onKey;
    to.onkeydown = onKey;
    row.querySelector('.rd-del').onclick = () => {
      redirectRows.splice(i, 1);
      rdDirty = true;
      renderRedirectRows();
      updateRdNote();
    };
  });
  if (focusLast) {
    const last = box.querySelector('.rd-row:last-child .rd-from');
    if (last) last.focus();
  }
}

function addRedirectRow() {
  redirectRows.push({ from: '', to: '' });
  rdDirty = true;
  renderRedirectRows(true);
  updateRdNote();
  const rows = $('rdRows').querySelectorAll('.rd-row');
  if (rows.length) rows[rows.length - 1].scrollIntoView({ block: 'nearest' });
}

async function saveRedirects() {
  const rows = redirectRows
    .map(r => ({ from: String(r.from || '').trim(), to: String(r.to || '').trim() }))
    .filter(r => r.from || r.to);
  for (let i = 0; i < rows.length; i++) {
    if (!rows[i].from || !rows[i].to) {
      toast('第 ' + (i + 1) + ' 行：左边和右边都必须填写', 'err');
      return;
    }
  }
  const btn = $('rdSave');
  if (btn) btn.disabled = true;
  try {
    const r = await api('/redirects', { method: 'PUT', body: JSON.stringify({ redirects: rows }) });
    toast('重定向已保存（' + (r.count || 0) + ' 条），立即生效', 'ok');
    if (r.models_error) toast('注意：' + r.models_error, 'warn');
    await loadRedirects();
  } catch (e) {
    if (e.status !== 401) toast(e.message || '保存失败', 'err');
  } finally {
    const b = $('rdSave');
    if (b) b.disabled = false;
  }
}

/* ── 错误分布（上游原始错误 | 客户端看到的错误 两列对照）─────────────
   数据源 /panel/api/code/error_stats：每次失败请求一条，左右两列对照同一错误的两种形态——
   · 上游原始错误：引擎 error / refused 终态（error_code + errors[]）、事件流缺失终态、
     引擎进程退出 / 超时、Code 池取号失败；本地前置错误无上游侧，显示「未调用上游」；
   · 客户端看到的错误：网关返回给客户端的固定四键错误（HTTP 状态或 SSE 错误帧形态、
     标准 type / code、param、固定文案）。
   下方折叠区另列上游尝试级明细（entries，含重试 / 换号后恢复、客户端收到 200 的尝试）。 */
const ERR_SOURCE_LABEL = { upstream: '上游', stream: '流式', transport: '引擎进程', local: '本地', other: '其他' };
const ERR_FORM_LABEL = { http: '', sse_error_frame: 'SSE 错误帧' };
const ERR_KIND_LABEL = {
  rejected: '上游拒绝请求', refused: '内容拦截', engine_error: '引擎错误终态', noise: '模型输出异常（noise）',
  stream_interrupted: '流中断（缺失终态）', engine_exit: '引擎进程退出', timeout: '超时',
  transport: '传输层错误', pool: 'Code 池取号失败', engine_unavailable: '引擎不可用', session: '会话已失效',
};
let errStatsHours = 24;
let errStatsData = null;
function errKindText(e) {
  const src = ERR_SOURCE_LABEL[e && e.source] || (e && e.source) || '—';
  const k = e && e.kind ? (ERR_KIND_LABEL[e.kind] || e.kind) : '';
  return k ? src + ' · ' + k : src;
}
function errCodeText(e) {
  const parts = [];
  if (e && e.biz_code) parts.push(String(e.biz_code));
  if (e && e.ext_code) parts.push(String(e.ext_code));
  if (parts.length) return parts.join(' / ');
  return e && e.status ? 'HTTP ' + e.status : '—';
}
function errTimeShort(iso) {
  if (!iso) return '—';
  const d = new Date(iso);
  if (isNaN(d.getTime())) return '—';
  const pad = n => String(n).padStart(2, '0');
  return pad(d.getMonth() + 1) + '-' + pad(d.getDate()) + ' ' + pad(d.getHours()) + ':' + pad(d.getMinutes());
}
function errSpark(hourly) {
  const arr = (hourly || []).map(v => Number(v) || 0);
  if (!arr.length) return '';
  const max = Math.max(1, ...arr);
  return '<span class="err-spark" title="' + esc('最近 ' + arr.length + ' 小时趋势（右端为当前小时）') + '">' +
    arr.map(v => '<i class="' + (v ? '' : 'z') + '" style="height:' + (v ? Math.max(10, Math.round(v / max * 100)) : 4) + '%"></i>').join('') + '</span>';
}
function errCountText(n) {
  return Number(n || 0).toLocaleString('zh-CN');
}
function errUpstreamBiz(up) {
  const parts = [];
  if (up && up.biz_code) parts.push(String(up.biz_code));
  if (up && up.ext_code) parts.push(String(up.ext_code));
  return parts.join(' / ');
}
function errUpstreamSub(up) {
  const src = (up && ERR_SOURCE_LABEL[up.source]) || '';
  const k = up && up.kind ? (ERR_KIND_LABEL[up.kind] || up.kind) : '';
  if (src && k) return src + ' · ' + k;
  return k || src;
}
function errUpstreamHtml(up) {
  if (!up || (!up.message && !up.kind && !up.status && !up.biz_code && !up.ext_code)) {
    return '<span class="err-none">—（未调用上游）</span>';
  }
  const biz = errUpstreamBiz(up);
  const status = up && up.status ? 'HTTP ' + up.status : '';
  const sub = errUpstreamSub(up);
  const msg = (up && up.message) || '—';
  return '<div class="err-col"><div class="err-head">' +
    (biz ? '<span class="err-code">' + esc(biz) + '</span>' : '') +
    (status ? '<span class="err-sub err-code">' + esc(status) + '</span>' : '') +
    (sub ? '<span class="err-sub">' + esc(sub) + '</span>' : '') +
    '</div><span class="err-msg" title="' + esc(msg) + '">' + esc(msg) + '</span></div>';
}
function errClientStatusText(e) {
  const status = (e && e.status) || '—';
  const form = (e && ERR_FORM_LABEL[e.form]) || '';
  if (form) return 'HTTP ' + status + ' · ' + form;
  return 'HTTP ' + status;
}
function errClientHtml(e) {
  const msg = (e && e.message) || '—';
  const hint = (e && e.hint) || '';
  const typ = (e && e.type) || '';
  const code = (e && e.code) || '';
  const param = (e && e.param) || '';
  const head = errClientStatusText(e) + (code ? ' · ' + code : (typ ? ' · ' + typ : ''));
  let meta = '';
  if (typ && code) meta += '<span class="err-sub">' + esc(typ) + '</span>';
  if (param) meta += '<span class="err-sub">param: ' + esc(param) + '</span>';
  return '<div class="err-col"><div class="err-head"><span class="err-code">' + esc(head) + '</span>' + meta + '</div>' +
    '<span class="err-msg">' + esc(msg) + '</span>' +
    (hint ? '<span class="err-hint" title="' + esc(hint) + '">网关诊断：' + esc(hint) + '</span>' : '') +
    '</div>';
}
function renderErrorStats(d) {
  const tb = $('errBody'), ub = $('errUpBody'), note = $('errNote');
  if (!tb) return;
  d = d || {};
  const clRows = d.client_entries || [];
  const upRows = d.entries || [];
  const win = d.window_hours || errStatsHours;
  const total = Number(d.client_total || 0);
  if (note) {
    const models = new Set();
    clRows.forEach(e => { if (e && e.model) models.add(e.model); });
    note.textContent = clRows.length
      ? ('近 ' + win + ' 小时 · 失败请求 ' + errCountText(total) + ' 次（' + clRows.length + ' 类）' +
        ' · 上游尝试失败 ' + errCountText(d.total || 0) + ' 次（' + upRows.length + ' 类）' +
        ' · 涉及 ' + models.size + ' 个模型')
      : ('近 ' + win + ' 小时 · 无失败请求' + (upRows.length ? '（上游尝试失败 ' + errCountText(d.total || 0) + ' 次）' : ''));
  }
  tb.innerHTML = clRows.length
    ? clRows.map(e => {
      const pct = total > 0 ? Math.round((Number(e.count) || 0) / total * 1000) / 10 : 0;
      return '<tr><td class="num">' + esc(errCountText(e.count || 0)) +
        (total > 0 ? '<span class="err-sub" style="display:block">' + esc(pct + '%') + '</span>' : '') + '</td>' +
        '<td>' + errUpstreamHtml(e.upstream) + '</td>' +
        '<td>' + errClientHtml(e) + '</td>' +
        '<td>' + esc(e.model || '—') + '</td>' +
        '<td class="err-time" title="最近 ' + esc(e.last_seen || '') + ' · 首次 ' + esc(e.first_seen || '') + '">' +
        esc(errTimeShort(e.last_seen)) +
        '<span class="err-sub">首次 ' + esc(errTimeShort(e.first_seen)) + '</span></td>' +
        '<td>' + errSpark(e.hourly) + '</td></tr>';
    }).join('')
    : '<tr><td colspan="6" class="empty">近 ' + win + ' 小时没有失败请求</td></tr>';
  if (ub) {
    ub.innerHTML = upRows.length
      ? upRows.map(e => {
        const msg = e.message || '—';
        return '<tr><td class="num">' + esc(errCountText(e.count || 0)) + '</td>' +
          '<td>' + esc(errKindText(e)) + '</td>' +
          '<td class="err-code">' + esc(errCodeText(e)) + '</td>' +
          '<td>' + esc(e.model || '—') + '</td>' +
          '<td><span class="err-msg" title="' + esc(msg) + '">' + esc(msg) + '</span></td>' +
          '<td class="num" title="首次 ' + esc(e.first_seen || '') + '">' + esc(errTimeShort(e.last_seen)) + '</td>' +
          '<td>' + errSpark(e.hourly) + '</td></tr>';
      }).join('')
      : '<tr><td colspan="7" class="empty">近 ' + win + ' 小时没有上游尝试级错误</td></tr>';
  }
}
async function loadErrorStats() {
  try {
    const d = await api('/code/error_stats?hours=' + errStatsHours, { quiet: true });
    errStatsData = d;
    renderErrorStats(d);
  } catch (e) { /* 轮询路径静默 */ }
}

/* ── 顶栏动作与事件绑定 ───────────────────────────────────────────── */
/* ── SophTeam Agent 通道（/agent/v1）────────────────────────────────
   数据源 /panel/api/agent/accounts：每账号 = 官网 Web 会话（服务端存 token，不回显），
   每个 Agent 一个并发位；请求按模型匹配选 Agent，必要时自动切换默认模型。
   计费走账户信控额度（creditLimitScope=SOPHTEAM）+ 赠送余额，与 Code 通道两套账。 */
let agData = null;

async function loadAgent(showToast) {
  agData = await api('/agent/accounts', { quiet: true });
  renderAgent();
  if (showToast) toast('已刷新', 'ok');
}

function renderAgent() {
  const st = (agData && agData.stats) || {};
  $('agStats').innerHTML = [
    ['账号', fmt(st.accounts)], ['启用', fmt(st.enabled)],
    ['Agent', fmt(st.agents)], ['空闲', fmt(st.idle), st.idle ? 'good' : 'warn'],
    ['忙碌', fmt(st.busy)],
    ['请求', fmt(st.requests)], ['错误', fmt(st.errors), st.errors ? 'bad' : ''],
  ].map(([k, v, cls]) =>
    `<div class="stat ${cls || ''}"><div class="v">${esc(v)}</div><div class="k">${esc(k)}</div></div>`).join('');
  const accs = (agData && agData.accounts) || [];
  $('agRows').innerHTML = accs.map(a => {
    const agents = (a.agents || []).map(w =>
      `<div style="margin:1px 0">${esc(w.name || w.agent_id)} ` +
      `<span class="tag mute" title="当前默认模型 id">${esc(w.model || '-')}</span> ` +
      (w.busy ? '<span class="tag warn">忙碌</span>' : '<span class="tag ok">空闲</span>') + '</div>').join('') ||
      '<span class="sub">无 Agent</span>';
    return `<tr class="${a.enabled ? '' : 'off'}">
      <td class="mark"><i></i></td>
      <td class="who"><div class="nm">${esc(a.label || a.id)}</div><div class="id">${esc(a.id)}</div></td>
      <td>${a.enabled ? '<span class="tag ok">启用</span>' : '<span class="tag mute">已禁用</span>'}
        <div class="sub" style="font-size:11px">到期 ${esc(a.expires_at ? fmtTime(a.expires_at) : '-')}</div></td>
      <td style="font-size:12px">${agents}${a.last_error ? `<div class="sub" style="color:var(--bad);font-size:11px" title="${esc(a.last_error)}">${esc(a.last_error).slice(0, 80)}</div>` : ''}</td>
      <td class="num">${fmt(a.requests)} / <span style="color:${a.errors ? 'var(--bad)' : 'inherit'}">${fmt(a.errors)}</span></td>
      <td class="sub" style="font-size:11.5px">${a.last_used_at ? esc(fmtTime(a.last_used_at)) : '-'}</td>
      <td class="c-acts"><div class="acts">
        <button data-agact="toggle" data-id="${esc(a.id)}" data-on="${a.enabled ? '0' : '1'}">${a.enabled ? '禁用' : '启用'}</button>
        <button data-agact="refresh" data-id="${esc(a.id)}">刷新</button>
        <button class="danger" data-agact="del" data-id="${esc(a.id)}">删除</button>
      </div></td>
    </tr>`;
  }).join('') || '<tr><td colspan="7"><div class="empty"><div class="big">还没有 Agent 账号</div>点右上「添加账号」粘贴官网 authorized-token cookie（该账号需先在 Sophteam 打开过，名下才有 Agent）</div></td></tr>';
  $('agRows').querySelectorAll('[data-agact]').forEach(b => {
    b.onclick = () => agentAccountAction(b.dataset.agact, b.dataset.id, b.dataset.on === '1');
  });
  const ms = (agData && agData.models) || [];
  $('agModelsNote').textContent = '默认模型 ' + ((agData && agData.default_model) || 'GLM-5.3') + ' · ' + ms.length + ' 个';
  $('agModels').innerHTML = ms.map(m =>
    `<span class="chip static" title="${esc(m.id)} · 倍率 ×${esc(m.price_factor)}"><b>${esc(m.name)}</b> <span class="sub">×${esc(m.price_factor)}</span></span>`).join(' ') || '<span class="sub">—</span>';
}

async function agentAccountAction(act, id, on) {
  try {
    if (act === 'toggle') {
      await api('/agent/accounts/' + encodeURIComponent(id), { method: 'PATCH', body: JSON.stringify({ enabled: on }) });
    } else if (act === 'refresh') {
      await api('/agent/accounts/' + encodeURIComponent(id) + '/refresh', { method: 'POST' });
      toast('已刷新账号', 'ok');
    } else if (act === 'del') {
      if (!confirm('从 Agent 池删除该账号？')) return;
      await api('/agent/accounts/' + encodeURIComponent(id), { method: 'DELETE' });
    }
    await loadAgent();
  } catch (e) { if (e.status !== 401) toast(e.message || '操作失败', 'err'); }
}

function openAgentAdd() {
  openDlg('添加 Agent 账号', '粘贴官网 Web 会话（authorized-token cookie，整段或 JSON 均可）。要求该账号已在 Sophteam 打开过（名下至少有一个和你有私聊的 Agent）。',
    '<label class="fld"><span class="lb">名称</span><input id="agLabel" placeholder="例如 19261740496"></label>' +
    '<label class="fld"><span class="lb">authorized-token cookie</span><textarea id="agCookie" rows="4" placeholder="authorized-token=%7B%22accessToken%22… 或 {&quot;accessToken&quot;:…}"></textarea></label>' +
    '<div class="state" id="agState"></div>',
    '<div class="grow"></div><button data-close>取消</button><button class="primary" id="agGo">添加</button>');
  const say = (cls, t) => { const el = $('agState'); if (!el) return; el.className = 'state' + (cls ? ' ' + cls : ''); el.textContent = t || ''; };
  $('agGo').onclick = async () => {
    const cookie = ($('agCookie').value || '').trim();
    if (!cookie) { say('err', '先粘贴 cookie'); return; }
    $('agGo').disabled = true; say('', '校验会话并发现 Agent…');
    try {
      const r = await api('/agent/accounts', { method: 'POST', body: JSON.stringify({ label: ($('agLabel').value || '').trim(), cookie: cookie }), timeoutMs: 90000 });
      const n = ((r.account && r.account.agents) || []).length;
      say('ok', '已添加：' + ((r.account && r.account.label) || '') + '（' + n + ' 个 Agent）');
      await loadAgent();
      setTimeout(closeDlg, 900);
    } catch (e) {
      if (e.status !== 401) say('err', e.message || '添加失败');
    } finally { if ($('agGo')) $('agGo').disabled = false; }
  };
}

function topAction() {
  if (view === 'accounts') openAddCodeAccount();
  else if (view === 'models') loadModelsView(true);
  else if (view === 'welfare') wfDaily();
  else if (view === 'agent') loadAgent(true).catch(e => { if (e.status !== 401) toast(e.message || '加载失败', 'err'); });
  else if (view === 'logs') loadLogs();
  else if (view === 'errors') loadErrorStats();
  else if (view === 'keys') openCreateKey();
}

function bind() {
  $('btnTheme').onclick = () => {
    theme = effTheme() === 'light' ? 'dark' : 'light';
    try { localStorage.setItem(LS_THEME, theme); } catch (e) {}
    applyTheme();
  };
  $('btnRefresh').onclick = () => loadView(view, true);
  $('btnAction').onclick = topAction;
  $('navBtn').onclick = () => {
    const open = document.body.classList.toggle('nav-open');
    $('navBtn').setAttribute('aria-expanded', open ? 'true' : 'false');
  };
  document.querySelectorAll('.nav a').forEach(a => {
    a.onclick = e => {
      e.preventDefault();
      document.body.classList.remove('nav-open');
      showView(a.dataset.view);
    };
  });
  $('cpNew').onclick = openAddCodeAccount;
  $('cpUsage').onclick = refreshCodeUsage;
  $('wfBtnSession').onclick = openWelfareSession;
  $('wfBtnCheckIn').onclick = wfCheckIn;
  $('wfBtnClaimAll').onclick = wfClaimAll;
  $('wfBtnWithdraw').onclick = wfWithdraw;
  $('wfBtnDaily').onclick = wfDaily;
  cpBindSortHeaders();
  document.addEventListener('visibilitychange', codePoolVisibility);
  $('cpQuotaSync').onclick = openQuotaSync;
  $('cpMode').onchange = saveSchedule;
  $('cpBatch').onchange = saveSchedule;
  $('cpResetAll').onclick = async () => {
    if (!confirm('清空全部账号的冷却与最近错误？')) return;
    try {
      const r = await api('/code/accounts/reset-all', { method: 'POST' });
      toast('已清 ' + fmt(r.reset || 0) + ' 个账号的冷却', 'ok');
      await loadCodePool(true);
    } catch (e) { if (e.status !== 401) toast(e.message || '操作失败', 'err'); }
  };
  $('ckNew').onclick = openCreateKey;
  $('ckRefresh').onclick = () => loadKeys().catch(() => {});
  $('agReload').onclick = () => loadAgent(true).catch(e => { if (e.status !== 401) toast(e.message || '加载失败', 'err'); });
  $('agNew').onclick = openAgentAdd;
  $('mdReload').onclick = () => loadModelsView(true);
  $('rdAdd').onclick = addRedirectRow;
  $('rdSave').onclick = saveRedirects;
  let mdQTimer = null;
  $('mdQ').oninput = () => {
    clearTimeout(mdQTimer);
    mdQTimer = setTimeout(() => { mdFilter.q = $('mdQ').value.trim(); renderModels(); }, 120);
  };
  $('mdCap').onchange = () => { mdFilter.cap = $('mdCap').value; renderModels(); };
  $('mdSort').onchange = () => { mdFilter.sort = $('mdSort').value; renderModels(); };
  $('mdReset').onclick = () => {
    mdFilter = { q: '', cap: '', sort: 'default' };
    $('mdQ').value = ''; $('mdCap').value = ''; $('mdSort').value = 'default';
    renderModels();
  };
  $('mdBody').addEventListener('click', async ev => {
    const el = ev.target.closest('[data-copy]');
    if (!el) return;
    const text = el.getAttribute('data-copy') || '';
    try { await navigator.clipboard.writeText(text); toast('已复制 ' + text, 'ok'); }
    catch (e) { prompt('复制这个模型名：', text); }
  });
  $('lgQ').oninput = e => { logsQ = e.target.value.trim(); renderLogTable(); };
  $('lgErrs').onchange = e => { logsErrs = e.target.checked; loadLogs().catch(() => {}); };
  if ($('errRangeChips')) $('errRangeChips').addEventListener('click', ev => {
    const b = ev.target.closest('button[data-hours]');
    if (!b) return;
    errStatsHours = Number(b.dataset.hours) || 24;
    document.querySelectorAll('#errRangeChips .chip').forEach(c => c.classList.toggle('on', c === b));
    loadErrorStats();
  });
  if ($('btnErrReload')) $('btnErrReload').onclick = () => loadErrorStats();

  addEventListener('hashchange', () => {
    const v = location.hash.slice(1);
    if (v && v !== view) showView(v);
  });
}

/* ── 福利中心（签到 + 领奖 + 提现到余额）─────────────────────────────
   最小范围恢复：只做 签到 / 领奖 / 提现到余额；定时任务由服务端调度（每天 CheckInHour
   自动签到 + 自动领奖 + 自动提现，配置见 sophteam.1taskapi .env SOPHTEAM_WELFARE_*）。
   500,000 tokens = ¥1（提现进组织余额，不可逆）。 */
let welfareData = null, welfareTimer = null;
const WELFARE_TOKENS_PER_CNY = 500000;

function wfCny(v) { return '¥' + ((Number(v) || 0) / WELFARE_TOKENS_PER_CNY).toFixed(2); }
function wfMmss(sec) {
  sec = Math.max(0, Math.floor(Number(sec) || 0));
  const m = Math.floor(sec / 60), s = sec % 60;
  return m + '分' + (s < 10 ? '0' : '') + s + '秒';
}

async function loadWelfare() {
  try {
    welfareData = await api('/welfare', { quiet: true });
    renderWelfare();
  } catch (e) {
    welfareData = null;
    if (e.status === 409) {
      renderWelfareEmpty('未配置会话凭证', '点右上「填入凭证」粘贴官网 authorized-token cookie（整段，含 refreshToken 才会自动续期）。');
    } else if (e.status === 502 || e.status === 401) {
      renderWelfareEmpty('会话已失效或上游不可用', e.message || '');
    } else {
      renderWelfareEmpty('福利数据不可用', e.message || '');
    }
  }
}

function renderWelfareEmpty(title, desc) {
  $('wfStats').innerHTML = '';
  $('wfTasks').innerHTML = '<div class="empty"><div class="big">' + esc(title) + '</div>' + esc(desc) + '</div>';
  $('wfQuotaHint').textContent = '';
  $('wfSessionNote').textContent = '未配置';
}

function renderWelfare() {
  const d = welfareData || {};
  const s = d.snapshot || {}, sch = d.scheduler || {}, sess = d.session || {};
  $('wfStats').innerHTML = [
    ['Token 余额 ' + wfCny(s.balance), fmt(s.balance), ''],
    ['连续签到', (s.continuous_days || 0) + ' 天', s.continuous_days >= 3 ? 'good' : ''],
    ['今日签到', s.today_checked_in ? '已完成' : '未签到', s.today_checked_in ? 'good' : 'warn'],
    ['今日可得', fmt((s.today_reward || 0) + (s.today_milestone || 0)), ''],
    ['累计获得 ' + wfCny(s.total_earned), fmt(s.total_earned), ''],
    ['累计提现 ' + wfCny(s.total_withdrawn), fmt(s.total_withdrawn), ''],
  ].map(([k, v, cls]) =>
    '<div class="stat ' + cls + '"><div class="v">' + esc(v) + '</div><div class="k">' + esc(k) + '</div></div>').join('');

  $('wfQuotaHint').textContent =
    (sch.auto_check_in ? ('自动签到 每天 ' + String(sch.check_in_hour).padStart(2, '0') + ':00') : '自动签到 关闭') +
    ' · 每 ' + Math.round((sch.claim_interval_sec || 0) / 60) + ' 分钟检查领取' +
    (sch.auto_withdraw ? ' · 自动提现到余额' : ' · 自动提现 关闭') +
    (sch.last_daily_date ? ' · 上次日常 ' + sch.last_daily_date : '') +
    (sch.withdrawn_cny ? ' · 本机累计提现 ¥' + Number(sch.withdrawn_cny).toFixed(2) : '');

  const exp = sess.expires_at && sess.has_access ? fmtTime(sess.expires_at) : '';
  $('wfSessionNote').textContent = sess.has_refresh
    ? ('含 refreshToken · access 尾号 ' + (sess.access_tail || '????') + (exp ? ' · 到期 ' + exp : ''))
    : (sess.has_access ? '仅 access token（无 refreshToken）' : '未配置');

  const rows = (s.tasks || []).map(t => {
    const pct = t.threshold > 0 ? Math.min(100, Math.round(t.progress * 100 / t.threshold)) : 0;
    const mine = t.type === 'RECHARGE'
      ? '¥' + (t.progress / 100) + ' / ¥' + (t.threshold / 100)
      : wfMmss(t.progress) + ' / ' + wfMmss(t.threshold);
    let btn;
    if (t.rewarded) btn = '<button class="xs" disabled>已领取</button>';
    else if (t.completed) btn = '<button class="xs primary" data-claim="' + esc(t.key) + '">领取</button>';
    else btn = '<button class="xs" disabled title="本服务只恢复签到/领奖/提现；交互时长任务请到官网完成">未完成</button>';
    const barCls = t.rewarded ? 'ok' : (t.completed ? '' : (pct > 0 ? 'warn' : ''));
    return '<div class="taskrow">' +
      '<div><div class="name">' + esc(t.name) + '</div><div class="meta">' + esc(mine) + ' · 奖励 ' + fmt(t.reward_tokens) + ' tokens</div></div>' +
      '<div><div class="bar"><i class="' + barCls + '" style="width:' + pct + '%"></i></div></div>' +
      '<div class="num sub">' + pct + '%</div>' +
      '<div style="text-align:right">' + btn + '</div>' +
      '</div>';
  }).join('');
  $('wfTasks').innerHTML = rows || '<div class="empty"><div class="big">暂无任务</div>上游未返回任务列表</div>';
  $('wfTasks').querySelectorAll('[data-claim]').forEach(b => {
    b.onclick = () => wfClaim(b.dataset.claim);
  });
}

async function wfCheckIn() {
  try {
    const r = await api('/welfare/checkin', { method: 'POST', body: '{}', timeoutMs: 60000 });
    const o = r.outcome || {};
    toast(o.already ? '今日已签到' : ('签到成功 +' + fmt((o.result || {}).total_reward) + ' tokens'), 'ok');
    await loadWelfare();
  } catch (e) { if (e.status !== 401) toast(e.message || '签到失败', 'err'); }
}

async function wfClaimAll() {
  try {
    const r = await api('/welfare/claim', { method: 'POST', body: '{}', timeoutMs: 60000 });
    const list = r.claimed || [];
    const okN = list.filter(c => c.ok).length;
    const gained = list.filter(c => c.ok).reduce((a, c) => a + (c.tokens || 0), 0);
    toast(okN ? ('领取 ' + okN + ' 项，+' + fmt(gained) + ' tokens') : (list.length ? '没有领取成功（见任务状态）' : '没有可领取的奖励'), 'ok');
    await loadWelfare();
  } catch (e) { if (e.status !== 401) toast(e.message || '领取失败', 'err'); }
}

async function wfClaim(key) {
  try {
    const r = await api('/welfare/claim', { method: 'POST', body: JSON.stringify({ task_key: key }), timeoutMs: 60000 });
    const c = (r.claimed || [])[0] || {};
    toast(c.ok ? ('领取成功 +' + fmt(c.tokens) + ' tokens') : (c.message || '领取失败'), c.ok ? 'ok' : 'err');
    await loadWelfare();
  } catch (e) { if (e.status !== 401) toast(e.message || '领取失败', 'err'); }
}

async function wfWithdraw() {
  const s = (welfareData && welfareData.snapshot) || {};
  const bal = Number(s.balance) || 0;
  if (bal <= 0) { toast('当前没有可提现的 Token 余额', 'warn'); return; }
  if (!confirm('把全部 ' + fmt(bal) + ' tokens（' + wfCny(bal) + '）提现到组织余额？\n\n提现不可逆，直接抵扣欠费 / 增加预付余额。')) return;
  try {
    const r = await api('/welfare/withdraw', { method: 'POST', body: '{}', timeoutMs: 60000 });
    const o = r.outcome || {};
    if (o.ok && o.result) {
      toast('已提现 ' + fmt(o.result.tokens_withdrawn) + ' tokens → ¥' + Number(o.result.cny_amount || 0).toFixed(4) + ' 到组织余额', 'ok');
    } else {
      toast('没有可提现余额', 'warn');
    }
    await loadWelfare();
  } catch (e) { if (e.status !== 401) toast(e.message || '提现失败', 'err'); }
}

async function wfDaily() {
  try {
    const r = await api('/welfare/daily', { method: 'POST', body: '{}', timeoutMs: 120000 });
    const o = r.outcome || {};
    const gained = (o.claimed || []).filter(c => c.ok).reduce((a, c) => a + (c.tokens || 0), 0);
    let msg = '日常完成：' + ((o.check_in || {}).already ? '今日已签到' : '已签到');
    if (gained) msg += ' · 领取 +' + fmt(gained) + ' tokens';
    if (o.withdraw && o.withdraw.ok && o.withdraw.result) msg += ' · 提现 ¥' + Number(o.withdraw.result.cny_amount || 0).toFixed(2);
    const errs = o.errors || [];
    toast(errs.length ? (msg + ' · ' + errs.join('; ')) : msg, errs.length ? 'warn' : 'ok');
    await loadWelfare();
  } catch (e) { if (e.status !== 401) toast(e.message || '一键日常失败', 'err'); }
}

function openWelfareSession() {
  openDlg('福利中心 · 会话凭证', '粘贴官网登录后的 Web 会话（整段 authorized-token cookie 或 access_token 均可）。服务端会用一次只读快照校验，校验通过后落盘 data/welfare.json（0600）；refreshToken 一次性轮换，刷新后自动回写。',
    '<label class="fld"><span class="lb">authorized-token cookie / access_token</span><textarea id="wfCookie" rows="4" placeholder="authorized-token=%7B%22accessToken%22…  或  {"accessToken":"…","refreshToken":"…"}"></textarea></label>' +
    '<label class="fld"><span class="lb">refresh_token（可选，cookie 里没有时可单独填）</span><input id="wfRefresh" placeholder="单独填 refresh token" autocomplete="off"></label>' +
    '<div class="sub">取法：Chrome DevTools → Application → Cookies → www.sophnet.com → authorized-token 的值。</div>' +
    '<div class="state" id="wfSessState"></div>',
    '<div class="grow"></div><button data-close>取消</button><button class="primary" id="wfSaveSession">保存并校验</button>');
  $('wfSaveSession').onclick = async () => {
    const st = $('wfSessState');
    st.className = 'state'; st.textContent = '校验中…';
    try {
      await api('/welfare/session', {
        method: 'POST', timeoutMs: 60000,
        body: JSON.stringify({ cookie: ($('wfCookie').value || '').trim(), refresh_token: ($('wfRefresh').value || '').trim() }),
      });
      closeDlg();
      toast('会话凭证已保存并通过校验', 'ok');
      await loadWelfare();
    } catch (e) {
      if (e.status !== 401) { st.className = 'state err'; st.textContent = e.message || '校验失败'; }
    }
  };
}

/* ── 启动 ─────────────────────────────────────────────────────────── */
async function boot() {
  applyTheme();
  bind();
  try {
    const h = await fetch('/healthz').then(r => r.json()).catch(() => null);
    if (h) {
      // 侧栏 176px 可用宽：只显示主版本，完整值进 title / 悬停可见。
      const fullVer = h.version || 'v-';
      $('navVer').textContent = String(fullVer).split('-')[0];
      $('navVer').title = fullVer;
      // Agent 通道被服务端暂停（SOPHTEAM_AGENT_ENABLED=false）：隐藏入口与视图。
      if (h.agent && h.agent.paused) { agentPaused = true; applyAgentPaused(); }
    }
  } catch (e) { /* 版本信息不是关键路径 */ }
  const v = location.hash.slice(1);
  showView(VIEWS[v] ? v : 'accounts');
  if (!getKey()) openKeyDlg('首次使用：填入管理密钥（服务端 SOPHTEAM_ADMIN_KEY）。');
}

boot();
