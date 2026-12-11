# sophteam2api

把 **SophTeam / SophCode 桌面客户端**所依赖的 SophNet OpenAPI 网关，包装成本地可直接调用的
标准 **OpenAI / Anthropic 兼容**服务。

- 上游：`https://www.sophnet.com/api/open-apis`
- 下游：`http://127.0.0.1:8788/v1/*`
- 鉴权：上游 `stkp-` 密钥池（轮询），下游本地密钥校验

逆向过程与接口全貌见 [`recon/REVERSE-ENGINEERING.md`](recon/REVERSE-ENGINEERING.md)。

---

## 1. 快速开始

```bash
# 1. 配置密钥（勿入库）
cp .env.example .env
#   SOPHTEAM_API_KEYS=stkp-xxxx            上游密钥，多个用逗号分隔
#   SOPHTEAM_LOCAL_KEY=sk-sophteam         下游调用方使用的密钥

# 2. 启动
uv run sophteam2api

# 3. 验证
curl http://127.0.0.1:8788/healthz
```

默认监听 `127.0.0.1:8788`（仅本机）。对外暴露请走 nginx 反代，并保持上游密钥只存在于服务端。

## 2. 调用示例

```bash
# OpenAI Chat Completions（非流式）
curl -s http://127.0.0.1:8788/v1/chat/completions \
  -H "Authorization: Bearer sk-sophteam" -H "Content-Type: application/json" \
  -d '{"model":"GLM-5.2","messages":[{"role":"user","content":"你好"}]}'

# 流式
curl -N http://127.0.0.1:8788/v1/chat/completions \
  -H "Authorization: Bearer sk-sophteam" -H "Content-Type: application/json" \
  -d '{"model":"GLM-5.2","messages":[{"role":"user","content":"数到3"}],"stream":true}'

# Anthropic Messages
curl -s http://127.0.0.1:8788/v1/messages \
  -H "Authorization: Bearer sk-sophteam" -H "anthropic-version: 2023-06-01" \
  -H "Content-Type: application/json" \
  -d '{"model":"GLM-5.2","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}'
```

Python（OpenAI SDK）：

```python
from openai import OpenAI

client = OpenAI(base_url="http://127.0.0.1:8788/v1", api_key="sk-sophteam")
print(client.chat.completions.create(
    model="GLM-5.2",
    messages=[{"role": "user", "content": "你好"}],
).choices[0].message.content)
```

## 3. 转发端点

| 方法 | 路径 | 说明 |
|---|---|---|
| POST | `/v1/chat/completions` | OpenAI Chat Completions，支持 `stream` |
| POST | `/v1/messages` | Anthropic Messages（`anthropic-version` 头透传） |
| POST | `/v1/responses` | OpenAI Responses API |
| GET | `/v1/models` | 模型目录；配置 allowlist 时自动过滤，附带号池可用模型 |
| * | `/v1/{path}` | 其余路径原样透传 |
| GET | `/admin` | 号池管理面板（HTML） |
| * | `/admin/*` | 号池管理 API（JSON） |

鉴权头两种都接受：`Authorization: Bearer <LOCAL_KEY>` 或 `x-api-key: <LOCAL_KEY>`。
`SOPHTEAM_LOCAL_KEY` 留空则不做本地校验（仅建议在回环场景使用）。
管理面用 `SOPHTEAM_ADMIN_KEY`，未配置时回落到 `SOPHTEAM_LOCAL_KEY`。

## 4. 号池

多把 `stkp-` 密钥组成池，按状态机调度。设计与取舍见
[`recon/POOL-DESIGN.md`](recon/POOL-DESIGN.md)。

**选号链路**

```
候选过滤(tried / 健康 / 模型授权 / 在途未满) → 权重 → Top5 → 加权随机
```

**错误处置**（关键：错误不等于账号故障）

| 上游响应 | 处置 | 是否换号 |
|---|---|---|
| `401 授权信息不正确` | 禁用账号 | 是 |
| `402` 额度不足 | 冷却到次日 04:00 | 是 |
| `403 MODEL_NOT_IN_TOKEN_PLAN` | **仅对「账号×模型」打标 24h，账号保持健康** | 是 |
| `403` 其他 / `429` | 软冷却，指数退避（支持 `Retry-After`） | 是 |
| `404` | 固定 30s 冷却 | 是 |
| `400` | 请求自身问题，不罚账号 | 否 |
| `5xx` | 熔断计数，达阈值熔断 | 是 |

