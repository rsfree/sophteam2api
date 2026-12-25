package panel

import (
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// 面板视图：账号池（#accounts，含添加账号）/ 模型（#models）/ 请求日志 / 错误分布，
// 以及「配置」分组下恢复的 API 密钥（#keys，下游调用密钥）；旧的号池/福利/会话池/
// 账单/套餐/SAT/SophCode 视图已移除。
func TestPanelViewsOnlyCodePool(t *testing.T) {
	html := string(indexHTML)
	for _, want := range []string{
		`data-view="accounts"`, `data-view="models"`, `data-view="logs"`, `data-view="errors"`,
		`id="view-accounts"`, `id="view-models"`, `id="view-logs"`, `id="view-errors"`,
		// 「配置」分组 + API 密钥视图（恢复的密钥访问：下游调用密钥 sk-…）
		`<li class="nav-h">配置</li>`, `data-view="keys"`, `href="#keys"`, `API 密钥</a></li>`,
		`id="view-keys"`, `id="ckStats"`, `id="ckRows"`, `id="ckNew"`, `id="ckRefresh"`, `id="ckLegacy"`,
		// 模型视图内的「模型重定向」编辑框（客户端模型名 → 引擎目录模型名）
		`id="rdBox"`, `id="rdRows"`, `id="rdAdd"`, `id="rdSave"`, `id="rdNote"`, `id="rdModelList"`, `id="rdModelsErr"`,
		`模型重定向`, `保存重定向`,
		`id="cpRows"`, `id="cpNew"`, `id="cpStats"`, `id="cpLog"`, `id="cpResetAll"`,
		`>预付余额</th>`, // 预付余额（充值+赠送，可用余额扣掉信控）独立列
		`预付余额正排`,     // 调度排序：干净号优先 → 预付余额正排（少的先刷）
		// 账号表分页 + 列头排序（点列头三态循环：升序 → 降序 → 池内顺序）
		`id="cpTable"`, `id="cpPager"`,
		`data-cpsort="name"`, `data-cpsort="logged"`, `data-cpsort="state"`, `data-cpsort="balance"`,
		`data-cpsort="prepaid"`, `data-cpsort="requests"`, `data-cpsort="last_used"`, `data-cpsort="expires"`,
		`点击排序`, `class="acc-pager"`,
		// 调度控件：mode（fill 紧着刷 / rr 轮询）+ batch（调度窗口大小）
		`id="cpMode"`, `id="cpBatch"`, `id="cpSchedHint"`, `value="fill"`, `value="rr"`,
		`紧着刷 fill`, `轮询 rr`, `>调度`, `>批次`,
		// 福利中心（最小范围恢复：签到 + 领奖 + 提现到余额）
		`data-view="welfare"`, `href="#welfare"`, `id="view-welfare"`, `id="wfStats"`, `id="wfSessionNote"`,
		`id="wfBtnSession"`, `id="wfTasks"`, `id="wfBtnCheckIn"`, `id="wfBtnClaimAll"`, `id="wfBtnWithdraw"`, `id="wfBtnDaily"`,
		`taskrow`,
		// SophTeam Agent 通道视图（/agent/v1）
		`data-view="agent"`, `id="view-agent"`, `id="agStats"`, `id="agRows"`, `id="agModels"`, `id="agNew"`, `id="agReload"`,
		`可用余额 = 充值 + 赠送 + 信控 − 欠费`,
		// 模型视图（参考 xhx2api #models）：筛选条 + 表格列
		`id="mdFilter"`, `id="mdQ"`, `id="mdCap"`, `id="mdSort"`, `id="mdCount"`, `id="mdReset"`,
		`id="mdReload"`, `id="mdBody"`, `id="mdNote"`,
		`<th scope="col">模型 / 名称</th>`, `<th scope="col">倍率</th>`, `<th scope="col">标签</th>`,
		`<th scope="col">可用窗口</th>`, `<th scope="col">最大输入</th>`, `<th scope="col">最大输出</th>`, `<th scope="col">实测</th>`,
		`<option value="default">默认模型</option>`, `<option value="window1m">支持 1M 窗口</option>`,
		`<option value="rate">倍率 低 → 高</option>`,
		`id="lgRows"`, `<th>账号</th>`,
		`id="errDistBox"`, `id="errBody"`, `id="errUpBody"`, `id="errRangeChips"`,
		`<th scope="col">上游原始错误</th>`, `<th scope="col">客户端看到的错误</th>`,
		`id="btnErrReload"`, `id="errNote"`, `data-hours="1"`, `data-hours="6"`, `data-hours="24"`,
		`id="errAttemptsBox"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("index.html 缺少 %s", want)
		}
	}
	// 模型目录已从账号池视图移出，独立成 #models 视图。
	if acc := html[strings.Index(html, `id="view-accounts"`):]; acc != "" {
		if i := strings.Index(acc, `id="view-models"`); i < 0 || strings.Contains(acc[:i], `id="cpModels"`) {
			t.Error("账号池视图内不应再有旧模型目录（id=cpModels），应独立为 #models")
		}
	}
	for _, gone := range []string{
		`id="view-sessions"`, `id="view-billing"`,
		`id="view-plan"`, `id="view-codes"`, `id="view-sat"`, `id="view-code"`,
		`data-view="sessions"`, `data-view="billing"`,
		`data-view="plan"`, `data-view="codes"`, `data-view="sat"`, `data-view="code"`,
		// 福利中心只恢复「签到 + 领奖 + 提现」：交互时长任务与邀请视图不再有。
		`id="wfBtnInteractStart"`, `id="wfInviteStats"`, `id="wfBtnBind"`, `data-interact`,
	} {
		if strings.Contains(html, gone) {
			t.Errorf("index.html 不应再包含旧视图 %s", gone)
		}
	}
}

// app.js 接线：Code 池加载 / 添加账号 / 请求日志账号列 / 错误分布加载与渲染；
// 不残留已删除接口的调用。
func TestPanelScriptWiring(t *testing.T) {
	js := string(appJS)
	for _, want := range []string{
		"async function loadCodePool(", "function openAddCodeAccount(", "api('/code/accounts'",
		"api('/code/error_stats?hours='", "async function loadErrorStats(", "function renderErrorStats(",
		"function errUpstreamHtml(", "function errClientHtml(", "function errSpark(",
		"function prepaidCell(", "预付余额", "无预付", "含信控 ¥",
		// 调度策略控件：同步 / 保存（PATCH /code/schedule）+ 窗口内账号「调度中」标签
		"function syncScheduleUi(", "async function saveSchedule(", "api('/code/schedule'", "--",
		"method: 'PATCH'", "调度中", "in_window", "cpMode", "cpBatch", "cpSchedHint",
		// 福利中心（签到 + 领奖 + 提现到余额）：加载 / 渲染 / 四项操作 / 填入凭证
		"async function loadWelfare(", "function renderWelfare(", "function renderWelfareEmpty(",
		"async function wfCheckIn(", "async function wfClaimAll(", "async function wfClaim(",
		"async function wfWithdraw(", "async function wfDaily(", "function openWelfareSession(",
		"api('/welfare'", "api('/welfare/checkin'", "api('/welfare/claim'", "api('/welfare/withdraw'",
		"api('/welfare/daily'", "api('/welfare/session'", "welfare:  {", "ttl: '福利中心'",
		"wfBtnWithdraw", "提现到余额", "data-claim",
		// SophTeam Agent 通道（/agent/v1）；服务端暂停（SOPHTEAM_AGENT_ENABLED=false）时
		// healthz.agent.paused 会隐藏入口与视图，直接访问 #agent 回落账号池。
		"async function loadAgent(", "function renderAgent(", "function openAgentAdd(", "agentAccountAction(",
		"api('/agent/accounts'", "data-agact",
		"function applyAgentPaused(", "h.agent && h.agent.paused", "if (v === 'agent' && agentPaused) v = 'accounts'",
		// 连败/退避展示（冷却标签带「连败 N」+ title 说明）
		"fail_streak", "连败 ", "退避随连败次数指数增长",
		"预付余额少的先刷",
		// 账号表排序 + 分页
		"function cpSortAccounts(", "function cpSyncSortHeaders(", "function cpBindSortHeaders(",
		"function renderCodePager(", "cpPageSize", "data-cppage", "st2api.cpSort", "st2api.cpPageSize",
		"e.account_label", "loadErrorStats();", "loadCodePool()",
		"accounts: {", "errors:   {", "ttl: '错误分布'",
		// 模型视图：加载 / 渲染 / 筛选排序 / 实测统计 / 点击复制
		"async function loadModelsView(", "function renderModels(", "function mdRowHtml(",
		"function mdMatch(", "function mdSortList(", "function mdModelStats(",
		"api('/code/models'", "api('/requests?limit=2000'", "data-copy",
		"api('/code/accounts/reset-all'",
		"models:   {", "ttl: '模型'",
		// API 密钥（恢复的密钥访问）：加载 / 渲染 / 新建（明文只显示一次）/ 启停删除
		"async function loadKeys(", "function renderKeyRows(", "async function keyAction(",
		"function openCreateKey(", "function showNewKey(",
		"api('/keys'", "api('/keys/'", "data-kact",
		"keys:     {", "ttl: 'API 密钥'",
		// 模型重定向：加载 / 渲染 / 新增行 / 保存（PUT /redirects）
		"async function loadRedirects(", "function renderRedirects(", "function renderRedirectRows(",
		"function addRedirectRow(", "async function saveRedirects(",
		"api('/redirects'", "method: 'PUT'", "rdAdd", "rdSave", "rdModelList",
	} {
		if !strings.Contains(js, want) {
			t.Errorf("app.js 缺少 %s", want)
		}
	}
	for _, gone := range []string{"cpModels", "loadCodePoolModels", "renderCodePoolModels"} {
		if strings.Contains(js, gone) {
			t.Errorf("app.js 不应再保留账号池内旧模型目录代码 %s", gone)
		}
	}
	for _, gone := range []string{
		"/sessions", "/growth", "/billing", "/plan",
		"/onboard", "/sat/", "/code/credential", "genCodeCred",
		// 福利中心未恢复的部分（交互时长任务 / 邀请）：前端不应残留调用
		"/welfare/interact", "/welfare/invite", "wfInteract(", "loadInvite(", "wfBind(",
	} {
		if strings.Contains(js, gone) {
			t.Errorf("app.js 不应再调用已删除接口 %s", gone)
		}
	}
	// 请求日志必须展示账号列（否则看不到选中的 Code 池账号）。
	if !strings.Contains(js, "account_label") || !strings.Contains(js, "account_id") {
		t.Error("请求日志缺少账号展示")
	}
}

// 错误分布两列对照渲染：每一行同时给出上游原始错误（类别/业务码/原文）与客户端看到的
// 错误（HTTP 状态/形态/标准 code/type/param/固定文案）；本地错误显示「未调用上游」；
// 下方折叠区渲染上游尝试级明细。
func TestErrorStatsDualColumnRender(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available; skipping error stats render check")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('const ERR_SOURCE_LABEL');
const end = src.indexOf('async function loadErrorStats');
if (start < 0 || end < 0) throw new Error('error stats block not found');
const code = 'const els = {};' +
  'const esc = s => String(s == null ? "" : s).replace(/[&<>"]/g, c => ({"&":"&amp;","<":"&lt;",">":"&gt;","\\"":"&quot;"}[c]));' +
  'const $ = id => els[id] || (els[id] = { innerHTML: "", textContent: "" });' +
  src.slice(start, end) +
  '; globalThis.__ctx = { els, render: renderErrorStats };';
const ctx = { Number, String, Math, Date, isNaN, parseInt, parseFloat, JSON };
vm.createContext(ctx);
vm.runInContext(code, ctx);
const data = {
  window_hours: 24, total: 3, client_total: 2,
  entries: [{ source: 'upstream', kind: 'engine_error', biz_code: 500, model: 'GLM-5.3', message: 'boom: upstream failed', count: 3, hourly: [0, 3] }],
  client_entries: [
    { status: 502, form: 'http', type: 'api_error', code: 'invalid_upstream_response', model: 'GLM-5.3',
      message: 'The upstream returned an invalid response.',
      upstream: { source: 'upstream', kind: 'engine_error', status: 0, biz_code: 500, message: 'boom: upstream failed' }, count: 1, hourly: [0, 1] },
    { status: 404, form: 'http', type: 'not_found_error', code: 'not_found', param: 'model', model: 'no-such-model',
      message: 'The requested model was not found.',
      first_seen: '2026-12-24T11:20:00+08:00', last_seen: '2026-12-24T12:20:00+08:00', count: 1, hourly: [0, 1] },
  ],
};
ctx.__ctx.render(data);
process.stdout.write(JSON.stringify({
  body: ctx.__ctx.els.errBody.innerHTML,
  upBody: ctx.__ctx.els.errUpBody.innerHTML,
  note: ctx.__ctx.els.errNote.textContent,
}));`
	f, err := os.CreateTemp(t.TempDir(), "errstats-render-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	cmd := exec.Command(node, f.Name(), "app.js")
	cmd.Dir = "."
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node render failed: %v\n%s", err, out)
	}
	var got struct {
		Body   string `json:"body"`
		UpBody string `json:"upBody"`
		Note   string `json:"note"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("unmarshal render output: %v\n%s", err, out)
	}
	for _, want := range []string{"失败请求 2 次", "上游尝试失败 3 次", "涉及 2 个模型"} {
		if !strings.Contains(got.Note, want) {
			t.Errorf("摘要缺少 %q：%q", want, got.Note)
		}
	}
	for _, want := range []string{
		"500", "HTTP 502 · invalid_upstream_response", "api_error",
		"The upstream returned an invalid response.", "boom: upstream failed",
		"上游 · 引擎错误终态", "未调用上游", "HTTP 404 · not_found", "param: model",
		"首次 ", "50%",
	} {
		if !strings.Contains(got.Body, want) {
			t.Errorf("对照表缺少 %q：%s", want, got.Body)
		}
	}
	if strings.Count(got.Body, "<tr>") != 2 {
		t.Errorf("对照表应有 2 行：%s", got.Body)
	}
	for _, want := range []string{"上游 · 引擎错误终态", "boom: upstream failed", "GLM-5.3"} {
		if !strings.Contains(got.UpBody, want) {
			t.Errorf("尝试级明细缺少 %q：%s", want, got.UpBody)
		}
	}
}

// 模型视图渲染（参考 xhx2api #models 的表格形态）：行含模型 ID（可复制）/ 名称 / 倍率 /
// 标签（默认·1M 窗口·场景）/ 可用窗口 / 最大输入 / 最大输出 / 实测（中位耗时·失败数）；
// 筛选（关键词·默认·1M 窗口）与排序（倍率升序）生效。
func TestModelsViewRender(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available; skipping models render check")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('let mdAll = [];');
const end = src.indexOf('async function loadModelsView');
if (start < 0 || end < 0) throw new Error('models block not found');
const code = 'const els = {};' +
  'const esc = s => String(s == null ? "" : s).split("&").join("&amp;").split("<").join("&lt;").split(">").join("&gt;").split(String.fromCharCode(34)).join("&quot;");' +
  'const fmt = n => Number(n || 0).toLocaleString("en-US");' +
  'const fmtTime = t => "T";' +
  'const $ = id => els[id] || (els[id] = { innerHTML: "", textContent: "" });' +
  src.slice(start, end) +
  '; globalThis.__ctx = { els, renderModels, mdSortList, mdMatch,' +
  ' setAll: a => { mdAll = a; }, setStats: s => { mdStats = s; }, setFilter: f => { mdFilter = f; } };';
const ctx = { Number, String, Math, Date, isNaN, parseInt, parseFloat, JSON, Array, Set };
vm.createContext(ctx);
vm.runInContext(code, ctx);
const C = ctx.__ctx;
const models = [
  { value: 'auto', displayName: 'Auto', priceFactor: 0.3, isDefault: true, scene: 'service_account', maxInputTokens: 200000, maxOutputTokens: 32000, availableContextWindows: [200000] },
  { value: 'gmodel', displayName: 'GLM-5.3', priceFactor: 1, scene: 'service_account', maxInputTokens: 180000, maxOutputTokens: 32000, availableContextWindows: [200000, 400000] },
  { value: 'dfmodel', displayName: 'DeepSeek-V4-Pro', priceFactor: 0.5, scene: 'service_account', maxInputTokens: 1000000, maxOutputTokens: 32000, availableContextWindows: [200000, 400000, 1000000] },
];
C.setAll(models);
C.setStats({ 'glm-5.3': { ok: 3, fail: 1, lats: [4000, 5000, 6000] } });
C.setFilter({ q: '', cap: '', sort: 'rate' });
C.renderModels();
const body = C.els.mdBody.innerHTML;
const sorted = C.mdSortList(models, { sort: 'rate' }).map(m => m.value).join(',');
const pick = C.mdSortList(models, { sort: 'context' }).map(m => m.value).join(',');
const capDef = models.filter(m => C.mdMatch(m, { cap: 'default' })).map(m => m.value).join(',');
const cap1m = models.filter(m => C.mdMatch(m, { cap: 'window1m' })).map(m => m.value).join(',');
const q = models.filter(m => C.mdMatch(m, { q: 'glm' })).map(m => m.value).join(',');
process.stdout.write(JSON.stringify({ body, sorted, pick, capDef, cap1m, q, note: C.els.mdNote.textContent, count: C.els.mdCount.textContent }));`
	f, err := os.CreateTemp(t.TempDir(), "models-render-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	cmd := exec.Command(node, f.Name(), "app.js")
	cmd.Dir = "."
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node render failed: %v\n%s", err, out)
	}
	var got struct {
		Body   string `json:"body"`
		Sorted string `json:"sorted"`
		Pick   string `json:"pick"`
		CapDef string `json:"capDef"`
		Cap1m  string `json:"cap1m"`
		Q      string `json:"q"`
		Note   string `json:"note"`
		Count  string `json:"count"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, out)
	}
	for _, want := range []string{
		"data-copy=\"auto\"", "Auto", "×0.3", "默认", "1M 窗口", "service_account",
		"200K / 400K / 1M", "200K", "32K", "GLM-5.3", "×1",
		"5,000ms", "失败 1",
	} {
		if !strings.Contains(got.Body, want) {
			t.Errorf("模型表缺少 %q：%s", want, got.Body)
		}
	}
	if got.Sorted != "auto,dfmodel,gmodel" {
		t.Errorf("按倍率排序 = %q", got.Sorted)
	}
	if got.Pick != "dfmodel,auto,gmodel" {
		t.Errorf("按最大输入排序 = %q", got.Pick)
	}
	if got.CapDef != "auto" || got.Cap1m != "dfmodel" || got.Q != "gmodel" {
		t.Errorf("筛选结果 default=%q 1m=%q q=%q", got.CapDef, got.Cap1m, got.Q)
	}
	if strings.Count(got.Body, "<tr>") != 3 || got.Note != "—" || got.Count == "" {
		t.Errorf("行数/备注/计数异常: rows=%d note=%q count=%q", strings.Count(got.Body, "<tr>"), got.Note, got.Count)
	}
}

// API 密钥视图渲染：行含名称 / 掩码密钥（sk-••••尾号）/ 启停标签 / 请求计数 /
// 最近使用 / 操作按钮；禁用行带 off 类；空表给出引导文案。
func TestKeysViewRender(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available; skipping keys render check")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('let keysData = null;');
const end = src.indexOf('/* ── 请求日志');
if (start < 0 || end < 0) throw new Error('keys block not found');
const code = 'const els = {};' +
  'const esc = s => String(s == null ? "" : s).split("&").join("&amp;").split("<").join("&lt;").split(">").join("&gt;").split(String.fromCharCode(34)).join("&quot;");' +
  'const fmt = n => Number(n || 0).toLocaleString("en-US");' +
  'const fmtTime = t => "T-" + String(t).slice(0, 10);' +
  'const $ = id => els[id] || (els[id] = { innerHTML: "", textContent: "" });' +
  'els.ckRows = { innerHTML: "", querySelectorAll: () => [] };' +
  src.slice(start, end) +
  '; globalThis.__ctx = { els, renderKeyRows, setData: d => { keysData = d; } };';
const ctx = { Number, String, Math, Date, isNaN, parseInt, parseFloat, JSON, Array, Set, confirm: () => true, toast: () => {}, encodeURIComponent };
vm.createContext(ctx);
vm.runInContext(code, ctx);
const C = ctx.__ctx;
C.setData({ keys: [
  { id: 'a2144e1a9426', name: 'cn', tail: '78e7', enabled: true, requests: 47991, created_at: '2026-12-23T18:03:10+08:00', last_used_at: '2026-12-24T15:51:46+08:00', note: '主力' },
  { id: '7c942179738a', name: 'df', tail: 'f751', enabled: false, requests: 132, created_at: '2026-12-14T18:31:26+08:00', note: '' },
] });
C.renderKeyRows();
const body = C.els.ckRows.innerHTML;
C.setData({ keys: [] });
C.renderKeyRows();
process.stdout.write(JSON.stringify({ body, empty: C.els.ckRows.innerHTML }));`
	f, err := os.CreateTemp(t.TempDir(), "keys-render-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	cmd := exec.Command(node, f.Name(), "app.js")
	cmd.Dir = "."
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node render failed: %v\n%s", err, out)
	}
	var got struct {
		Body  string `json:"body"`
		Empty string `json:"empty"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, out)
	}
	for _, want := range []string{
		"cn", "a2144e1a9426", "sk-••••78e7", "启用", "47,991", "主力",
		"T-2026-12-24", "T-2026-12-23",
		"df", "sk-••••f751", "已禁用", "tr class=\"off\"",
		`data-kact="toggle"`, `data-kact="del"`, "禁用", "删除",
	} {
		if !strings.Contains(got.Body, want) {
			t.Errorf("API 密钥表缺少 %q：%s", want, got.Body)
		}
	}
	if strings.Count(got.Body, "<tr") != 2 {
		t.Errorf("应有 2 行：%s", got.Body)
	}
	if !strings.Contains(got.Empty, "还没有 API 密钥") || !strings.Contains(got.Empty, "新建密钥") {
		t.Errorf("空表引导缺失：%s", got.Empty)
	}
}

// 模型重定向渲染：行含左侧 from / 箭头 / 右侧 to（挂在 datalist） / 删除按钮；
// 有规则时按行渲染、空表给出引导；候选目标 datalist 来自引擎目录 models。
func TestRedirectsViewRender(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available; skipping redirects render check")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('let redirectsData = null;');
const end = src.indexOf('/* ── 错误分布');
if (start < 0 || end < 0) throw new Error('redirects block not found');
const code = 'const els = {};' +
  'const esc = s => String(s == null ? "" : s).split("&").join("&amp;").split("<").join("&lt;").split(">").join("&gt;").split(String.fromCharCode(34)).join("&quot;");' +
  'const $ = id => els[id] || (els[id] = { innerHTML: "", textContent: "" });' +
  'els.rdRows = { innerHTML: "", querySelectorAll: () => [], querySelector: () => null };' +
  src.slice(start, end) +
  '; globalThis.__ctx = { els, renderRedirects, renderRedirectRows, updateRdNote,' +
  ' setData: d => { redirectsData = d; }, setRows: r => { redirectRows = r; }, addRow: addRedirectRow,' +
  ' getRows: () => redirectRows, getDirty: () => rdDirty };';
const ctx = { Number, String, Math, Date, isNaN, parseInt, parseFloat, JSON, Array, Set };
vm.createContext(ctx);
vm.runInContext(code, ctx);
const C = ctx.__ctx;
C.setData({ redirects: [{ from: 'glm-5-4', to: 'GLM-5.3' }], models: ['Auto', 'GLM-5.3', 'Qwen4-Max'] });
C.setRows([{ from: 'glm-5-4', to: 'GLM-5.3' }]);
C.renderRedirects();
const body = C.els.rdRows.innerHTML;
const list = C.els.rdModelList.innerHTML;
const note = C.els.rdNote.textContent;
const withRule = body;
C.setData({ redirects: [], models: [] });
C.setRows([]);
C.renderRedirects();
const empty = C.els.rdRows.innerHTML;
const errNote = C.els.rdModelsErr.textContent;
// addRow：加一行空白 + 标脏
C.setRows([]);
C.addRow();
const added = C.getRows().length + '|' + C.getDirty();
process.stdout.write(JSON.stringify({ body: withRule, list, note, empty, errNote, added }));`
	f, err := os.CreateTemp(t.TempDir(), "redirects-render-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	cmd := exec.Command(node, f.Name(), "app.js")
	cmd.Dir = "."
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node render failed: %v\n%s", err, out)
	}
	var got struct {
		Body    string `json:"body"`
		List    string `json:"list"`
		Note    string `json:"note"`
		Empty   string `json:"empty"`
		ErrNote string `json:"errNote"`
		Added   string `json:"added"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, out)
	}
	for _, want := range []string{
		`value="glm-5-4"`, `value="GLM-5.3"`, `class="rd-arrow"`, "→",
		`class="rd-from"`, `class="rd-to"`, `list="rdModelList"`, `class="xs danger rd-del"`,
	} {
		if !strings.Contains(got.Body, want) {
			t.Errorf("重定向行缺少 %q：%s", want, got.Body)
		}
	}
	for _, want := range []string{`value="Auto"`, `value="GLM-5.3"`, `value="Qwen4-Max"`} {
		if !strings.Contains(got.List, want) {
			t.Errorf("候选 datalist 缺少 %q：%s", want, got.List)
		}
	}
	if !strings.Contains(got.Note, "1 条") || !strings.Contains(got.Note, "已生效") {
		t.Errorf("备注不对: %q", got.Note)
	}
	if !strings.Contains(got.Empty, "还没有重定向规则") {
		t.Errorf("空表引导缺失：%s", got.Empty)
	}
	if got.ErrNote != "" {
		t.Errorf("目录正常时不应有错误提示: %q", got.ErrNote)
	}
	if got.Added != "1|true" {
		t.Errorf("addRow 结果不对: %q", got.Added)
	}
}

// 账号表「预付余额」独立列：预付余额 = 充值 + 赠送（可用余额扣掉信控）。
// 有预付 → 显示金额与拆分；预付 0 → 红色「¥0 无预付」；旧快照无字段 → 「未知」；无快照 → 「-」。
func TestAccountsPrepaidColumnRender(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available; skipping prepaid column render check")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('function quotaCell(a)');
const end = src.indexOf('function renderCodePoolEvents');
if (start < 0 || end < 0) throw new Error('accounts cell block not found');
const code = 'const esc = s => String(s == null ? "" : s);' +
  'const money = n => Number(n).toFixed(2);' +
  'const fmtCredits = v => String(Number(v || 0));' +
  'const fmt = n => String(n || 0);' +
  'const fmtTime = t => "T";' +
  src.slice(start, end) +
  '; globalThis.__ctx = { quotaCell, prepaidCell, usageCell };';
const ctx = { Number, String, Math, Date, isNaN, parseInt, parseFloat, JSON };
vm.createContext(ctx);
vm.runInContext(code, ctx);
const c = ctx.__ctx;
const y8zI = { quota_credits: 2800, remain_credits: 2799, plan_code: 'REWARD', balance: 105.49, gift: 5.49, prepaid: 5.49, credit_limit: 100, quota_at: '2026-12-24T20:22:25+08:00' };
const dead = { quota_credits: 2600, remain_credits: 2600, plan_code: 'REWARD', balance: 99.38, gift: 0, prepaid: 0, credit_limit: 100, quota_at: '2026-12-14T20:22:25+08:00' };
const legacy = { quota_credits: 2400, remain_credits: 2400, plan_code: 'REWARD', balance: 99.38, quota_at: '2026-12-14T20:22:25+08:00' };
const none = {};
const fresh = { balance: 100, gift: 5, prepaid: 5, credit_limit: 100, quota_at: new Date(Date.now() - 30 * 60000).toISOString() };
const stale = { balance: 100, gift: 5, prepaid: 5, credit_limit: 100, quota_at: new Date(Date.now() - 3 * 3600 * 1000).toISOString() };
// Web 会话自动刷新：
const auto = { balance: 100, gift: 5, prepaid: 5, credit_limit: 100, web_refresh: true, in_window: true,
  quota_at: new Date(Date.now() - 10 * 60000).toISOString() };
const autoErr = { balance: 100, gift: 5, prepaid: 5, credit_limit: 100, web_refresh: true, in_window: true,
  web_error: 'onboard: 上游返回 401', quota_at: new Date(Date.now() - 3 * 3600 * 1000).toISOString() };
const dormant = { balance: 100, gift: 5, prepaid: 5, credit_limit: 100, web_refresh: true, in_window: false,
  quota_at: new Date(Date.now() - 5 * 3600 * 1000).toISOString() };
// Web 会话已失效（refreshToken 被上游 401/403 拒绝，自动刷新已停用）：
const deadWeb = { balance: 100, gift: 5, prepaid: 5, credit_limit: 100, web_error: 'onboard: 上游返回 401',
  quota_at: new Date(Date.now() - 5 * 3600 * 1000).toISOString() };
process.stdout.write(JSON.stringify({
  yQuota: c.quotaCell(y8zI), yPre: c.prepaidCell(y8zI),
  dQuota: c.quotaCell(dead), dPre: c.prepaidCell(dead),
  lPre: c.prepaidCell(legacy), nPre: c.prepaidCell(none),
  fQuota: c.quotaCell(fresh), sQuota: c.quotaCell(stale), fPre: c.prepaidCell(fresh),
  aQuota: c.quotaCell(auto), aPre: c.prepaidCell(auto),
  eQuota: c.quotaCell(autoErr), d2Quota: c.quotaCell(dormant), wQuota: c.quotaCell(deadWeb),
}));`
	f, err := os.CreateTemp(t.TempDir(), "accounts-prepaid-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	cmd := exec.Command(node, f.Name(), "app.js")
	cmd.Dir = "."
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node render failed: %v\n%s", err, out)
	}
	var got struct {
		YQuota  string `json:"yQuota"`
		YPre    string `json:"yPre"`
		DQuota  string `json:"dQuota"`
		DPre    string `json:"dPre"`
		LPre    string `json:"lPre"`
		NPre    string `json:"nPre"`
		FQuota  string `json:"fQuota"`
		SQuota  string `json:"sQuota"`
		FPre    string `json:"fPre"`
		AQuota  string `json:"aQuota"`
		APre    string `json:"aPre"`
		EQuota  string `json:"eQuota"`
		D2Quota string `json:"d2Quota"`
		WQuota  string `json:"wQuota"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, out)
	}
	if !strings.Contains(got.YQuota, "可用余额 ¥105.49") || !strings.Contains(got.YQuota, "含信控 ¥100.00") {
		t.Errorf("额度列应展示可用余额与信控：%s", got.YQuota)
	}
	// Token Plan credits（REWARD 2400/2400 等）只给 stkp 调 GLM-5.2 用，与 Code 通道取 SAT 无关，
	// 号池看板不展示，避免被误读成「号还有这么多额度」。
	if strings.Contains(got.YQuota, "credits") || strings.Contains(got.YQuota, "REWARD") || strings.Contains(got.DQuota, "credits") {
		t.Errorf("额度列不应展示 Token Plan credits：y=%s d=%s", got.YQuota, got.DQuota)
	}
	if !strings.Contains(got.YPre, "<b title=\"") || !strings.Contains(got.YPre, ">¥5.49</b>") || !strings.Contains(got.YPre, "充值 0.00 + 赠金 5.49") {
		t.Errorf("预付余额列应展示金额与充值/赠金拆分（金额带快照提示）：%s", got.YPre)
	}
	if !strings.Contains(got.DQuota, "可用余额 ¥99.38") {
		t.Errorf("额度列应展示可用余额：%s", got.DQuota)
	}
	if !strings.Contains(got.DPre, "无预付") || !strings.Contains(got.DPre, "tag bad") {
		t.Errorf("预付余额为 0 应显示无预付警示：%s", got.DPre)
	}
	if !strings.Contains(got.LPre, "未知") || strings.Contains(got.LPre, "无预付") {
		t.Errorf("旧快照应显示未知而非无预付：%s", got.LPre)
	}
	if !strings.Contains(got.NPre, ">-<") && !strings.Contains(got.NPre, ">-</span>") {
		t.Errorf("无快照应显示 -：%s", got.NPre)
	}
	// 快照新鲜（30 分钟前）：显示相对时长，不标「不自动更新」。
	if !strings.Contains(got.FQuota, "快照 30 分钟前") || strings.Contains(got.FQuota, "不自动更新") {
		t.Errorf("新鲜快照应显示相对时长且不警示：%s", got.FQuota)
	}
	// 快照过期（3 小时前）：警戒色 + 「不自动更新」，避免误以为余额没扣。
	if !strings.Contains(got.SQuota, "快照 3.0 小时前") || !strings.Contains(got.SQuota, "不自动更新") || !strings.Contains(got.SQuota, "--warn") {
		t.Errorf("过期快照应醒目提示不自动更新：%s", got.SQuota)
	}
	// 有 Web 会话 refreshToken 且在调度窗口内：显示「自动刷新」，不标黄、不写「不自动更新」。
	if !strings.Contains(got.AQuota, "自动刷新 · 快照 10 分钟前") || strings.Contains(got.AQuota, "不自动更新") || strings.Contains(got.AQuota, "--warn") {
		t.Errorf("窗口内已启用自动刷新的账号应显示「自动刷新」：%s", got.AQuota)
	}
	if !strings.Contains(got.APre, "后台定时自动刷新") {
		t.Errorf("自动刷新账号的预付金额 title 应说明自动刷新：%s", got.APre)
	}
	// 自动刷新失败：标黄显示失败 + title 带失败原因。
	if !strings.Contains(got.EQuota, "自动刷新失败") || !strings.Contains(got.EQuota, "--warn") || !strings.Contains(got.EQuota, "401") {
		t.Errorf("自动刷新失败应醒目显示并带原因：%s", got.EQuota)
	}
	// 有 refreshToken 但不在窗口（休眠）：显示「入窗后自动刷新」，不标黄。
	if !strings.Contains(got.D2Quota, "入窗后自动刷新") || strings.Contains(got.D2Quota, "--warn") || strings.Contains(got.D2Quota, "不自动更新") {
		t.Errorf("休眠账号应显示「入窗后自动刷新」且不标黄：%s", got.D2Quota)
	}
	// refreshToken 已被上游拒绝（Web 会话失效、自动刷新停用）：标黄显示失效 + 原因。
	if !strings.Contains(got.WQuota, "Web 会话失效") || !strings.Contains(got.WQuota, "--warn") || !strings.Contains(got.WQuota, "401") {
		t.Errorf("失效 Web 会话应醒目显示并带原因：%s", got.WQuota)
	}
}

// 用真实请求封装和可控计时器验证账号页，不靠实际等待轮询周期。
func TestCodePoolPollingAndRender(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("账号页回归测试需要 node")
	}
	script := `const vm = require('vm'), assert = require('node:assert/strict');
const src = require('fs').readFileSync(0, 'utf8');
const els = {}, listeners = {}, timers = new Map(), requests = [];
let seq = 0, respond;
const document = {
  hidden: false, addEventListener(name, f) { listeners[name] = f; },
  querySelectorAll: () => [],
  getElementById(id) {
    if (id === 'toasts') return null;
    return els[id] ||= { querySelectorAll: () => [], querySelector: () => null,
      classList: {add(){}}, addEventListener(){}, innerHTML: '', textContent: '' };
  },
};
const data = {
  accounts: [
    {id: 'a', label: '<Alice>', in_window: true, window_rank: 2, enabled: true, logged_in: true, prepaid: 0},
    {id: 'b', label: 'Bob', in_window: true, window_rank: 1, enabled: true, logged_in: true, prepaid: 1.25},
    {id: 'c', label: 'C', quota_at: '2026-12-24T16:00:00Z'},
  ],
  stats: {available: 2, available_prepaid: 1.25, available_prepaid_known: 2, available_prepaid_estimated: 1},
  events: [{kind:'switch', account_label:'<Alice>', message:'from Bob'}, {kind:'fail',account_id:'b',message:'<bad>'}],
  schedule: {mode:'fill',batch:2},
};
const ok = () => Promise.resolve({status:200,ok:true,json:async()=>data});
const ctx = vm.createContext({
  document, addEventListener(){}, localStorage:{getItem:()=> 'sk-change-me'},
  setTimeout(f,ms) { timers.set(++seq,{f,ms}); return seq; },
  clearTimeout(id) { timers.delete(id); },
  fetch(path,opts) { requests.push([path,opts.method]); return respond(); },
});
vm.runInContext(src.slice(0,src.lastIndexOf('boot();')) + '\nbind();',ctx);
const load = () => vm.runInContext('loadCodePool()',ctx);
const tick = () => new Promise(resolve=>setImmediate(resolve));
const next = async ms => {
  assert.equal(timers.size,1);
  const [id,timer] = [...timers][0];
  assert.equal(timer.ms,ms);
  timers.delete(id);
  await timer.f();
};
(async () => {
  let finish;
  respond = () => new Promise(resolve=>{finish=resolve});
  const first = load();
  await load();
  assert.deepEqual(requests,[['/panel/api/code/accounts','GET']]);
  assert.equal(timers.size,0);
  finish(await ok());
  await first;
  const html = els.cpRows.innerHTML;
  assert.match(html,/先刷 2.*&lt;Alice&gt;/);
  assert.match(html,/先刷 1.*Bob/);
  assert.match(html,/¥0 无预付/);
  assert.match(html,/未知/);
  assert.match(html,/未查询/);
  assert.match(els.cpLog.innerHTML,/换号.*&lt;Alice&gt;.*失败.*&lt;bad&gt;/);
  assert.match(els.cpStats.innerHTML,/¥1.25.*已知 2 个，含 1 个按赠金近似/);
  respond=ok;
  await next(10000);
  document.hidden=true;
  listeners.visibilitychange();
  await load();
  assert.equal(timers.size,0);
  assert.equal(requests.length,2);
  document.hidden=false;
  listeners.visibilitychange();
  await tick();
  assert.equal(requests.length,3);
  respond=async()=>{throw Error('offline')};
  for (const ms of [10000,20000,40000,60000]) await next(ms);
  assert.equal(els.navState.textContent,'连接异常');
  respond=ok;
  await next(60000);
  await next(10000);
  assert.equal(els.navState.textContent,'已连接');
  assert.ok(requests.every(([path,m])=>path==='/panel/api/code/accounts' && m==='GET'));
  Object.assign(data.accounts[0],{usage_at:'2026-12-24T16:00:00Z',daily_used:7,daily_limit:200,monthly_used:10,monthly_limit:3000});
  data.accounts[1].quota_error='<denied>';
  const usage=els.cpUsage.onclick();
  await els.cpUsage.onclick();
  await usage;
  assert.deepEqual(requests.slice(-2),[['/panel/api/code/accounts/usage','POST'],['/panel/api/code/accounts','GET']]);
  assert.equal(requests.filter(([,m])=>m==='POST').length,1);
  assert.match(els.cpRows.innerHTML,/今日 7 \/ 200.*本月 10 \/ 3,000.*查询于/);
  assert.match(els.cpRows.innerHTML,/&lt;denied&gt;.*查询失败/);
  respond=async()=>({status:401});
  await next(10000);
  assert.equal(timers.size,0);
  console.log('passed');
})().catch(e=>{console.error(e);process.exitCode=1});`
	cmd := exec.Command(node, "-e", script)
	cmd.Stdin = strings.NewReader(string(appJS))
	if out, err := cmd.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "passed" {
		t.Fatalf("账号页渲染或轮询失败: %v\n%s", err, out)
	}
}

// 账号表分页与列头排序：默认每页 20 条、翻页/每页条数切换、点列头三态循环
// （升序 → 降序 → 池内顺序）、未知预付排最后、排序/每页条数落 localStorage。
func TestCodePoolPagingAndSort(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available; skipping paging/sort render check")
	}
	script := `const vm = require('vm'), assert = require('node:assert/strict');
const src = require('fs').readFileSync(0, 'utf8');
const store = {}, els = {};
const el = id => els[id] ||= { id, innerHTML: '', textContent: '', value: '', disabled: false,
  querySelectorAll: () => [], querySelector: () => null,
  classList: { add() {}, toggle() {} }, addEventListener() {} };
els.cpPager = { innerHTML: '', querySelectorAll: () => [],
  querySelector(sel) { return sel === '#cpPageSize' ? (els.cpPager.sel ||= { value: '50', onchange: null }) : null; } };
const ths = ['name', 'prepaid', 'requests'].map(k => ({
  attrs: { 'data-cpsort': k }, onclick: null,
  getAttribute(n) { return this.attrs[n] === undefined ? null : this.attrs[n]; },
  setAttribute(n, v) { this.attrs[n] = String(v); },
  removeAttribute(n) { delete this.attrs[n]; },
}));
els.cpTable = { querySelectorAll: sel => sel === 'th[data-cpsort]' ? ths : [] };
const document = { hidden: false, activeElement: null, getElementById: id => el(id),
  addEventListener() {}, querySelectorAll: () => [] };
const ctx = vm.createContext({
  document, addEventListener() {}, console, setTimeout, clearTimeout,
  localStorage: { getItem: k => (k in store ? store[k] : null), setItem: (k, v) => { store[k] = String(v); } },
});
vm.runInContext(src.slice(0, src.lastIndexOf('boot();')), ctx);
// 26 个账号：默认 20 条/页 → 2 页；含未知 prepaid(旧快照)/冷却/禁用/未登录/0 预付各一个。
const accounts = [];
for (let i = 1; i <= 26; i++) {
  accounts.push({ id: 'a' + String(i).padStart(2, '0'), label: 'user' + i, enabled: true, logged_in: true,
    prepaid: i, requests: i * 10 });
}
Object.assign(accounts[3], { prepaid: null, quota_at: '2026-12-14T00:00:00+08:00', label: 'legacy-acct' });
Object.assign(accounts[5], { cooling: true, label: 'cooling-acct' });
Object.assign(accounts[7], { enabled: false, label: 'off-acct' });
Object.assign(accounts[9], { logged_in: false, label: 'nologin-acct' });
accounts[10].prepaid = 0;
const data = { accounts, stats: { available: 1 }, events: [],
  schedule: { mode: 'rr', batch: 2 } };
ctx.__data = data; ctx.__els = els; ctx.__ths = ths; ctx.__store = store;
vm.runInContext(` + "`" + `(function(){
  const A = (c, msg) => { if (!c) throw new Error(msg); };
  const els = __els, ths = __ths, store = __store;
  cpData = __data;
  cpSort = { key: '', dir: 1 }; cpPage = 1; cpPageSize = 20;
  renderCodePool();
  const rowCount = () => (els.cpRows.innerHTML.match(/<tr class=/g) || []).length;
  // 1) 默认：池内顺序 + 第 1 页 20 条
  A(rowCount() === 20, '第 1 页应有 20 行，实际 ' + rowCount());
  A(els.cpPager.innerHTML.includes('第 1–20 个 / 共 26 个 · 第 1 / 2 页'), '分页信息: ' + els.cpPager.innerHTML);
  A(els.cpRows.innerHTML.includes('off-acct') && !els.cpRows.innerHTML.includes('a21'), '第 1 页应含第 8 个账号 off-acct、不含第 21 个账号 a21');
  // 2) 第 2 页 6 条
  cpPage = 2; renderCodePoolRows();
  A(rowCount() === 6, '第 2 页应有 6 行，实际 ' + rowCount());
  A(els.cpRows.innerHTML.includes('a21') && els.cpRows.innerHTML.includes('a26'), '第 2 页应含 a21..a26');
  A(els.cpPager.innerHTML.includes('第 21–26 个 / 共 26 个 · 第 2 / 2 页'), '第 2 页分页信息: ' + els.cpPager.innerHTML);
  // 3) 页码越界自动夹回最后一页
  cpPage = 99; renderCodePoolRows();
  A(cpPage === 2, '越界页码应夹到 2，实际 ' + cpPage);
  // 4) 排序：预付升序（少→多），未知 prepaid 排最后
  cpSort = { key: 'prepaid', dir: 1 }; cpPage = 1; renderCodePoolRows();
  let ord = cpSortAccounts();
  A(ord[0].prepaid === 0 && ord[0].id === 'a11', '预付升序第一个应是 0 预付的 a11，实际 ' + ord[0].id + '/' + ord[0].prepaid);
  A(ord[ord.length - 1].prepaid === null && ord[ord.length - 1].id === 'a04', '未知预付应排最后，实际 ' + ord[ord.length - 1].id);
  A(ord[ord.length - 2].prepaid === 26, '未知之前应是最大预付 26');
  // 预付降序：未知仍在最后
  cpSort.dir = -1; ord = cpSortAccounts();
  A(ord[0].prepaid === 26 && ord[ord.length - 1].prepaid === null, '预付降序：最大在前、未知仍在最后');
  // 5) 请求数降序（默认方向）
  cpSort = { key: 'requests', dir: -1 }; ord = cpSortAccounts();
  A(ord[0].requests === 260 && ord[0].id === 'a26', '请求数降序第一个应是 a26');
  // 6) 状态升序：可用在前、禁用最后
  cpSort = { key: 'state', dir: 1 }; ord = cpSortAccounts();
  A(ord[0].enabled && ord[0].logged_in && !ord[0].cooling, '状态升序第一个应为可用号');
  A(ord[ord.length - 1].id === 'a08' && ord[ord.length - 1].enabled === false, '状态升序最后应为禁用号 a08');
  // 7) 点列头三态循环：预付 升序 → 降序 → 池内顺序 → 升序；并写 localStorage
  cpBindSortHeaders();
  const th = ths[1];
  th.onclick();
  A(cpSort.key === 'prepaid' && cpSort.dir === 1 && cpPage === 1, '第一次点击应升序');
  A(th.attrs['data-dir'] === '1', '升序箭头 data-dir=1');
  A(store['st2api.cpSort'] === '{"key":"prepaid","dir":1}', '排序写入 localStorage: ' + store['st2api.cpSort']);
  th.onclick();
  A(cpSort.key === 'prepaid' && cpSort.dir === -1 && th.attrs['data-dir'] === '-1', '第二次点击应降序');
  th.onclick();
  A(cpSort.key === '' && cpSort.dir === 1 && th.attrs['data-dir'] === undefined, '第三次点击回池内顺序并清箭头');
  th.onclick();
  A(cpSort.key === 'prepaid' && cpSort.dir === 1, '第四次点击重新升序');
  // 8) 每页条数切换：50 → 26 条全显示、回第 1 页、落 localStorage
  cpPage = 2; cpSort = { key: '', dir: 1 };
  els.cpPager.sel.onchange();
  A(cpPageSize === 50 && cpPage === 1, '每页 50 应回第 1 页');
  A(store['st2api.cpPageSize'] === '50', '每页条数写入 localStorage');
  renderCodePoolRows();
  A(rowCount() === 26, '每页 50 时 26 条应全显示，实际 ' + rowCount());
  A(els.cpPager.innerHTML.includes('第 1–26 个 / 共 26 个 · 第 1 / 1 页'), '一页时分页信息: ' + els.cpPager.innerHTML);
  return 'ok';
})()` + "`" + `, ctx);
console.log('passed');`
	cmd := exec.Command(node, "-e", script)
	cmd.Stdin = strings.NewReader(string(appJS))
	if out, err := cmd.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "passed" {
		t.Fatalf("账号表分页/排序失败: %v\n%s", err, out)
	}
}

// Agent 通道暂停（healthz.agent.paused）：面板隐藏侧栏入口与视图；
// 暂停时直接访问 #agent 回落账号池（showView('agent') → accounts）。
func TestAgentPausedHidesPanelView(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available; skipping agent paused view check")
	}
	script := `const vm = require('vm'), assert = require('node:assert/strict');
const src = require('fs').readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('let agentPaused = false;');
const end = src.indexOf('function showView(v) {');
if (start < 0 || end < 0) throw new Error('agentPaused block not found');
const li = { hidden: false }, sec = { hidden: false };
const document = {
  querySelector(sel) { return sel === '.nav a[data-view="agent"]' ? { closest: () => li } : null; },
  getElementById(id) { return id === 'view-agent' ? sec : null; },
};
const ctx = { document, $: id => document.getElementById(id) };
vm.createContext(ctx);
vm.runInContext(src.slice(start, end) + '; globalThis.__ = {applyAgentPaused, setPaused(v){agentPaused=v}, paused(){return agentPaused}};', ctx);
assert.equal(ctx.__.paused(), false);
assert.equal(li.hidden, false);
ctx.__.setPaused(true);
ctx.__.applyAgentPaused();
assert.equal(li.hidden, true, 'nav li should be hidden');
assert.equal(sec.hidden, true, 'view-agent should be hidden');
// showView：暂停时直接访问 #agent 回落 accounts。
const s2 = src.indexOf('function showView(v) {');
const e2 = src.indexOf('let pendingView = null;');
if (s2 < 0 || e2 < 0) throw new Error('showView block not found');
const els = { ttl: {}, subMeta: {}, btnAction: {} };
let loaded = null, replaced = null;
const ctx2 = {
  document: { querySelectorAll: () => [] },
  $: id => els[id] || (els[id] = {}),
  VIEWS: { accounts: { ttl: '账号池', meta: 'm', action: 'a' }, agent: { ttl: 'Agent 通道', meta: 'm', action: 'a' } },
  location: { hash: '#agent' },
  history: { replaceState: (_a, _b, u) => { replaced = u; } },
  clearTimeout: () => {}, logsTimer: null, cpTimer: null, welfareTimer: null,
  loadView: v => { loaded = v; },
  agentPaused: true,
};
vm.createContext(ctx2);
vm.runInContext(src.slice(s2, e2) + '; globalThis.showView = showView;', ctx2);
ctx2.showView('agent');
assert.equal(loaded, 'accounts', 'paused #agent should fall back to accounts, got ' + loaded);
assert.equal(replaced, '#accounts');
assert.equal(els.ttl.textContent, '账号池');
console.log('passed');`
	f, err := os.CreateTemp(t.TempDir(), "agent-paused-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	cmd := exec.Command(node, f.Name(), "app.js")
	cmd.Dir = "."
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "passed" {
		t.Fatalf("Agent 暂停隐藏视图测试失败: %v\n%s", err, out)
	}
}
