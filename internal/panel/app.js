'use strict';
/* ══════════════════════════════════════════════════════════════════════════
   SOPHTEAM2API 控制台前端
   与 workbuddy2api/internal/panel/app.js 同一套框架约定：
   - 密钥只存本机（localStorage），请求时以 Bearer 发出；
   - GET 带超时与同路径防重入，POST 给长任务留足时间；
   - 401 一律弹密钥框，不静默重试；
   - 所有用户数据经 esc() 转义后再拼进 HTML。
   ══════════════════════════════════════════════════════════════════════════ */

const LS_KEY = 'st2api.key', LS_THEME = 'st2api.theme';
const $ = id => document.getElementById(id);

let theme = 'auto';            // auto | light | dark
let view = 'accounts';
let overview = null, accounts = [];
let accFilter = 'all', accQ = '';
let welfareData = null, welfareTimer = null, inviteData = null;
let sessionsData = null;
let billingData = null;
let planData = null;
let satData = null, satDevice = null, satPollTimer = null;
let codeData = null;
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
function mmss(sec) {
  sec = Math.max(0, Math.floor(sec || 0));
  const m = Math.floor(sec / 60), s = sec % 60;
  return m + '分' + String(s).padStart(2, '0') + '秒';
}
function fmtTime(t) {
  if (!t) return '-';
  const d = new Date(t);
  if (isNaN(d.getTime()) || d.getFullYear() < 2000) return '-';
  return d.toLocaleString('zh-CN', { hour12: false });
}
function tailOf(s, n) {
  s = String(s || '');
  return s.length <= n ? s : s.slice(-n);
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
function openDlg(title, hint, bodyHTML, footHTML, wide) {
  $('dlgTitle').textContent = title || '';
  $('dlgHint').textContent = hint || '';
  $('dlgBody').innerHTML = bodyHTML || '';
  $('dlgFoot').innerHTML = footHTML || '<div class="grow"></div><button data-close>关闭</button>';
  document.querySelector('.dlg').classList.toggle('wide', !!wide);
  $('veil').classList.add('on');
  document.querySelectorAll('#dlgFoot [data-close]').forEach(b => {
    b.onclick = closeDlg;
  });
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
    const r = await fetch('/panel/api/' + path, {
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
  accounts: { ttl: '账号池', meta: '多密钥状态机 · 按错误分类处置', action: '添加账号' },
  welfare:  { ttl: '福利中心', meta: '签到 · 每日任务 · 交互会话 · 邀请', action: '一键日常' },
  sessions: { ttl: '会话池', meta: 'Web 会话 · 探活 / 刷新 / 增长档案', action: '导入会话' },
  keys:     { ttl: '调用密钥', meta: '下游全局 key · 一把 key 用整池，池内轮换透明', action: '新建密钥' },
  logs:     { ttl: '请求日志', meta: '三种调用方式 · /v1 号池 · /code 池 · /sat 直连', action: '刷新' },
  billing:  { ttl: '账单与用量', meta: '平台侧只读 · 余额与五维用量', action: '查询用量' },
  plan:     { ttl: '套餐', meta: 'Coding Plan · credits 与每日消耗', action: '刷新' },
  codes:    { ttl: 'Code 池', meta: '多账号 SAT 凭证 · /code 与 /code/v1 轮换，失败自动冷却换号', action: '添加账号' },
  sat:      { ttl: 'SAT 通道', meta: '设备授权 → 租约 → SAT（主账号）', action: '申请设备码' },
  code:     { ttl: 'SophCode', meta: '官方编码引擎 · 服务账号凭证', action: '打开客户端' },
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
  clearTimeout(welfareTimer); welfareTimer = null;
  clearTimeout(logsTimer); logsTimer = null;
  clearTimeout(cpTimer); cpTimer = null;
  stopSatPoll();
  loadView(v);
}

let pendingView = null;
async function loadView(v, force) {
  // 上一次加载还在跑时切换页签：记下最后一次意图，结束后补加载。
  // 直接 return 会让新页签永远空白——用户看不到任何提示，只会以为面板坏了。
  if (refreshing && !force) { pendingView = v; return; }
  refreshing = true;
  try {
    if (v === 'accounts') await loadAccounts();
    else if (v === 'welfare') await loadWelfare();
    else if (v === 'sessions') await loadSessions();
    else if (v === 'keys') await loadKeys();
    else if (v === 'logs') await loadLogs();
    else if (v === 'billing') await loadBilling(true);
    else if (v === 'plan') await loadPlan();
    else if (v === 'codes') await loadCodePool();
    else if (v === 'sat') await loadSAT();
    else if (v === 'code') await loadCode();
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

/* ── 账号池 ───────────────────────────────────────────────────────── */
function tagOf(a) {
  if (!a.enabled) return '<span class="tag bad">已禁用</span>';
  if (a.cooling) return '<span class="tag warn">冷却' + (a.cooldown_kind ? ' · ' + esc(a.cooldown_kind) : '') + '</span>';
  if (a.breaker) return '<span class="tag warn">熔断</span>';
  if (a.degraded) return '<span class="tag warn">降级</span>';
  return '<span class="tag ok">健康</span>';
}
function kindOf(k) {
  return ({ cp: 'CP 订阅', project: '项目键', payg: '按量键' })[k] || (k || '未知');
}
function hostOf(u) {
  if (!u) return '默认入口';
  try { return new URL(u).host; } catch (e) { return u; }
}
function accMatch(a) {
  if (accFilter === 'ok' && !(a.enabled && a.healthy && !a.cooling && !a.breaker)) return false;
  if (accFilter === 'cool' && !a.cooling) return false;
  if (accFilter === 'off' && a.enabled) return false;
  if (accQ) {
    const hay = [a.label, a.key, a.kind, a.base_url, a.id].join(' ').toLowerCase();
    if (!hay.includes(accQ.toLowerCase())) return false;
  }
  return true;
}

async function loadAccounts() {
  const [o, list, rd] = await Promise.all([
    api('/overview', { quiet: true }), api('/accounts', { quiet: true }),
    api('/redirects', { quiet: true }).catch(() => null),
  ]);
  overview = o;
  accounts = list.accounts || [];
  renderAccStats();
  renderAccChips();
  renderAccTable();
  renderMatrix();
  // 模型重定向与模型授权矩阵同页（账号池）；/redirects 失败不拖垮账号池渲染。
  redirectsData = rd || null;
  redirectRows = ((rd && rd.redirects) || []).map(r => ({ from: (r && r.from) || '', to: (r && r.to) || '' }));
  rdDirty = false;
  renderRedirects();
  $('accHint').textContent = '策略 ' + (o.stats ? o.stats.strategy : '-') + ' · 改动即时落盘';
  const sel = $('strategySel');
  if (sel && o.stats) sel.value = o.stats.strategy;
  const now = o.now ? new Date(o.now).toLocaleTimeString('zh-CN', { hour12: false }) : '';
  if (now) $('subMeta').textContent = VIEWS.accounts.meta + ' · ' + now;
}

function renderAccStats() {
  const s = (overview && overview.stats) || {};
  const items = [
    ['账号', fmt(s.accounts)], ['健康', fmt(s.healthy), 'good'], ['冷却', fmt(s.cooling), 'warn'],
    ['禁用', fmt(s.disabled), 'bad'], ['在途', fmt(s.in_flight)], ['请求', fmt(s.requests)],
    ['错误', fmt(s.errors), s.errors ? 'bad' : ''], ['Token', fmt(s.total_tokens)],
  ];
  $('accStats').innerHTML = items.map(([k, v, cls]) =>
    `<div class="stat ${cls || ''}"><div class="v" title="${esc(v)}">${esc(v)}</div><div class="k">${esc(k)}</div></div>`).join('');
}

function renderAccChips() {
  const s = (overview && overview.stats) || {};
  const defs = [['all', '全部', s.accounts], ['ok', '健康', s.healthy],
                ['cool', '冷却', s.cooling], ['off', '禁用', s.disabled]];
  $('accChips').innerHTML = defs.map(([k, label, n]) =>
    `<button class="chip ${accFilter === k ? 'on' : ''}" data-filter="${k}">${label}<b class="n">${fmt(n)}</b></button>`).join('');
  $('accChips').querySelectorAll('[data-filter]').forEach(b => {
    b.onclick = () => { accFilter = b.dataset.filter; renderAccChips(); renderAccTable(); };
  });
}

function renderAccTable() {
  const rows = accounts.filter(accMatch).map(a => {
    const cls = !a.enabled ? 'off' : (a.cooling ? 'cool' : '');
    const blocked = a.model_blocked ? Object.keys(a.model_blocked).length : 0;
    const err = a.last_error ? String(a.last_error) : '';
    return `<tr class="${cls}" title="id: ${esc(a.id)}">
      <td class="mark"><i></i></td>
      <td class="who">
        <div class="nm">${esc(a.label || a.id)}</div>
        <div class="id">${esc(a.key || '')}${blocked ? ' · 屏蔽 ' + blocked + ' 模型' : ''}</div>
      </td>
      <td><div>${esc(kindOf(a.kind))}</div><div class="id mono" style="font-size:11px;color:var(--ink-3)">${esc(hostOf(a.base_url))}</div></td>
      <td>${tagOf(a)}${a.cooldown_until ? `<div class="sub" style="font-size:11px">至 ${esc(fmtTime(a.cooldown_until))}</div>` : ''}</td>
      <td class="num">${fmt(a.in_flight)}</td>
      <td class="num">${fmt(a.requests)}</td>
      <td class="num" title="${esc(a.last_error || '')}">${fmt(a.errors)}</td>
      <td class="num">${fmt(a.total_tokens)}</td>
      <td class="mono" style="max-width:220px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap" title="${esc(err)}">${err ? esc(err) : '-'}</td>
      <td class="c-acts"><div class="acts">
        <button data-act="test" data-id="${esc(a.id)}">实测</button>
        <button data-act="reset" data-id="${esc(a.id)}">清冷却</button>
        <button data-act="toggle" data-id="${esc(a.id)}" data-on="${a.enabled ? '0' : '1'}">${a.enabled ? '禁用' : '启用'}</button>
        <button class="danger" data-act="del" data-id="${esc(a.id)}">删除</button>
      </div></td>
    </tr>`;
  }).join('');
  $('accRows').innerHTML = rows || '<tr><td colspan="10"><div class="empty"><div class="big">没有符合筛选的账号</div>用「添加账号」导入 stkp- / 3ae_ / 服务密钥</div></td></tr>';
  $('accRows').querySelectorAll('[data-act]').forEach(b => {
    b.onclick = () => accAction(b.dataset.act, b.dataset.id, b.dataset.on === '1');
  });
}

function renderMatrix() {
  const m = (overview && overview.model_matrix) || {};
  const entries = Object.entries(m);
  $('matrix').innerHTML = entries.length
    ? entries.map(([model, accts]) =>
        `<span class="chip static"><b>${esc(model)}</b> · ${esc((accts || []).join(', '))}</span>`).join('')
    : '<div class="empty" style="width:100%"><div class="big">尚无成功调用记录</div>矩阵由真实调用结果反推，不是 /v1/models 的全量目录</div>';
  $('matrixNote').textContent = entries.length ? entries.length + ' 个模型有成功记录' : '';
}

async function accAction(act, id, on) {
  const a = accounts.find(x => x.id === id);
  try {
    if (act === 'reset') {
      await api('/accounts/' + encodeURIComponent(id) + '/reset', { method: 'POST' });
      toast('已清冷却', 'ok');
    } else if (act === 'toggle') {
      await api('/accounts/' + encodeURIComponent(id), { method: 'PATCH', body: JSON.stringify({ enabled: on }) });
      toast(on ? '已启用' : '已禁用', 'ok');
    } else if (act === 'del') {
      if (!confirm('确认删除账号「' + (a && (a.label || a.id)) + '」？')) return;
      await api('/accounts/' + encodeURIComponent(id), { method: 'DELETE' });
      toast('已删除', 'ok');
    } else if (act === 'test') {
      const model = prompt('用哪个模型实测？', 'GLM-5.2');
      if (!model) return;
      toast('正在真实调用 ' + model + ' …', 'warn');
      const r = await api('/accounts/' + encodeURIComponent(id) + '/test', {
        method: 'POST', body: JSON.stringify({ model }), timeoutMs: 90000,
      });
      if (r.ok) toast('实测通过：' + model + ' · ' + r.elapsed_ms + 'ms' + (r.reply ? ' · ' + r.reply : ''), 'ok');
      else toast('实测失败：HTTP ' + (r.status || '-') + ' · ' + (r.error || r.body || '').slice(0, 160), 'err');
    }
    await loadAccounts();
  } catch (e) {
    if (e.status !== 401) toast(e.message || '操作失败', 'err');
  }
}

function openAddAccount() {
  openDlg('添加账号', '密钥只在服务端落盘（data/pool.json，0600），面板只显示掩码。',
    '<div class="grid2">' +
    '<label class="fld"><span class="lb">密钥 *</span><input id="addKey" placeholder="stkp-… / 3ae_… / 服务密钥" autocomplete="off"></label>' +
    '<label class="fld"><span class="lb">标签</span><input id="addLabel" placeholder="可读名称"></label>' +
    '</div>' +
    '<div class="grid2">' +
    '<label class="fld"><span class="lb">类型</span><select id="addKind"><option value="">按密钥形态推断</option>' +
    '<option value="cp">cp（订阅额度）</option><option value="project">project（项目按量）</option>' +
    '<option value="payg">payg（服务/旧式按量）</option></select></label>' +
    '<label class="fld"><span class="lb">入口基址</span><input id="addBase" placeholder="留空 = 全局默认"></label>' +
    '</div>' +
    '<div class="grid2">' +
    '<label class="fld"><span class="lb">权重倍率</span><input id="addWeight" value="1" inputmode="decimal"></label>' +
    '<label class="fld"><span class="lb">并发上限</span><input id="addInFlight" placeholder="留空 = 全局默认" inputmode="numeric"></label>' +
    '</div>' +
    '<label class="fld" style="margin-bottom:0"><span class="lb">类型说明</span><span class="hint">cp 走订阅额度（402 冷却到次日 04:00）；project / payg 走按量余额（402 冷却 30 分钟）。</span></label>',
    '<div class="grow"></div><button data-close>取消</button><button class="primary" id="addSave">添加</button>');

  $('addSave').onclick = async () => {
    const body = {
      api_key: $('addKey').value.trim(),
      label: $('addLabel').value.trim(),
      kind: $('addKind').value,
      base_url: $('addBase').value.trim(),
    };
    if (!body.api_key) { toast('密钥必填', 'err'); return; }
    const w = Number($('addWeight').value);
    if (w > 0 && w !== 1) body.weight_scale = w;
    const mif = Number($('addInFlight').value);
    if (mif > 0) body.max_in_flight = mif;
    try {
      await api('/accounts', { method: 'POST', body: JSON.stringify(body) });
      closeDlg();
      toast('账号已添加', 'ok');
      await loadAccounts();
    } catch (e) {
      if (e.status !== 401) toast(e.message || '添加失败', 'err');
    }
  };
}

/* ── 一键接入 ─────────────────────────────────────────────────────── */
function openOnboard() {
  openDlg('一键接入（号池）', '只做一件事：用一条 Web 会话（手机号+验证码登录即注册）建一把按量 key 并入号池。没有组织/项目会自动创建。code 凭证在「SAT 通道」页单独生成，会话导入在「会话池」页。',
    '<div class="grid2">' +
    '<label class="fld"><span class="lb">手机号</span><input id="obPhone" placeholder="短信验证码登录（验证码即注册）" inputmode="numeric" autocomplete="off"></label>' +
    '<label class="fld"><span class="lb">短信验证码</span><input id="obCode" placeholder="官网登录页收码后填入" inputmode="numeric" autocomplete="off"></label>' +
    '</div>' +
    '<div class="inline" style="margin:-4px 0 8px">' +
    '<button class="xs" id="obSmsRent">接码取号</button>' +
    '<button class="xs" id="obSmsCode">轮询验证码</button>' +
    '<button class="xs" id="obSmsRelease">释放号码</button>' +
    '<span class="sub" id="obSmsNote"></span>' +
    '</div>' +
    '<label class="fld"><span class="lb">或：已登录会话</span><textarea id="obSession" rows="2" placeholder="localStorage 整段 JSON，或 access_token（可带 refreshToken）"></textarea></label>' +
    '<div class="grid2">' +
    '<label class="fld"><span class="lb">标签</span><input id="obLabel" placeholder="留空 = 项目名"></label>' +
    '<label class="fld"><span class="lb">登录密码（可选）</span><input id="obPwd" placeholder="8–20 位字母+数字，留空自动生成"></label>' +
    '</div>' +
    '<div class="state" id="obState"></div>',
    '<div class="grow"></div><button data-close>关闭</button><button class="primary" id="obRun">开始接入</button>');

  const say = (cls, msg) => {
    const el = $('obState');
    if (!el) return;
    el.className = 'state' + (cls ? ' ' + cls : '');
    el.textContent = msg || '';
  };

  // ── 接码平台（豪猪）：取号 → 轮询验证码 → 释放 ──
  let smsPhone = '';
  let smsTimer = null;
  const smsNote = t => { if ($('obSmsNote')) $('obSmsNote').textContent = t || ''; };
  const stopSmsPoll = () => { if (smsTimer) { clearInterval(smsTimer); smsTimer = null; } };
  if ($('obSmsRent')) $('obSmsRent').onclick = async () => {
    stopSmsPoll(); smsNote('取号中…');
    try {
      const r = await api('/sms/rent', { method: 'POST', body: '{}' });
      smsPhone = (r.number && r.number.phone) || '';
      if ($('obPhone')) $('obPhone').value = smsPhone;
      smsNote('已取号 ' + smsPhone + (r.number && r.number.sp ? ' · ' + r.number.sp : '') + (r.number && r.number.province ? ' · ' + r.number.province : ''));
    } catch (e) {
      smsNote((e.message || '取号失败') + (e.status === 503 ? '（未配置 SOPHTEAM_SMS_*）' : ''));
    }
  };
  if ($('obSmsCode')) $('obSmsCode').onclick = () => {
    const phone = ($('obPhone') && $('obPhone').value.trim()) || smsPhone;
    if (!phone) { smsNote('先取号或填手机号'); return; }
    stopSmsPoll();
    let tries = 0;
    const tick = async () => {
      tries++;
      try {
        const r = await api('/sms/code', { method: 'POST', body: JSON.stringify({ phone }) });
        if (r.ok && r.code) {
          if ($('obCode')) $('obCode').value = r.code;
          smsNote('已收到验证码（第 ' + tries + ' 次查询）');
          stopSmsPoll();
          return;
        }
      } catch (e) {
        if (!(e.data && e.data.pending)) { smsNote(e.message || '查询失败'); stopSmsPoll(); return; }
      }
      smsNote('等待短信…（第 ' + tries + ' 次，5 秒后重试）');
      if (tries >= 36) { smsNote('3 分钟未收到验证码，可释放号码后重取'); stopSmsPoll(); }
    };
    tick();
    smsTimer = setInterval(tick, 5000);
  };
  if ($('obSmsRelease')) $('obSmsRelease').onclick = async () => {
    stopSmsPoll();
    const phone = smsPhone || ($('obPhone') && $('obPhone').value.trim());
    if (!phone) { smsNote('没有可释放的号码'); return; }
    try {
      await api('/sms/release', { method: 'POST', body: JSON.stringify({ phone }) });
      smsNote('已释放 ' + phone);
      smsPhone = '';
    } catch (e) { smsNote(e.message || '释放失败'); }
  };

  $('obRun').onclick = async () => {
    const body = { label: $('obLabel').value.trim() };
    const pwd = ($('obPwd') && $('obPwd').value.trim()) || '';
    if (pwd) body.password = pwd;
    const phone = $('obPhone').value.trim();
    const code = $('obCode').value.trim();
    const raw = $('obSession').value.trim();
    if (phone && code) {
      body.phone = phone;
      body.code = code;
    } else if (raw) {
      let doc = null;
      try { doc = JSON.parse(raw); } catch (e) {}
      if (doc && typeof doc === 'object') {
        body.access_token = doc.token || doc.accessToken || doc.access_token || '';
        body.refresh_token = doc.refreshToken || doc.refresh_token || '';
      } else {
        body.access_token = raw;
      }
      if (!body.access_token && !body.refresh_token) { say('err', '这段 JSON 里没有 token / refreshToken'); return; }
    } else {
      say('err', '填手机号 + 验证码，或粘贴登录态');
      return;
    }

    const btn = $('obRun');
    btn.disabled = true;
    say('', '正在接入：会话 → 组织 → 项目 → 建密钥 → 入池…（最长 90 秒）');
    try {
      const r = await api('/onboard', { method: 'POST', body: JSON.stringify(body), timeoutMs: 120000 });
      showOnboardResult(r);
      await loadAccounts();
      toast('接入完成', 'ok');
    } catch (e) {
      if (e.status !== 401) {
        const d = e.data || {};
        const meta = [];
        if (d.stage) meta.push('环节 ' + d.stage);
        if (d.upstream) meta.push('上游 HTTP ' + d.upstream);
        if (d.code) meta.push('code ' + d.code);
        if (d.request_id) meta.push('request_id ' + d.request_id);
        let html = '<div class="state err">' + esc(e.message || '接入失败') + '</div>';
        if (meta.length) html += '<div class="hint" style="margin-top:4px">' + esc(meta.join(' · ')) + '</div>';
        if (d.hint) html += '<div class="hint">' + esc(d.hint) + '</div>';
        if (d.raw) html += '<div class="hint mono" style="margin-top:4px;word-break:break-all;max-height:140px;overflow:auto;white-space:pre-wrap;background:var(--surface-2);padding:6px;border-radius:6px">' + esc(String(d.raw)) + '</div>';
        html += '<div class="inline" style="margin-top:8px"><button class="xs" id="obDiagCopy">复制诊断信息</button><span class="sub">服务端日志：docker logs … | grep \\[onboard\\]</span></div>';
        if ($('obState')) { $('obState').className = ''; $('obState').innerHTML = html; }
        const diag = JSON.stringify(Object.assign({ at: new Date().toISOString(), error: e.message }, d), null, 2);
        if ($('obDiagCopy')) $('obDiagCopy').onclick = async () => {
          try { await navigator.clipboard.writeText(diag); toast('诊断信息已复制', 'ok'); } catch (_) { toast('复制失败', 'err'); }
        };
      }
    } finally {
      if ($('obRun')) btn.disabled = false;
    }
  };
}

function showOnboardResult(r) {
  const key = (r.key && r.key.api_key) || '';
  const bits = [];
  if (r.org) bits.push('组织 ' + esc(r.org.id) + (r.org.name ? '（' + esc(r.org.name) + '）' : ''));
  if (r.project) bits.push('项目 ' + esc(r.project.id) + (r.project.name ? '（' + esc(r.project.name) + '）' : ''));
  if (r.models_count != null) bits.push('模型目录 ' + r.models_count + ' 个');
  if (r.balance) bits.push('余额 ¥' + money(r.balance.current_balance));
  if (r.account && r.account.label) bits.push('已入池 ' + esc(r.account.label));
  const warns = (r.warnings || []).map(w => '<div class="state err">' + esc(w) + '</div>').join('');
  const pks = (r.plan_keys || []).map(k => {
    const shown = k.revealed && k.api_key ? (k.api_key.slice(0, 10) + '…' + k.api_key.slice(-4)) : '未取到明文';
    return '<div class="hint" style="margin-top:4px">stkp #' + esc(k.id) + '（' + esc(k.plan_code || '-') + '）：' +
      esc(shown) + (k.account_id ? ' · 已入池' : '') + '</div>';
  }).join('');
  const miss = r.errors ? '<div class="hint" style="margin-top:8px">未取到：' + esc(Object.keys(r.errors).join(' / ')) + '</div>' : '';

  const login = r.login || null;
  $('dlgBody').innerHTML =
    '<div class="state ok">接入完成</div>' +
    '<label class="fld"><span class="lb">新密钥（只显示这一次）</span>' +
    '<input id="obKeyOut" readonly value="' + esc(key) + '"></label>' +
    (login ? '<label class="fld"><span class="lb">登录账号 / 密码（下次可用密码登录' + (login.generated ? '，自动生成' : '') + '）</span>' +
      '<input id="obLoginOut" readonly value="' + esc((login.account || '') + ' / ' + (login.password || '')) + '"></label>' : '') +
    '<div class="hint" style="margin:8px 0 10px">' + bits.join(' · ') + '</div>' + pks + warns + miss;
  $('dlgFoot').innerHTML =
    '<div class="grow"></div><button data-close>关闭</button>' +
    (login ? '<button id="obCopyLogin">复制账号密码</button>' : '') +
    '<button class="primary" id="obCopy">复制密钥</button>';
  if (login && $('obCopyLogin')) $('obCopyLogin').onclick = async () => {
    try { await navigator.clipboard.writeText((login.account || '') + ' / ' + (login.password || '')); toast('已复制', 'ok'); } catch (_) { toast('复制失败', 'err'); }
  };
  $('obCopy').onclick = async () => {
    try {
      await navigator.clipboard.writeText(key);
      toast('已复制', 'ok');
    } catch (e) {
      const el = $('obKeyOut');
      if (el) { el.select(); document.execCommand && document.execCommand('copy'); }
    }
  };
  document.querySelectorAll('#dlgFoot [data-close]').forEach(b => { b.onclick = closeDlg; });
  const out = $('obKeyOut');
  if (out) setTimeout(() => out.select(), 60);
}

/* ── 福利中心 ─────────────────────────────────────────────────────── */
async function loadWelfare() {
  try {
    welfareData = await api('/welfare', { quiet: true });
    renderWelfare();
    loadInvite();
  } catch (e) {
    welfareData = null;
    if (e.status === 409) {
      renderWelfareEmpty('未配置会话凭证', '福利 / 账单 / 套餐共用一套 Web 会话 JWT。点右上角「填入凭证」粘贴 access_token 与 refresh_token。');
    } else if (e.status === 502 || e.status === 401) {
      renderWelfareEmpty('会话已失效或上游不可用', e.message || '');
    } else {
      renderWelfareEmpty('福利数据不可用', e.message || '');
    }
  }
}

function renderWelfareEmpty(title, desc) {
  $('wfStats').innerHTML = '';
  $('wfTasks').innerHTML = `<div class="empty"><div class="big">${esc(title)}</div>${esc(desc)}</div>`;
  $('wfQuotaHint').textContent = '';
  $('wfSessionNote').textContent = '未配置';
  $('wfInteractNote').textContent = '未开始';
  $('wfInviteStats').innerHTML = '';
  $('wfInviteMeta').textContent = '';
}

function renderWelfare() {
  const d = welfareData || {};
  const s = d.snapshot || {}, q = d.quota || {}, sch = d.scheduler || {};
  const sess = d.session || {};

  // 福利 token 的兑换比例已实测：500,000 tokens = ¥1（见 recon/WELFARE-API.md §6.5）。
  // 只展示折算值，不提供提现入口——上游接口「无参数即全部提现」，做成按钮等于埋雷。
  const TOKENS_PER_CNY = 500000;
  const cny = v => '¥' + ((Number(v) || 0) / TOKENS_PER_CNY).toFixed(2);
  $('wfStats').innerHTML = [
    ['Token 余额 ' + cny(s.balance), fmt(s.balance), ''],
    ['连续签到', (s.continuous_days || 0) + ' 天', s.continuous_days >= 3 ? 'good' : ''],
    ['今日签到', s.today_checked_in ? '已完成' : '未签到', s.today_checked_in ? 'good' : 'warn'],
    ['今日可得', fmt((s.today_reward || 0) + (s.today_milestone || 0)), ''],
    ['累计获得 ' + cny(s.total_earned), fmt(s.total_earned), ''],
  ].map(([k, v, cls]) =>
    `<div class="stat ${cls}"><div class="v">${esc(v)}</div><div class="k">${esc(k)}</div></div>`).join('');

  $('wfQuotaHint').textContent = '今日交互 ' + fmt(q.today_total) + ' / ' + fmt(q.daily_limit) + ' 秒' +
    ' · 自动签到 ' + (sch.auto_check_in ? ('每天 ' + String(sch.check_in_hour).padStart(2, '0') + ':00') : '关闭') +
    ' · 每 ' + Math.round((sch.claim_interval_sec || 0) / 60) + ' 分钟自动领取' +
    (s.total_withdrawn ? ' · 已提现 ' + cny(s.total_withdrawn) : '');

  const exp = sess.expires_at ? fmtTime(sess.expires_at) : '';
  $('wfSessionNote').textContent = sess.has_refresh ? ('含 refresh · ' + (exp ? '到期 ' + exp : '未到期'))
    : (sess.has_access ? '仅 access token' : '未配置');
  if (!$('wfModel').value) $('wfModel').value = d.model || '';

  const rows = (s.tasks || []).map(t => {
    const pct = t.threshold > 0 ? Math.min(100, Math.round(t.progress * 100 / t.threshold)) : 0;
    const mine = t.type === 'RECHARGE'
      ? '¥' + (t.progress / 100) + ' / ¥' + (t.threshold / 100)
      : mmss(t.progress) + ' / ' + mmss(t.threshold);
    let btn;
    if (t.rewarded) btn = '<button class="xs" disabled>已领取</button>';
    else if (t.completed) btn = `<button class="xs primary" data-claim="${esc(t.key)}">领取</button>`;
    else if (t.type === 'RECHARGE') btn = '<button class="xs" data-tip="recharge">去充值</button>';
    else btn = `<button class="xs" data-interact="${Math.ceil(t.threshold / 60)}">去完成</button>`;
    const barCls = t.rewarded ? 'ok' : (t.completed ? '' : (pct > 0 ? 'warn' : ''));
    return `<div class="taskrow">
      <div><div class="name">${esc(t.name)}</div><div class="meta">${esc(mine)} · 奖励 ${fmt(t.reward_tokens)} tokens</div></div>
      <div><div class="bar" style="max-width:none"><i class="${barCls}" style="width:${pct}%"></i></div></div>
      <div class="num sub">${pct}%</div>
      <div style="text-align:right">${btn}</div>
    </div>`;
  }).join('');
  $('wfTasks').innerHTML = rows || '<div class="empty"><div class="big">暂无任务</div>上游未返回任务列表</div>';
  $('wfTasks').querySelectorAll('[data-claim]').forEach(b => {
    b.onclick = () => wfClaim(b.dataset.claim);
  });
  $('wfTasks').querySelectorAll('[data-interact]').forEach(b => {
    b.onclick = () => { $('wfMinutes').value = b.dataset.interact; wfInteract('start'); };
  });
  $('wfTasks').querySelectorAll('[data-tip="recharge"]').forEach(b => {
    b.onclick = () => toast('充值任务需在官网真实支付，服务端只负责检测完成后领取', 'warn');
  });

  renderInteract(d.interact);
  if (d.interact && d.interact.status === 'running') {
    clearTimeout(welfareTimer);
    welfareTimer = setTimeout(pollInteract, 5000);
  }
}

function renderInteract(s) {
  const el = $('wfInteractNote');
  if (!s) { el.textContent = '未开始'; return; }
  const label = { running: '进行中', done: '已完成', stopped: '已停止',
                  interrupted: '已中断', failed: '失败', quota_exhausted: '日上限用尽' }[s.status] || s.status;
  let txt = label + ' · 已上报 ' + mmss(s.reported_sec) + ' / ' + mmss(s.target_sec) + ' · 真实调用 ' + fmt(s.chats) + ' 次';
  if (s.chat_fails) txt += ' · 失败 ' + fmt(s.chat_fails) + ' 次';
  if (s.last_error) txt += ' · ' + s.last_error;
  el.textContent = txt;
}

async function pollInteract() {
  clearTimeout(welfareTimer);
  try {
    const r = await api('/welfare/interact', { quiet: true });
    renderInteract(r.session);
    if (r.session && r.session.status === 'running') welfareTimer = setTimeout(pollInteract, 5000);
    else { toast('交互会话已结束', 'ok'); await loadWelfare(); }
  } catch (e) { /* 轮询失败不打扰 */ }
}

async function loadInvite() {
  try {
    const d = await api('/welfare/invite?page=1&size=10', { quiet: true });
    inviteData = d;
    const code = d.code || {}, st = d.stats || {}, bind = d.bind || {};
    $('wfInviteStats').innerHTML = [
      ['我的邀请码', code.code || '-'], ['累计邀请', fmt(st.total_count)],
      ['本月邀请', fmt(st.month_count)], ['付费人数', fmt(st.recharge_count)],
      ['奖励金', '¥' + (st.current_reward || 0)],
    ].map(([k, v]) => `<div class="stat"><div class="v" style="font-size:18px">${esc(v)}</div><div class="k">${esc(k)}</div></div>`).join('');
    $('wfInviteMeta').textContent = code.url ? ('邀请链接 ' + code.url) : '上游未返回邀请链接';
    $('wfBindNote').textContent = bind.bound ? ('已绑定 ' + (bind.code || '')) : '未绑定邀请码';
  } catch (e) { /* 邀请接口失败不影响主视图 */ }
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
    const gained = list.filter(c => c.ok).reduce((a, c) => a + (c.tokens || 0), 0);
    toast(list.length ? ('领取 ' + list.filter(c => c.ok).length + ' 项，+' + fmt(gained) + ' tokens') : '没有可领取的奖励', 'ok');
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

async function wfDaily() {
  try {
    const r = await api('/welfare/daily', { method: 'POST', body: '{}', timeoutMs: 120000 });
    const o = r.outcome || {};
    const gained = (o.claimed || []).filter(c => c.ok).reduce((a, c) => a + (c.tokens || 0), 0);
    let msg = '日常完成：' + ((o.check_in || {}).already ? '今日已签到' : '已签到');
    if (gained) msg += ' · 领取 +' + fmt(gained) + ' tokens';
    toast((o.errors || []).length ? msg + ' · ' + o.errors.join('; ') : msg, (o.errors || []).length ? 'warn' : 'ok');
    await loadWelfare();
  } catch (e) { if (e.status !== 401) toast(e.message || '一键日常失败', 'err'); }
}

async function wfInteract(action) {
  if (action === 'stop') {
    try {
      await api('/welfare/interact', { method: 'POST', body: JSON.stringify({ action: 'stop' }) });
      pollInteract();
    } catch (e) { if (e.status !== 401) toast(e.message || '停止失败', 'err'); }
    return;
  }
  const minutes = Number($('wfMinutes').value);
  if (!confirm('将真实调用模型约 ' + minutes + ' 分钟（每 15 秒一次），确认开始？')) return;
  try {
    await api('/welfare/interact', {
      method: 'POST', body: JSON.stringify({ minutes, model: $('wfModel').value.trim() }),
    });
    toast('交互会话已启动', 'ok');
    pollInteract();
  } catch (e) { if (e.status !== 401) toast(e.message || '启动失败', 'err'); }
}

function openWelfareSession() {
  openDlg('会话凭证', '与福利 / 账单 / 套餐共用；服务端落盘 data/welfare.json（0600），refresh token 自动轮换并回写。',
    '<label class="fld"><span class="lb">access_token</span><input id="wfAccess" placeholder="粘贴 Web 会话 token" autocomplete="off"></label>' +
    '<label class="fld"><span class="lb">refresh_token</span><input id="wfRefresh" placeholder="粘贴 refresh token（建议填写）" autocomplete="off"></label>' +
    '<div class="sub">取法：DevTools → Application → Local Storage → sophteam.sophnet.session.v1 的整段值。</div>',
    '<div class="grow"></div><button data-close>取消</button><button class="primary" id="wfSaveSession">保存并校验</button>');
  $('wfSaveSession').onclick = async () => {
    try {
      await api('/welfare/session', {
        method: 'POST', timeoutMs: 60000,
        body: JSON.stringify({ access_token: $('wfAccess').value.trim(), refresh_token: $('wfRefresh').value.trim() }),
      });
      closeDlg();
      toast('凭证已保存并通过校验', 'ok');
      await loadWelfare();
    } catch (e) { if (e.status !== 401) toast(e.message || '校验失败', 'err'); }
  };
}

async function wfBind() {
  const code = $('wfBindCode').value.trim();
  if (!code) return toast('先填入邀请码', 'err');
  if (!confirm('绑定邀请码 ' + code + ' 不可撤销，确认？')) return;
  try {
    await api('/welfare/invite/bind', { method: 'POST', body: JSON.stringify({ code, confirm: true }) });
    toast('绑定成功', 'ok');
    $('wfBindCode').value = '';
    loadInvite();
  } catch (e) { if (e.status !== 401) toast(e.message || '绑定失败', 'err'); }
}

/* ── 会话池 ───────────────────────────────────────────────────────── */
function ssTag(s) {
  const map = { valid: ['ok', '有效'], invalid: ['bad', '失效'], blocked: ['warn', '风控'], error: ['warn', '异常'] };
  const [cls, text] = map[s.state] || ['warn', '待探活'];
  return `<span class="tag ${cls}">${text}</span>`;
}

async function loadSessions() {
  sessionsData = await api('/sessions', { quiet: true });
  const st = sessionsData.stats || {};
  $('ssStats').innerHTML = [
    ['会话', st.total || 0], ['有效', st.valid || 0, 'good'], ['失效', st.invalid || 0, 'bad'],
    ['风控', st.blocked || 0, 'warn'], ['待探活', st.unknown || 0], ['已过期', st.expired || 0, 'warn'],
  ].map(([k, v, cls]) =>
    `<div class="stat ${cls || ''}"><div class="v">${fmt(v)}</div><div class="k">${esc(k)}</div></div>`).join('');

  const list = sessionsData.sessions || [];
  const rows = list.map(s => `<tr>
    <td class="who"><div class="nm">${esc(s.display_name || '-')}</div><div class="id">${esc(s.user_id || '')}</div></td>
    <td class="mono">${esc(s.org_id || '-')}</td>
    <td class="mono">${esc(s.invite_code || '-')}</td>
    <td class="mono">…${esc(s.token_tail)} ${s.has_refresh ? '<span class="tag ok">含 refresh</span>' : '<span class="tag warn">无 refresh</span>'}</td>
    <td class="mono">${esc(fmtTime(s.expires_at))}</td>
    <td>${ssTag(s)}${s.reason ? `<div class="sub" style="font-size:11px">${esc(s.reason)}</div>` : ''}</td>
    <td class="mono">${esc(s.note || '-')}</td>
    <td class="c-acts"><div class="acts">
      <button data-act="probe" data-id="${esc(s.id)}">探活</button>
      <button data-act="refresh" data-id="${esc(s.id)}">刷新</button>
      <button class="danger" data-act="del" data-id="${esc(s.id)}">删除</button>
    </div></td></tr>`).join('');
  $('ssRows').innerHTML = rows || '<tr><td colspan="8"><div class="empty"><div class="big">暂无会话</div>先粘贴一份 localStorage 里的会话 JSON</div></td></tr>';
  $('ssRows').querySelectorAll('[data-act]').forEach(b => {
    b.onclick = () => ssAction(b.dataset.act, b.dataset.id);
  });

  const sel = $('ssGrowthSel');
  const cur = sel.value;
  sel.innerHTML = list.map(s => `<option value="${esc(s.id)}">${esc(s.display_name || s.user_id || s.id)}</option>`).join('');
  if (list.some(s => s.id === cur)) sel.value = cur;
}

async function ssAction(act, id) {
  try {
    if (act === 'del') {
      if (!confirm('删除该会话（仅本地，上游无吊销接口）？')) return;
      await api('/sessions/' + encodeURIComponent(id), { method: 'DELETE' });
      toast('已删除', 'ok');
    } else if (act === 'probe') {
      const r = await api('/sessions/' + encodeURIComponent(id) + '/probe', { method: 'POST', timeoutMs: 60000 });
      toast('探活：' + r.probe.state + (r.probe.reason ? ' · ' + r.probe.reason : ''), r.probe.state === 'valid' ? 'ok' : 'warn');
    } else if (act === 'refresh') {
      const r = await api('/sessions/' + encodeURIComponent(id) + '/refresh', { method: 'POST', timeoutMs: 60000 });
      toast('已刷新，新 token 尾号 …' + r.token_tail, 'ok');
    }
    await loadSessions();
  } catch (e) { if (e.status !== 401) toast(e.message || '操作失败', 'err'); }
}

async function ssImport() {
  const text = $('ssText').value.trim();
  if (!text) return toast('先粘贴凭据', 'err');
  try {
    const r = await api('/sessions', { method: 'POST', body: JSON.stringify({ text, note: $('ssNote').value.trim() }), timeoutMs: 60000 });
    const p = r.probe || {};
    if (r.created === false) toast('会话已存在，未重复探活', 'ok');
    else if (p.state === 'valid') { toast('导入成功：' + (p.display_name || '') + ' ' + (p.user_id || ''), 'ok'); $('ssText').value = ''; $('ssNote').value = ''; }
    else toast('已导入但探活未通过：' + p.state + ' ' + (p.reason || ''), 'warn');
    await loadSessions();
  } catch (e) { if (e.status !== 401) toast(e.message || '导入失败', 'err'); }
}

async function ssProbeAll() {
  toast('全部探活中…', 'warn');
  try {
    const r = await api('/sessions/probe', { method: 'POST', timeoutMs: 120000 });
    const st = r.stats || {};
    toast('已探活 ' + r.probed + ' 份：有效 ' + (st.valid || 0) + ' / 失效 ' + (st.invalid || 0) + ' / 风控 ' + (st.blocked || 0), 'ok');
    await loadSessions();
  } catch (e) { if (e.status !== 401) toast(e.message || '探活失败', 'err'); }
}

async function ssGrowth() {
  const sel = $('ssGrowthSel');
  if (!sel.value) return toast('没有可选的会话', 'err');
  try {
    const r = await api('/growth?session=' + encodeURIComponent(sel.value), { timeoutMs: 60000 });
    const g = r.growth || {};
    const inv = g.invited || {};
    $('ssGrowthStats').innerHTML = [
      ['本人邀请码', g.invite_code || '-'],
      ['邀请人得', money(g.inviter_reward_yuan) + ' 元'],
      ['被邀请人得', money(g.invitee_reward_yuan) + ' 元'],
      ['老用户欢迎金', money(g.welcome_reward_yuan) + ' 元'],
      ['KOL 被邀请人', money(g.kol_invitee_reward_yuan) + ' 元'],
      ['累计邀请', (inv.total || 0) + ' / 已发 ' + (inv.rewarded || 0) + ' / 待绑号 ' + (inv.pending_phone || 0)],
      ['累计奖励', money(g.rewards_yuan_total) + ' 元'],
      ['新用户资格', g.new_user ? '在窗口期内' : '不可领'],
    ].map(([k, v]) => `<div class="stat"><div class="v" style="font-size:16px">${esc(v)}</div><div class="k">${esc(k)}</div></div>`).join('');
    const bits = [];
    if (r.deadline) bits.push('领取截止 ' + fmtTime(r.deadline));
    if (g.invite_url) bits.push(g.invite_url);
    $('ssGrowthMeta').textContent = bits.join(' · ') || '无附加信息';
  } catch (e) { if (e.status !== 401) toast(e.message || '读取失败', 'err'); }
}

async function ssClaim() {
  const sel = $('ssGrowthSel');
  const code = $('ssClaimCode').value.trim();
  const kind = $('ssClaimKind').value;
  if (!sel.value) return toast('先选一个会话', 'err');
  if (!code) return toast('填入要领取的邀请码', 'err');
  const name = sel.options[sel.selectedIndex] ? sel.options[sel.selectedIndex].text : sel.value;
  if (!confirm('用会话「' + name + '」领取 ' + code + '（' + kind + '）？\n领取不可逆，同手机号只能领一次。')) return;
  try {
    const r = await api('/growth/claim', {
      method: 'POST', timeoutMs: 90000,
      body: JSON.stringify({ session: sel.value, code, kind, confirm: true }),
    });
    const o = r.outcome || {};
    $('ssClaimNote').textContent = 'status=' + (o.status || '-') + ' grant=' + (o.grant_status || '-') + ' reward=' + (o.reward_yuan || '-') + ' 元';
    toast(o.status === 'granted' ? '领取成功' : '领取请求已提交，结果见下方', o.status === 'granted' ? 'ok' : 'warn');
    await loadSessions();
  } catch (e) { if (e.status !== 401) toast(e.message || '领取失败', 'err'); }
}

/* ── 账单与用量 ───────────────────────────────────────────────────── */
async function loadBilling(withUsage) {
  try {
    billingData = await api('/billing', { quiet: true });
  } catch (e) {
    billingData = { ok: false, reason: e.message || '余额不可用' };
  }
  const r = billingData || {};
  if (!r.ok) {
    $('blStats').innerHTML = '';
    $('blSession').textContent = '';
    $('blNote').innerHTML = `<div class="state err">${esc(r.reason || '余额不可用')}</div>`;
  } else {
    const b = r.balance || {}, sess = r.session || {};
    $('blStats').innerHTML = [
      ['可用余额', money(b.current_balance), 'good'],
      ['其中赠金', money(b.current_gift_balance)],
      ['非赠金余额', money(b.current_balance_without_gift), b.current_balance_without_gift <= 0 ? 'warn' : ''],
      ['当前欠费', money(b.current_debt), b.current_debt > 0 ? 'bad' : ''],
      ['授信额度', money(b.credit_limit)],
      ['告警阈值', money(b.balance_threshold)],
    ].map(([k, v, cls]) =>
      `<div class="stat ${cls}"><div class="v">${esc(v)}</div><div class="k">${esc(k)}</div></div>`).join('');
    $('blSession').textContent = sess.expires_at ? ('会话到期 ' + fmtTime(sess.expires_at)) : '';
    const notes = [];
    if (b.credit_limit_scope) notes.push('授信范围 ' + b.credit_limit_scope);
    if (b.current_balance_without_gift <= 0) notes.push('非赠金余额为 0，普通 API Key 调用会返回 20109 余额不足');
    $('blNote').innerHTML = notes.length ? `<div class="state err">${esc(notes.join(' · '))}</div>` : '<div class="sub">余额口径：可用 = 赠金 + 非赠金；欠费为负数余额。</div>';
  }
  if (withUsage) await loadUsage();
}

function renderAnyTable(list) {
  if (!Array.isArray(list) || !list.length) return '<div class="empty">暂无数据</div>';
  const cols = [...new Set(list.flatMap(o => Object.keys(o || {})))].slice(0, 8);
  const head = cols.map(c => `<th>${esc(c)}</th>`).join('');
  const body = list.slice(0, 50).map(o => '<tr>' + cols.map(c => {
    const v = o ? o[c] : '';
    const text = v == null ? '-' : (typeof v === 'object' ? JSON.stringify(v) : String(v));
    return `<td class="mono" style="max-width:260px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap" title="${esc(text)}">${esc(text)}</td>`;
  }).join('') + '</tr>').join('');
  return `<div class="tbl-wrap"><table class="acc" style="min-width:0"><thead><tr>${head}</tr></thead><tbody>${body}</tbody></table></div>`;
}

// 用量接口返回的是「一行一个指标」的宽表：metric + longValue/decimalValue。
// 通用表渲染只会把字段名和 null 原样铺出来——用户看不到真正的数字。
// 这里按指标口径收敛成三列：指标 / 值 / 记录数（+ 统计起点），其余维度表做字段名翻译。
const USAGE_METRICS = {
  cost: ['费用', v => '¥' + Number(v).toFixed(4)],
  cost_usd: ['费用（USD）', v => '$' + Number(v).toFixed(4)],
  input_tokens: ['输入 tokens', v => fmt(v)],
  output_tokens: ['输出 tokens', v => fmt(v)],
  input_cached_tokens: ['缓存命中 tokens', v => fmt(v)],
  token: ['总 tokens', v => fmt(v)],
  requests: ['请求数', v => fmt(v)],
};
const USAGE_LABELS = {
  metric: '指标', recordCount: '记录数', periodStartTime: '统计起点',
  modelFamily: '模型', apikeyId: '密钥 ID', name: '名称', userId: '用户 ID',
  nickname: '昵称', projectId: '项目', orgId: '组织', resourceUuid: '资源',
  llmType: '模型类型', easyllmType: '类型', periodRange: '周期', valueType: '值类型',
};

function usageCell(o) {
  if (o.decimalValue != null) return o.decimalValue;
  if (o.longValue != null) return o.longValue;
  return null;
}

function renderUsageTable(list, kind) {
  if (!Array.isArray(list) || !list.length) {
    return `<div class="empty"><div class="big">暂无数据</div>${kind === 'detail' ? '明细为空：可能还没产生计费调用' : ''}</div>`;
  }
  const rows = list.slice(0, 50).map(o => {
    const out = {};
    if (o.metric) {
      const [label, format] = USAGE_METRICS[o.metric] || [o.metric, v => fmt(v)];
      const v = usageCell(o);
      out['指标'] = label;
      out['值'] = v == null ? '-' : format(v);
      if (o.recordCount != null) out['记录数'] = fmt(o.recordCount);
      if (o.periodStartTime) out['统计起点'] = fmtTime(o.periodStartTime);
      return out;
    }
    for (const [k, v] of Object.entries(o)) {
      if (v == null || v === '') continue;
      out[USAGE_LABELS[k] || k] = typeof v === 'object' ? JSON.stringify(v) : String(v);
    }
    return out;
  });
  const cols = [...new Set(rows.flatMap(r => Object.keys(r)))];
  const keep = cols.filter(c => rows.some(r => r[c] != null && r[c] !== '-' && r[c] !== ''));
  if (!keep.length) return '<div class="empty">暂无数据</div>';
  const head = keep.map(c => `<th>${esc(c)}</th>`).join('');
  const body = rows.map(r => '<tr>' + keep.map(c => {
    const text = r[c] == null ? '-' : String(r[c]);
    return `<td class="mono" style="max-width:280px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap" title="${esc(text)}">${esc(text)}</td>`;
  }).join('') + '</tr>').join('');
  return `<div class="tbl-wrap"><table class="acc" style="min-width:0"><thead><tr>${head}</tr></thead><tbody>${body}</tbody></table></div>`;
}

async function loadUsage() {
  const kind = $('blKind').value;
  const ps = $('blPageSize').value || '20';
  $('blUsageMeta').textContent = '加载中…';
  try {
    const r = await api('/usage?kind=' + encodeURIComponent(kind) + '&pageNum=1&pageSize=' + encodeURIComponent(ps), { timeoutMs: 60000 });
    if (!r.ok) {
      $('blUsage').innerHTML = `<div class="empty">${esc(r.reason || '用量不可用')}</div>`;
      $('blUsageMeta').textContent = '';
      return;
    }
    const d = r.data;
    const list = Array.isArray(d) ? d : (d && Array.isArray(d.content) ? d.content : []);
    const total = (d && d.page && (d.page.total ?? d.page.totalElements)) ?? (Array.isArray(d) ? d.length : list.length);
    $('blUsageMeta').textContent = kind + ' · 共 ' + fmt(total) + ' 条';
    $('blUsage').innerHTML = renderUsageTable(list, kind);
  } catch (e) {
    $('blUsageMeta').textContent = '';
    toast(e.message || '查询失败', 'err');
  }
}

/* ── 套餐 ─────────────────────────────────────────────────────────── */
async function loadPlan() {
  try {
    planData = await api('/plan', { timeoutMs: 60000 });
  } catch (e) {
    planData = { ok: false, reason: e.message || '套餐数据不可用' };
  }
  const r = planData || {};
  if (!r.ok) {
    $('plStats').innerHTML = '';
    $('plNote').innerHTML = `<div class="state err">${esc(r.reason || '套餐数据不可用')}</div>`;
    $('plRewardStats').innerHTML = '';
    $('plRewardMeta').textContent = '';
    $('plUsage').innerHTML = '';
    $('plKeys').innerHTML = '';
    $('plPacks').innerHTML = '';
    // 无数据时整块隐藏：留下四个空壳盒子只会让人以为页面没加载完
    ['plRewardBox', 'plUsageBox', 'plKeysBox', 'plPacksBox'].forEach(id => { $(id).hidden = true; });
    return;
  }
  const errs = r.errors || {};
  // 同一句错误会重复出现在 account / rewards / keys / packs / plans / usage 六项上
  // （它们共用同一套会话凭证）。按消息归并，避免页面上刷出六行一样的红字。
  const byMsg = new Map();
  for (const [k, v] of Object.entries(errs)) {
    if (!byMsg.has(v)) byMsg.set(v, []);
    byMsg.get(v).push(k);
  }
  $('plNote').innerHTML = byMsg.size
    ? `<div class="state err">${esc([...byMsg].map(([v, ks]) => v + '（' + ks.join(' / ') + '）').join('；'))}</div>`
    : '<div class="sub">数据来自 token-plan 聚合接口；单项失败只影响该项。</div>';

  const a = r.account;
  if (a) {
    const used = (a.quota_credits || 0) - (a.remain_credits || 0);
    $('plStats').innerHTML = [
      ['套餐', a.plan_code || '-'], ['剩余 Credits', fmt(a.remain_credits), 'good'],
      ['总额度', fmt(a.quota_credits)], ['已用', fmt(used)],
      ['剩余天数', (a.remain_days ?? '-') + ' 天', (a.remain_days <= 3 ? 'warn' : '')],
      ['状态', a.status || '-'],
    ].map(([k, v, cls]) =>
      `<div class="stat ${cls || ''}"><div class="v" style="font-size:22px">${esc(v)}</div><div class="k">${esc(k)}</div></div>`).join('');
    $('plMeta').textContent = a.period_end
      ? ('到期 ' + String(a.period_end).slice(0, 10) + (a.auto_renew ? ' · 自动续费' : ''))
      : '';
  } else {
    $('plStats').innerHTML = '';
  }

  const rw = r.rewards;
  if (rw) {
    const pct = rw.total_days ? Math.round((rw.received_days / rw.total_days) * 100) : 0;
    $('plRewardStats').innerHTML = [
      ['签到进度', `${rw.received_days}/${rw.total_days}`],
      ['今日已领', rw.today_rewarded ? '是' : '否'],
      ['注册礼', fmt(rw.signup_gift_credits)],
      ['奖励池剩余', fmt(rw.pool_remain_credits)],
    ].map(([k, v]) => `<div class="stat"><div class="v" style="font-size:18px">${esc(v)}</div><div class="k">${esc(k)}</div></div>`).join('');
    $('plRewardMeta').textContent = rw.eligible ? ('可参与 · 完成度 ' + pct + '%') : '当前账号不可参与该奖励';
  } else {
    $('plRewardStats').innerHTML = '';
    $('plRewardMeta').textContent = '';
  }

  const u = r.usage;
  if (u && Array.isArray(u.dates)) {
    const used = Array.isArray(u.creditsUsed) ? u.creditsUsed : [];
    const rows = u.dates.map((d, i) => ({ date: d, credits: used[i] ?? 0 })).filter(x => x.credits > 0);
    const total = rows.reduce((s, x) => s + (x.credits || 0), 0);
    $('plUsage').innerHTML = rows.length
      ? `<div class="tbl-wrap"><table class="acc" style="min-width:0"><thead><tr><th>日期</th><th>消耗 Credits</th></tr></thead><tbody>` +
        rows.slice(-30).reverse().map(x => `<tr><td class="mono">${esc(x.date)}</td><td class="num">${fmt(x.credits)}</td></tr>`).join('') +
        `</tbody></table></div>`
      : '<div class="empty">暂无用量记录</div>';
    $('plUsageNote').textContent = '近 ' + rows.length + ' 天合计 ' + fmt(total) + ' Credits';
  } else {
    $('plUsage').innerHTML = '';
    $('plUsageNote').textContent = '';
  }

  const keys = Array.isArray(r.keys) ? r.keys : [];
  $('plKeys').innerHTML = keys.length
    ? `<div class="tbl-wrap"><table class="acc" style="min-width:0"><thead><tr><th>ID</th><th>密钥</th><th>计划</th><th>最近使用</th></tr></thead><tbody>` +
      keys.map(k => `<tr><td class="mono">${esc(k.api_key_id)}</td><td class="mono">${esc(k.masked_key || '-')}</td>` +
        `<td>${esc(k.plan_code || '-')}</td><td class="mono">${esc(k.last_used_time ? String(k.last_used_time).replace('T', ' ').slice(0, 19) : '从未')}</td></tr>`).join('') +
      `</tbody></table></div>`
    : '<div class="empty">暂无套餐密钥</div>';

  const packs = (r.packs && (r.packs.packs || r.packs)) || [];
  const plans = (r.plans && (r.plans.plans || r.plans)) || [];
  const rows = [];
  (Array.isArray(plans) ? plans : []).forEach(x => rows.push({
    type: '套餐', name: x.planCode || x.planName, credits: x.credits, price: x.price,
    days: x.validDays, note: x.description || '', current: x.current ? '当前' : '',
  }));
  (Array.isArray(packs) ? packs : []).forEach(x => rows.push({
    type: '流量包', name: x.packCode || x.packName, credits: x.credits, price: x.price,
    days: x.validDays, note: x.description || '', current: '',
  }));
  $('plPacks').innerHTML = rows.length
    ? `<div class="tbl-wrap"><table class="acc" style="min-width:0"><thead><tr><th>类型</th><th>名称</th><th>Credits</th><th>价格</th><th>有效期</th><th>说明</th><th></th></tr></thead><tbody>` +
      rows.map(x => `<tr><td>${esc(x.type)}</td><td>${esc(x.name || '-')}</td><td class="num">${x.credits ?? '-'}</td>` +
        `<td class="num">¥${x.price ?? '-'}</td><td class="num">${x.days ?? '-'} 天</td><td>${esc(x.note)}</td><td>${esc(x.current)}</td></tr>`).join('') +
      `</tbody></table></div>`
    : '<div class="empty">暂无套餐数据</div>';

  // 有数据才显示整块（空壳盒子会被误读成「还没加载完」）
  $('plRewardBox').hidden = !rw;
  $('plUsageBox').hidden = !(u && Array.isArray(u.dates));
  $('plKeysBox').hidden = !keys.length;
  $('plPacksBox').hidden = !rows.length;
}

/* ── SAT 通道 ─────────────────────────────────────────────────────── */
async function loadSAT() {
  satData = await api('/sat', { quiet: true });
  const st = satData.status || {};
  const lease = st.lease || {}, sat = st.sat || {};
  $('satStats').innerHTML = [
    ['登录态', st.logged_in ? '已授权' : '未授权', st.logged_in ? 'good' : 'bad'],
    ['Access 到期', st.access_token_expires_at ? fmtTime(st.access_token_expires_at) : '-', st.access_token_expired ? 'warn' : ''],
    ['租约', lease.lease_id ? String(lease.lease_id).slice(0, 8) + '…' : '无', lease.lease_id ? 'good' : ''],
    ['SAT', sat.expires_at ? (sat.expired ? '已过期' : '有效') : '无', sat.expired ? 'warn' : (sat.expires_at ? 'good' : '')],
    ['设备 ID', st.device_id ? String(st.device_id).slice(0, 12) + '…' : '-'],
  ].map(([k, v, cls]) =>
    `<div class="stat ${cls || ''}"><div class="v" style="font-size:19px" title="${esc(v)}">${esc(v)}</div><div class="k">${esc(k)}</div></div>`).join('');
  $('satAuthNote').textContent = st.logged_in ? '已完成设备授权' : '等待授权';
  renderSatSteps();
}

function renderSatSteps() {
  const st = (satData && satData.status) || {};
  const dev = satDevice;
  const steps = [
    { n: '1', t: '申请设备码', d: dev ? ('user_code ' + dev.user_code + ' · ' + dev.expires_in + ' 秒内有效') : '点右上角「申请设备码」或「重新申请」', done: !!dev },
    { n: '2', t: '浏览器确认', d: dev ? '打开链接并用账号本人确认' : '链接在申请后显示', done: !!(dev && st.logged_in) },
    { n: '3', t: '兑换登录态', d: st.logged_in ? ('已登录 · access 到期 ' + (st.access_token_expires_at || '-')) : '确认后自动轮询兑换', done: !!st.logged_in },
  ];
  let html = steps.map(s =>
    `<div class="step ${s.done ? 'done' : ''}"><div class="n">${s.done ? '✓' : s.n}</div>` +
    `<div><div class="t">${esc(s.t)}</div><div class="d">${esc(s.d)}</div></div></div>`).join('');
  if (dev && dev.verify_url) {
    html += `<div class="step"><div class="n">↗</div><div><div class="t">授权链接</div>` +
      `<div class="url" id="satVerifyUrl">${esc(dev.verify_url)}</div>` +
      `<div class="inline"><button class="xs" id="satBtnCopyUrl">复制链接</button>` +
      `<button class="xs" id="satBtnPollNow">立即检查授权</button>` +
      `<span class="sub" id="satPollNote"></span></div></div></div>`;
  }
  $('satSteps').innerHTML = html;
  if (dev && dev.verify_url) {
    $('satBtnCopyUrl').onclick = () => {
      navigator.clipboard.writeText(dev.verify_url).then(
        () => toast('链接已复制', 'ok'), () => toast('复制失败，请手动选中', 'err'));
    };
    $('satBtnPollNow').onclick = () => pollSatDevice(true);
  }
}

async function satStartDevice() {
  try {
    const r = await api('/sat/device', { method: 'POST', body: '{}', timeoutMs: 40000 });
    satDevice = r;
    toast('设备码已申请：' + r.user_code, 'ok');
    renderSatSteps();
    startSatPoll();
  } catch (e) { if (e.status !== 401) toast(e.message || '申请失败', 'err'); }
}

function startSatPoll() {
  stopSatPoll();
  if (!satDevice || !satDevice.interval) return;
  const tick = async () => {
    const done = await pollSatDevice(false);
    if (!done) satPollTimer = setTimeout(tick, Math.max(3, satDevice.interval) * 1000);
  };
  satPollTimer = setTimeout(tick, Math.max(3, satDevice.interval) * 1000);
}
function stopSatPoll() {
  if (satPollTimer) { clearTimeout(satPollTimer); satPollTimer = null; }
}

async function pollSatDevice(manual) {
  if (!satDevice || !satDevice.device_code) return true;
  try {
    const r = await api('/sat/device/poll', {
      method: 'POST', body: JSON.stringify({ device_code: satDevice.device_code }), timeoutMs: 40000,
    });
    if (r.status === 'authorized') {
      stopSatPoll();
      satDevice = null;
      toast('设备授权完成', 'ok');
      await loadSAT();
      return true;
    }
    if (manual) toast('仍在等待浏览器确认', 'warn');
    return false;
  } catch (e) {
    if (e.status !== 401) {
      stopSatPoll();
      toast(e.message || '兑换失败', 'err');
    }
    return true;
  }
}

async function satCall(label, path, method, body) {
  $('satOut').textContent = label + ' …\n';
  try {
    const r = await api(path, { method: method || 'POST', body: body || '{}', timeoutMs: 60000 });
    $('satOut').innerHTML = `<span class="o">${esc(label)} 成功</span>\n` + esc(JSON.stringify(r, null, 2));
    await loadSAT();
  } catch (e) {
    $('satOut').innerHTML = `<span class="e">${esc(label)} 失败：${esc(e.message || '')}</span>`;
    if (e.status !== 401) toast(e.message || (label + '失败'), 'err');
  }
}

/* ── SophCode ─────────────────────────────────────────────────────── */
async function loadCode() {
  codeData = await api('/code/status', { quiet: true });
  const c = codeData.code || {}, sat = codeData.sat || {};
  $('cdStats').innerHTML = [
    ['引擎', c.engine_ready ? '就绪' : '缺失', c.engine_ready ? 'good' : 'bad'],
    ['登录态', sat.logged_in ? '已授权' : '未授权', sat.logged_in ? 'good' : 'warn'],
    ['默认模型', c.default_model || '-'],
    ['权限模式', c.permission_mode || '-', c.permission_mode === 'dont_ask' ? 'warn' : ''],
  ].map(([k, v, cls]) =>
    `<div class="stat ${cls || ''}"><div class="v" style="font-size:19px">${esc(v)}</div><div class="k">${esc(k)}</div></div>`).join('');
  $('cdInfo').innerHTML =
    `<div class="grid2">` +
    `<label class="fld"><span class="lb">引擎路径</span><div class="url">${esc(c.engine || '-')}</div></label>` +
    `<label class="fld"><span class="lb">默认工作目录</span><div class="url">${esc(c.default_workdir || '-')}</div></label>` +
    `</div>` +
    `<div class="sub">这条链路按引擎侧 credits 计量（实测每次 0.002–0.03），结算归到 SOPHTEAM_CODE 额度；与 /v1 的 stkp / 按量是两套账。` +
    `权限模式 dont_ask 会自动放行文件写入与命令执行，只做问答请在 prompt 里显式要求只读。</div>`;
}

async function loadCodeModels() {
  $('cdModelsNote').textContent = '加载中（initialize 握手，约 3–10 秒）…';
  try {
    const r = await api('/code/models', { timeoutMs: 60000 });
    const models = r.models || [];
    $('cdModels').innerHTML = models.map(m =>
      `<span class="chip static" title="${esc(m.scene || '')}">` +
      `<b>${esc(m.value)}</b> · ${esc(m.displayName || '')} · ${esc(String(m.priceFactor ?? '-'))}×` +
      `${m.isDefault ? ' · 默认' : ''}</span>`).join('') || '<span class="sub">目录为空</span>';
    $('cdModelsNote').textContent = '共 ' + (r.count || models.length) + ' 个模型';
  } catch (e) {
    $('cdModelsNote').textContent = '';
    if (e.status !== 401) toast(e.message || '模型目录加载失败', 'err');
  }
}

/* ── Code 池（多账号 SAT 凭证） ──────────────────────────────────── */
let cpData = null;
let cpCalls = [];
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
  const [acc, req] = await Promise.all([
    api('/code/accounts', { quiet: true }),
    api('/requests?channel=code&limit=20', { quiet: true }).catch(() => ({ entries: [] })),
  ]);
  cpData = acc;
  cpCalls = (req && req.entries) || [];
  const st = cpData.stats || {};
  $('cpStats').innerHTML = [
    ['账号', fmt(st.total)], ['启用', fmt(st.enabled)],
    ['已登录', fmt(st.logged_in), st.logged_in ? 'good' : 'warn'],
    ['冷却', fmt(st.cooling), st.cooling ? 'warn' : ''],
    ['累计请求', fmt(st.requests)],
  ].map(([k, v, cls]) =>
    `<div class="stat ${cls || ''}"><div class="v">${esc(v)}</div><div class="k">${esc(k)}</div></div>`).join('');
  renderCodePoolRows();
  renderCodePoolCalls();
  renderCodePoolEvents();
  if (!cpModels) loadCodePoolModels(false); // 只在首次进页签拉一次，避免 8 秒轮询反复握手
  // 在「Code 池」页签上时每 8 秒自动刷新（冷却到期/换号命中会自己变）
  if (view === 'codes') cpTimer = setTimeout(() => { if (view === 'codes') loadCodePool().catch(() => {}); }, 8000);
}

function renderCodePoolRows() {
  const rows = (cpData && cpData.accounts) || [];
  $('cpRows').innerHTML = rows.map(a => `<tr class="${a.enabled ? '' : 'off'}">
    <td><div class="nm">${esc(a.label || a.id)}${a.primary ? ' <span class="tag mute">主账号</span>' : ''}</div>
      <div class="id mono" style="font-size:11px">${esc(a.id)}</div></td>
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
  </tr>`).join('') || '<tr><td colspan="10"><div class="empty"><div class="big">Code 池为空</div>点右上「添加账号」用 Web 会话换一份 code 凭证入池</div></td></tr>';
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

function renderCodePoolCalls() {
  const box = $('cpCalls');
  if (!box) return;
  box.innerHTML = cpCalls.length
    ? cpCalls.map(e => {
        const tok = (e.prompt_tokens || 0) + (e.output_tokens || 0);
        const cached = Number(e.cached_tokens || 0);
        const cacheRate = cached && e.prompt_tokens ? Math.round(cached / e.prompt_tokens * 100) : 0;
        const cacheNote = cached ? `<div class="sub" style="font-size:11px">缓存 ${fmt(cached)} (${cacheRate}%)</div>` : '';
        return `<tr>
          <td class="mono" style="font-size:11.5px;white-space:nowrap">${esc(fmtTime(e.at))}</td>
          <td>${esc(e.model || '-')}</td>
          <td class="num">${esc(String(e.status || '-'))}</td>
          <td class="num">${fmt(e.latency_ms)}ms</td>
          <td class="num">${tok ? fmt(tok) : '-'}${cacheNote}</td>
          <td class="num">${e.credits ? fmtCredits(e.credits) : '-'}</td>
          <td class="mono" style="max-width:220px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap" title="${esc(e.error || '')}">${e.error ? esc(e.error) : '-'}</td>
        </tr>`;
      }).join('')
    : '<tr><td colspan="7"><div class="empty">暂无 Code 调用记录（重启后日志清空，发一次 /code/v1 试试）</div></td></tr>';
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
  openDlg('添加 Code 池账号', '粘贴该账号的 Web 会话（access_token，或整段 cookie / authorized-token JSON）→ 服务端自动走设备授权换 code 凭证并加入 Code 池（不覆盖主账号 SAT）。',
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

/* ── code 凭证（SAT 通道页，独立于号池接入） ─────────────────────── */
async function genCodeCred() {
  const tok = ($('cctToken').value || '').trim();
  const out = $('cctOut');
  if (!tok) { $('cctNote').textContent = '先粘贴 Web 会话 access_token'; return; }
  const save = $('cctSave').checked;
  $('cctNote').textContent = '申请设备码 → 会话确认 → 兑换凭证…';
  try {
    const r = await api('/code/credential', { method: 'POST', body: JSON.stringify({ access_token: tok, save }), timeoutMs: 60000 });
    const c = r.code || {};
    out.textContent = 'OK user_code=' + (c.user_code || '-') + ' · 到期 ' + (c.expires_at || '-') +
      (r.saved ? ' · 已写入 SAT' : ' · 未写入 SAT') +
      '\naccess_token:  ' + (c.access_token || '') +
      '\nrefresh_token: ' + (c.refresh_token || '');
    $('cctNote').textContent = '已生成（明文只显示在这里，保存好）';
    if (view === 'sat') loadSAT().catch(() => {});
  } catch (e) {
    if (e.status !== 401) {
      const d = e.data || {};
      out.textContent = 'FAIL ' + (e.message || '生成失败') +
        (d.upstream ? ' · 上游 HTTP ' + d.upstream : '') + (d.code ? ' · ' + d.code : '') +
        (d.request_id ? ' · request_id ' + d.request_id : '') +
        (d.hint ? '\n' + d.hint : '') + (d.raw ? '\n' + d.raw : '');
      $('cctNote').textContent = '';
    }
  }
}

/* ── 调用密钥（下游全局 key） ─────────────────────────────────────── */
let keysData = null;

async function loadKeys() {
  keysData = await api('/keys', { quiet: true });
  const st = keysData.stats || {};
  const legacy = keysData.legacy_local_key || {};
  $('ckStats').innerHTML = [
    ['密钥', fmt(st.total)], ['启用', fmt(st.enabled), st.enabled ? 'good' : ''],
    ['累计请求', fmt(st.requests)],
    ['环境 key', legacy.configured ? '已配置' : '未配置', legacy.configured ? 'good' : 'warn'],
  ].map(([k, v, cls]) =>
    `<div class="stat ${cls || ''}"><div class="v">${esc(v)}</div><div class="k">${esc(k)}</div></div>`).join('');
  $('ckLegacy').textContent = legacy.configured
    ? '环境全局 key 尾号 ' + legacy.tail + ' 仍可用；面板新建的 key 与它并存。'
    : '环境未配置 SOPHTEAM_LOCAL_KEY：当前只认面板新建的调用密钥。';
  renderKeyRows();
}

function renderKeyRows() {
  const rows = (keysData && keysData.keys) || [];
  $('ckRows').innerHTML = rows.map(k => `<tr class="${k.enabled ? '' : 'off'}">
    <td><div class="nm">${esc(k.name || k.id)}</div><div class="id mono" style="font-size:11px">${esc(k.id)}</div></td>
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
  </tr>`).join('') || '<tr><td colspan="8"><div class="empty"><div class="big">还没有调用密钥</div>点右上「新建密钥」生成一把，用于 /v1 或 /code/v1</div></td></tr>';
  $('ckRows').querySelectorAll('[data-kact]').forEach(b => {
    b.onclick = () => keyAction(b.dataset.kact, b.dataset.id, b.dataset.on === '1');
  });
}

async function keyAction(act, id, on) {
  try {
    if (act === 'toggle') {
      await api('/keys/' + encodeURIComponent(id), { method: 'PATCH', body: JSON.stringify({ enabled: on }) });
      toast(on ? '已启用' : '已禁用', 'ok');
    } else if (act === 'del') {
      if (!confirm('删除后这把 key 立即失效，且不可恢复。继续？')) return;
      await api('/keys/' + encodeURIComponent(id), { method: 'DELETE' });
      toast('已删除', 'ok');
    }
    await loadKeys();
  } catch (e) {
    if (e.status !== 401) toast(e.message || '操作失败', 'err');
  }
}

function openCreateKey() {
  openDlg('新建调用密钥', '明文只显示一次。这把 key 调 /v1（以及开启开关后的 /code/v1），一个 key 用整池，池内轮换对调用方透明。',
    '<label class="fld"><span class="lb">名称</span><input id="ckName" placeholder="给谁用 / 用途"></label>' +
    '<label class="fld" style="margin-bottom:0"><span class="lb">备注</span><input id="ckNote" placeholder="可选"></label>' +
    '<div class="state" id="ckState"></div>',
    '<div class="grow"></div><button data-close>取消</button><button class="primary" id="ckGo">生成</button>');
  $('ckGo').onclick = async () => {
    const btn = $('ckGo');
    btn.disabled = true;
    try {
      const r = await api('/keys', { method: 'POST', body: JSON.stringify({ name: $('ckName').value.trim(), note: $('ckNote').value.trim() }) });
      showNewKey(r.token);
      await loadKeys();
    } catch (e) {
      if (e.status !== 401) { $('ckState').className = 'state err'; $('ckState').textContent = e.message || '生成失败'; }
    } finally {
      if ($('ckGo')) btn.disabled = false;
    }
  };
}

function showNewKey(token) {
  $('dlgBody').innerHTML = '<div class="state ok">已创建，请立即拷贝（只显示这一次）</div>' +
    '<label class="fld"><span class="lb">调用密钥</span><input id="ckOut" readonly value="' + esc(token) + '"></label>' +
    '<div class="hint">用法：<code>Authorization: Bearer ' + esc(token) + '</code> → <code>/v1/chat/completions</code></div>';
  $('dlgFoot').innerHTML = '<div class="grow"></div><button data-close>关闭</button><button class="primary" id="ckCopy">复制</button>';
  $('ckCopy').onclick = async () => {
    try { await navigator.clipboard.writeText(token); toast('已复制', 'ok'); }
    catch (e) { const el = $('ckOut'); if (el) { el.select(); document.execCommand && document.execCommand('copy'); } }
  };
  document.querySelectorAll('#dlgFoot [data-close]').forEach(b => { b.onclick = closeDlg; });
  const out = $('ckOut'); if (out) setTimeout(() => out.select(), 60);
}

/* ── 模型重定向（/v1 客户端模型名 → 上游 id） ─────────────────────── */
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
  $('rdNote').textContent = txt;
}

function renderRedirects() {
  const models = (redirectsData && redirectsData.models) || [];
  $('rdModelList').innerHTML = models.map(id => `<option value="${esc(id)}"></option>`).join('');
  updateRdNote();
  renderRedirectRows();

  const aliases = (redirectsData && redirectsData.aliases) || {};
  const keys = Object.keys(aliases).sort();
  const abox = $('rdAliases');
  if (keys.length) {
    abox.hidden = false;
    abox.innerHTML = '环境变量旧别名（SOPHTEAM_MODEL_ALIASES，只读，仍生效；同名时以上面重定向为准）：' +
      keys.map(k => `<span class="chip static"><b>${esc(k)}</b> → ${esc(aliases[k])}</span>`).join(' ');
  } else {
    abox.hidden = true;
    abox.innerHTML = '';
  }
  const err = redirectsData && redirectsData.models_error;
  const ebox = $('rdModelsErr');
  if (ebox) ebox.textContent = err ? '（上游模型列表获取失败：' + err + '，可手填右侧 id）' : '';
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
      <input class="rd-from" placeholder="客户端调用的名字，如 glm-5-4" value="${esc(r.from)}" spellcheck="false" autocomplete="off" aria-label="客户端模型名">
      <span class="rd-arrow">→</span>
      <input class="rd-to" list="rdModelList" placeholder="上游 id，如 GLM-5.4（可从下拉选）" value="${esc(r.to)}" spellcheck="false" autocomplete="off" aria-label="上游模型 id">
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
    await loadRedirects();
  } catch (e) {
    if (e.status !== 401) toast(e.message || '保存失败', 'err');
  } finally {
    const b = $('rdSave');
    if (b) b.disabled = false;
  }
}

/* ── 请求日志（三种调用方式 = 三个池） ───────────────────────────── */
let logsData = null;
let logsChannel = 'all';
let logsQ = '';
let logsErrs = false;
let logsTimer = null;

const CH_META = {
  v1:   { name: '/v1 号池', cls: 'ok' },
  code: { name: '/code 池', cls: 'warn' },
  sat:  { name: '/sat 直连', cls: 'mute' },
};
function chOf(e) { return (e && e.channel) || 'v1'; }
// credits 是引擎侧小数（实测 0.002–0.2），保留 3 位足够；0 显示为 0
function fmtCredits(v) {
  const n = Number(v || 0);
  if (!n) return '0';
  return n >= 1 ? String(Math.round(n * 100) / 100) : String(Math.round(n * 1000) / 1000);
}
function chTag(ch) {
  const m = CH_META[ch] || { name: ch || '-', cls: 'mute' };
  return '<span class="tag ' + m.cls + '">' + esc(m.name) + '</span>';
}

async function loadLogs() {
  clearTimeout(logsTimer); logsTimer = null;
  try {
    const qs = new URLSearchParams({ limit: '200' });
    if (logsChannel !== 'all') qs.set('channel', logsChannel);
    if (logsErrs) qs.set('errors', '1');
    logsData = await api('/requests?' + qs.toString(), { quiet: true });
    renderLogPools();
    renderLogStats();
    renderLogChips();
    renderLogTable();
  } finally {
    if (view === 'logs') logsTimer = setTimeout(() => { if (view === 'logs') loadLogs().catch(() => {}); }, 5000);
  }
}

function renderLogPools() {
  const chs = (logsData && logsData.channels) || [];
  $('lgPools').innerHTML = chs.map(c => {
    let v = c.route || '', cls = '';
    if (c.id === 'v1') {
      v = '账号 ' + fmt(c.accounts) + ' · 健康 ' + fmt(c.healthy);
      cls = c.accounts ? (c.healthy ? 'good' : 'warn') : '';
    } else if (c.id === 'code') {
      v = c.logged_in ? '已授权' : '未授权';
      cls = c.logged_in ? 'good' : 'warn';
    } else {
      v = '默认关闭';
    }
    return '<div class="stat ' + cls + '"><div class="v" style="font-size:15px">' + esc(c.name || c.id) +
      '</div><div class="k">' + esc(v) + '</div></div>';
  }).join('');
  const rowsHtml = chs.map(c => {
    let extra = '';
    if (c.id === 'v1') extra = '池内账号 ' + fmt(c.accounts) + '（健康 ' + fmt(c.healthy) + ' · 冷却 ' + fmt(c.cooling) + ' · 禁用 ' + fmt(c.disabled) + '）';
    else if (c.id === 'code') extra = (c.logged_in ? '设备凭证已授权' : '设备凭证未授权') + (c.access_token_expires_at ? ' · 到期 ' + fmtTime(c.access_token_expires_at) : '');
    else if (c.id === 'sat') extra = '默认关闭（501）';
    return '<div style="padding:7px 0;border-bottom:1px solid var(--line-soft)">' +
      chTag(c.id) + ' <b>' + esc(c.route || '') + '</b> <span class="sub">' + esc(c.proto || '') + '</span>' +
      '<div class="sub">' + esc(c.billing || '') + (extra ? ' · ' + esc(extra) : '') + '</div>' +
      '<div class="sub">' + esc(c.desc || '') + '</div></div>';
  }).join('') || '<div class="sub">-</div>';
  $('lgModes').innerHTML = rowsHtml +
    '<div class="sub" style="margin-top:8px">会话池（Web 登录态）不直接参与推理调用，只服务福利 / 增长 / 只读管理面。</div>';
}

function renderLogStats() {
  const s = (logsData && logsData.stats) || {};
  const bc = s.by_channel || {};
  const cached = Number(s.cached_tokens || 0);
  const promptTok = Number(s.prompt_tokens || 0);
  const cachedRate = promptTok ? Math.round(cached / promptTok * 100) : 0;
  const items = [
    ['总请求', fmt(s.total)], ['成功', fmt(s.ok), 'good'], ['失败', fmt(s.failed), s.failed ? 'bad' : ''],
    ['平均延迟', fmt(s.avg_latency_ms) + 'ms'], ['Token', fmt(s.tokens)],
    ['缓存命中 tokens', cached ? fmt(cached) + ' · ' + cachedRate + '%' : '0', cached ? 'good' : ''],
    ['消耗 credits', fmtCredits(s.credits), s.credits ? 'warn' : ''],
    ['/v1 号池', fmt(bc.v1 || 0), 'good'], ['/code 池', fmt(bc.code || 0), 'warn'], ['/sat 直连', fmt(bc.sat || 0)],
  ];
  $('lgStats').innerHTML = items.map(([k, v, cls]) =>
    `<div class="stat ${cls || ''}"><div class="v">${esc(v)}</div><div class="k">${esc(k)}</div></div>`).join('');
}

function renderLogChips() {
  const bc = ((logsData && logsData.stats) || {}).by_channel || {};
  const total = (bc.v1 || 0) + (bc.code || 0) + (bc.sat || 0);
  const defs = [['all', '全部', total], ['v1', '/v1 号池', bc.v1 || 0], ['code', '/code 池', bc.code || 0], ['sat', '/sat 直连', bc.sat || 0]];
  $('lgChips').innerHTML = defs.map(([k, label, n]) =>
    `<button class="chip ${logsChannel === k ? 'on' : ''}" data-ch="${k}">${esc(label)}<b class="n">${fmt(n)}</b></button>`).join('');
  $('lgChips').querySelectorAll('[data-ch]').forEach(b => {
    b.onclick = () => { logsChannel = b.dataset.ch; loadLogs().catch(() => {}); };
  });
}

function renderLogTable() {
  const all = (logsData && logsData.entries) || [];
  let rows = all;
  if (logsQ) {
    const q = logsQ.toLowerCase();
    rows = rows.filter(e => [e.model, e.account_label, e.account_id, e.error, e.path].join(' ').toLowerCase().includes(q));
  }
  $('lgRows').innerHTML = rows.map(e => {
    const tok = (e.prompt_tokens || 0) + (e.output_tokens || 0);
    const cached = Number(e.cached_tokens || 0);
    const cacheRate = cached && e.prompt_tokens ? Math.round(cached / e.prompt_tokens * 100) : 0;
    const cacheCell = cached
      ? `<span title="缓存命中 ${fmt(cached)} / 输入 ${fmt(e.prompt_tokens || 0)} tokens">${fmt(cached)}<span class="sub"> (${cacheRate}%)</span></span>`
      : (e.prompt_tokens ? '<span class="sub" title="本轮未命中缓存（新会话首轮或历史前缀不可复用）">0</span>' : '-');
    return `<tr>
      <td class="mono" style="font-size:11.5px;white-space:nowrap">${esc(fmtTime(e.at))}</td>
      <td>${chTag(chOf(e))}<div class="id mono" style="font-size:11px;color:var(--ink-3)">${esc(e.path || '')}${e.stream ? ' · 流式' : ''}</div></td>
      <td>${esc(e.model || '-')}</td>
      <td>${esc(e.account_label || e.account_id || '-')}</td>
      <td class="num">${esc(String(e.status || '-'))}</td>
      <td class="num">${fmt(e.latency_ms)}ms</td>
      <td class="num">${tok ? fmt(tok) : '-'}</td>
      <td class="num">${cacheCell}</td>
      <td class="num">${e.credits ? fmtCredits(e.credits) : '-'}</td>
      <td class="num">${e.attempts > 1 ? fmt(e.attempts) : '-'}</td>
      <td class="mono" style="max-width:240px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap" title="${esc(e.error || '')}">${e.error ? esc(e.error) : '-'}</td>
    </tr>`;
  }).join('') || '<tr><td colspan="11"><div class="empty"><div class="big">暂无请求明细</div>发一条 /v1 或 /code/v1 请求后这里会出现记录（内存保留最近 2000 条）</div></td></tr>';
}

/* ── 顶栏动作与事件绑定 ───────────────────────────────────────────── */
function topAction() {
  if (view === 'accounts') openAddAccount();
  else if (view === 'keys') openCreateKey();
  else if (view === 'logs') loadLogs();
  else if (view === 'welfare') wfDaily();
  else if (view === 'sessions') { $('ssText').focus(); $('ssText').scrollIntoView({ block: 'center' }); }
  else if (view === 'billing') loadUsage();
  else if (view === 'plan') loadPlan();
  else if (view === 'codes') openAddCodeAccount();
  else if (view === 'sat') satStartDevice();
  else if (view === 'code') window.open('/code', '_blank', 'noopener');
}

function bind() {
  $('btnTheme').onclick = () => {
    theme = effTheme() === 'light' ? 'dark' : 'light';
    try { localStorage.setItem(LS_THEME, theme); } catch (e) {}
    applyTheme();
  };
  $('btnRefresh').onclick = () => loadView(view, true);
  $('btnAction').onclick = topAction;
  $('btnOnboard').onclick = openOnboard;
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
  $('strategySel').onchange = async e => {
    try {
      await api('/strategy', { method: 'POST', body: JSON.stringify({ strategy: e.target.value }) });
      toast('策略已切换为 ' + e.target.value, 'ok');
      await loadAccounts();
    } catch (err) { if (err.status !== 401) toast(err.message || '切换失败', 'err'); }
  };
  $('accQ').oninput = e => { accQ = e.target.value.trim(); renderAccTable(); };
  if ($('cctGo')) $('cctGo').onclick = genCodeCred;
  $('cpNew').onclick = openAddCodeAccount;
  $('cpQuotaSync').onclick = openQuotaSync;
  $('cpRefresh').onclick = () => loadCodePool().catch(() => {});
  $('cpModelsReload').onclick = () => loadCodePoolModels(true);
  $('ckNew').onclick = openCreateKey;
  $('ckRefresh').onclick = () => loadKeys().catch(() => {});
  $('rdAdd').onclick = addRedirectRow;
  $('rdSave').onclick = saveRedirects;
  $('lgQ').oninput = e => { logsQ = e.target.value.trim(); renderLogTable(); };
  $('lgErrs').onchange = e => { logsErrs = e.target.checked; loadLogs().catch(() => {}); };

  $('wfBtnSession').onclick = openWelfareSession;
  $('wfBtnCheckIn').onclick = wfCheckIn;
  $('wfBtnClaimAll').onclick = wfClaimAll;
  $('wfBtnDaily').onclick = wfDaily;
  $('wfBtnInteractStart').onclick = () => wfInteract('start');
  $('wfBtnInteractStop').onclick = () => wfInteract('stop');
  $('wfBtnBind').onclick = wfBind;

  $('ssBtnImport').onclick = ssImport;
  $('ssBtnProbeAll').onclick = ssProbeAll;
  $('ssBtnGrowth').onclick = ssGrowth;
  $('ssBtnClaim').onclick = ssClaim;

  $('blBtnQuery').onclick = loadUsage;
  $('blKind').onchange = loadUsage;

  $('satBtnRefresh').onclick = () => satCall('续期登录', '/sat/refresh');
  $('satBtnLease').onclick = () => satCall('取租约', '/sat/lease');
  $('satBtnToken').onclick = () => satCall('取 SAT', '/sat/token');
  $('satBtnRelease').onclick = () => {
    if (!confirm('释放当前租约？后续调用会重新申请。')) return;
    satCall('释放租约', '/sat/lease', 'DELETE', undefined);
  };

  $('cdBtnModels').onclick = loadCodeModels;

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
      // 侧栏 176px 可用宽：完整版本号（0.3.2-dev-<sha>）会折成三行，
      // 只显示主版本，完整值进 title / 悬停可见。
      const fullVer = h.version || 'v-';
      $('navVer').textContent = String(fullVer).split('-')[0];
      $('navVer').title = fullVer;
      let host = '-';
      try { host = h.upstream ? new URL(h.upstream).host : '-'; } catch (e) { host = h.upstream || '-'; }
      $('navUp').textContent = host;
      $('navUp').title = h.upstream || '';
    }
  } catch (e) { /* 版本信息不是关键路径 */ }
  const v = location.hash.slice(1);
  showView(VIEWS[v] ? v : 'accounts');
  if (!getKey()) openKeyDlg('首次使用：填入管理密钥（服务端 SOPHTEAM_ADMIN_KEY）。');
}

boot();
