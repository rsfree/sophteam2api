"""号池管理面（/admin）。

鉴权：`Authorization: Bearer <SOPHTEAM_ADMIN_KEY>`，未配置时回落到
`SOPHTEAM_LOCAL_KEY`；两者都为空则仅允许回环访问。
"""

from __future__ import annotations

import os
import time
from typing import Any

from fastapi import APIRouter, Body, HTTPException, Request
from fastapi.responses import HTMLResponse, JSONResponse

from .pool import Pool, VALID_STRATEGIES

router = APIRouter(prefix="/admin", tags=["admin"])

# 由 main 注入
_pool: Pool | None = None


def bind(pool: Pool) -> None:
    global _pool
    _pool = pool


def _require_admin(request: Request) -> None:
    admin_key = os.getenv("SOPHTEAM_ADMIN_KEY", "").strip()
    local_key = os.getenv("SOPHTEAM_LOCAL_KEY", "").strip()
    expected = admin_key or local_key
    if not expected:
        host = request.client.host if request.client else ""
        if host not in ("127.0.0.1", "::1", "localhost"):
            raise HTTPException(403, "admin 未配置密钥，仅允许本机访问")
        return
    header = request.headers.get("authorization", "")
    token = header[7:].strip() if header.lower().startswith("bearer ") else ""
    token = token or request.headers.get("x-api-key", "").strip()
    if token != expected:
        raise HTTPException(401, "admin 密钥不正确")


def _pool_or_500() -> Pool:
    if _pool is None:
        raise HTTPException(500, "账号池未初始化")
    return _pool


# ---------------------------------------------------------------- JSON API

@router.get("/overview")
def overview(request: Request) -> dict:
    _require_admin(request)
    p = _pool_or_500()
    return {
        "stats": p.stats(),
        "model_matrix": p.model_matrix(),
        "strategy": p.strategy,
        "strategies": list(VALID_STRATEGIES),
        "now": time.time(),
    }


@router.get("/accounts")
def list_accounts(request: Request) -> dict:
    _require_admin(request)
    return {"accounts": _pool_or_500().view()}


@router.post("/accounts")
def add_account(request: Request, payload: dict = Body(...)) -> dict:
    _require_admin(request)
    key = str(payload.get("api_key") or "").strip()
    if not key:
        raise HTTPException(400, "api_key 必填")
    label = str(payload.get("label") or "")
    a = _pool_or_500().add(key, label,
                          enabled=payload.get("enabled"),
                          weight_scale=payload.get("weight_scale"),
                          max_in_flight=payload.get("max_in_flight"))
    _pool_or_500().save()
    return {"ok": True, "account": a.view()}


@router.patch("/accounts/{aid}")
def patch_account(aid: str, request: Request, payload: dict = Body(...)) -> dict:
    _require_admin(request)
    a = _pool_or_500().update(aid, **payload)
    if not a:
        raise HTTPException(404, "账号不存在")
    _pool_or_500().save()
    return {"ok": True, "account": a.view()}


@router.delete("/accounts/{aid}")
def delete_account(aid: str, request: Request) -> dict:
    _require_admin(request)
    if not _pool_or_500().remove(aid):
        raise HTTPException(404, "账号不存在")
    _pool_or_500().save()
    return {"ok": True}


@router.post("/accounts/{aid}/reset")
def reset_account(aid: str, request: Request) -> dict:
    _require_admin(request)
    a = _pool_or_500().reset(aid)
    if not a:
        raise HTTPException(404, "账号不存在")
    _pool_or_500().save()
    return {"ok": True, "account": a.view()}


@router.post("/accounts/{aid}/test")
async def test_account(aid: str, request: Request, payload: dict = Body(default={})) -> dict:
    """用指定模型实测一次，直接返回上游判定。"""
    _require_admin(request)
    p = _pool_or_500()
    a = p.get(aid)
    if not a:
        raise HTTPException(404, "账号不存在")
    model = str(payload.get("model") or "GLM-5.2")

    import httpx

    upstream = os.getenv("SOPHTEAM_UPSTREAM",
                         "https://www.sophnet.com/api/open-apis").rstrip("/")
    body = {
        "model": model,
        "messages": [{"role": "user", "content": "Reply with exactly: OK"}],
        "max_tokens": 8,
        "stream": False,
    }
    t0 = time.time()
    try:
        async with httpx.AsyncClient(timeout=60) as client:
            resp = await client.post(
                f"{upstream}/v1/chat/completions",
                headers={"Authorization": f"Bearer {a.api_key}"},
                json=body,
            )
            text = resp.text
    except Exception as exc:
        return {"ok": False, "error": f"连接失败: {exc}", "elapsed_ms": int((time.time() - t0) * 1000)}

    elapsed = int((time.time() - t0) * 1000)
    if resp.status_code == 200:
        p.note_success(a, model)
        p.save()
        try:
            data = resp.json()
            reply = data["choices"][0]["message"].get("content", "")[:40]
        except Exception:
            reply = ""
        return {"ok": True, "status": 200, "model": model, "reply": reply,
                "elapsed_ms": elapsed}

    action = p.note_error(a, model, resp.status_code, text)
    p.save()
    return {"ok": False, "status": resp.status_code, "body": text[:400],
            "action": action, "elapsed_ms": elapsed}


