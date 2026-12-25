# sophteam2api · Code 号池

把 SophCode 引擎（官方 `qodercli`）包装成可直接调用的标准 **OpenAI 兼容**服务，带
**多账号 Code 池**（设备授权 → 租约 → SAT 凭证）。

- 推理入口：`http://127.0.0.1:8788/code/v1/*`（OpenAI Chat Completions 协议；`/v1/*` 为等价别名）
- SophTeam Agent 入口：`http://127.0.0.1:8788/agent/v1/*`（OpenAI 兼容；走团队域 Agent，**消耗账户信控额度 SOPHTEAM**，见 §2.3）
- 网页客户端：`http://127.0.0.1:8788/code`
- 管理面板：`http://127.0.0.1:8788/panel/`（`#accounts` 账号池 / `#models` 模型（含模型重定向） / `#logs` 请求日志 / `#errors` 错误分布 / `#keys` API 密钥）
- 形态：单二进制，零第三方依赖（纯标准库）

> **范围**：本服务只承载 **Code 号池**（`/code/v1/*`、`/v1/*` 与 `/code`）。旧版的号池数据面
> `/v1` 多密钥状态机（stkp / 3ae_ 号池转发）、SAT 直连 `/sat/v1/*`、福利中心、会话池、
> 套餐、账单等接口与面板视图已移除。保留：**API 密钥**（面板「配置 → API 密钥」，下游调用密钥
> `sk-…` 用于调 `/code/v1`，见 §2.1）、**模型重定向**（面板「模型 → 模型重定向」，见 §2.2）
> 与一个 **stkp 导出接口**（`POST /panel/api/stkp`，见 §7，不接入号池）。

## 0. 文档

| 文档 | 内容 |
|---|---|
| [`recon/REVERSE-ENGINEERING.md`](recon/REVERSE-ENGINEERING.md) | 客户端逆向：网关地址、三套凭证体系、租约协议（历史笔记） |
| [`deploy/ai-prod/README.md`](deploy/ai-prod/README.md) | ai-prod 部署：容器、回环端口、nginx HTTPS、自动升级 |

## 1. 快速开始

```bash
cp .env.example .env       # 至少填 SOPHTEAM_ADMIN_KEY
go build -o dist/sophteam2api ./cmd/server
./dist/sophteam2api
```

开发模式：`go run ./cmd/server`。验证：`curl http://127.0.0.1:8788/healthz`。

默认监听 `127.0.0.1:8788`（仅本机）。对外暴露请走 nginx 反代，凭证只存在于服务端。

## 2. 调用示例

```bash
# 非流式（Bearer 用 SOPHTEAM_ADMIN_KEY，或面板「API 密钥」新建的 sk-…，见 §2.1；SOPHTEAM_CODE_ALLOW_LOCAL_KEY=true 时也可用 LOCAL_KEY）
curl -s http://127.0.0.1:8788/code/v1/chat/completions \
  -H "Authorization: Bearer $ADMIN" -H "Content-Type: application/json" \
  -d '{"model":"auto","messages":[{"role":"user","content":"你好"}]}'

# 流式
curl -N http://127.0.0.1:8788/code/v1/chat/completions \
  -H "Authorization: Bearer $ADMIN" -H "Content-Type: application/json" \
  -d '{"model":"auto","messages":[{"role":"user","content":"数到3"}],"stream":true}'

# 模型目录
curl -s http://127.0.0.1:8788/code/v1/models -H "Authorization: Bearer $ADMIN"
```

OpenAI SDK：

```python
from openai import OpenAI

client = OpenAI(base_url="http://127.0.0.1:8788/code/v1", api_key="<ADMIN_KEY>")
print(client.chat.completions.create(
    model="auto",
    messages=[{"role": "user", "content": "你好"}],
).choices[0].message.content)
```

> `/v1/*`（`/v1/chat/completions`、`/v1/models`、`/v1/policy`）与 `/code/v1/*` 是**同一组处理器**：
> 同一鉴权（ADMIN_KEY / 面板 API 密钥 / 开开关的 LOCAL_KEY）、同一 Code 池、同一重定向与会话复用。
> base_url 写 `https://host/code`（如 jieapi 渠道 #434）或 `https://host`（OpenAI SDK 默认拼 `/v1/...`）都能用。

模型名支持显示名与引擎别名（大小写不敏感）；省略 `model` 时用 `SOPHTEAM_CODE_MODEL`（默认 `auto`）。

### 2.1 API 密钥（下游调用密钥，恢复的密钥访问）

调用方用面板里新建的 `sk-…` 密钥访问 `/code/v1`（不再需要拿管理密钥去调推理）：

```bash
# 面板「配置 → API 密钥」→ 新建密钥（明文只显示一次），或接口：
curl -s -X POST https://sophteam.1task.cn/panel/api/keys   -H "Authorization: Bearer $ADMIN" -H "Content-Type: application/json"   -d '{"name":"cn","note":"客户端"}'
# → {"ok":true,"token":"sk-<32hex>","key":{...}}

# 用这把 key 调推理（Authorization: Bearer 或 x-api-key 均可）：
curl -s https://sophteam.1task.cn/code/v1/chat/completions \
  -H "Authorization: Bearer sk-<32hex>" -H "Content-Type: application/json" \
  -d '{"model":"auto","messages":[{"role":"user","content":"你好"}]}'
```

- 存储：`data/keys.json`（`SOPHTEAM_KEYS_FILE`，0600），**只存 sha256**；明文只在新建响应里返回一次；
  面板只显示尾号（`sk-••••abcd`）与使用计数（30 秒节流落盘）。
