"""sophteam2api — SophNet OpenAPI 网关 + 账号池。

对外暴露标准 OpenAI / Anthropic 端点，内部按号池选择上游 `stkp-` 密钥：

  选号 → 在途租约 → 上游调用 → 记账（成功 / 冷却 / 熔断 / 模型授权台账）→ 失败换号

上游：`https://www.sophnet.com/api/open-apis`
管理面：`/admin`（号池面板）
"""

from __future__ import annotations

import asyncio
import json
import os
import time
from contextlib import asynccontextmanager
from pathlib import Path
from typing import AsyncIterator

import httpx
from fastapi import FastAPI, Request
from fastapi.responses import JSONResponse, Response, StreamingResponse

from . import admin as admin_module
from .pool import Pool

# ---------------------------------------------------------------- 配置

def _load_dotenv() -> None:
    """极简 .env 读取；不引入额外依赖。"""
    candidates = [Path.cwd() / ".env", Path(__file__).resolve().parents[2] / ".env"]
    for candidate in candidates:
        if not candidate.is_file():
            continue
        for line in candidate.read_text(encoding="utf-8").splitlines():
            line = line.strip()
            if not line or line.startswith("#") or "=" not in line:
                continue
            key, _, value = line.partition("=")
            os.environ.setdefault(key.strip(), value.strip().strip('"').strip("'"))
        return


_load_dotenv()

UPSTREAM = os.getenv("SOPHTEAM_UPSTREAM", "https://www.sophnet.com/api/open-apis").rstrip("/")
LOCAL_KEY = os.getenv("SOPHTEAM_LOCAL_KEY", "").strip()
MODEL_ALLOWLIST = {m.strip() for m in os.getenv("SOPHTEAM_MODEL_ALLOWLIST", "").split(",") if m.strip()}
TIMEOUT = float(os.getenv("SOPHTEAM_TIMEOUT", "600"))
MAX_RETRY = int(os.getenv("SOPHTEAM_MAX_RETRY", "3"))
STATE_FILE = Path(os.getenv("SOPHTEAM_STATE_FILE", "data/pool.json"))

DROP_REQUEST_HEADERS = {
    "host", "content-length", "authorization", "x-api-key", "connection",
    "accept-encoding", "transfer-encoding", "upgrade", "proxy-authorization",
}
DROP_RESPONSE_HEADERS = {
    "content-encoding", "content-length", "transfer-encoding", "connection",
    "keep-alive", "proxy-authenticate", "trailer", "upgrade",
}

pool = Pool(STATE_FILE, cfg={
    "strategy": os.getenv("SOPHTEAM_STRATEGY", "weighted_random"),
    "max_in_flight": int(os.getenv("SOPHTEAM_MAX_IN_FLIGHT", "8")),
    "breaker_threshold": int(os.getenv("SOPHTEAM_BREAKER_THRESHOLD", "3")),
    "soft_rate": float(os.getenv("SOPHTEAM_SOFT_RATE", "60")),
    "soft_rate_max": float(os.getenv("SOPHTEAM_SOFT_RATE_MAX", "7200")),
    "model_block_ttl": float(os.getenv("SOPHTEAM_MODEL_BLOCK_TTL", str(24 * 3600))),
})

_client: httpx.AsyncClient | None = None
_started_at = time.time()
_counters = {"requests": 0, "retries": 0, "upstream_errors": 0}


def _boot_pool() -> None:
    pool.load()
    seeded = pool.bootstrap_from_env(os.getenv("SOPHTEAM_API_KEYS", ""))
    if seeded:
        pool.save(force=True)


async def _persist_loop() -> None:
    while True:
        await asyncio.sleep(15)
        try:
            pool.save()
        except Exception:
            pass


@asynccontextmanager
async def lifespan(app: FastAPI):
    global _client
    _boot_pool()
    admin_module.bind(pool)
    _client = httpx.AsyncClient(timeout=httpx.Timeout(TIMEOUT, connect=20.0), follow_redirects=False)
    task = asyncio.create_task(_persist_loop())
    try:
        yield
    finally:
        task.cancel()
        try:
            pool.save(force=True)
        except Exception:
            pass
        if _client is not None:
            await _client.aclose()


app = FastAPI(title="sophteam2api", version="0.2.0", docs_url=None, redoc_url=None, lifespan=lifespan)
app.include_router(admin_module.router)


# ---------------------------------------------------------------- 工具

def _authorized(request: Request) -> bool:
    if not LOCAL_KEY:
        return True
    header = request.headers.get("authorization", "")
    token = header[7:].strip() if header.lower().startswith("bearer ") else ""
    token = token or request.headers.get("x-api-key", "").strip()
    return token == LOCAL_KEY


def _error(status: int, message: str, code: str = "gateway_error", **extra) -> JSONResponse:
    body = {"error": {"message": message, "type": code, "code": code}}
    if extra:
        body["error"].update(extra)
    return JSONResponse(status_code=status, content=body)


def _parse_model(body: bytes) -> tuple[str, dict | None]:
    if not body:
        return "", None
    try:
        parsed = json.loads(body)
    except Exception:
        return "", None
    if not isinstance(parsed, dict):
        return "", None
    return str(parsed.get("model") or ""), parsed


# ---------------------------------------------------------------- 路由

@app.get("/healthz")
async def healthz() -> dict:
    return {
        "ok": True,
        "upstream": UPSTREAM,
        "pool": pool.stats(),
        "uptime": round(time.time() - _started_at, 1),
        "counters": dict(_counters),
    }


