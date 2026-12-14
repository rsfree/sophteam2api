# SophNet 平台接口实测矩阵

测试时间：2026-12-11 22:15 CST
账号：userId `217041`，orgId `249796`，项目 `457699`(Individual) / `457700`(SophTeam Agent)
凭证：Web 会话 JWT（`SOPHTEAM_SESSION_TOKEN`）

> 平台接口与推理网关是两套鉴权：`stkp-` 密钥调 `/api/open-apis/v1/*`；
> `/api/*` 业务接口只认 Web 会话 JWT，用密钥调一律 401 `You must log in first`。

---

## 一、Coding Plan（`/api/orgs/{orgId}/token-plan/*`）

| # | 方法 | 路径 | HTTP | 耗时 | 结论 |
|---|---|---|---|---|---|
| 1 | GET | `account` | 200 | 215ms | 套餐账户：planCode / quotaCredits / remainCredits / period / status / autoRenew / remainDays |
| 2 | GET | `packs` | 200 | 244ms | 流量包，当前 1 项 `PACK_20`（4000 credits / ¥20 / 30 天） |
| 3 | GET | `plans` | 200 | 197ms | 套餐档位 3 项：Lite ¥39 / Standard ¥139 / Pro ¥499 |
| 4 | GET | `keys` | 200 | 667ms | 密钥列表，**返回值中的 apiKey 是掩码**（`stkp-xxxxxxxx***xxxx`） |
| 5 | GET | `rewards` | 200 | 508ms | 奖励进度：eligible / signupGiftCredits / receivedDays / totalDays / todayRewarded / poolRemainCredits |
| 6 | GET | `rewards/records` | 200 | 721ms | 奖励发放记录，分页（content / totalElements） |
| 7 | GET | `usage/daily` | 200 | 197ms | 每日用量：dates[] / creditsUsed[] / bySource{}，长度为整个计费周期 |
| 8 | GET | `settings/prefer-pack` | 200 | 154ms | 偏好套餐，当前返回 `false`（未设置） |
| 9 | GET | `upgrade/preview` | **500** | 172ms | 稳定复现「服务器繁忙」。当前为 REWARD 计划，无可升级目标，判定为上游未处理该分支 |
| 10 | POST | `keys/reveal` | **403** | 197ms | `SUDO_REQUIRED`（见第三节） |
| 11 | GET | `orders/{id}` | 200 | 159ms | 订单不存在时仍返回 200 且 `result: null`，**不抛 404**，调用方需自行判空 |

### 实测数据快照

```
account : planCode=REWARD  quota=2200  remain=2199  剩余 30 天  ACTIVE  autoRenew=false
rewards : eligible=true  signupGift=2000  receivedDays=1/14  todayRewarded=true
          poolRemain=2199  poolEnd=2027-01-10
config  : signupCredits=2000  dailyLoginCredits=200  signinWindowDays=14  giftValidDays=30
keys    : [368954] stkp-wgTJ3yL***Iy6Q  planCode=REWARD  lastUsed=2026-12-11T13:36:31Z
```

2200 = 2000 注册礼 + 200 首日签到。**套餐 credits 与账户余额（人民币）是两套账**，
互不相通：余额接口显示 98.92 元、`currentBalanceWithoutGift=0`。

---

## 二、账户与用量（`/api/orgs/{orgId}/*`、`/api/usages/*`）

| 方法 | 路径 | HTTP | 结论 |
|---|---|---|---|
| GET | `/orgs/{id}/balance` | 200 | currentBalance / currentDebt / creditLimit / **creditLimitScope** / balanceThreshold |
| GET | `/orgs/{id}/projects` | 200 | 项目列表（当前 2 个） |
| GET | `/orgs/{id}/member` | 200 | 成员列表 |
| GET | `/orgs/joined-org` | 200 | 当前账号加入的组织 |
| GET | `/usages/stats?orgId=` | 200 | 汇总，`{content, page}` |
| GET | `/usages/models?orgId=` | 200 | 按模型 |
| GET | `/usages/apikeys?orgId=` | 200 | 按密钥（返回 apikeyId/name/projectId） |
| GET | `/usages/members?orgId=` | 200 | 按成员 |
| GET | `/usages/detail?orgId=&pageNum=&pageSize=` | 200 | 明细 |
| GET | `/projects/{id}/apikey` | 200 | 项目密钥列表（掩码） |
| POST | `/projects/{id}/apikey` | 200 | **创建并返回明文**（唯一无二次验证的取明文入口） |

### 2.1 接入链（onboard）

上述端点组合成「新账号 → 可用密钥」的一次调用，已实现为 `POST /panel/api/onboard`：

```
login/code → joined-org → orgs/{id}/projects → POST projects/{id}/apikey → balance / token-plan
```

- 明文只在 `POST /projects/{id}/apikey` 的响应里存在；`keys/reveal` 恒 `SUDO_REQUIRED`。
- 建 key 后立刻用新密钥探 `/v1/models`：≤2 个模型 = 项目未添加服务（README §9.3 的判据）。
- 请求体形状未文档化：`{"name":…}` 被 400/422 拒绝时自动退化为 `{}` 重试一次。

### 2.2 登录与组织（2026-12-14 实账号 18457 实测）