- 鉴权口径：`/code/v1/*` 接受 `ADMIN_KEY`、**面板里启用状态的 API 密钥**，以及（仅当
  `SOPHTEAM_CODE_ALLOW_LOCAL_KEY=true` 时）环境里的 `LOCAL_KEY`；管理面 `/panel/api/*` 只认 `ADMIN_KEY`。
- 禁用 / 删除立即生效：下一个请求即 `401 invalid_api_key`。一把 key 用整条 Code 池，池内轮换 / 换号对调用方透明。
- 旧 `data/keys.json` 里的密钥（名称 / 尾号 / 计数）恢复后直接可用，无需重新下发。

### 2.2 模型重定向（客户端模型名 → 引擎目录模型名）

面板「模型 → 模型重定向」维护一张映射表，**保存即生效**（下一个请求按新规则改写）：

```bash
# 查询（含候选目标 = 引擎目录里的模型名）
curl -s https://sophteam.1task.cn/panel/api/redirects -H "Authorization: Bearer $ADMIN"
# 整体替换
curl -s -X PUT https://sophteam.1task.cn/panel/api/redirects \
  -H "Authorization: Bearer $ADMIN" -H "Content-Type: application/json" \
  -d '{"redirects":[{"from":"glm-5.4","to":"GLM-5.4"},{"from":"fast","to":"qfmodel"}]}'
```

- 客户端在 `/code/v1/chat/completions`（或 `/v1/chat/completions`）里写 `model: "glm-5.4"` →
  网关先改写成 `to`，再做目录匹配 / 倍率计价 / 引擎别名解析；响应回显与请求日志都记改写后的目标名。
- `to` 必须是引擎目录里的模型名或别名（`/code/v1/models` 列出的名字；大小写不敏感）；保存时校验，
  不在目录里的目标直接 400，避免规则「看起来已生效却永远打不通」。
- 单跳：`to` 不能再是另一条规则的 `from`（链式/环状被 `Normalize` 拒绝）；`from` 不能重复、左右不能相同。
- `from` 会作为虚拟模型条目出现在 `/code/v1/models` 与 `/v1/models`（已被接管的目录条目不再重复）；
- 存储 `data/redirects.json`（`SOPHTEAM_REDIRECTS_FILE`，0600，原子写盘）；`Store=nil` 时管理接口 503，
  推理面不受影响（不重定向）。
- 最多 500 条；模型名 ≤ 200 字符、不含空白。
公开错误体固定四键 `{"error":{"message","type","param","code"}}`，不回显上游原文 / requestId。
支持 `stream`、`tools`（客户端工具经内嵌 MCP 协商回填）、`max_tokens` / `stop`（网关侧裁剪）、
`thinking` / `reasoning_effort`、`X-Sophteam-Workdir`（需配置 `SOPHTEAM_CHAT_WORKROOT`）。

### 2.3 SophTeam Agent 通道（`/agent/v1`，信控额度）

**为什么单独一条通道**：平台「新用户 ¥100 信控额度」（`creditLimitScope=SOPHTEAM`）只给
**SophTeam Agent**（`sophteam.sophnet.com` 的 digital-employee）用——按量 key 报错
「新用户额度仅限 SophTeam Agent 使用」，Code 通道取 SAT 的租约也只看预付（赠送+充值）。
`/agent/v1` 把 SophTeam Agent 当上游，是这 ¥100 唯一能花出去的入口。

```
GET  /agent/v1/models              模型目录（13 个：巅峰/卓越/专业/高效/GLM-5.3/Qwen3.8-Max/…）
POST /agent/v1/chat/completions    OpenAI 兼容（stream / 非流式 / max_tokens / stop）
```

- **暂停开关**：`SOPHTEAM_AGENT_ENABLED=false` 时整条通道暂停——不建 Agent 池、不读
  `agent-accounts.json`（不轮换其中 Web 会话的 refreshToken）；`/agent/v1/*` 返回 503
  `{"error":{"message":"The agent channel is paused.","type":"server_error","code":"agent_paused","param":null}}`；
  面板 Agent 接口 503「Agent 通道已暂停」、面板隐藏「Agent 通道」视图、`/healthz` 的 `agent` 为
  `{"paused": true}`。状态文件保持原样，改回 `true` 重启即恢复（被禁用的账号需在面板重新启用）。
- **账号**：官网 Web 会话（`authorized-token` cookie 里的 `accessToken` + `refreshToken`），
  在面板「Agent 通道 → 添加账号」或 `POST /panel/api/agent/accounts {"label","cookie"}` 添加；
  账号需已在 Sophteam 网页打开过（名下有和本人私聊的 Agent，通常是 5 个：指挥官/Qwen/Kimi/GLM/DeepSeek）。
  access token 约 2h 过期：临近过期或上游 401 时自动用 `refreshToken` 刷新并**立刻落盘**
  （refreshToken 一次性轮换，旧值随即失效）。
- **一次请求**：`model` 解析到模型 id → 选一个空闲 Agent（优先当前模型就是目标模型的）→
  若模型不同则 `PATCH …/agents/{id}/profile {default_model, version}` 切模型（带乐观锁，冲突自动重取版本重试）
  → `POST …/messages/send {ch_id, text, muid}` 发到该 Agent 的私聊频道 → 轮询
  `GET /api/sophteam/v1/runs/{run_id}` 到终态 → 取 `output.message_id` 的频道消息正文作为回复。
- **并发**：每个 Agent 同一时刻只处理一个请求（占位 busy），池内账号 × Agent 即并发度；
  全忙时请求排队等待（最多等到 `SOPHTEAM_AGENT_TIMEOUT`，默认 300s）。
