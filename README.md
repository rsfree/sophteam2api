# sophteam2api

把 SophNet 的 OpenAPI 网关包装成本地可直接调用的标准 **OpenAI / Anthropic 兼容**服务，
带多密钥账号池。

- 上游：`https://www.sophnet.com/api/open-apis`
- 下游：`http://127.0.0.1:8788/v1/*`
- 管理面：`http://127.0.0.1:8788/panel/`
- 形态：单二进制，零第三方依赖（纯标准库）

## 0. 文档

| 文档 | 内容 |
|---|---|
| [`recon/REVERSE-ENGINEERING.md`](recon/REVERSE-ENGINEERING.md) | 客户端逆向：网关地址、双通道配置、三套凭证体系、租约协议、错误口径、实测结论 |
| [`recon/POOL-DESIGN.md`](recon/POOL-DESIGN.md) | 号池设计：选号链路、错误处置映射、关键不变式、未移植项 |
| [`recon/WELFARE-API.md`](recon/WELFARE-API.md) | 福利中心接口实测：签到 / 任务 / 交互上报 / 邀请 / 刷新，含频率限制与自动到账结论 |
| [`recon/GROWTH-INVITE.md`](recon/GROWTH-INVITE.md) | 链式邀请（增长域）实测：`growth/claim`、四档金额、九个拒绝码、与福利码的区别 |

## 1. 快速开始

```bash
cp .env.example .env       # 填 SOPHTEAM_API_KEYS 与 SOPHTEAM_LOCAL_KEY
go build -o dist/sophteam2api ./cmd/server
./dist/sophteam2api
```

或者开发模式：

```bash
go run ./cmd/server
```

验证：

```bash
curl http://127.0.0.1:8788/healthz
```

默认监听 `127.0.0.1:8788`（仅本机）。对外暴露请走 nginx 反代，上游密钥只存在于服务端。

## 2. 调用示例

```bash
# OpenAI Chat Completions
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

OpenAI SDK：

```python
from openai import OpenAI