**策略**：`weighted_random`（默认，权重 = 闲置补偿 + 手动倍率）、`round_robin`、
`sequential_exhaust`（用完一个再换下一个）。

**管理面**：浏览器打开 `http://127.0.0.1:8788/admin`，可查看状态、增删账号、
清冷却、按模型实测、切换策略。

```bash
# 命令行同样可用
curl -H "Authorization: Bearer sk-sophteam" http://127.0.0.1:8788/admin/overview
curl -X POST -H "Authorization: Bearer sk-sophteam" -H "Content-Type: application/json" \
     -d '{"api_key":"stkp-...","label":"账号B"}' http://127.0.0.1:8788/admin/accounts
```

## 5. 配置项

| 变量 | 默认 | 说明 |
|---|---|---|
| `SOPHTEAM_UPSTREAM` | `https://www.sophnet.com/api/open-apis` | 上游网关 |
| `SOPHTEAM_API_KEYS` | 必填 | 初始账号池，逗号分隔；已存在账号不覆盖运行时状态 |
| `SOPHTEAM_LOCAL_KEY` | 空 | 下游校验密钥；空 = 不校验 |
| `SOPHTEAM_ADMIN_KEY` | 空 | 管理面密钥；空 = 回落 LOCAL_KEY |
| `SOPHTEAM_STATE_FILE` | `data/pool.json` | 号池状态落盘（冷却/熔断/模型台账） |
| `SOPHTEAM_STRATEGY` | `weighted_random` | 选号策略 |
| `SOPHTEAM_MAX_IN_FLIGHT` | `8` | 单账号并发上限，0 = 不限 |
| `SOPHTEAM_MAX_RETRY` | `3` | 单请求最多换几个账号 |
| `SOPHTEAM_BREAKER_THRESHOLD` | `3` | 连续 5xx 触发熔断的阈值 |
| `SOPHTEAM_SOFT_RATE` / `_MAX` | `60` / `7200` | 软冷却基数与上限（秒） |
| `SOPHTEAM_MODEL_BLOCK_TTL` | `86400` | 模型未开通的跳过时长（秒） |
| `SOPHTEAM_MODEL_ALLOWLIST` | 空 | 仅放行这些模型，空 = 全部透传 |
| `SOPHTEAM_HOST` / `SOPHTEAM_PORT` | `127.0.0.1` / `8788` | 监听地址 |
| `SOPHTEAM_TIMEOUT` | `600` | 上游超时（秒） |

## 6. 行为约定

- **错误透传**：上游非 2xx 原样返回（状态码、body、`request_id`），不做改写。
- **失败换号**：按错误分类决定是否换号；`400` 这类请求自身的问题不消耗账号。
- **模型台账前置**：对已知无权限的模型，选号阶段直接跳过，返回 `503 pool_exhausted`，
  不再把注定 403 的请求发到上游。
- **流式**：`text/event-stream` 逐块转发，不缓冲、不改写；在途槽位在流结束后释放。
- **持久化**：每 15 秒落盘一次，`SIGTERM` 时强写；重启后恢复冷却与模型台账。
- **自检**：`uv run python tests/test_pool.py`（11 项行为断言）。

## 7. 已知限制

- 上游 `stkp-` 密钥的可用模型由 **Token Plan（Coding Plan）套餐**决定。未纳入套餐的模型会返回
  `403 MODEL_NOT_IN_TOKEN_PLAN`，这与本服务无关，属于账号授权范围。
- Coding Plan 目前**已暂停新订阅**；按量计费请使用平台上其他类型的密钥。
- `/v1/models` 返回的是平台全量目录，与「该密钥实际可调用」的集合不一致。
  号池会在响应里附 `_pool` 字段给出实测矩阵，需以实际调用结果为准。
- 未实现出口隔离与会话粘性（见 `recon/POOL-DESIGN.md` 第 6 节）。