- **消息折算**：单条 user 消息原样发送；多条 / 含 system 等折成带 `[system]/[user]/[assistant]`
  角色标记的对话记录（见 `buildAgentPrompt`）。Agent 不返回 token 用量，`usage` 按字符估算。
- **非流式本质**：Agent 回复在 run 结束后才出现（不是逐 token 流）；`stream=true` 时输出
  role 帧 → 整段 content 帧 → finish 帧 → `[DONE]`。
- **鉴权**：与 `/code/v1` 同一套（ADMIN_KEY / 面板 API 密钥 / 开关打开的 LOCAL_KEY）。
- **默认模型**：`model` 省略或写 `auto` 时用 `SOPHTEAM_AGENT_MODEL`（默认 `GLM-5.3`）。
- **状态落盘**：`data/agent-accounts.json`（`SOPHTEAM_AGENT_STATE`，0600；含 token 与 Agent 列表缓存）。

```bash
# 面板添加账号（cookie 为官网登录后的 authorized-token 原文，整段或 JSON 均可）
curl -s -X POST https://sophteam.1task.cn/panel/api/agent/accounts \
  -H "Authorization: Bearer $ADMIN" -H "Content-Type: application/json" \
  -d '{"label":"19261740496","cookie":"<authorized-token cookie>"}'

# 调用（model 写显示名即可）
curl -s https://sophteam.1task.cn/agent/v1/chat/completions \
  -H "Authorization: Bearer $ADMIN" -H "Content-Type: application/json" \
  -d '{"model":"GLM-5.3","messages":[{"role":"user","content":"只回复两个字：收到"}]}'
```

### 2.4 福利中心（签到 + 领奖 + 提现到余额；2026-12-25 最小范围恢复）

官网 `https://www.sophnet.com/organization/welfare` 的活动（用**官网 Web 会话 JWT** 鉴权，与
Code 池的 SAT / Agent 是两套凭证）。只恢复三项能力：**每日签到、领取任务奖励、提现到余额**；
旧版的「bot 交互时长任务」与「邀请」不再恢复（见 §10）。

- **会话**：`data/welfare.json`（`SOPHTEAM_WELFARE_STATE`，0600）存 Web 会话（accessToken +
  refreshToken + expires）。`refreshToken` 一次性轮换，刷新后立即写回；401 自动刷新重试。
  面板「福利中心 → 填入凭证」粘贴整段 `authorized-token` cookie（含 `authorized-token=`）或 JSON
  即可（服务端用一次只读快照校验，失败不覆盖原会话）。`.env` 里的 `SOPHTEAM_SESSION_TOKEN` /
  `SOPHTEAM_REFRESH_TOKEN` 仅在状态文件无会话时兜底，不覆盖轮换后的会话。
- **自动调度**（`welfare.RunScheduler`，每分钟检查）：每天 `SOPHTEAM_WELFARE_CHECKIN_HOUR`
  （默认 9 点，本地时区）后执行「签到 → 领取全部可领奖励 → 余额 > 0 则全部提现」；之后每
  `SOPHTEAM_WELFARE_CLAIM_MINUTES`（默认 30 分钟）检查一次领取与提现。签到失败 / 提现失败按
  1,2,4,8,16,32 分钟退避重试，只有全部成功才推进 `last_daily_date`（当天不漏签）。
- **提现口径**：`POST /api/sys/checkin/token/withdraw` body `{}` = **全部提现**，500,000 tokens = ¥1
  （服务端回 `tokensPerCny`），进**组织余额**（抵扣欠费 / 增加预付余额），**不可逆**。余额为 0 时
  不调用上游提现接口（先读一次快照判断）。
- **与 Code 池 / Agent 的 refreshToken 冲突**：同一份登录 cookie 的 refreshToken 一次性轮换，
  不能同时给两个模块用（谁先刷谁把对方作废）。福利中心用独立的 `data/welfare.json` 会话
  （当前是旧福利账号 userId 217041，余额约 ¥0.x 量级）；窗口号 / Agent 账号的会话不要混用。

## 3. 端点