client = OpenAI(base_url="http://127.0.0.1:8788/v1", api_key="sk-sophteam")
print(client.chat.completions.create(
    model="GLM-5.2",
    messages=[{"role": "user", "content": "你好"}],
).choices[0].message.content)
```

## 3. 端点

| 方法 | 路径 | 说明 |
|---|---|---|
| POST | `/v1/chat/completions` | OpenAI Chat Completions，支持 `stream` |
| POST | `/v1/messages` | Anthropic Messages（`anthropic-version` 头透传） |
| POST | `/v1/responses` | OpenAI Responses API |
| GET | `/v1/models` | 模型目录；逐条附 `_status` 实测状态，配置别名时追加别名条目 |
| * | `/v1/{path}` | 其余路径原样透传 |
| POST | `/sat/v1/chat/completions` | SAT 通道（设备授权 + 运行租约），与号池链路并行 |
| GET | `/sat/v1/models` | SAT 通道的模型目录 |
| GET | `*/sat` | SAT 状态：登录态 / 租约 / 凭证到期 |
| POST | `*/sat/device` | 申请设备码（返回授权链接与 user_code） |
| POST | `*/sat/device/poll` | 兑换设备码（pending 时返回 `status: pending`） |
| POST | `*/sat/login` | 阻塞式兑换（内部轮询，`wait_seconds` 默认 120） |
| POST | `*/sat/refresh` \| `/sat/lease` \| `/sat/token` | 手动续期 / 取租约 / 取当前 SAT |
| DELETE | `*/sat/lease` | 释放租约 |
| GET | `/panel/` | 面板页面（HTML） |
| GET | `/panel/app.js` \| `/panel/mobile.css` \| `/panel/mobile.js` \| `/panel/favicon.svg` | 面板静态资源（`go:embed`，随二进制分发） |
| * | `/panel/api/*` | 号池管理 API（JSON） |
| GET | `/panel/api/welfare` | 福利中心总览（签到状态 / 任务进度 / 交互会话 / 今日配额） |
| POST | `/panel/api/welfare/checkin` \| `/claim` \| `/daily` | 签到、领取、一键日常（幂等） |
| POST | `/panel/api/welfare/interact` | 启动 / 停止交互会话（真实调用，按墙钟上报） |
| GET | `/panel/api/welfare/interact` \| `/invite` \| `/transactions` | 会话状态、邀请数据、token 流水 |
| POST | `/panel/api/welfare/session` | 写入 Web 会话凭证并校验 |
| POST | `/panel/api/welfare/invite/bind` | 绑定邀请码（不可逆，需 `confirm: true`） |
| GET | `/panel/api/sessions` | 会话池列表（脱敏）+ 四态统计 |
| POST | `/panel/api/sessions` | 导入会话（localStorage JSON / `k=v` / 裸 token），首次导入即探活 |
| POST | `/panel/api/sessions/probe` | 全部探活（并发 4） |
| POST | `/panel/api/sessions/{id}/probe` \| `/refresh` | 单会话探活 / 刷新（轮换后原子写回） |
| DELETE | `/panel/api/sessions/{id}` | 删除会话（仅本地，上游无吊销接口） |
| GET | `/panel/api/growth?session=` | 增长域档案：邀请码、四档金额、邀请明细、领取截止 |
| POST | `/panel/api/growth/claim` | 领取邀请奖励（不可逆，需 `confirm: true`） |
| POST | `/panel/api/onboard` | 一键接入：手机号/登录态 → 组织 → 项目 → 明文密钥 → 入池（见 §4.1） |
| GET/POST | `/panel/api/keys` | 调用密钥列表 / 新建（明文只返回一次） |
| PATCH/DELETE | `/panel/api/keys/{id}` | 启停 / 吊销（立即生效） |
| GET/PUT | `/panel/api/redirects` | `/v1` 模型重定向列表 / 整体保存（GET 附带旧别名与上游模型 id 下拉；保存即生效） |
| GET/POST | `/panel/api/sms/summary`、`/sms/rent`、`/sms/code`、`/sms/release`、`/sms/blacklist` | 接码平台（豪猪）代理：余额 / 取号 / 收码（202=pending）/ 释放 / 拉黑 |

鉴权头两种都接受：`Authorization: Bearer <LOCAL_KEY>` 或 `x-api-key: <LOCAL_KEY>`。
`SOPHTEAM_LOCAL_KEY` 留空则不做本地校验（仅建议回环场景）。

**面板与两个前缀**（与 workbuddy2api 对齐）

| 路径 | 公网 | 说明 |
|---|---|---|
| `/panel/` | 放行 | 面板页面；页面本身不含密钥 |
| `/panel/api/*` | 放行 | Code 管理接口要求显式配置 `SOPHTEAM_ADMIN_KEY`，其余管理接口沿用通用鉴权 |
| `/admin/*` | **404** | 旧路径别名，只在 SSH 隧道（回环端口）里可用 |

面板既然公网可达，`SOPHTEAM_ADMIN_KEY` **必须是随机值**，不能沿用 `sk-<二级域名>-admin` 这种可推算形态。

### 3.1 面板实现（与 workbuddy2api 对齐）

页面不是单文件，而是与 `workbuddy2api/internal/panel` 同构的一套资源：

```
internal/panel/
  index.go        embed + 静态资源 handler（Index / Script / MobileCSS / MobileJS / Favicon）
  index.html      壳层 + 设计令牌 + 视图骨架（约 34KB）
  app.js          主题 / 路由 / 请求 / 七个视图的渲染与交互（约 58KB）
  mobile.css      ≤900px 适配：抽屉导航、两列统计、表格保留关键列
  mobile.js       抽屉的关闭路径（遮罩 / 导航项 / 视口回宽）
  favicon.svg     侧栏品牌标记同图
```

**壳层**：左侧 208px 导航（运营 / 观测 / 工具三组）+ 固定顶栏（标题、副标题、主题、刷新、当前视图主操作）+ 内容区。
九个视图：账号池、**调用密钥**、福利中心、会话池、请求日志、账单与用量、套餐、SAT 通道、SophCode。

**调用密钥**（`#keys`）：给不同调用方各发一把全局 key，只存 sha256，可单独启停/吊销，
调用 `/v1`（以及开启 `SOPHTEAM_CODE_ALLOW_LOCAL_KEY` 后的 `/code/v1`）时使用；
一把 key 用整池，号池轮换对调用方透明。环境里的 `SOPHTEAM_LOCAL_KEY` 与之并存，
面板新建的调用密钥不能用于 Code 管理接口。

**三种调用方式 = 三个池**（「请求日志」页签按通道区分并可筛选，`GET /panel/api/requests?channel=v1|code|sat`）：

| 通道 | 入口 | 池 | 计费口径 |
|---|---|---|---|
| `v1` | `/v1/*`（chat/completions、messages、responses） | 号池：stkp- / 3ae_ / 服务密钥 | 订阅额度 / 按量余额 |
| `code` | `/code`、`/code/v1/chat/completions`、面板 `/code/run` | Code 池：设备授权 → 租约 → SAT | SOPHTEAM_CODE 额度（credits） |
| `sat` | `/sat/v1/*` | SAT 直连（实验，默认 501） | SOPHTEAM_CODE 额度 |

会话池（Web 登录态）**不直接参与推理调用**，只服务福利 / 增长 / 只读管理面，所以不算第四种调用方式。
`/panel/api/requests` 同时返回 `channels`（三池实时规模：号池账号数/健康数、Code 池授权状态、SAT 开关）。

**设计令牌**：冷石墨底色 + 单一靛蓝强调色（仅交互），语义色只给状态；
明暗两套独立色板（`[data-theme="light"]`），首访跟随系统，点击在浅/深之间翻转，
选择存 `localStorage["st2api.theme"]`。等宽数字承载所有观测值。

**管理密钥**：存 `localStorage["st2api.key"]`，任何接口 401 都会弹密钥框；
页面本身不鉴权（浏览器地址栏无法带 Bearer 头），门在 `/panel/api/*` 每个接口上。

**请求层**：GET 15 秒超时 + 同路径防重入（上一轮未回就跳过本轮，不排队）；
POST 300 秒（覆盖实测 / 一键日常 / 探活）；响应乱序时只认最新一次。

**边界**：静态资源只服务同源三个文件，响应带 `nosniff` / `X-Frame-Options: DENY` /
`Referrer-Policy: no-referrer` 与 `default-src 'self'` 的 CSP。

**兼容**：`/panel/api/*` 的契约与旧面板完全一致，既有脚本无需改动；
`/admin` 与 `/admin/*` 仍作隧道内别名（公网入口层 404）。

上游入口与密钥类型见 [§9](#9-上游入口与密钥类型实测)：`api.sophnet.com/v1` 与
`www.sophnet.com/api/open-apis/v1` 是同一链路的两个门牌，三类密钥协议一致、计费口径不同。

## 4. 号池

多把 `stkp-` 密钥组成池，按状态机调度。

**选号链路**

```
候选过滤(tried / 健康 / 模型授权 / 在途未满) → 权重 → Top5 → 加权随机
```

**错误处置** —— 关键：错误不等于账号故障

| 上游响应 | 处置 | 换号 |
|---|---|---|
| `401 授权信息不正确` | 禁用账号 | 是 |
| `402` 额度不足 | 冷却到次日 04:00 | 是 |
| `403 MODEL_NOT_IN_TOKEN_PLAN` | **仅对「账号×模型」打 24h 跳过标记，账号保持健康** | 是 |
| `403` 其他 / `429` | 软冷却，指数退避（封顶可配） | 是 |
| `404` | 固定 30s 冷却 | 是 |
| `400` | 请求自身问题，不罚账号 | 否 |
| `5xx` | 熔断计数，达阈值熔断 | 是 |

**策略**：`weighted_random`（默认，权重 = 1 + 闲置补偿 × 手动倍率）、`round_robin`、
`sequential_exhaust`（用完一个再换下一个）。

**管理面**：浏览器打开 `http://127.0.0.1:8788/panel/`（七个视图：账号池 / 福利中心 /
会话池 / 账单与用量 / 套餐 / SAT 通道 / SophCode），可查看状态、增删账号、清冷却、
按模型实测、切换策略。

```bash
curl -H "Authorization: Bearer sk-sophteam" http://127.0.0.1:8788/panel/api/overview
curl -X POST -H "Authorization: Bearer sk-sophteam" -H "Content-Type: application/json" \
     -d '{"api_key":"stkp-...","label":"账号B"}' http://127.0.0.1:8788/panel/api/accounts
```

### 4.1 一键接入（onboard）

把「新账号 → 池里可用的密钥」压成一次调用。面板「账号池」右上角有入口，
接口：

```bash
curl -X POST -H "Authorization: Bearer $ADMIN" -H 'Content-Type: application/json' \
  -d '{"phone":"13800000000","code":"123456"}' \
  http://127.0.0.1:8788/panel/api/onboard
# 或已有登录态（浏览器 localStorage）
curl -X POST -H "Authorization: Bearer $ADMIN" -H 'Content-Type: application/json' \
  -d '{"access_token":"…","refresh_token":"…","label":"账号C"}' \
  http://127.0.0.1:8788/panel/api/onboard
```

三种凭据入口，效果等价（`refresh_token` 单独传时会先续期，旧值随即作废）：

| 传入 | 动作 |
|---|---|
| `phone` + `code` | `POST /api/sys/login/code`（实测请求体：`{phoneNumber, code, business:"0", secureMode:false}`；传 `phone`/`account` 会得到 20122「用户账号不能为空」） |
| `access_token` | 直接使用 |
| `refresh_token` | `POST /api/sys/login/refresh`（一次性轮换，续完由本次流程接管） |

> **发码不能由服务端代发**：`POST /api/sys/code` 要求阿里云智能验证 token
> （`verifyIntelligentCaptchaRequest.captchaVerifyParam`，空值 `400 CAPTCHA_FAIL`）。
> 用户需先在官网登录页点「获取验证码」，再把收到的 6 位码填进来；本接口只做「拿码换会话」。
>
> **多组织账号**：新账号实测会同时挂在个人团队（`orgType=individual`）与旧组织下，
> 默认自动选个人团队；若仍分不清才返回 `org_ambiguous` 要求传 `org_id`。

链路（一次跑完，约 6–8 个请求）：

```
POST /api/sys/login/code                     -> token / refreshToken（验证码登录即注册）
GET  /api/orgs/joined-org                    -> orgId
GET  /api/orgs/{orgId}/projects              -> projectId
POST /api/projects/{projectId}/apikey        -> 明文 key   ← 唯一无二次验证的明文出口
GET  /api/orgs/{orgId}/balance|token-plan/*  -> 余额 / 套餐（失败不阻断）
```

**返回**：`{ok, user, org, project, key:{api_key}, models_count, plan_keys:[{id, api_key, plan_code, revealed, account_id}], code:{access_token, refresh_token, expires_at, user_code, saved}, balance, plan, account, warnings[], errors{}}`。
密钥明文只在这里出现一次；`account` 是入池后的账号视图。

**注册分支**：验证码登录即注册；若新账号**没有任何组织**，流程会 `POST /api/orgs`
（name 默认 `sophteam-<手机尾号>`、unifiedCode 用手机号）建个人团队；**组织下没有项目**时
`POST /api/orgs/{id}/projects` 建一个（默认 `sophteam-project`）。两条都可分别用
`create_org=false` / `create_project=false` 关掉，或用 `org_name` / `project_name` 指定名字。
建成功后返回 `org_created` / `project_created` 标记。

**设置登录密码（默认开，手机号路径）**：登录后调用 `POST /api/sys/user/me/password {newPassword}`（新账号无需
oldPassword；改密才带 oldPassword）。未传 `password` 时自动生成 12 位字母+数字密码（规则 8–20 位且同时含字母和数字），
结果返回 `password_set: true` 与 `login: {account, password, generated}`，并落盘 `SOPHTEAM_LOGIN_FILE`（0600）。
注意：官网密码登录 `/api/sys/login/password` 仍要求阿里云验证码参数（同发码），纯 API 密码登录需浏览器自动化。

**邀请兑换（可选）**：`SOPHTEAM_INVITE_TOKEN`（或请求体 `invite_token`）非空时，拿到新会话后会调用
`POST https://sophteam.com/api/sophteam/v1/contact-invites/redeem {token}`（Bearer=新账号 access_token，
`X-Sophteam-Org: srv_sophteam`），结果记在 `invite.outcome`（`connected` / `already_connected`），失败只进 warnings。

**解耦边界（v0.3.44 起）**：`/panel/api/onboard` 只负责号池——登录/会话 → 组织 → 项目 →
按量 key → 入池。`plan_keys`（stkp 明文 reveal）只随结果返回、**不自动入池**；
code 凭证拆到独立接口 `POST /panel/api/code/credential {access_token, save}`；
会话导入走会话池自己的 `POST /panel/api/sessions`。

**边界**：不代收验证码（由账号主人提供，且发码有阿里云智能验证，只能官网登录页触发）；
`keys/reveal` 只在近期认证窗口内可用，窗口外 `403 SUDO_REQUIRED` 不重试、不代填密码；
`save_session=true` 才把会话导入会话池，且该账号的 refresh token 一次性轮换，导入后浏览器端不要再刷新。

## 5. 配置

| 变量 | 默认 | 说明 |
|---|---|---|
| `SOPHTEAM_UPSTREAM` | `https://www.sophnet.com/api/open-apis` | 上游网关；接受基址 / 带 `/v1` / 完整端点，启动时归一化 |
| `SOPHTEAM_PLATFORM_BASE` | `https://www.sophnet.com` | 平台业务域（福利/余额），与推理入口解耦 |
| `SOPHTEAM_API_KEYS` | 空 | 初始账号池，逗号分隔；单条可写 `key@https://api.sophnet.com` 指定入口 |
| `SOPHTEAM_LOCAL_KEY` | 空 | 环境内置的全局调用密钥；与面板新建的调用密钥并存 |
| `SOPHTEAM_KEYS_FILE` | `data/keys.json` | 面板调用密钥落盘位置（只存 sha256，0600） |
| `SOPHTEAM_ADMIN_KEY` | 空 | Code 管理接口必须配置。其余管理接口未配置时可回落至本地调用身份，两者都为空时仅限本机 |
| `SOPHTEAM_STATE_FILE` | `data/pool.json` | 号池状态落盘（冷却/熔断/模型台账） |
| `SOPHTEAM_STATE_KEY` | 空 | 32 字节密钥（base64/hex）；配了则 `api_key` 以 AES-256-GCM 密文落盘，并自动迁移旧明文。空 = 明文 + 启动告警 |
| `SOPHTEAM_STRATEGY` | `weighted_random` | 选号策略 |
| `SOPHTEAM_MAX_IN_FLIGHT` | `8` | 单账号并发上限，0 = 不限 |
| `SOPHTEAM_MAX_RETRY` | `3` | 单请求最多换几个账号 |
| `SOPHTEAM_BREAKER_THRESHOLD` | `3` | 连续 5xx 触发熔断的阈值 |
| `SOPHTEAM_SOFT_RATE` / `_MAX` | `60` / `7200` | 软冷却基数与上限（秒） |
| `SOPHTEAM_BALANCE_COOLDOWN` | `1800` | 按量密钥 402 后的冷却（秒）；订阅密钥仍对齐次日 04:00 |
| `SOPHTEAM_MODEL_BLOCK_TTL` | `86400` | 模型未开通的跳过时长（秒） |
| `SOPHTEAM_MODEL_ALLOWLIST` | 空 | 仅放行这些模型，空 = 全部透传 |
| `SOPHTEAM_MODEL_ALIASES` | 空 | 别名映射，`gmodel=GLM-5.3,fast=GLM-5.2`；非法条目自动丢弃 |
| `SOPHTEAM_REDIRECTS_FILE` | `data/redirects.json` | 面板「模型重定向」落盘位置（JSON，0600）；保存即生效，同名时覆盖静态别名 |
| `SOPHTEAM_CODE_ALLOW_LOCAL_KEY` | `false` | 启用后允许本地和面板调用身份使用 `/code/v1`，不授予 Code 管理权限 |
| `SOPHTEAM_CODE_MODEL` | `auto` | 新请求省略 `model` 时使用，支持模型显示名和引擎别名 |
| `SOPHTEAM_CODE_WORKDIR` | 进程工作目录 | 新请求未指定目录头时使用（管理员配置，不受客户端目录头约束） |
| `SOPHTEAM_CHAT_PERMISSION` | `plan` | `/code/v1` 固定权限模式；`plan` = 只读（禁写、无 Bash） |
| `SOPHTEAM_CHAT_WORKROOT` | 空 | 空时拒绝 `X-Sophteam-Workdir`，非空时显式目录须在根内（未带头沿用默认目录） |
| `SOPHTEAM_CHAT_MAX_PRICE` | `0` | 正数启用倍率上限，目录不可用时返回 503。0 表示不限价 |
| `SOPHTEAM_CHAT_RPM` | `0` | `/code/v1` 每分钟请求上限；0 = 不限 |
| `SOPHTEAM_CHAT_SESSION_TTL` | `600` | `/code/v1` 多轮会话复用池的空闲上限（秒）；超时回收并关闭引擎进程 |
| `SOPHTEAM_CHAT_SESSION_MAX` | `32` | 多轮会话池同时保留的引擎进程上限；超限按最久空闲淘汰 |
| `SOPHTEAM_CODE_CONTEXT_WINDOW` | `1000000` | 引擎 `--context-window`（200000 / 400000 / 1000000，0 = 不下发）；不匹配模型档位时回退模型默认窗口（`efficient` 只有 200000） |
| `SOPHTEAM_CODE_MAX_OUTPUT_TOKENS` | `32000` | 单轮输出偏好（`auto` 例外），经 `--settings` 的 `model.preferences.<别名>.maxTokens` 下发（实测 `--max-output-tokens` 是死参数）；撞顶自动续写 ≤2 次后报错；0 = 不下发 |
| `SOPHTEAM_ERROR_FORMAT` | `legacy` | `legacy` 透传上游错误体；`openai` 收敛为四键信封 |
| `SOPHTEAM_REQLOG_SIZE` | `2000` | 请求明细保留条数（内存环形缓冲，不落盘） |
| `SOPHTEAM_CACHE_TTL` | `0` | 非流式响应缓存秒数；0 = 关闭 |
| `SOPHTEAM_CACHE_SIZE` | `500` | 缓存条目上限 |
| `SOPHTEAM_HOST` / `SOPHTEAM_PORT` | `127.0.0.1` / `8788` | 监听地址 |
| `SOPHTEAM_TIMEOUT` | `600` | 上游超时（秒） |
| `SOPHTEAM_SESSION_TOKEN` / `_REFRESH_TOKEN` | 空 | Web 会话凭证（福利 / 余额 / 用量共用）；也可在面板填写 |
| `SOPHTEAM_WELFARE_STATE` | `data/welfare.json` | 福利状态 + 轮换后的 token（0600） |
| `SOPHTEAM_WELFARE_AUTO` | `true` | 自动签到 + 自动领取已完成奖励 |
| `SOPHTEAM_WELFARE_CHECKIN_HOUR` | `9` | 每日例行整点（本地时区，0-23） |
| `SOPHTEAM_WELFARE_CLAIM_MINUTES` | `30` | 自动领取间隔（分钟） |
| `SOPHTEAM_WELFARE_MODEL` | `GLM-5.2` | 交互会话使用的模型 |
| `SOPHTEAM_TEAM_BASE` | `https://sophteam.sophnet.com` | 团队域（会话池 / 增长域）；与平台域解耦 |
| `SOPHTEAM_SESSIONS_FILE` | `data/sessions.json` | 额外导入的会话落盘（0600），不含福利主会话 |

### 5.4.1 模型状态与别名

`/v1/models` 逐条标注实测状态，让客户端不必靠 403 试错：

```json
{"data":[
  {"id":"GLM-5.2","object":"model","_status":"available"},
  {"id":"Kimi-K3","object":"model","_status":"blocked"},
  {"id":"qwen4-max","object":"model","_status":"unknown"},
  {"id":"fast","object":"model","_alias_of":"GLM-5.2","_status":"available"}
]}
```

| `_status` | 含义 |
|---|---|
| `available` | 至少一个启用账号成功调过，且不在屏蔽期 |
| `blocked` | 见过的账号全部被 403 屏蔽（不在套餐内） |
| `unknown` | 没有任何账号试过 |

单账号同时有成功记录与未过期屏蔽时取 `blocked`，与选号逻辑一致；多账号时只要有一个可用即 `available`。

**别名**：配 `SOPHTEAM_MODEL_ALIASES` 后，别名会作为虚拟模型出现在列表里（带 `_alias_of`），
请求里的 `model` 会在转发前换成真实模型名——选号、白名单校验、上游请求都用真名。
写坏的条目（缺 `=`、空键值）自动丢弃，不会让整份配置失效。

**模型重定向（账号池 → 模型授权矩阵下方，热更新）**：面板账号池视图底部的「模型重定向」卡片维护一组 `客户端模型名 → 上游模型 id`
（`GET/PUT /panel/api/redirects`），保存在 `SOPHTEAM_REDIRECTS_FILE`（默认 `data/redirects.json`，
0600），**保存后下一个 `/v1` 请求立即生效，不需要重启**：

- 左边是客户端调用时写的名字，右边是上游 `/v1` 接受的真实 id；右侧输入框带上游模型目录下拉
  （从号池取一个账号实时拉 `/v1/models`，失败不影响保存，可手填）；
- 重定向名作为虚拟模型出现在 `/v1/models`（带 `_alias_of` 与按目标计算的 `_status`）；
  若重定向名与上游真实模型同名，虚拟条目接管该 id，上游原条目不再重复输出；
- 旧 `SOPHTEAM_MODEL_ALIASES` 仍生效；两边同名时**以面板重定向为准**；
- 校验（不通过整次保存被拒，旧规则保持不变）：左右必填、不含空白字符、左边不重复、
  左右不同、不允许链式/环状（右边不能再是另一条规则的左边，须直接填最终上游 id）、最多 500 条；
- 白名单 `SOPHTEAM_MODEL_ALLOWLIST` 非空时，重定向目标必须在白名单内：保存时 400 拒绝，
  请求时也会按真名再校验一次（白名单外 403）。

## 5.5 福利中心

`/panel/` 面板第二个页签，覆盖 `sophnet.com/organization/welfare` 的全部能力。
用的是 **Web 会话 JWT**（`/api/sys/*`），与推理用的 `stkp-` 密钥是两套凭证。

**三块能力**

| 能力 | 实现 |
|---|---|
| 签到 | `POST /sys/checkin/do`，幂等（422「今日已签到」按成功处理）；每日 100K，连续 3 天再 +100K |
| 每日任务 | 3/10/30 分钟 bot 交互（+30K/+150K/+600K）、充值 ¥100（+7,000K）；进度来自上游，达标后**平台自动到账**，`/claim` 是兜底 |
| 邀请 | 邀请码 / 链接 / 统计 / 受邀请人列表；绑定需显式 `confirm` |

**交互会话的记账不变式** —— 这段是刻意设计成「无法虚报」的：

1. 每 15 秒先发起一次**真实** `chat/completions`（走号池，真实计费）；
2. 只有该次调用成功，才把这段墙钟计入可上报时长；
3. 调用失败时把游标推到当前时刻，失败区间**永久作废**；
4. 游标只按服务端 `accepted` 秒数推进，因此 `已上报 ≤ 启动至今真实秒数` 恒成立。

也就是说：想拿 30 分钟的 600K 奖励，就得真的持续交互 30 分钟。
服务端对 `interact/report` 有 10 秒频率限制与 7200 秒/日上限，两者都在服务端二次裁剪。

**不做的事**（边界）：不伪造上报秒数、不伪造充值（充值任务只负责检测完成并领取）、
不跨账号绑码或刷邀请。

## 5.6 会话池与增长域

面板第四个页签「会话」。它管的是**额外导入的 Web 会话**，与福利中心的主会话并行但**不共享续期**。

**四态判活**（`GET /api/user`，零成本）

| 态 | 判据 | 处置 |
|---|---|---|
| `valid` | `status=ok` 且 `user_id` 存在 | 正常 |
| `invalid` | 401 / `auth_required` | 摘号或重登 |
| `blocked` | 403 / 412 / 429 | **只退避，不许摘号**（风控不是失效） |
| `error` | 网络错误、5xx、断言未命中 | 重试；断言未命中可能是协议变了 |

**两条硬约束**

1. **refresh token 一次性轮换**：若会话池里的 token 与福利中心主会话相同，`/refresh` 直接 409。
   两边各自续期会互相作废——这不是保守，是唯一正确的做法。
2. **导入幂等**：按 `sha256(token)[:12]` 指纹去重，重复导入不产生任何上游调用。

**增长域（链式邀请）的实测口径**

| 项 | 值 |
|---|---|
| 邀请人 / 被邀请人 | 各 30 元赠送金 |
| 老用户欢迎金 | 20 元（一生一次） |
| KOL 渠道被邀请人 | 50 元 |
| 领取窗口 | `claim_until`（实测 7 天） |
| 防刷闸门 | 手机号摘要去重（`phone_reused`）、不能邀自己（`self_invite`）、邮箱账号不发（`email_account`）、虚拟号段拒（20123） |

两套邀请码**不互通**：福利域（`/api/sys/user/invite/code`）与增长域（`/growth/me`）各发各的码，
把福利码拼进 `?invite=` 链接会被判 `growth_code_not_found`。详见 [`recon/GROWTH-INVITE.md`](recon/GROWTH-INVITE.md)。

**不做的事**：批量注册、代收验证码、跨会话自动绑码。链的长度只能等于真实手机号数量。

## 5.7 SAT 通道（设备授权 + 租约）

用途：不依赖桌面客户端取得 SophCode 的运行时凭证。链路与官方 headless CLI 一致：

```
POST /api/open-apis/sophcode-cli/auth/device        -> device_code + user_code（匿名可调）
   浏览器打开 https://sophnet.com/sophcode/authorize.html?user_code=XXXX 确认
POST /api/open-apis/sophcode-cli/auth/device/token  -> access_token / refresh_token
POST /api/open-apis/sophcode-cli/auth/refresh       -> 轮换（一次性，只有本服务持有）
POST /api/open-apis/sophcode-cli/runtime/leases     -> leaseId / leaseEpoch（实测 5 分钟）
POST .../runtime/leases/{id}/qoder-token            -> SAT（实测 10 分钟、约 1KB）
```

授权页的真实路径是 `/sophcode/authorize.html`；`/authorize.html` 只是 SPA 兜底页。

**实测边界（重要）**

| 探测 | 结果 | 含义 |
|---|---|---|
| SAT → `SophNet /v1/chat/completions` | `401 授权信息不正确` | **SAT 不是网关 Bearer** |
| SAT → `api3.qoder.sh/.../agent_chat_generation` | 200（业务错误而非 401） | SAT 属于 **Qoder Agent** |
| `POST .../relay-token` | `404 资源不存在` | 中继凭证未开通 |
| `GET .../runtime/capabilities` | features 无 `relay_credential` | 同上，后端未启用 |

因此 `/sat/v1/*` **默认关闭**，返回 501 `sat_not_gateway_credential`；
只有确认后端开通中继凭证后，才设 `SOPHTEAM_SAT_RELAY_PROXY=true` 启用实验转发。

结论：`SOPHTEAM_CODE` 的 100 元额度只能在官方客户端的 SophCode / Qoder Agent 里消耗，
**不能转换成 OpenAI 兼容的 `/v1` 调用**。要 `/v1`，只能走 `stkp-` 套餐或按量充值。

## 5.8 Sophcode 客户端（编码代理）

把官方的 SophCode 引擎（`sophcode-engine`，本质是 qodercli）包成本地客户端：
网页在 `/code`，接口在 `*/code/*`。**这条链路消耗 `SOPHTEAM_CODE` 额度（100 元赠金），
不需要充值，也不需要 stkp 密钥**——与客户端「Sophcode」页签同源。

**协议要点**（全部实测，非推测）

| 环节 | 做法 |
|---|---|
| 凭证 | `sat.Service` 设备授权 → 租约 → SAT；引擎认的是服务账号 key |
| 注入 | `QODER_SDK_AUTH_PAYLOAD_FILE` 指向 `{"type":"serviceAccount","serviceAccountTokenProvider":"host"}` |
| 取 token | 引擎发 `control_request{subtype:"fetch_service_account_token"}`，本服务回 `control_response{token,expires_at}` |
| 握手 | 必须先发 `control_request{request:"initialize"}`，成功后才能发用户消息，否则 `initialize_required` |
| 收尾 | 收到 `result` 事件即关 stdin，引擎才会退出（否则会话挂起） |

**接口**

```bash
# 状态 / 跑任务（SSE 逐行转发引擎事件）
curl -H "Authorization: Bearer $ADMIN" http://127.0.0.1:8788/panel/api/code/status
curl -N -X POST -H "Authorization: Bearer $ADMIN" -H 'Content-Type: application/json' \
     -d '{"prompt":"只读：说明这个仓库做什么","permission_mode":"dont_ask"}' \
     http://127.0.0.1:8788/panel/api/code/run

# 网页客户端
open http://127.0.0.1:8788/code
```

**模型目录**：`GET */code/models` 用一次 initialize 握手取 `available_models_update`，
不发用户消息、不消耗额度，返回 20 个模型（实测）：

**入口以真实模型名为主键**，客户端直接写 `GLM-5.3` / `Qwen4-Max` 即可，不必记别名。
别名（`gmodel` 等）仍兼容，**且大小写不敏感**（`glm-5.3` / `Glm-5.3` 都能路由）。
`/code/v1/models` 的 `id` 优先使用显示名，显示名为空时使用别名。目录响应仅含标准字段。

| 入口模型名 | 引擎别名 | 倍率 | 实测延迟 |
|---|---|---|---|
| `Auto` ★ | `auto` | 0.3 | 4.7s |
| `Ultimate` / `Fast` / `Efficient` | `ultimate` / `fast` / `efficient` | 2 / 0.6 / 0.1 | 9.4s / 5.0s / 6.1s |
| `GLM-5.4` / `GLM-5.3` / `GLM-5.3-Flash` | `gmodel_latest` / `gmodel` / `gfmodel` | 0.8 / 0.8 / 0.1 | 4.7s / 6.6s / 15.5s |
| `DeepSeek-V4-Pro` / `DeepSeek-Flash` | `dmodel` / `dfmodel` | 0.5 / 0.1 | 14.8s / 9.0s |
| `Qwen4-Max` / `Qwen3.8-Max` / `Qwen3.8-Flash` | `qmodel_latest` / `qmodel_38max` / `qfmodel` | 0.4 / 0.2 / 0.04 | 36.3s / 10.4s / 5.8s |
| `Kimi-K3.1-Pro` / `Kimi-K2.8-Preview` | `kmodel_latest` / `kmodel` | 1 / 0.8 | 11.1s / 9.2s |
| `MiniMax-M4` / `MiniMax-M3.1-Flash` | `mmodel_latest` / `mmodel` | 0.2 / 0.1 | 5.2s / 8.7s |
| `Sonus` / `Cantus` | `smodel` / `cmodel` | 8 / 4 | 未测（倍率过高） |
| `Step-5` / `MiMo-V2.6-Pro` | `jmodel` / `xmodel` | 0.3 / 0.1 | 4.6s / 7.4s |

共 **20 个**（cli 1.1.71 实测，18 个已跑通）。延迟是单次短请求的端到端时间，含引擎
启动与思考阶段，仅供量级参考。`Auto` / `Ultimate` / `Fast` / `Efficient` 是抽象档位，
由引擎自选底层模型，响应里不会暴露具体是哪个。

**`performance` 与 `qmodel` 在本版 cli 已不存在**：传了返回
`404 not_found`（1.5ms 内快速拒绝，不是上游超时）。旧文档列过这两个别名，已移除。

传 `-m` 时用**别名**（如 `gmodel`），不是显示名；显示名会 500。
实测：`auto` 2 轮 7.6s / 0.29 credits；`gmodel`（GLM-5.3）1 轮 5.6s / 1.91 credits。

**注意**：引擎带文件写入与命令执行工具，`permission_mode` 默认 `dont_ask`（自动放行）。
只做问答时请在 prompt 里显式要求只读，或把权限模式改成更保守的值。

**上下文窗口与最大输出**：

- 窗口：两条生成路径默认下发 `--context-window 1000000`（`SOPHTEAM_CODE_CONTEXT_WINDOW`，0 = 不下发）。
  引擎只接受模型目录 `availableContextWindows` 列出的档位（200K / 400K / 1M），不匹配时**静默回退**
  模型默认窗口（= 目录 `maxInputTokens`，如 180K 档模型回退 180K）；`efficient` 只有 200K 档位，是唯一
  拿不到 1M 的模型。实测 180K 档模型在 1M 配置下上游照常放行 250K–400K 输入（非硬上限）。
- 输出：默认单轮上限 32000（目录 `maxOutputTokens`），经 `--settings` 内联 JSON
  `{"model":{"preferences":{"<别名>":{"maxTokens":N}, ...}}}` 下发（`SOPHTEAM_CODE_MAX_OUTPUT_TOKENS`，0 = 不下发）。
  **引擎 1.1.71 的 `--max-output-tokens` CLI flag 是死参数**（只挂了主循环不读的
  `generateContentConfig.maxOutputTokens`，实测传 8/16/32/100 均不截断），已不再使用。
  偏好按**具体模型别名**逐一枚举（`internal/code` 的 `outputLimitAliases`），抽象路由别名 `auto` 不认该偏好。
  撞顶（`stop_reason=max_tokens`）时引擎自动续写最多 2 次（`num_turns≤3`，输出/输入/缓存计数累加）；
  3 轮仍未写完返回 `is_error=true`，普通流式返回 `stream_interrupted`，非流式和工具路径通常返回 `invalid_upstream_response`。实测 `mmodel` 设 `maxTokens=64000`
  时单轮输出 42,460 token 放行、`num_turns=1`（上游不强制 32K 上限）。
- `/code/v1` 的 `usage` 来自引擎真实计数（见 5.9 `usage` 段）；`context_usage_ratio` 的分母即这里的生效窗口
  （映射见 `internal/code/windows.go`）。

## 5.9 OpenAI 兼容前门（Sophcode → Chat Completions）

把编码代理投影成标准 Chat Completions，OpenAI SDK 只改 `base_url` 即可：

```python
client = OpenAI(base_url="http://127.0.0.1:8788/code/v1", api_key="<ADMIN_KEY>")
client.chat.completions.create(model="auto", messages=[{"role":"user","content":"你好"}])
```

| 方法 | 路径 |
|---|---|
| POST | `/code/v1/chat/completions`（同时注册 `/chat/completions`） |
| GET | `/code/v1/models` |

**投影规则**

| 输入 | 处理 |
|---|---|
| system/developer | 前置「系统指令：…」 |
| `model` | 新会话省略时取 `SOPHTEAM_CODE_MODEL`，仍为空才使用 `auto`。解析别名后检查倍率，响应和日志保留入口名称 |
| user / assistant | 依次拼成「用户：…」「助手：…」。普通和工具新会话均支持最后一条 user 消息中的 `image_url` |
| `thinking` / `reasoning_effort` | `disabled`（含 `reasoning_effort:"none"`）清除思考预算和强度，其他模式的正预算上限为 128000；模型不支持关闭思考时静默忽略（见 5.9 思考参数兜底） |
| tool / function | 折叠成「（工具返回：…）」；`tool_call_id` 命中挂起会话时改走 MCP 回填（见 5.10） |
| `tools` / `functions` | 注册成内嵌 MCP server，由客户端执行，见 5.10 |
| `tool_choice: "none"` | 仅字符串 `"none"` 关闭新会话的客户端工具，函数名为 `none` 的对象不受影响 |
| `tool_choice` 其它取值 | 全量注册；引擎不保证一定调用，语义弱于 OpenAI |
| `n>1` | `400 unsupported_parameter` |
| `temperature` / `top_p` | 普通和工具请求均忽略，仅在服务端 `ignored_params` 日志中记录，不加响应头 |
| `max_tokens` / `max_completion_tokens` / `stop` | 优先采用正的 `max_tokens`，其次为正的 `max_completion_tokens`，两者均不为正时不限长。网关按每 token 2 个字符裁剪，停止词取正文中最早命中位置，正文截断返回 `length`。不裁剪 `reasoning_content` |

**错误契约**：只回四键信封，不回显上游文本、request id、URL 或异常字符串。

```json
{"error":{"message":"The request is invalid. Check the request parameters.",
          "type":"invalid_request_error","param":null,"code":"invalid_request"}}
