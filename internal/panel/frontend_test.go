package panel

import (
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// 面板只保留 Code 池四个视图：账号池（#accounts，含添加账号）/ 模型（#models）/
// 请求日志 / 错误分布；旧的号池/福利/会话池/密钥/账单/套餐/SAT/SophCode 视图已移除。
func TestPanelViewsOnlyCodePool(t *testing.T) {
	html := string(indexHTML)
	for _, want := range []string{
		`data-view="accounts"`, `data-view="models"`, `data-view="logs"`, `data-view="errors"`,
		`id="view-accounts"`, `id="view-models"`, `id="view-logs"`, `id="view-errors"`,
		`id="cpRows"`, `id="cpNew"`, `id="cpStats"`, `id="cpLog"`, `id="cpResetAll"`,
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
		`id="view-welfare"`, `id="view-sessions"`, `id="view-keys"`, `id="view-billing"`,
		`id="view-plan"`, `id="view-codes"`, `id="view-sat"`, `id="view-code"`,
		`data-view="welfare"`, `data-view="sessions"`, `data-view="keys"`, `data-view="billing"`,
		`data-view="plan"`, `data-view="codes"`, `data-view="sat"`, `data-view="code"`,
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
		"e.account_label", "loadErrorStats();", "loadCodePool()",
		"accounts: {", "errors:   {", "ttl: '错误分布'",
		// 模型视图：加载 / 渲染 / 筛选排序 / 实测统计 / 点击复制
		"async function loadModelsView(", "function renderModels(", "function mdRowHtml(",
		"function mdMatch(", "function mdSortList(", "function mdModelStats(",
		"api('/code/models'", "api('/requests?limit=2000'", "data-copy",
		"api('/code/accounts/reset-all'",
		"models:   {", "ttl: '模型'",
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
		"/welfare", "/sessions", "/growth", "/keys", "/redirects", "/billing", "/plan",
		"/onboard", "/sat/", "/code/credential", "genCodeCred",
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