| 方法 | 路径 | 说明 |
|---|---|---|
| POST | `/code/v1/chat/completions` · `/v1/chat/completions` | OpenAI Chat Completions 前门（流式 / 非流式 / 客户端工具 / 多轮会话复用）；两个路径同一处理器 |
| GET | `/code/v1/models` · `/v1/models` | 模型目录（标准 `id/object/created/owned_by` 字段；含模型重定向的 `from` 虚拟条目） |
| GET | `/code/v1/policy` · `/v1/policy` | `/code/v1` 投影策略（workdir 根、权限模式、限价、RPM） |
| GET | `/code` | 网页聊天客户端（`go:embed`） |
| GET | `/healthz` | 版本 / Code 池健康度与调度窗口 / 多轮会话池 / 请求日志统计 |
| GET | `/panel/` | 面板页面（HTML，不含密钥） |
| GET | `/panel/app.js` \| `/panel/mobile.css` \| `/panel/mobile.js` \| `/panel/favicon.svg` | 面板静态资源 |
| GET | `/panel/api/code/accounts` | Code 池本地快照（脱敏）+ 统计 + 最近动态，不访问上游 |
| POST | `/panel/api/code/accounts/usage` | 按需查询已登录账号的 `/me` 调用次数，返回 `{ok, accounts}`，单号失败见 `quota_error` |
| POST | `/panel/api/code/accounts` | 添加账号：Web 会话 `{access_token,label}` → 设备授权 → 入池 |
| PATCH/DELETE | `/panel/api/code/accounts/{id}` | 启停 / 改名 / 删除（主账号不可删） |
| POST | `/panel/api/code/accounts/{id}/reset` \| `/quota` | 清冷却 / 用 Web 会话刷新额度快照 |
| POST | `/panel/api/code/accounts/reset-all` | 清全部账号冷却（充值 / 赠金到账后批量解除 402 冷却） |
| POST | `/panel/api/code/accounts/quota-sync` | 批量补额度（按 JWT userId 自动匹配池内账号） |
| PATCH | `/panel/api/code/schedule` | 更新选号调度策略 `{mode:"fill"\|"rr", batch:N}`（省略的字段不改；立即生效并落盘，重启仍生效） |
| POST | `/panel/api/code/credential` | 用 Web 会话换一份 code 凭证（`save=true` 写主账号 SAT） |
| GET | `/panel/api/code/status` \| `/models` | 引擎状态 / 模型目录（含窗口元数据：maxInputTokens / maxOutputTokens / availableContextWindows / defaultContextWindow / originPriceFactor） |
| POST | `/panel/api/code/run` | 直接驱动引擎（SSE 原始事件，管理面） |
| GET | `/panel/api/code/error_stats?hours=1..24` | Code 通道错误分布快照（`errstats` 聚合，进程内 24h） |
| GET | `/panel/api/requests` | 请求日志明细与累计聚合（含 `account_id/account_label`） |
| GET \| POST | `/panel/api/keys` | API 密钥列表（尾号 + 计数）/ 新建（明文只返回一次 `token`） |
| PATCH \| DELETE | `/panel/api/keys/{id}` | 启停（`{"enabled":bool}`）/ 删除（立即失效） |
| GET \| PUT | `/panel/api/redirects` | 模型重定向规则列表（含候选目标 `models`）/ 整体替换（校验后落盘，保存即生效） |
| POST | `/panel/api/stkp` | stkp 套餐密钥导出（按 Web 会话 reveal，仅管理面，见 §7） |
| **GET** | **`/agent/v1/models`** | **SophTeam Agent 模型目录（OpenAI list 形态；`owned_by=sophteam-agent`）** |
| **POST** | **`/agent/v1/chat/completions`** | **SophTeam Agent 前门（OpenAI 兼容；消耗信控额度，见 §2.3）** |
| GET | `/panel/api/agent/accounts` | Agent 账号列表（脱敏）+ 统计 + 模型目录 + 默认模型 |
| POST | `/panel/api/agent/accounts` | 添加 Agent 账号：`{label, cookie}`（authorized-token cookie）或 `{label, access_token, refresh_token}` |
| PATCH \| DELETE | `/panel/api/agent/accounts/{id}` | 启停（`{"enabled":bool}`）/ 删除 |
| POST | `/panel/api/agent/accounts/{id}/refresh` | 清错误并重新发现 Agent（频道 / 模型缓存） |
| GET | `/panel/api/welfare` | 福利中心状态：Web 会话（脱敏）+ 上游快照（签到/任务/token 余额）+ 调度状态（见 §2.4） |
| POST | `/panel/api/welfare/checkin` | 手动签到（今日已签到视为幂等成功） |
| POST | `/panel/api/welfare/claim` | 领取任务奖励 `{task_key?}`（省略 = 领取全部可领项） |
| POST | `/panel/api/welfare/withdraw` | 把福利 token 全部提现到组织余额（余额 0 不调上游）；重提规则见 §2.4 |
| POST | `/panel/api/welfare/daily` | 一键日常：签到 + 领奖 + 提现到余额 |
| POST | `/panel/api/welfare/session` | 填入 / 更新福利 Web 会话 `{cookie}` 或 `{access_token, refresh_token}`（只读快照校验后落盘） |

管理接口要求 `SOPHTEAM_ADMIN_KEY`（`Authorization: Bearer` 或 `x-api-key`）。`/admin/*` 是旧路径
别名，公网入口层 `return 404`，只供 SSH 隧道内使用。面板页面本身不放密钥，401 时弹出密钥框。

## 4. 面板

六个视图（侧栏）：