```

| 情形 | HTTP / code |
|---|---|
| 本地密钥错误 | 401 `authentication_error/invalid_api_key` |
| 未知模型 | 404 `not_found_error/not_found` |
| 末尾网关调用 ID 已过期或已消费、混合回填、身份或模型不符 | 400 `invalid_request_error/invalid_request` |
| 工作目录不符合策略或与会话不符 | 400 `invalid_request_error/workdir_denied` |
| 模型超限 / 启用限价且目录不可用 | 403 `model_price_exceeded` / 503 `service_unavailable` |
| `n>1` 等不支持参数 | 400 `invalid_request_error/unsupported_parameter` |
| 引擎安全拒答（406） | 400 `invalid_request_error/content_filter` |
| 流缺终态 / 引擎异常 | 502 `api_error/stream_interrupted` 或 `invalid_upstream_response` |
| 引擎超时 | 504 `timeout_error/upstream_timeout` |

**流式输出**按正文顺序发送。普通流式请求保留最长停止词长度减一的尾部字符，支持跨块匹配。
命中后不发送停止词及后续正文，仍读取引擎终态来结算全量费用。网关裁剪不会减少生成成本。
成功收尾顺序统一为 `finish_reason` → 独立 `usage` 块（`choices: []`）→ `[DONE]`。
缺少终态时发送公开错误和 `[DONE]`，不伪造 `stop`。工具协商路径按轮缓冲，见 5.10。
引擎在上游拒绝、空响应等错误时会先发一条 synthetic assistant 通知（如
`The model service rejected this request. …`）再跟 `is_error` 的 `result`；该通知不是模型正文，
网关不把它当 `content` 下发（否则流式会先吐错误文案再报 `stream_interrupted`）。

**思考参数兜底**：线上逐别名探测显示 `--thinking disabled` 会被部分模型的上游拒绝
（`mmodel` MiniMax-M3.1-Flash、`mmodel_latest` MiniMax-M4、`gmodel_latest` GLM-5.4、`smodel` Sonus、`cmodel` Cantus：
result `is_error=true`、`error_code=500`、`The model service rejected this request.`，0 次推理、0 credits）。
网关对 `thinking=disabled`（或 `reasoning_effort:"none"`）的处理是**静默成功**：已知不支持的别名直接不下发
`--thinking disabled`，按模型默认思考执行并返回正常 200；未列出的别名首次被上游拒绝时自动去掉思考参数
重试一次（拒绝那次 0 credits）并记住该模型，对客户端透明（无错误帧、无错误文案）。
`thinking=auto/adaptive/enabled` 与 `--thinking-budget` / `--reasoning-effort` 原样下发。

**模型特殊 token 清洗**：MiniMax 模型在只读 `plan` 模式下偶尔把 chat template 的特殊 token
与工具调用载荷当正文吐出（观测到 `]<]minimax[>[<tool_call>\n</mm:think>正文…`、
`<invoke name="functions.Bash">{"command":"pwd…"}`、`to=functions.Write code: {"path":…,"content":…}`）。
网关在流式 / 非流式 / 工具协商路径输出前统一清洗：

- 剥离命名空间标记 `]<]minimax[>[`、`<tool_call>` / `<invoke>` / `<content>` / `<file_path>` /
  `<plan>` / `<question>` / `<step>` / `<mm:think>` 等 XML 标签及 `plan>`、`invoke name="…">`、
  ` name:ExitPlanMode`、`to=functions.X code`、尾部 `]<]` 等畸形残片，保留标记之间的正文；
- Write 类调用的 JSON（`content` + `path`/`file_path`/`filePath`，或 `name: Write` + `arguments.content`）
  **抽取 `content` 作为正文**；`<step>…<tool_name>Write</tool_name><parameters><path>…</path>正文` 剔除元数据后保留正文；
- Bash / Read / RunCode / AskUserQuestion / ExitPlanMode 等工具载荷整段丢弃，不泄漏命令、容器路径或内部理由；
- **整段都是不可恢复的泄漏**（清洗后为空、只剩符号，或残留模板/英文思维链碎片）时，非流式返回
  `502 invalid_upstream_response`，流式发送流内错误帧 `stream_interrupted` + `[DONE]`（不伪造 `stop`），
  工具协商路径同样返回 502；请求日志仍照常记录引擎真实 tokens 与 credits。

只有整段文本出现过触发标记（ns_token、`mm:think` 标签、明确的工具调用语法）才进入清洗；
正常讨论 `<tool_call>` 字样、数学比较或普通 JSON 的文本原样返回。

**无工具声明**：禁用内置工具（`SOPHTEAM_CODE_DISABLE_TOOLS=1` 或请求级 `DisableTools`）时，
系统提示末尾追加工具边界声明：无客户端工具时是「当前会话没有任何可用工具，不要调用工具、不要写计划文件……」
（A/B 实测 8 个计划类诱导 prompt，MiniMax-M3.1-Flash：不声明时 4/8 出现模板/工具调用泄漏，声明后 0/8）；
请求带客户端 `tools`（MCP）时改为「当前会话没有内置工具……只可使用本次会话已声明的客户端工具，
需要时直接调用……」。`--tools ""` 只禁内置工具、不禁 MCP 工具，若对带 `tools` 的请求仍说「没有任何可用工具」，
模型会在系统提示与工具列表之间矛盾并随机放弃 `tool_calls`（实测 MiniMax-M4 2/8 退化为纯文本拒答）。
有自定义 `--system-prompt` 时拼接进同一参数，否则用 `--append-system-prompt` 追加到引擎默认人设后。

**usage**：本服务给引擎注入 `QODER_EXPOSE_TOKEN_USAGE=1`（`engineEnv` 强制，引擎默认会把 token
计数清零），`result.usage` / `modelUsage` 上报真实计数，`usage` 直接用真值：

```json
"usage": {"prompt_tokens": 1279, "completion_tokens": 151, "total_tokens": 1430,
          "prompt_tokens_details": {"cached_tokens": 384}}
