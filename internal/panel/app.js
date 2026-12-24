'use strict';
/* ══════════════════════════════════════════════════════════════════════════
   SOPHTEAM2API · Code 池控制台前端
   视图：账号池（Code 池账号） · 请求日志 · 错误分布。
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
  logs:     { ttl: '请求日志', meta: 'Code 通道请求明细 · 每次请求用了哪个账号', action: '刷新' },
  errors:   { ttl: '错误分布', meta: '上游原始错误 → 客户端看到的错误', action: '刷新' },
};

function showView(v) {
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
  cpTimer = null;
  loadView(v);
}

let pendingView = null;
async function loadView(v, force) {
  // 上一次加载还在跑时切换页签：记下最后一次意图，结束后补加载。
  if (refreshing && !force) { pendingView = v; return; }
  refreshing = true;
  try {
    if (v === 'accounts') await loadCodePool();
    else if (v === 'logs') await loadLogs();
    else if (v === 'errors') await loadErrorStats();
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
let cpModels = null;

async function loadCodePoolModels(force) {
  const note = $('cpModelsNote'), box = $('cpModels');
  if (!box) return;
  if (cpModels && !force) { renderCodePoolModels(); return; }
  note.textContent = '加载中…';
  try {
    const r = await api('/code/models', { timeoutMs: 60000, quiet: true });
    cpModels = r.models || [];
    renderCodePoolModels();
    note.textContent = '共 ' + (r.count || cpModels.length) + ' 个模型';
  } catch (e) {
    note.textContent = '加载失败';
    if (!cpModels) box.innerHTML = '<span class="sub">模型目录加载失败：' + esc(e.message || '') + '</span>';
  }
}

function renderCodePoolModels() {
  const box = $('cpModels');
  if (!box) return;
  const ms = cpModels || [];
  box.innerHTML = ms.length
    ? ms.map(m => `<span class="chip static" title="${esc((m.scene || '') + (m.isDefault ? ' · 默认' : ''))}">` +
        `<b>${esc(m.value)}</b> · ${esc(m.displayName || '')} · ${esc(String(m.priceFactor ?? '-'))}×` +
        `${m.isDefault ? ' · 默认' : ''}</span>`).join('')
    : '<span class="sub">目录为空</span>';
  const note = $('cpModelsNote');
  if (note && !note.textContent) note.textContent = '共 ' + ms.length + ' 个模型';
}

async function loadCodePool() {
  clearTimeout(cpTimer); cpTimer = null;
  const acc = await api('/code/accounts', { quiet: true });
  cpData = acc;
  const st = cpData.stats || {};
  $('cpStats').innerHTML = [
    ['账号', fmt(st.total)], ['启用', fmt(st.enabled)],
    ['已登录', fmt(st.logged_in), st.logged_in ? 'good' : 'warn'],
    ['冷却', fmt(st.cooling), st.cooling ? 'warn' : ''],
    ['累计请求', fmt(st.requests)],
  ].map(([k, v, cls]) =>
    `<div class="stat ${cls || ''}"><div class="v">${esc(v)}</div><div class="k">${esc(k)}</div></div>`).join('');
  renderCodePoolRows();
  renderCodePoolEvents();
  if (!cpModels) loadCodePoolModels(false); // 只在首次进页签拉一次，避免 8 秒轮询反复握手
  // 在「账号池」页签上时每 8 秒自动刷新（冷却到期/换号命中会自己变）
  if (view === 'accounts') cpTimer = setTimeout(() => { if (view === 'accounts') loadCodePool().catch(() => {}); }, 8000);
}

function renderCodePoolRows() {
  const rows = (cpData && cpData.accounts) || [];
  $('cpRows').innerHTML = rows.map(a => {
    const cls = !a.enabled ? 'off' : (a.cooling ? 'cool' : '');
    return `<tr class="${cls}">
    <td class="mark"><i></i></td>
    <td class="who"><div class="nm">${esc(a.label || a.id)}${a.primary ? ' <span class="tag mute">主账号</span>' : ''}</div>
      <div class="id">${esc(a.id)}</div></td>
    <td>${a.logged_in ? '<span class="tag ok">已登录</span>' : '<span class="tag bad">未登录</span>'}</td>
    <td>${a.has_lease ? '<span class="tag ok">有</span>' : '<span class="tag mute">无</span>'}</td>
    <td>${!a.enabled ? '<span class="tag mute">已禁用</span>' : (a.cooling ? '<span class="tag warn">冷却至 ' + esc(fmtTime(a.cooldown_until)) + '</span>' : '<span class="tag ok">可用</span>')}</td>
    <td style="font-size:12px">${quotaCell(a)}</td>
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
  }).join('') || '<tr><td colspan="11"><div class="empty"><div class="big">Code 池为空</div>点右上「添加账号」用 Web 会话换一份 code 凭证入池</div></td></tr>';
  $('cpRows').querySelectorAll('[data-cpact]').forEach(b => {
    b.onclick = () => codePoolAction(b.dataset.cpact, b.dataset.id, b.dataset.on === '1');
  });
}

function quotaCell(a) {
  const parts = [];
  if (a.quota_credits || a.remain_credits) {
    parts.push('credits <b>' + fmtCredits(a.remain_credits) + '</b> / ' + fmtCredits(a.quota_credits) + (a.plan_code ? ' <span class="tag mute">' + esc(a.plan_code) + '</span>' : ''));
  }
  if (a.balance != null && (a.balance || a.gift)) {
    parts.push('余额 ¥' + money(a.balance) + (a.gift ? '（赠金 ¥' + money(a.gift) + '）' : ''));
  }
  if (!parts.length) {
    return a.quota_at ? '<span class="sub">-</span>' : '<span class="tag warn">待补额度</span>';
  }
  return parts.join('<br>') + (a.quota_at ? '<div class="sub" style="font-size:11px">快照 ' + esc(fmtTime(a.quota_at)) + '</div>' : '');
}

function usageCell(a) {
  if (!a.daily_limit && !a.monthly_limit) {
    return a.quota_error ? '<span class="sub" title="' + esc(a.quota_error) + '">查询失败</span>' : '<span class="sub">-</span>';
  }
  const daily = fmt(a.daily_used) + ' / ' + fmt(a.daily_limit);
  const monthly = fmt(a.monthly_used) + ' / ' + fmt(a.monthly_limit);
  const warn = a.daily_limit && a.daily_used >= a.daily_limit ? 'warn' : '';
  return '今日 ' + (warn ? '<span class="tag ' + warn + '">' + daily + '</span>' : daily) + '<br>本月 ' + monthly;
}

function renderCodePoolEvents() {
  const evs = (cpData && cpData.events) || [];
  const box = $('cpLog');
  if (!box) return;
  const color = { error: 'var(--bad)', warn: 'var(--warn)', info: 'var(--ink-2)' };
  box.innerHTML = evs.length
    ? evs.map(e => {
        const t = e.at ? new Date(e.at).toLocaleTimeString('zh-CN', { hour12: false }) : '';
        const tag = ({ pick: '选号', ok: '成功', fail: '失败', exhausted: '无可用', add: '新增', remove: '删除', toggle: '启停', reset: '清冷却', keepalive: '保活' })[e.kind] || e.kind;
        return '<div style="margin:2px 0;color:' + (color[e.level] || 'var(--ink-2)') + '">' +
          '<span class="mono" style="color:var(--ink-3)">' + esc(t) + '</span> ' +
          '<b>[' + esc(tag) + ']</b> ' +
          (e.account_label ? esc(e.account_label) + ' · ' : '') + esc(e.message || '') + '</div>';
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
      const tok = prompt('粘贴该账号的 Web 会话 access_token（或整段 cookie）以刷新额度：');
      if (!tok) return;
      let raw = tok.trim();
      if (raw.includes('authorized-token=')) {
        const m = raw.match(/authorized-token=([^;]+)/);
        if (m) { try { raw = decodeURIComponent(m[1]); } catch (_) {} }
      }
      if (raw.startsWith('{')) { try { const d = JSON.parse(raw); raw = d.accessToken || d.access_token || d.token || raw; } catch (_) {} }
      await api('/code/accounts/' + encodeURIComponent(id) + '/quota', { method: 'POST', body: JSON.stringify({ access_token: raw }) });
      toast('额度已刷新', 'ok');
    } else if (act === 'del') {
      if (!confirm('从 Code 池删除该账号？')) return;
      await api('/code/accounts/' + encodeURIComponent(id), { method: 'DELETE' });
    }
    await loadCodePool();
  } catch (e) {
    if (e.status !== 401) toast(e.message || '操作失败', 'err');
  }
}

function openQuotaSync() {
  openDlg('批量补额度', '每行粘贴一个账号的 Web 会话（整段 cookie / authorized-token JSON / access_token 均可），按会话里的 userId 自动匹配 Code 池账号并刷新额度（credits + 余额）。最多 50 行。',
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
        (x.ok ? ('  credits ' + fmtCredits(x.remain_credits) + ' · 余额 ¥' + money(x.balance)) : ('  ' + (x.error || ''))));
      st.className = 'state ' + (r.updated ? 'ok' : 'err');
      st.style.whiteSpace = 'pre-wrap';
      st.textContent = '成功 ' + r.updated + ' / ' + r.total + '\n' + rows.join('\n');
      await loadCodePool();
    } catch (e) {
      if (e.status !== 401) { st.className = 'state err'; st.textContent = e.message || '批量补额度失败'; }
    } finally { if ($('cpBatchGo')) $('cpBatchGo').disabled = false; }
  };
}

function openAddCodeAccount() {
  openDlg('添加账号', '粘贴该账号的 Web 会话（access_token，或整段 cookie / authorized-token JSON）→ 服务端自动走设备授权换 code 凭证并加入 Code 池（不覆盖主账号 SAT）。',
    '<label class="fld"><span class="lb">名称</span><input id="cpLabel" placeholder="例如 用户5314"></label>' +
    '<label class="fld"><span class="lb">Web 会话 / cookie</span><textarea id="cpToken" rows="3" placeholder="eyJ…  或  authorized-token={…} 整段 cookie"></textarea></label>' +
    '<div class="state" id="cpState"></div>',
    '<div class="grow"></div><button data-close>取消</button><button class="primary" id="cpGo">生成并入池</button>');
  const say = (cls, t) => { const el = $('cpState'); if (!el) return; el.className = 'state' + (cls ? ' ' + cls : ''); el.textContent = t || ''; };
  $('cpGo').onclick = async () => {
    let raw = ($('cpToken').value || '').trim();
    if (!raw) { say('err', '先粘贴会话'); return; }
    // 允许直接贴整段 cookie / authorized-token JSON：自动抠出 accessToken
    if (raw.includes('authorized-token=')) {
      const m = raw.match(/authorized-token=([^;]+)/);
      if (m) { try { raw = decodeURIComponent(m[1]); } catch (_) {} }
    }
    let token = raw;
    if (raw.startsWith('{')) {
      try { const d = JSON.parse(raw); token = d.accessToken || d.access_token || d.token || raw; } catch (_) {}
    }
    $('cpGo').disabled = true; say('', '申请设备码 → 会话确认 → 兑换凭证…');
    try {
      const r = await api('/code/accounts', { method: 'POST', body: JSON.stringify({ access_token: token, label: ($('cpLabel').value || '').trim() }), timeoutMs: 90000 });
      say('ok', '已入池：' + ((r.account && r.account.label) || '') + '（' + ((r.account && r.account.id) || '') + '）');
      await loadCodePool();
      setTimeout(closeDlg, 900);
    } catch (e) {
      if (e.status !== 401) {
        const d = e.data || {};
        say('err', (e.message || '入池失败') + (d.upstream ? '（上游 HTTP ' + d.upstream + '）' : '') + (d.hint ? ' · ' + d.hint : ''));
      }
    } finally { if ($('cpGo')) $('cpGo').disabled = false; }
  };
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
function topAction() {
  if (view === 'accounts') openAddCodeAccount();
  else if (view === 'logs') loadLogs();
  else if (view === 'errors') loadErrorStats();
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
  $('cpQuotaSync').onclick = openQuotaSync;
  $('cpModelsReload').onclick = () => loadCodePoolModels(true);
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
    }
  } catch (e) { /* 版本信息不是关键路径 */ }
  const v = location.hash.slice(1);
  showView(VIEWS[v] ? v : 'accounts');
  if (!getKey()) openKeyDlg('首次使用：填入管理密钥（服务端 SOPHTEAM_ADMIN_KEY）。');
}

boot();