| 视图 | 锚点 | 内容 |
|---|---|---|
| **账号池** | `#accounts` | Code 池统计（含可用号数和预付合计，旧快照按赠金近似时标注个数）；**调度控件**「调度」（`紧着刷 fill` / `轮询 rr`）+「批次」（batch 窗口大小，1–9999）改完即保存（PATCH `/panel/api/code/schedule`）；当前调度窗口内的账号名称旁带绿色「先刷 N」标签；冷却标签显示「冷却至 … · 连败 N」（连败>1 时），悬停看上次错误与退避说明；账号表（名称/已登录/租约/状态/额度/**预付余额**/用量/请求-错误/最近使用/到期/操作：禁用·清冷却·补额度·删除），**列头点击排序**（三态循环：升序 → 降序 → 池内顺序；可排序列：名称、已登录、状态、额度、预付余额、请求/错误、最近使用、到期；旧快照未知的预付余额始终排最后；排序偏好存 localStorage）；**底部分页条**（每页 20/50/100/全部，首页·上一页·下一页·末页，显示「第 a–b 个 / 共 N 个 · 第 x / y 页」；数据每 10 秒刷新不跳页）；**右上「添加账号」**（贴 Web 会话 → 设备授权 → 入池）；「清全部冷却」「批量补额度」；最近动态。**预付余额** = 充值余额 + 赠送余额（快照里由可用余额扣掉信控额度得出），租约准入只看这一项：`0` 显示红色「¥0 无预付」（取 SAT 恒 402），旧快照无该字段显示「未知」，点「补额度」刷新后出现 |
| **模型** | `#models` | 参考 xhx2api `#models`：模型目录表（模型 ID + 显示名 / 倍率（含原价划线）/ 标签（默认·1M 窗口·场景）/ 可用窗口 / 最大输入 / 最大输出 / 实测（请求日志中的中位耗时与失败数））；筛选条：搜索、特征（默认 / 支持 1M 窗口 / 低倍率 ≤0.5×）、排序（引擎默认 / 倍率 / 最大输入 / 最大输出 / 名称）、重置；点模型 ID 可复制；「从引擎刷新」重新做 initialize 握手。同页下方「**模型重定向**」：左边客户端调用名 → 右边引擎模型名（带目录 datalist 下拉），`+ 添加一行` / 删除行 / `保存重定向`（回车即保存），保存后下一个请求即按新映射改写（见 §2.2） |
| **福利中心** | `#welfare` | 最小范围（签到 + 领奖 + 提现到余额）：统计卡（Token 余额/¥、连续签到、今日签到、今日可得、累计获得、累计提现）；会话凭证状态（含 refreshToken / access 尾号 / 到期）+「填入凭证」；每日任务列表（进度条 / 领取按钮；未完成的任务只展示不提供交互任务入口）；按钮「签到 / 领取全部 / 提现到余额（确认后全部提现，不可逆）/ 一键日常」；顶部提示自动调度状态（自动签到时间、检查领取间隔、自动提现开关、上次日常）|
| **Agent 通道** | `#agent` | SophTeam Agent 池（`/agent/v1`）：统计卡（账号 / 启用 / Agent / 空闲 / 忙碌 / 请求 / 错误）；账号表（名称 / 会话状态与到期 / 名下 Agent 及当前模型与忙闲 / 请求-错误 / 最近使用 / 操作：禁用·刷新·删除）；右上「添加账号」粘贴 authorized-token cookie；下方「可用模型」按目录列出显示名与倍率（`/agent/v1/models` 同源） |
| 请求日志 | `#logs` | 累计统计卡；请求明细表（时间/路径/模型/**账号**/状态/延迟/Token/缓存命中/credits/错误），每 5 秒自动刷新，支持只看失败与搜索 |
| 错误分布 | `#errors` | 双列对照「上游原始错误 \| 客户端看到的错误」+ 下方折叠「上游尝试级明细」；窗口 1h/6h/24h（见 §6） |
| **API 密钥**（「配置」分组） | `#keys` | 下游调用密钥表（名称 / 掩码 `sk-••••尾号` / 状态 / 请求次数 / 最近使用 / 创建 / 备注 / 操作：禁用·启用·删除）；右上「新建密钥」弹出明文一次（带复制）；统计 4 卡；底部提示环境 `LOCAL_KEY` 的可用状态 |

**添加账号**：打开 `https://sophteam.1task.cn/panel/#accounts`，点右上「添加账号」，粘贴该账号
官网登录后的 Web 会话（`access_token` 或整段 `authorized-token=...` cookie / JSON）。服务端用
它确认设备码并兑换 Code 凭证入池，再用同一条会话查一份额度快照（REWARD credits / 余额）。
`SOPHTEAM_ADMIN_KEY` 必须是随机值（面板公网可达）。

## 5. Code 池与选号（调度策略：fill / rr + batch）

**调度策略**由 `mode` + `batch`（调度窗口）两个参数决定：面板账号池右上「调度 / 批次」即改即生效
（`PATCH /panel/api/code/schedule`），改动落盘 `code-accounts.json` 顶层 `mode`/`batch`，重启后仍生效；
没有落盘值时取环境变量 `SOPHTEAM_CODEPOOL_MODE`（默认 `fill`）/ `SOPHTEAM_CODEPOOL_BATCH`（默认 `1`）。

- **调度窗口（batch）**：只有**排序最靠前**的 `batch` 个可用账号（启用 / 已登录 / 未冷却）参与调度
  （「开启」），其余账号休眠、不接流量；窗口里的号耗尽（402 冷却）后，后面的号自动补进窗口。
  面板按 `window_rank` 显示「先刷 1 / 2 …」，同时保留 `in_window`。排名反映窗口优先级，实际命中还取决于会话绑定和轮询游标。
- **窗口排序**：`(连败次数 FailStreak 升序 → 预付余额正排（少的先刷）→ 池内顺序)`。
  1. 连败 0 的干净号（从未失败或已成功恢复）永远排在连败号前面——死号冷却到期后不会插队回窗口最前
     被反复探测，只有干净号都用尽才轮到它探活（探活再失败 → 连败 +1，退避翻倍）。
  2. 干净号之间按**预付余额（赠送 + 充值）升序**：余额最少的先刷，先烧完（402 冷却）先退出，把余额多的
     留到最后；余额相同的按池内顺序。旧快照（无 `prepaid` 字段）用 赠送余额 近似；没有额度快照的账号
     余额未知，排在已知余额之后。
- **`fill`（默认，紧着刷）**：总是选窗口第 1 个账号，一个号刷到取 SAT 失败（402 冷却）才换下一个；
  新会话也落到同一个号上（`batch` 在 fill 下只决定「前 N 个」的候选集合，实际只打第 1 个）。
- **`rr`（轮询）**：在窗口内按游标轮转（旧行为）；配 `batch=N` 即「每次开 N 个号轮询，耗尽一个补一个」。