@app.get("/v1/models")
async def models(request: Request) -> Response:
    if not _authorized(request):
        return _error(401, "invalid local api key", "invalid_api_key")

    acct = pool.pick("any")
    if acct is None:
        return _error(503, "号池无可用账号", "pool_exhausted")

    assert _client is not None
    try:
        resp = await _client.get(f"{UPSTREAM}/v1/models",
                                 headers={"Authorization": f"Bearer {acct.api_key}"})
    except httpx.HTTPError as exc:
        return _error(502, f"上游不可达: {exc}", "upstream_unavailable")

    if resp.status_code != 200:
        return Response(resp.content, status_code=resp.status_code,
                        media_type=resp.headers.get("content-type", "application/json"))

    payload = resp.json()
    data = payload.get("data") if isinstance(payload, dict) else None
    if MODEL_ALLOWLIST and isinstance(data, list):
        payload["data"] = [m for m in data if isinstance(m, dict) and m.get("id") in MODEL_ALLOWLIST]
    # 附带号池已知可用的模型，便于调用方判断
    payload["_pool"] = pool.model_matrix()
    return JSONResponse(payload)


@app.api_route("/v1/{path:path}", methods=["GET", "POST", "DELETE", "PUT", "PATCH", "OPTIONS"])
async def proxy(path: str, request: Request) -> Response:
    if not _authorized(request):
        return _error(401, "invalid local api key", "invalid_api_key")

    body = await request.body()
    model, _parsed = _parse_model(body)

    if model and MODEL_ALLOWLIST and model not in MODEL_ALLOWLIST:
        return _error(403, f"模型 '{model}' 不在 SOPHTEAM_MODEL_ALLOWLIST 内", "model_not_allowed")

    headers = {k: v for k, v in request.headers.items() if k.lower() not in DROP_REQUEST_HEADERS}
    url = f"{UPSTREAM}/v1/{path}"
    if request.url.query:
        url = f"{url}?{request.url.query}"

    _counters["requests"] += 1
    assert _client is not None

    tried: set[str] = set()
    last_error: Response | None = None
    attempts = max(1, min(MAX_RETRY, max(1, len(pool.all()))))

    for attempt in range(attempts):
        acct = pool.pick(model, tried)
        if acct is None:
            break
        if not pool.acquire(acct):
            tried.add(acct.id)
            continue

        upstream_headers = dict(headers)
        upstream_headers["Authorization"] = f"Bearer {acct.api_key}"

        try:
            req = _client.build_request(request.method, url, headers=upstream_headers,
                                        content=body if body else None)
            resp = await _client.send(req, stream=True)
        except httpx.HTTPError as exc:
            pool.release(acct)
            pool.note_error(acct, model, 502, str(exc))
            tried.add(acct.id)
            _counters["upstream_errors"] += 1
            last_error = _error(502, f"上游连接失败: {exc}", "upstream_unavailable")
            continue

        content_type = resp.headers.get("content-type", "application/json")
        resp_headers = {k: v for k, v in resp.headers.items() if k.lower() not in DROP_RESPONSE_HEADERS}

        # ---- 失败：记账，视策略决定是否换号
        if resp.status_code >= 400:
            payload = await resp.aread()
            await resp.aclose()
            pool.release(acct)
            action = pool.note_error(acct, model, resp.status_code,
                                     payload.decode("utf-8", "replace"))
            tried.add(acct.id)
            _counters["upstream_errors"] += 1

            if action.get("retry_other") and attempt < attempts - 1:
                _counters["retries"] += 1
                last_error = Response(payload, status_code=resp.status_code,
                                      media_type=content_type, headers=resp_headers)
                continue

            out = Response(payload, status_code=resp.status_code,
                           media_type=content_type, headers=resp_headers)
            if action.get("cooldown"):
                out.headers["x-sophteam-pool-action"] = str(action["cooldown"])
            return out

        # ---- 流式：拿到头就返回，槽位在流结束后释放
        if "text/event-stream" in content_type:
            async def stream(a=acct) -> AsyncIterator[bytes]:
                try:
                    async for chunk in resp.aiter_raw():
                        yield chunk
                finally:
                    await resp.aclose()
                    pool.release(a)
                    pool.note_success(a, model)

            return StreamingResponse(stream(), media_type=content_type, headers=resp_headers)

        # ---- 非流式
        payload = await resp.aread()
        await resp.aclose()
        pool.release(acct)
        usage = None
        try:
            parsed = json.loads(payload)
            if isinstance(parsed, dict):
                usage = parsed.get("usage")
        except Exception:
            pass
        pool.note_success(acct, model, usage)
        return Response(payload, status_code=resp.status_code,
                        media_type=content_type, headers=resp_headers)

    if last_error is not None:
        return last_error
    return _error(503, "号池暂无可用账号承接该模型", "pool_exhausted",
                  hint="检查 /admin 面板：账号是否全部冷却，或该模型未在任何账号的套餐内")


def run() -> None:
    import uvicorn

    uvicorn.run("sophteam2api.main:app",
                host=os.getenv("SOPHTEAM_HOST", "127.0.0.1"),
                port=int(os.getenv("SOPHTEAM_PORT", "8788")),
                log_level=os.getenv("SOPHTEAM_LOG_LEVEL", "info"))


if __name__ == "__main__":
    run()
