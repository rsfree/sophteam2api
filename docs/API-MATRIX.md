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

---

## 三、`keys/reveal` 的二次验证（结论：不可服务端代劳）

链路探测：

1. `POST /token-plan/keys/reveal`（空 body）→ `403 {"status":46001,"code":"SUDO_REQUIRED"}`
2. `POST /sys/login/verify`（空 body）→ `200`，但返回的是**普通会话 token**，
   与 `POST /sys/login/refresh` 的返回结构完全一致（token/expires/refreshToken/secureMode），
   **不含任何 sudo 专用字段**
3. 用该 token 重放 reveal → 仍 `403 SUDO_REQUIRED`

前端实现印证：拦截器命中 `SUDO_REQUIRED` 时不是简单重试，而是设置 `scope` 并弹出
「重新验证身份」对话框（`RecentAuthCancelledError`），用户交互完成后才重放原请求。
该对话框的组件不在首屏 chunk 内，说明是独立加载的模块。

**结论**：reveal 依赖客户端侧交互式重新认证，服务端无法在不引入用户密码中转的前提下复现。
故本项目的面板**不暴露该操作**，只展示密钥掩码与最近使用时间，并在界面标注明文需在控制台验证后查看。

安全性上这是合理取舍：把用户密码经过自建服务中转，风险远大于一次手工复制密钥的便利。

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
| 密钥明文 | — | 不开放（见第三节） |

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