凭证来源：每个账号 = 一次设备授权（`sat.Service`，状态文件 `data/sat.json` 为主账号，其余
`data/code-<id>.json`，索引 `data/code-accounts.json`）。`/code` 与 `/code/v1` 每次请求取 SAT，
引擎会话运行中经 `control_request(fetch_service_account_token)` 按需续签。

**选号顺序**（`codepool.Pool.SATExpiring`）：

1. **会话 pin 优先**：每个引擎会话持有自己的选号槽（`codepool.PickSlot`）。新建会话时按调度策略
   选中一个账号并 pin 住；同一会话后续的续签都沿用该账号（只要它仍在调度窗口内，prompt cache
   前缀与账号一致，不中途换号）。
2. **窗口内选号**：未 pin 或 pin 的账号已不在窗口（冷却 / 禁用 / 未登录 / 被移出窗口）时，
   `fill` 取窗口第 1 个（= 余额最少的干净号）、`rr` 从游标起在窗口内轮询下一个可用账号。
3. **失败冷却换号（连败指数退避）**：取 SAT 失败先累加该账号的「连败次数」`FailStreak`，冷却时长按
   `基数 × 2^(连败−1)` 指数增长、封顶，并带 ±10% 抖动（避免同批号同时到期一起涌进窗口）：

   | 错误分类 | 基数 | 封顶 | 退避序列 |
   |---|---|---|---|
   | `quota_exhausted / 402` | 6h（`SOPHTEAM_CODEPOOL_COOLDOWN_EXHAUSTED`） | 24h（`SOPHTEAM_CODEPOOL_COOLDOWN_MAX`） | 6h → 12h → 24h → 24h… |
   | `401 / unauthorized` | 60s | 15m | 60s → 2m → 4m → … → 15m |
   | 其余 | 30s | 10m | 30s → 1m → 2m → … → 10m |

   - **成功一次即清零**：连败归零、冷却清空，账号恢复「干净」重新参与调度排序。
   - **并发重复失败不重复计数**：账号已在冷却中时并发撞上的失败只累加错误次数，避免重复事件和额外退避。
   - 402 `quota_exhausted` 来自 `POST …/runtime/leases`，含义是账号**预付余额（赠送+充值）为 0**（只剩信控额度），
     取 SAT 确认耗尽时将已有的 `prepaid` 置零并落盘。旧快照缺少该字段时仍显示未知。清冷却或成功取 SAT 不推算余额，点「补额度」用新快照覆盖。
   - **持久化**：`cooldown_until` / `last_error` / `fail_streak` / `last_ok_at` / `requests` / `errors` 都在
     `data/code-accounts.json`，重启 / 发版不丢（连败号重启后也不会插到干净号前面；「最近使用」列也恢复；
     「请求 / 错误」累计计数保留——成功计数按 30 秒节流落盘，重启最多丢最后 ~30 秒，失败计数随冷却立即落盘）。
     充值/赠金到账后在面板点「清全部冷却」（`POST /panel/api/code/accounts/reset-all`）或单账号「清冷却」
     —— 同时把连败计数归零，立即可用。
   - 请求上下文超时/取消不算账号故障：不冷却、不计错误，也不会把没试到的账号批量打成冷却。
4. 后台**保活**：每 `SOPHTEAM_CODEPOOL_KEEPALIVE`（默认 30 分钟）检查一次，`access_token`
   距过期 ≤ `SOPHTEAM_CODEPOOL_KEEPALIVE_LEAD`（默认 15 分钟）或已过期才用 `refresh_token` 续期。

**可观测**：
- 请求日志 `reqlog.Entry.AccountID / AccountLabel` 记本次请求实际绑定的账号（来自选号槽），
  面板「请求日志」与「Code 池 → 最近 Code 调用」都展示；`/panel/api/requests?account=<id>`
  可按账号过滤。
- 账号页可见时，上一次列表返回 10 秒后再轮询。失败依次退避 20、40、60 秒，成功恢复，401 等待重新鉴权。
  「查询用量」才会发起 `/me`，每池最多并发 8 个，单号超时 3 秒，成功和失败均缓存 60 秒。
  列表保留最近一次结果和查询时间 `usage_at`，进程重启后清空。首次查询前四个日/月用量字段为 0，面板显示「未查询」。
- `/healthz` 的 `codepool` 和列表的 `stats` 共用口径。`available` 统计启用、已登录、未冷却的账号，含冷却已过期的连败号。
  `window` 按排名列出窗口内账号 ID。`available_prepaid` 与调度排序同口径：精确 `prepaid` 快照优先，
  缺少 `prepaid` 的旧快照按赠送余额近似计入（元），未抓取快照的账号不计入；`available_prepaid_known`
  是计入合计的账号数，`available_prepaid_estimated` 是其中按赠金近似的个数。
- 列表的 `events` 按时间倒序返回最近 100 条。`pick` 和 `ok` 各保留最近一次，独立于 200 条关键动态，
  包括失败冷却、无可用账号、换号（`switch`）、增删、启停、重置和调度调整。保活按轮汇总，失败明细每轮最多展示 10 条，完整记录见日志。

## 6. 错误分布

数据源 `internal/errstats`（进程内聚合，小时分桶保留 24 小时，重启清零；不落盘、不记正文/密钥）。
接口：`GET /panel/api/code/error_stats?hours=1..24`（缺省/越界按 24）。

两种形态分表返回、面板主表按请求逐行对照：