```

| 字段 | 口径（实测 qodercli 1.1.71） |
|---|---|
| `prompt_tokens` | `input_tokens`，**已包含**缓存命中的部分（OpenAI 口径） |
| `prompt_tokens_details.cached_tokens` | `cache_read_input_tokens`（仅 >0 时带此键；它是 `prompt_tokens` 的子集，计费打折） |
| `completion_tokens` | `output_tokens`（含思考 token） |
| 多轮自动续写 | 三个计数是**各轮累加之和**（如首轮 32K 撞顶 + 续写轮）；`context_usage_ratio` 只反映**末轮**上下文占比 |
| 客户端工具调用（5.10） | `result.usage` 同样是会话累计值；续跑轮由网关减去前序轮次，**按 HTTP 请求下发增量** |
| 多轮会话复用（见下） | `input_tokens` / `output_tokens` / `cache_read_input_tokens` 是当轮上下文真值；`total_credits` 按会话累计，请求日志只记本轮增量 |

**多轮会话复用（prompt cache 落地）**：普通请求（无客户端 `tools`，含带 `thinking`/`reasoning_effort` 参数的请求）
进入长驻引擎会话池。客户端仍按 OpenAI 无状态协议回放完整 `messages`；网关对消息列表做链式前缀哈希，
只有本次请求是上一轮历史的严格延续（追加 `user`，或 `assistant`+`user`，且回放的 assistant 正文与上一轮
下发一致）时，才把新增的尾部 user 消息发给同一引擎进程继续生成——引擎上下文前缀不变，上游 prompt cache
才能稳定命中。实测 `Qwen3.8-Flash` 新建会话连续两次发同一份 10k token 提示 `cached_tokens=0`；
同一会话第 2 轮 `cached_tokens=6669/6735`（≈99%，流式 `6670/6739`），第 3 轮继续命中，请求日志 credits
由 0.1204 降到 0.0122（约 10% 缓存价）。

- 会话按 调用方身份 `owner` + 模型别名 + 工作目录 + 引擎参数 隔离，任一不同不会复用；
- `max_tokens`/`stop` 截断、异常/断连轮次不保留会话（引擎内部输出与客户端所见不一致）；
- 空闲 `SOPHTEAM_CHAT_SESSION_TTL` 秒或超过 `SOPHTEAM_CHAT_SESSION_MAX` 个进程时后台关闭旧会话；
- 带 `thinking` / `reasoning_effort` / `thinking_budget` 的请求同样进入会话池，思考参数并入会话签名；
  若上游拒绝该思考参数（如未学习的模型不支持 `thinking=disabled`），网关丢弃拒绝终态、关闭旧会话、
  记住该模型并去掉思考参数重建会话静默重试一次（客户端可见结果与一次性路径一致）；
- 带客户端 `tools` 的协商路径仍按 5.10 的挂起会话管理（一次工具循环内的续跑轮本来就在同一会话内命中缓存）；
- 生效状态见 `/healthz.chat_sessions`（`sessions` / `indexed` / `max` / `ttl_seconds`）。

网关优先使用 `modelUsage` 的有效计数，缺失或全零时检查顶层 `usage`。
输入、输出分别补估。输入取 `context_usage_ratio × 生效窗口`，输出按字符折算
（CJK 2 字/token，其余 4 字/token），缓存读取是输入的子集，不重复相加。

请求日志 `/panel/api/requests` 记录未经裁剪的引擎用量、缓存命中 `cached_tokens`（prompt_tokens 的子集）和
`credits`，缺少真值时按完整正文补估。面板「请求日志」页展示逐条「缓存命中」列（命中 token + 占输入比例）
与累计「缓存命中 tokens · 命中率」卡片；`/code` 池页的「最近 Code 调用」也在 Token 列下方显示缓存命中。
`/v1` 号池非流式调用同样解析上游 `prompt_tokens_details.cached_tokens` / `cache_read_input_tokens` 写入该字段。
客户端正文截断时，`completion_tokens` 取原计数与实际下发内容估算值的较小者，`total_tokens` 同步重算。
SSE 已写出 HTTP 200 后发生中断，日志会记为 502 和 `stream_interrupted`，计入失败统计。

## 5.9.1 安全边界（生产必读）

`/code/v1` 是公网可写的推理口，而引擎自带 Bash / Write / Edit。三项约束缺一不可：

| 约束 | 默认 | 作用 |
|---|---|---|
| `SOPHTEAM_CODE_ALLOW_LOCAL_KEY` | `false` | 默认仅接受显式管理身份，启用后推理口也接受本地和面板调用身份。`/panel/api/code/*` 与 `/admin/code/*` 始终要求管理身份，不回落到本地调用身份或回环地址 |
| `SOPHTEAM_CHAT_PERMISSION` | `plan` | 只读投影。实测 `plan` 下引擎禁写文件、不暴露 Bash；`default` 仍可执行命令 |
| `SOPHTEAM_CHAT_WORKROOT` | 空 | 空 = 拒绝任何 `X-Sophteam-Workdir` 头；非空时必须是解析软链后仍在根内的目录 |
| `SOPHTEAM_STATE_KEY` | 空 | 32 字节密钥，配了之后 `pool.json` 只存 `api_key_enc`（AES-256-GCM） |

为什么必须同时限制：容器里 `/app/data` 是唯一可写挂载，`pool.json` 存着上游密钥。
若放开工作目录且用 `dont_ask`，任何持推理密钥的调用方都能让 agent 在该目录执行
`grep`/`cat` 把密钥读进回复。实测过一次，返回体里直接带出了命中的行数。

配套措施：

- 新会话和回填都检查模型倍率。`SOPHTEAM_CHAT_MAX_PRICE` 为正时，目录不可用返回 503，超限返回 403。未启用限价时，目录故障仍允许引擎尝试生成。
- 外链图片由网关下载。每次连接和重定向均检查目标，拒绝私网、回环、链路本地及元数据地址，按已校验 IP 拨号。非 `image/*`、超限或下载失败的图片会跳过。
- `SOPHTEAM_CHAT_RPM` 按分钟限流；
- 引擎自执行工具**失败**时结果固定为「（工具执行失败，错误详情已省略）」，不回显容器路径与命令。
- `/v1` 切 `SOPHTEAM_ERROR_FORMAT=openai` 可把上游错误体收敛为四键信封（默认透传）。

**tool_calls（引擎自执行）**：引擎自己的 `tool_use` 映射为标准 `tool_calls`
（id / name / arguments），`tool_result` 通过扩展字段 `delta.tool_result` 下发；
非流式只列出调用。这类工具由引擎自行执行，
`finish_reason` 仍是 `stop`。

**tool_calls（客户端执行）**：请求里带 `tools` 时走协商路径，`finish_reason` 为
`tool_calls`，工具由客户端执行后回填——见下一节。

`/code` 页面已切到这条通道（`/code/v1/chat/completions` + `stream:true`），
多轮上下文由前端维护；工作目录经 `X-Sophteam-Workdir` 头传递，
仅配置 `SOPHTEAM_CHAT_WORKROOT` 时允许指定。显式目录须为解析软链后仍在根内的现有目录，
空值、重复的目录头或普通文件均返回 400 `workdir_denied`。未带目录头时沿用管理员配置的默认工作目录
（`SOPHTEAM_CODE_WORKDIR`，客户端不可影响，不受根目录约束）。回填未带头时沿用会话目录，带头时必须解析到同一目录。

## 5.10 客户端工具调用（MCP 协商）

`tools` 不再是拒绝项：它会被注册成引擎的**内嵌 MCP server**，由模型决定调用、
客户端负责执行。与 5.9 里「引擎自执行」的区别是**谁执行工具**。

**两轮往返**

```
第 1 轮  POST /code/v1/chat/completions  {tools:[...], messages:[...]}
         ← finish_reason:"tool_calls"
           message.tool_calls:[{id, type:"function", function:{name, arguments}}]

客户端执行工具

第 2 轮  POST /code/v1/chat/completions  {messages:[..., {role:"tool", tool_call_id, content}]}
         ← finish_reason:"stop"，最终回答
```

回填使用与首轮相同的调用身份。省略 `model` 时沿用首轮模型，显式切换模型返回 400。
同一模型可用显示名或别名，响应始终回显首轮名称，限价和用量窗口均按首轮引擎别名计算。
回填忽略新传的 `tools`、`functions`、`tool_choice`、`thinking` 和 `reasoning_effort`，沿用已启动进程的设置。
首轮和回填都可指定本次响应的截断参数。工具流式按轮收集后输出，
调用轮和最终回答均按 `finish_reason` → `usage` → `[DONE]` 收尾。

**用量、截断与思考口径**（与普通路径对齐）

- 挂起轮没有 `result`，网关按 assistant 消息 ID 排除已交付轮的重复事件，使用本轮最后一条有效 `message.usage` 快照。
  仅有 ratio 或 credits 时也保留。收集调用后最多再等 1.5 秒，缺少输出真值时用完整正文、函数名及参数估算。
- 每次真实推理将未裁剪的计数（缺失侧含估算）记入 `prior`。最终 `result` 的累计真值扣除 `prior`，
  负差钳到 0。估算误差和客户端截断会使响应之和偏离引擎总量，已发送的响应不会追溯改写。
- `max_tokens` / `max_completion_tokens` / `stop` 在工具路径同样生效：截断时
  `finish_reason:"length"`，`completion_tokens` 钳制到截断后实际下发内容（正文 + 工具调用参数）
  的估算；`tool_calls` 响应里的前导文本会被截断，但 `finish_reason` 保持 `tool_calls`
  （调用完整可执行，否则挂起会话无法续跑）。
- `reasoning_content` 与普通路径一致：流式在 `content` 之前下发，非流式放 `message.reasoning_content`。
- **并行工具调用**（一条 assistant 消息含多个 `tool_use`）：引擎按顺序逐个交付——上一个回填后才发
  下一个 control_request，且整条消息的 `message.usage` 只报一次。网关按 OpenAI 客户端的循环语义逐轮返回
  `tool_calls`：承载首个调用的响应 `usage` 含整条消息的用量，之后只交付剩余调用的响应**无新推理**，
  `usage` 为 0，不再等待额外的用量事件。
- 一批并行调用可一次回填或分批回填。网关串行处理同一会话，先验证整批 ID，拒绝时不消费任何调用。
  部分回填会返回尚未完成的原调用及其 ID（`usage` 为 0），客户端应按 ID 去重，收齐后再继续推理。
- `RunSession` 与 `Stream` 共用 `--system-prompt`（`SOPHTEAM_CODE_SYSTEM_PROMPT`）与
  `--tools ""`（`SOPHTEAM_CODE_DISABLE_TOOLS`；禁用工具时系统提示会追加无工具声明，见 5.9），
  以及 `--context-window` / 输出上限 `--settings`。
  实测同一工具 prompt 的 `prompt_tokens` 从 ~22K 降到 ~1.5K，MCP 工具调用不受 `--tools ""` 影响。

**实现要点**

- 仅接受 `function` 类型，旧版平铺定义可省略类型。`parameters` 须为 JSON 对象，省略时补空对象 schema。
- 两条路径均在进程启动后等待 initialize 成功，25 秒未完成则终止进程。
- 工具名在引擎侧是 `mcp__<server>__<tool>`，启动时必须显式
  `--allowed-tools`，否则 `dont_ask` 模式下会被判「需要审批但无法弹窗」而拒绝。
- 每个挂起会话保留一个引擎进程。网关为每次调用生成独立随机 `tool_call_id`，内部映射到原始 MCP ID，
  会话只保存调用凭据的摘要用于校验归属。共用同一凭据的客户端视为同一身份。
- 挂起或成功部分回填后重新计时，闲置 10 分钟即失效。后台每分钟清理过期索引，同一会话只关闭一次。
  进程总超时仍然生效。

**脏历史自愈**

先按 ID 配对历史中的调用与结果，已闭环的调用不再标记为缺失结果。

| 形态 | 处置 |
|---|---|
| 无有效回填的外部孤儿结果 | 折叠成「（工具返回：…）」作为用户消息继续对话 |
| 未闭环调用（有 `tool_calls` 无结果） | 写进助手文本「（曾调用：name(args)，结果未回传）」，避免模型重复调用 |
| 末尾重复提交同一个有效 `tool_call_id` | 本次只取最先出现的结果，忽略后续重复项 |
| 有效回填混入孤儿、无效 ID 或其他会话的结果 | 整批返回 400，不向运行中的引擎写入任何结果 |

**限制**

- 不支持 `tool_choice` 强制调用某个函数：注册后由模型自行决定。
- 工具新会话支持用户图片，工具结果仍以文本回填。
- 请求末尾重放已消费或已过期的网关调用 ID 会返回 400。

## 6. 行为约定

- **错误透传**：上游非 2xx 原样返回（状态码、body、`request_id`），不改写。
- **失败换号**：按错误分类决定是否换号；`400` 这类请求自身的问题不消耗账号。
- **模型台账前置**：对已知无权限的模型，选号阶段直接跳过，返回 `503 pool_exhausted`，
  不再把注定 403 的请求发到上游。
- **流式**：`text/event-stream` 逐块转发并即时 flush；在途槽位在流结束后释放。
- **持久化**：每 15 秒落盘一次，收到 SIGTERM 时强写；重启后恢复冷却与模型台账。
- **自检**：`go test ./...`（号池、会话池、SAT、MCP 协议、适配层全部用例）。

## 7. 发版

`.github/workflows/release.yml` 采用混合模型：

- push 到 `main` → 自动 patch 自增（`v0.1.0` → `v0.1.1`）
- 推送 `v*.*.*` tag → 以该 tag 发布（人工定 minor/major）
- `workflow_dispatch` + tag 输入 → 补发已有 tag

产物为 5 个平台二进制（linux/darwin/windows × amd64/arm64，Windows 为 amd64）。

commit message 含 `[skip release]` 时分支推送跳过发版；tag 推送不受影响。

## 8. 已知限制

- **`/code` 通道依赖 qodercli 引擎。** macOS 走 `Sophteam.app` 内置二进制；Linux 需用官方
  分发的 musl 版（`https://download.qoder.com/qodercli/channels/<ver>/manifest.json`，
  11 个平台包，含 `linux-amd64-musl`）。在 alpine 容器里还要补两处：
  `apk add libstdc++`（否则报 `Error loading shared library libstdc++.so.6`），
  以及 `HOME=/tmp`（容器 `read_only: true`，引擎要建 `~/.qoder`，否则报 `EROFS`）。
  完整示例见 `deploy/ai-prod/Dockerfile` 与 `docker-compose.yml`。
- 上游 `stkp-` 密钥的可用模型由 **Token Plan（Coding Plan）套餐**决定。未纳入套餐的模型返回
  `403 MODEL_NOT_IN_TOKEN_PLAN`，属于账号授权范围，与本服务无关。
- **部分模型无法关闭思考**：`--thinking disabled` 会被 `mmodel`（MiniMax-M3.1-Flash）、`mmodel_latest`（MiniMax-M4）、
  `gmodel_latest`（GLM-5.4）、`smodel`（Sonus）、`cmodel`（Cantus）的上游拒绝
  （`The model service rejected this request.`，0 credits）。网关已做静默兜底：对这些模型忽略 `disabled`/`none`
  并按默认思考正常返回（不报错，见 5.9「思考参数兜底」）。`--thinking auto/adaptive/enabled` 对 MiniMax 与默认
  基本等价；`--reasoning-effort low/medium/high/max` 可调思考长度（M4 中位：low≈330 / 默认≈1100 / max≈1430 字符）；
  `--thinking-budget` 只能粗调、不严格封顶思考长度；`reasoning_effort=none` 等价于 `disabled`。
  在真正支持 `disabled` 的模型（如 `gmodel` GLM-5.3）上仍为 0 思考。因此 MiniMax 的减思考手段是
  禁用工具时追加无工具声明（A/B 4/8 → 0/8）、`reasoning_effort=low` 与网关侧清洗兜底。
  实测本项目当前密钥在 `/v1` 下**只有 `GLM-5.2` 可用**（78 个目录项中 77 个 403）；
  `/code` 走 SAT 通道，有 22 个模型可选。
- `/v1/models` 返回的是平台全量目录，与「该密钥实际可调用」的集合不一致。
  号池在响应里附 `_pool` 字段给出实测矩阵，以实际调用结果为准。
- 未实现出口隔离与会话粘性（当前按请求轮换）。

## 9. 上游入口与密钥类型（实测）

### 9.1 两个门牌，一条链路

| 入口 | 形态 | 说明 |
|---|---|---|
| `https://api.sophnet.com/v1` | 官方 API 域 | SDK / 第三方客户端常用基址 |
| `https://www.sophnet.com/api/open-apis/v1` | 控制台同域 | 历史默认入口 |

实测二者是同一条 envoy 链路（同一 `x-envoy-upstream-service-time`、同一 `x-real-ip`），
`chat/completions`、`messages`（Anthropic）、`models` 行为一致。

`SOPHTEAM_UPSTREAM` 接受三种写法并自动归一化：

```
https://api.sophnet.com                       # 基址
https://api.sophnet.com/v1                    # SDK 基址
https://api.sophnet.com/v1/chat/completions   # 完整端点
```

需要按号分流时，在账号池里写 `key@base`：

```bash
SOPHTEAM_API_KEYS='stkp-xxx@https://www.sophnet.com/api/open-apis,3ae_xxx@https://api.sophnet.com'
```

### 9.2 三类密钥

| 类型 | 形态 | 计费 | 实测行为 | 402 处置 |
|---|---|---|---|---|
| CP Key | `stkp-…` | College Plan 订阅额度 | 目录 78 个模型，实测仅 `GLM-5.2` 放行，其余 `403 MODEL_NOT_IN_TOKEN_PLAN` | 冷却至次日 04:00 |
| 项目 Key | `3ae_…` | 按量余额（项目级） | 覆盖项目内已添加的全部服务 | 冷却 `SOPHTEAM_BALANCE_COOLDOWN`（默认 30 分钟） |
| 服务 / 旧式 Key | 无前缀长串 | 按量余额 | `/v1/models` 带 `logic_resource_uuid`，即该账号已添加的服务 | 同上 |

共同点：都是 `Authorization: Bearer <key>` 调同一网关，协议零差异。
差异只在「谁付钱、能调哪些模型」，因此号池把它们视为同一种账号，
仅用 `Kind`（`cp` / `project` / `payg`，缺省按密钥形态推断）区分 402 的冷却语义。
402 不是 401：账号本身没坏，不要自动禁用。

### 9.3 两个坑

1. **`/v1/models` 的 200 不代表鉴权成功**。无效 Bearer 或 `x-api-key` 也返回 200，
   但内容是 2 个公开模型（字段是 `name`，没有 `id`）。判断依据看 `id` 是否存在。
2. **按量 Key 的余额校验先于模型授权**。余额为 0 时所有模型都返回
   `402 余额不足`（`status: 20109`），无法用调用结果反推它到底能调哪些模型。