@router.post("/strategy")
def set_strategy(request: Request, payload: dict = Body(...)) -> dict:
    _require_admin(request)
    try:
        _pool_or_500().set_strategy(str(payload.get("strategy") or ""))
    except ValueError as exc:
        raise HTTPException(400, str(exc))
    _pool_or_500().save()
    return {"ok": True, "strategy": _pool_or_500().strategy}


@router.get("/models")
def models(request: Request) -> dict:
    _require_admin(request)
    return {"model_matrix": _pool_or_500().model_matrix()}


# ---------------------------------------------------------------- 面板

@router.get("", response_class=HTMLResponse)
@router.get("/", response_class=HTMLResponse)
def panel(request: Request) -> HTMLResponse:
    _require_admin(request)
    return HTMLResponse(_PANEL_HTML)


_PANEL_HTML = """<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>sophteam2api · 号池</title>
<style>
:root{--bg:#0f1115;--card:#171a21;--line:#262b36;--fg:#e6e9ef;--dim:#8b93a7;
--ok:#3fb950;--warn:#d29922;--bad:#f85149;--accent:#58a6ff}
*{box-sizing:border-box}
body{margin:0;font:14px/1.5 -apple-system,BlinkMacSystemFont,"PingFang SC",sans-serif;
background:var(--bg);color:var(--fg);padding:24px}
h1{font-size:18px;margin:0 0 4px}
.sub{color:var(--dim);font-size:12px;margin-bottom:20px}
.cards{display:grid;grid-template-columns:repeat(auto-fit,minmax(120px,1fr));gap:12px;margin-bottom:20px}
.card{background:var(--card);border:1px solid var(--line);border-radius:10px;padding:14px}
.card .n{font-size:22px;font-weight:600}
.card .k{color:var(--dim);font-size:12px;margin-top:2px}
table{width:100%;border-collapse:collapse;background:var(--card);
border:1px solid var(--line);border-radius:10px;overflow:hidden}
th,td{padding:10px 12px;text-align:left;border-bottom:1px solid var(--line);font-size:13px}
th{color:var(--dim);font-weight:500;background:#12151c}
tr:last-child td{border-bottom:none}
.tag{display:inline-block;padding:1px 7px;border-radius:20px;font-size:11px}
.t-ok{background:rgba(63,185,80,.15);color:var(--ok)}
.t-warn{background:rgba(210,153,34,.15);color:var(--warn)}
.t-bad{background:rgba(248,81,73,.15);color:var(--bad)}
.mono{font-family:ui-monospace,Menlo,monospace;font-size:12px;color:var(--dim)}
.bar{display:flex;gap:8px;margin-bottom:16px;flex-wrap:wrap}
input,select,button{background:#12151c;border:1px solid var(--line);color:var(--fg);
border-radius:7px;padding:6px 10px;font-size:13px}
button{cursor:pointer}
button:hover{border-color:var(--accent)}
button.primary{background:var(--accent);color:#08111f;border-color:var(--accent);font-weight:600}
.matrix{display:flex;flex-wrap:wrap;gap:8px;margin-top:8px}
.chip{background:var(--card);border:1px solid var(--line);border-radius:8px;
padding:6px 10px;font-size:12px}
.chip b{color:var(--accent);font-weight:600}
</style></head><body>
<h1>sophteam2api · 号池</h1>
<div class="sub">策略 <span id="strategy">-</span> · 每次改动即时落盘</div>

<div class="cards" id="cards"></div>

<div class="bar">
  <input id="key" placeholder="stkp-... 新密钥" size="42">
  <input id="label" placeholder="标签（可选）" size="14">
  <button class="primary" onclick="addAccount()">添加账号</button>
  <select id="strategySel" onchange="setStrategy(this.value)">
    <option value="weighted_random">weighted_random</option>
    <option value="round_robin">round_robin</option>
    <option value="sequential_exhaust">sequential_exhaust</option>
  </select>
  <button onclick="refresh()">刷新</button>
</div>

<table><thead><tr>
<th>标签</th><th>密钥</th><th>状态</th><th>在途</th><th>请求</th><th>错误</th>
<th>Token</th><th>最近错误</th><th>操作</th>
</tr></thead><tbody id="rows"></tbody></table>

<h1 style="margin-top:24px">模型授权矩阵</h1>
<div class="sub">仅统计成功调用过的模型；被 403 标记的已剔除</div>
<div class="matrix" id="matrix"></div>

<script>
const $ = s => document.querySelector(s);
const auth = () => {
  const k = prompt('admin 密钥（SOPHTEAM_ADMIN_KEY / LOCAL_KEY）') || '';
  sessionStorage.setItem('ak', k); return k;
};
const H = () => ({'Authorization':'Bearer ' + (sessionStorage.getItem('ak') || '')});

async function api(path, opts={}) {
  opts.headers = Object.assign(H(), opts.headers||{}, {'Content-Type':'application/json'});
  const r = await fetch('/admin' + path, opts);
  if (r.status === 401) { auth(); return api(path, opts); }
  return r.json();
}

function tag(a) {
  if (!a.enabled) return '<span class="tag t-bad">已禁用</span>';
  if (a.cooling) return '<span class="tag t-warn">冷却 ' + a.cooldown_kind + '</span>';
  if (a.breaker) return '<span class="tag t-warn">熔断</span>';
  if (a.degraded) return '<span class="tag t-warn">降级</span>';
  return '<span class="tag t-ok">健康</span>';
}

async function refresh() {
  const o = await api('/overview');
  const s = o.stats;
  $('#strategy').textContent = s.strategy;
  $('#strategySel').value = s.strategy;
  $('#cards').innerHTML = [
    ['账号', s.accounts], ['健康', s.healthy], ['冷却', s.cooling],
    ['禁用', s.disabled], ['在途', s.in_flight], ['请求', s.requests],
    ['错误', s.errors], ['Token', s.total_tokens]
  ].map(([k,v]) => `<div class="card"><div class="n">${v}</div><div class="k">${k}</div></div>`).join('');

  const d = await api('/accounts');
  $('#rows').innerHTML = d.accounts.map(a => `<tr>
    <td>${a.label || '-'}</td>
    <td class="mono">${a.key}</td>
    <td>${tag(a)}</td>
    <td>${a.in_flight}</td>
    <td>${a.requests}</td>
    <td>${a.errors}</td>
    <td>${a.total_tokens}</td>
    <td class="mono">${a.last_error || '-'}</td>
    <td>
      <button onclick="testAcct('${a.id}')">实测</button>
      <button onclick="resetAcct('${a.id}')">清冷却</button>
      <button onclick="toggleAcct('${a.id}', ${!a.enabled})">${a.enabled?'禁用':'启用'}</button>
      <button onclick="delAcct('${a.id}')">删除</button>
    </td></tr>`).join('') || '<tr><td colspan="9" style="color:#8b93a7">暂无账号</td></tr>';

  $('#matrix').innerHTML = Object.entries(o.model_matrix).map(
    ([m, accts]) => `<div class="chip"><b>${m}</b> · ${accts.join(', ')}</div>`
  ).join('') || '<span class="sub">尚无成功调用记录</span>';
}

async function addAccount() {
  const api_key = $('#key').value.trim();
  if (!api_key) return;
  await api('/accounts', {method:'POST', body: JSON.stringify({api_key, label: $('#label').value.trim()})});
  $('#key').value = ''; $('#label').value = '';
  refresh();
}
async function resetAcct(id) { await api(`/accounts/${id}/reset`, {method:'POST'}); refresh(); }
async function delAcct(id) { if (confirm('确认删除？')) { await api(`/accounts/${id}`, {method:'DELETE'}); refresh(); } }
async function toggleAcct(id, on) { await api(`/accounts/${id}`, {method:'PATCH', body: JSON.stringify({enabled:on})}); refresh(); }
async function testAcct(id) {
  const model = prompt('用哪个模型实测？', 'GLM-5.2'); if (!model) return;
  const r = await api(`/accounts/${id}/test`, {method:'POST', body: JSON.stringify({model})});
  alert(JSON.stringify(r, null, 2)); refresh();
}
async function setStrategy(v) { await api('/strategy', {method:'POST', body: JSON.stringify({strategy:v})}); refresh(); }
refresh();
</script></body></html>
"""