- **entries（上游原始错误，尝试级）**：每次失败尝试一条，含换号/重试后恢复成功的尝试。
  - `upstream`：引擎 `result is_error / refused` 终态（`error_code` → `biz_code`，`errors[]` 原文）；
    类别 `rejected`（上游拒绝参数）/ `refused`（内容拦截）/ `engine_error`（其它错误终态）；
  - `stream`：事件流关闭但未收到 `result` 终态（`stream_interrupted`）；
  - `transport`：引擎进程退出（`engine_exit`）/ 超时（`timeout`）/ 其它传输层错误；
  - `local`：Code 池取号失败（`pool`）/ 引擎不可用（`engine_unavailable`）/ 会话失效（`session`）。
- **client_entries（客户端可见错误，最终态）**：每次失败请求一条——HTTP 错误体（`form=http`，
  出口 `statusWriter` 捕获 ≤8KB 响应体并解析固定四键）或 SSE 流内 error 帧（`form=sse_error_frame`，
  HTTP 状态仍为 200）。每条带 `upstream` 列：产生该错误的上游原始形态（本地前置错误为 nil，
  面板显示「未调用上游」）。
- 聚合去重：`NormalizeMessage` 压平空白、抹平易变 ID（`req-…` / 16+ 位 hex）与引擎临时目录名
  （`sophteam-code-*`），`hint` 不入客户端聚合键，避免同一错误因 requestId / 冷却时间不同拆成多行。

## 7. stkp 套餐密钥导出（保留接口，不接入号池）

`POST /panel/api/stkp`（需 `SOPHTEAM_ADMIN_KEY`）：

```bash
curl -s -X POST http://127.0.0.1:8788/panel/api/stkp \
  -H "Authorization: Bearer $ADMIN" -H "Content-Type: application/json" \
  -d '{"access_token":"<官网登录后的 Web 会话>"}'
# → {"ok":true,"org":{...},"keys":[{"id":"…","api_key":"stkp-…","plan_code":"REWARD","revealed":true}],"count":1,"revealed":1}
```

链路：Web 会话 → 组织列表（可传 `org_id` 指定，缺省取个人团队）→
`GET /api/orgs/{id}/token-plan/keys` 逐个 `POST …/reveal` 拿明文（「近期认证」窗口内直接 200；
窗口外 403 `SUDO_REQUIRED` 时该条 `revealed=false, error=…`，其余照常返回）。

stkp 属于旧号池（`/v1`）的订阅密钥，本服务已不维护号池，仅保留此接口供批量导出来源数据。

## 8. 配置（环境变量）