| 步骤 | 契约 |
|---|---|
| `POST /api/sys/code` | 发短信。body `{phoneNumber, verifyIntelligentCaptchaRequest:{captchaVerifyParam, sceneId:"1soao76c"}}`；**需阿里云智能验证**，空 token 返回 `400 CAPTCHA_FAIL` |
| `POST /api/sys/login/code` | body `{phoneNumber, code, business:"0", secureMode:false}` → `result:{token, refreshToken, expires, refreshExpires, secureMode, userInfo:{id,name,phoneNumber}, isFirstLogin}`。字段传 `phone`/`account` 返回 `422 20122 用户账号不能为空` |
| `GET /api/orgs/joined-org` | Spring Page `{list:[…]}`；条目含 `id / name / orgType("individual") / isSpecificOrg / creatorId` |
| `GET /api/sys/user/me` | `{name, phoneNumber, email, hasPassword, wechatBindFlag, …}`，**不含用户 id** |
| `POST /api/projects/{id}/apikey` | body `{"name":"…"}` 被接受；返回 `{apiKey, apiKeyId, name}`，`apiKey` 为无前缀长串（按量，91 字符，`Kind=payg`） |
| `GET /api/orgs/{id}/token-plan/keys` | 返回单个对象或数组：`{apiKeyId, apiKey(掩码), planCode, lastUsedTime}` |
| `POST /api/orgs/{id}/token-plan/keys/reveal` | body `{"apiKeyId":<数字>}`；**近期认证窗口内 200 返回明文 `stkp-…`**，窗口外 `403 SUDO_REQUIRED`。`POST/PUT /token-plan/keys` 均为 500「服务器繁忙」 |

---

### 2.3 SophCode 设备授权（code 凭证，2026-12-14 实测）

| 步骤 | 契约 |
|---|---|
| `POST /api/open-apis/sophcode-cli/auth/device` | 匿名；body `{"client":"sophcode-cli"}` → `device_code / user_code / expires_in / interval` |
| `GET /api/open-apis/sophcode-cli/auth/device/authorization?user_code=…` | 授权页展示用（需 Web 会话） |
| `POST /api/open-apis/sophcode-cli/auth/device/authorization/approve` | **用 Web 会话替本人确认**：body `{"userCode":"…"}`，Bearer 为 Web 会话 JWT |
| `POST /api/open-apis/sophcode-cli/auth/device/token` | body `{"deviceCode":"…"}` → `access_token / refresh_token / expires_in` |

即：一次登录的会话即可在服务端完成「申请 → 确认 → 兑换」，不必人工打开授权页；产出的
access/refresh 是 `/code` 控制面凭证（租约 → SAT），与 `/v1` 的 stkp/按量 key 互不通用。

## 三、`keys/reveal` 的二次验证（修订：近期认证窗口内可直接取明文）

链路探测：

1. `POST /token-plan/keys/reveal`（空 body）→ `403 {"status":46001,"code":"SUDO_REQUIRED"}`
2. `POST /sys/login/verify`（空 body）→ `200`，但返回的是**普通会话 token**，
   与 `POST /sys/login/refresh` 的返回结构完全一致（token/expires/refreshToken/secureMode），
   **不含任何 sudo 专用字段**
3. 用该 token 重放 reveal → 仍 `403 SUDO_REQUIRED`

前端实现印证：拦截器命中 `SUDO_REQUIRED` 时不是简单重试，而是设置 `scope` 并弹出
「重新验证身份」对话框（`RecentAuthCancelledError`），用户交互完成后才重放原请求。
该对话框的组件不在首屏 chunk 内，说明是独立加载的模块。

**结论（2026-12-14 修订）**：`reveal` 依赖「近期认证」——**刚通过验证码登录后的窗口内，
`POST /token-plan/keys/reveal {"apiKeyId":<数字>}` 直接 200 返回明文**（实测账号 18457 / org 53751 /
apiKeyId 367196），不弹二次验证；只有窗口外或旧会话才 `403 SUDO_REQUIRED`。
早先「恒 403」的判断是因为当时拿的是过期/非近期会话。

安全上仍是合理取舍：本项目**不引入用户密码中转**、不尝试绕过交互式二次验证；
onboard 只在刚登录的合法窗口内调用一次 reveal，失败（403）则只告警并保留按量密钥。

---

## 四、异常与边界

| 场景 | 表现 | 处理 |
|---|---|---|
| 无 token | 401 `You must log in first` | 提示更新 `SOPHTEAM_SESSION_TOKEN` |
| token 过期 | 401（同上） | 有 refreshToken 时自动续期并落盘 |
| refreshToken 失效 | 401 且续期失败 | 面板提示重新获取会话 |
| 错误 orgId | 400 `ENTITY_NOT_FOUND` | 检查 `SOPHTEAM_ORG_ID` |
| 不存在路径 | 404 `资源不存在` | — |
| 订单不存在 | **200 + result:null** | 调用方判空，不能只看状态码 |
| upgrade/preview | 500 | 已知上游问题，面板降级显示 |

---

## 五、接入现状

| 能力 | 端点 | 面板 |
|---|---|---|
| 组织余额 | `GET /admin/billing` | 账单页 |
| 通用用量五维 | `GET /admin/usage?kind=` | 账单页 |
| 套餐账户 / 奖励 / 每日用量 / 密钥 / 套餐包 | `GET /admin/plan` | 套餐页 |
| 密钥明文（stkp） | `POST {p}/onboard` 内 reveal（近期认证窗口） | 账号池「一键接入」返回 `plan_keys` |

`/admin/plan` 为聚合端点，单项失败仅写入 `errors` 字段，不拖垮整页——
`upgrade/preview` 的 500 因此不影响其余四个维度。

---

## 六、复测方式

```bash
# 单次全量矩阵（需 SOPHTEAM_SESSION_TOKEN 有效）
cd /Users/macstudio/Desktop/wb/sophteam2api
TOKEN=$(grep '^SOPHTEAM_SESSION_TOKEN=' .env | cut -d= -f2-) python3 scripts/api_matrix.py
```

矩阵脚本会逐条打印 `方法 / 路径 / HTTP / 耗时 / 语义`，新增接口时在 `cases` 里追加一行即可。