| 变量 | 默认 | 说明 |
|---|---|---|
| `SOPHTEAM_ADMIN_KEY` | 空 | 管理面与 `/code/v1` 推理鉴权（必须随机值；面板公网可达） |
| `SOPHTEAM_LOCAL_KEY` | 空 | 本地调用密钥；仅当 `SOPHTEAM_CODE_ALLOW_LOCAL_KEY=true` 时可用于 `/code/v1`，不能用于管理面 |
| `SOPHTEAM_KEYS_FILE` | `data/keys.json` | 面板「API 密钥」存储文件（只存 sha256，0600）；已启用密钥可调 `/code/v1` |
| `SOPHTEAM_AGENT_STATE` | `data/agent-accounts.json` | SophTeam Agent 账号池状态（Web 会话 token + Agent 列表缓存，0600） |
| `SOPHTEAM_AGENT_BASE` | `https://sophteam.sophnet.com` | 团队域基址（Agent 目录 / 发送消息 / 运行状态） |
| `SOPHTEAM_AGENT_MODEL` | `GLM-5.3` | `/agent/v1` 请求省略 `model`（或写 `auto`）时的默认模型 |
| `SOPHTEAM_AGENT_TIMEOUT` | `300` | 单次 Agent 对话超时（秒，等待回复） |
| `SOPHTEAM_AGENT_ENABLED` | `true` | Agent 通道总开关；`false` = 暂停（不加载 Agent 池、`/agent/v1` 返回 503 `agent_paused`、面板隐藏 Agent 视图；`agent-accounts.json` 保留） |
| `SOPHTEAM_WELFARE_STATE` | `data/welfare.json` | 福利中心 Web 会话状态（access/refresh token，0600；refreshToken 轮换后自动写回） |
| `SOPHTEAM_WELFARE_AUTO` | `true` | 福利自动任务总开关（同时控制自动签到与自动领奖；`false` 只手动） |
| `SOPHTEAM_WELFARE_CHECKIN_HOUR` | `9` | 每天自动签到的整点（本地时区） |
| `SOPHTEAM_WELFARE_CLAIM_MINUTES` | `30` | 检查可领取奖励 / 自动提现的间隔（分钟） |
| `SOPHTEAM_WELFARE_WITHDRAW` | `true` | 余额 > 0 时自动全部提现到组织余额（500,000 tokens = ¥1，不可逆）；`false` 只手动提现 |
| `SOPHTEAM_REDIRECTS_FILE` | `data/redirects.json` | 面板「模型重定向」规则文件（0600）；保存即生效 |
| `SOPHTEAM_HOST` / `SOPHTEAM_PORT` | `127.0.0.1` / `8788` | 监听地址 |
| `SOPHTEAM_PLATFORM_BASE` | `https://www.sophnet.com` | 平台业务域（设备授权 / 额度快照） |
| `SOPHTEAM_SAT_STATE` | `data/sat.json` | 主账号 state（其余账号 `data/code-*.json`） |
| `SOPHTEAM_SAT_API_BASE` | 官方控制面 | 设备授权 / 租约接口 |
| `SOPHTEAM_SAT_RELAY_BASE` | `https://www.sophnet.com/api/open-apis` | SAT 推理中继 |
| `SOPHTEAM_SAT_CLIENT_VERSION` | 内置默认 | 租约上报客户端版本 |
| `SOPHTEAM_SAT_WORKSPACE` | 进程工作目录 | `workspaceHash` 来源目录 |
| `SOPHTEAM_CODEPOOL_KEEPALIVE` | `30m` | Code 池保活检查间隔（`0` 关闭） |
| `SOPHTEAM_CODEPOOL_KEEPALIVE_LEAD` | `15m` | 距过期 ≤ lead 才续期 |
| `SOPHTEAM_CODEPOOL_COOLDOWN_EXHAUSTED` | `6h` | 402 `quota_exhausted`（预付余额为 0）的冷却时长；冷却状态落盘，重启不丢 |
| `SOPHTEAM_CODEPOOL_COOLDOWN_MAX` | `24h` | 指数退避的冷却上限（402 连败 6h→12h→24h 封顶） |
| `SOPHTEAM_CODEPOOL_MODE` | `fill` | 选号调度模式：`fill` 紧着窗口第一个号刷，402 冷却才换下一个；`rr` 在调度窗口内轮询。面板保存过的值优先 |
| `SOPHTEAM_CODEPOOL_BATCH` | `1` | 调度窗口大小：只开启排序最靠前的 N 个可用账号参与调度，其余休眠；耗尽一个补一个 |
| `SOPHTEAM_CODE_ENGINE` | macOS 默认路径 | SophCode 引擎（`qodercli`）路径 |
| `SOPHTEAM_CODE_WORKDIR` | 进程工作目录 | 未指定目录头时的默认工作目录 |
| `SOPHTEAM_CODE_MODEL` | `auto` | 省略 `model` 时的默认模型 |
| `SOPHTEAM_CODE_PERMISSION` | `dont_ask` | `/code/run` 的权限模式 |
| `SOPHTEAM_CODE_TIMEOUT` | `1800` | 单次任务超时（秒） |
| `SOPHTEAM_CODE_CONTEXT_WINDOW` | `1000000` | `--context-window`（0 不下发） |
| `SOPHTEAM_CODE_MAX_OUTPUT_TOKENS` | `32000` | 经 `--settings` 下发的单轮输出上限（0 不下发） |
| `SOPHTEAM_CODE_CLEAR_SYSTEM_PROMPT` | `false` | 抹掉引擎自带 Qoder 人设 |
| `SOPHTEAM_CODE_SYSTEM_PROMPT` | 空 | 自定义系统提示 |
| `SOPHTEAM_CODE_DISABLE_TOOLS` | `false` | 传 `--tools ""` 禁用引擎内置工具（不影响客户端 MCP 工具） |
| `SOPHTEAM_CHAT_PERMISSION` | `plan` | `/code/v1` 固定权限模式（`plan` = 只读，禁写、无 Bash） |
| `SOPHTEAM_CHAT_WORKROOT` | 空 | 空 = 拒绝 `X-Sophteam-Workdir`；非空时该头必须落在根内 |
| `SOPHTEAM_CHAT_MAX_PRICE` | `0` | 正数启用倍率上限（0 = 不限） |
| `SOPHTEAM_CHAT_RPM` | `0` | `/code/v1` 每分钟请求上限（0 = 不限） |
| `SOPHTEAM_CHAT_SESSION_TTL` | `600` | 多轮会话复用池空闲 TTL（秒） |
| `SOPHTEAM_CHAT_SESSION_MAX` | `32` | 多轮会话池引擎进程上限 |
| `SOPHTEAM_CODE_ALLOW_LOCAL_KEY` | `false` | 允许 `LOCAL_KEY` 调 `/code/v1`（不授予管理面）；不影响面板新建的 API 密钥 |
| `SOPHTEAM_REQLOG_SIZE` | `2000` | 请求明细环形缓冲条数（内存，不落盘） |

## 9. 部署

`deploy/ai-prod/`：`ai-prod`（`154.40.45.22`）`Dockerfile` + `docker-compose.yml`（端口只绑
`127.0.0.1:39430`）+ nginx HTTPS（`https://sophteam.1task.cn`，`/admin` 404）+ 拉模式自动升级
（`deploy.sh` / `install-deploy.sh`）。细节见 [`deploy/ai-prod/README.md`](deploy/ai-prod/README.md)。
发版：push `main` 触发 `.github/workflows/release.yml`（自动递增 patch tag、构建 `sophteam2api-linux-amd64`）。

## 10. 已移除的能力（历史）

号池数据面 `/v1/*`（stkp / 3ae_ 多密钥状态机与 OpenAI / Anthropic / Responses 转发）、SAT 直连 `/sat/v1/*`、
福利中心（签到 / 任务 / 交互 / 邀请；2026-12-25 已按最小范围恢复**签到 + 领奖 + 提现到余额**，见 §2.4；交互时长任务与邀请仍移除）、Web 会话池与增长域、套餐、账单与用量、
一键接入 `/panel/api/onboard`、接码、SMTP。相关逆向与设计笔记仍留在 `recon/`、`docs/` 作为历史参考。

> 注：旧版「调用密钥」曾随号池一起移除，现已作为面板「配置 → API 密钥」恢复（`#keys`，
> `clientkeys` 存储 + `/panel/api/keys`），改为对 `/code/v1` 生效，见 §2.1。
> 旧版「模型重定向」（针对 `/v1` 号池）现已恢复为面板「模型 → 模型重定向」（`modelredirect` 存储 +
> `/panel/api/redirects`），改为对 `/code/v1` 生效，见 §2.2。`/v1/*` 路径现在只是 `/code/v1/*` 的别名。
