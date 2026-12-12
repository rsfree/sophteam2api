# SophNet 福利中心接口实测

- 页面：`https://www.sophnet.com/organization/welfare`（另有 `/organization/invite`）
- 前端：Vue SPA，接口层在 `redirect-DmrxZbRL.js`（`const u="/sys/checkin"`，`Pe=e=>\`/api${e}\``）
- 页面组件：`welfare-CBhhdtDk.js`、`invite-B-l7CkQu.js`、`useInvite-CYNWfokR.js`
- 鉴权：**Web 会话 JWT**，`Authorization: Bearer <access_token>`
- 与推理侧完全隔离：`stkp-` 调 `/api/sys/*` 不认，会话 JWT 调 `/api/open-apis/*` 返回
  `401 授权信息不正确`

## 1. 接口清单

| 方法 | 路径 | 参数 | 说明 |
|---|---|---|---|
| GET | `/api/sys/checkin/welfare` | - | 全量快照：签到状态 + 任务 + token 汇总 |
| POST | `/api/sys/checkin/do` | - | 签到 |
| POST | `/api/sys/checkin/task/claim` | `taskKey`（query） | 领取任务奖励 |
| POST | `/api/sys/checkin/interact/report` | `durationSeconds`、`clientType=web`、可选 `botId`/`sessionId`（query） | 上报 bot 交互时长 |
| GET | `/api/sys/checkin/token/transactions` | `page`、`size` | 福利 token 流水（Spring Page） |
| POST | `/api/sys/checkin/token/withdraw` | **无参数即「全部提现」**（见 §6.5） | 提现到组织余额，不可逆 |
| GET | `/api/sys/user/invite/code` | - | 本人邀请码 / 链接 |
| GET | `/api/sys/user/invite/statistics/info` | - | 邀请统计 |
| GET | `/api/sys/user/invite/list` | `pageNum`、`pageSize` | 受邀请人列表 |
| GET | `/api/sys/user/invite/code/bind/judge` | - | 是否已绑码（只读） |
| GET | `/api/sys/user/invite/code/bind` | `inviteCode` | **绑定邀请码（写操作）** |
| POST | `/api/sys/login/refresh` | body `{"refreshToken": "..."}` | 刷新会话 |

> 注意 `bind` 与 `bind/judge` 都是 GET：`judge` 只读，`bind` 是真实写操作。
> 前者容易误当成「校验」，后者一旦调用即绑定，且没有解绑接口。

## 2. 响应壳与错误口径

```json
{"status":0,"message":"请求成功","result":{...},"timestamp":1796995747581,"error":null}
```

`status != 0` 或 `error != null` 即业务失败，`request_id` 可用于对账。

| HTTP | status | code | message | 语义 |
|---|---|---|---|---|
| 422 | 1 | `BUSINESS_FAIL` | 今日已签到 | 幂等成功，不是错误 |
| 422 | 1 | `BUSINESS_FAIL` | 任务未完成 | 未达阈值 |
| 422 | 1 | `BUSINESS_FAIL` | 上报过于频繁，请10秒后再试 | 上报频率限制 |
| 401 | 10023 | `REFRESH_TOKEN_EXPIRED` | refresh token is not valid | 会话失效 |
| 400 | 1 | - | refreshToken不能为空 | 刷新参数缺失 |

## 3. 签到

```json
{"checkInDate":"2026-12-11","dailyReward":100000,"milestoneReward":0,"totalReward":100000,
 "currentContinuousDays":1,"milestoneDesc":null,"tokenBalance":100000,
 "nextMilestone":{"days":3,"reward":100000,"remainingDays":2}}
```

- 每日 100,000 tokens；连续第 3 天额外 +100,000
- 重复签到返回 `422 今日已签到`（实测）
- `todayPotentialReward` 在签到后归零，属于正常

## 4. 每日任务

```json
{"taskKey":"interact_3min","taskName":"使用bot交互3分钟","taskType":"INTERACT",
 "threshold":180,"currentProgress":0,"completed":false,"rewarded":false,"rewardTokens":30000}
```

| taskKey | 阈值 | 单位 | 奖励 |
|---|---|---|---|
| `interact_3min` | 180 | 秒 | 30,000 |
| `interact_10min` | 600 | 秒 | 150,000 |
| `interact_30min` | 1800 | 秒 | 600,000 |
| `recharge_100` | 10000 | 分（¥100） | 7,000,000 |

**关键实测结论：达标后平台会自动到账**。3 分钟任务达到 180 秒后，`rewarded` 直接变 `true`，
余额从 100,000 变成 130,000，无需调用 `task/claim`。因此 `claim` 只作为兜底路径保留。

## 5. 交互时长上报（本页最关键的接口）

```
POST /api/sys/checkin/interact/report?durationSeconds=15&clientType=web
 -> {"todayTotal":46,"dailyLimit":7200,"accepted":15}
```

- **服务端信任客户端上报的秒数**，没有服务端侧的时间证明
- `accepted` 可能小于上报值：服务端按日上限 / 频率裁剪，必须按 `accepted` 记账
- `dailyLimit = 7200`（2 小时/日）
- 两次上报间隔 **< 10 秒**会被拒（`422 上报过于频繁`）
- `botId` / `sessionId` 可选，`clientType` 默认 `web`

正因如此，本项目的实现把「不虚报」写成了结构性约束而不是自律条款：

1. 每拍先真实调用一次 `chat/completions`（走号池、真实计费）；
2. 仅当调用成功，才把这段墙钟计入可上报时长；
3. 调用失败则把游标推到当前时刻，失败区间永久作废；
4. 游标只随 `accepted` 前进 ⇒ `reported ≤ now - startedAt` 恒成立（有单测锁死）。

## 6. 邀请

```json
GET /api/sys/user/invite/code
{"inviteCode":"QE747H","inviteUrl":"https://www.sophnet.com?code=QE747H"}

GET /api/sys/user/invite/statistics/info
{"totalInviteCount":0,"monthInviteCount":0,"rechargeCount":0,
 "currentInviteRewardAmount":null,"totalInviteRewardAmount":null}

GET /api/sys/user/invite/code/bind/judge
{"isBind":false,"bindInviteCode":null,"rewardInfo":null,"rewardRate":null}
```

- 金额字段可为 `null`，解析时必须用指针或兜底 0
- `bind` 实测对老账号返回 `500 服务器繁忙`（上游限制，非参数错误）
- 绑定不可逆，面板要求显式 `confirm=true`

## 6.5 提现（2026-12-12 实测一次，代价已付）

```
POST /api/sys/checkin/token/withdraw   body {}
 -> {"tokensWithdrawn":230000,"cnyAmount":0.4600,"tokenBalanceAfter":0,
     "cnyBalanceAfter":-0.62,"tokensPerCny":500000}
```

- **兑换比例：500,000 tokens = ¥1**（服务端直接回 `tokensPerCny`）
- 🔴 **空 body = 全部提现**。`amount` 不是必填；缺省即清空余额。
  也就是说资金类接口不能靠「空请求」探语义——这是本条最贵的教训（230K 一次清空）。
- 提现进**组织余额**，不是现金：`currentBalance 98.92 → 99.38`、`currentDebt 1.08 → 0.62`，
  实际效果是抵扣欠费。
- 流水：`type=WITHDRAW`、`amount=-230000`、`balanceAfter=0`、
  `description="提现 230000 Token → ¥0.4600"`；`tokenSummary.totalWithdrawn` 同步 +230000。
- 没有反向接口，`totalWithdrawn` 只增不减。

价值换算（按 500K:1）：

| 来源 | tokens | 折合 |
|---|---|---|
| 每日签到 | 100,000 | ¥0.20 |
| 连续 3 天里程碑 | 100,000 | ¥0.20 |
| 交互 3 分钟 | 30,000 | ¥0.06 |
| 交互 10 分钟 | 150,000 | ¥0.30 |
| 交互 30 分钟 | 600,000 | ¥1.20 |
| 充值 ¥100 赠 | 7,000,000 | ¥14.00（回报率 14%） |

结论：福利 token 是「签到积分」量级，日常收益以「分」计；真正的杠杆只有充值返利。

## 7. 会话刷新

```
POST /api/sys/login/refresh  {"refreshToken":"..."}
 -> {"token":"...","refreshToken":"...","expires":"...","refreshExpires":"..."}
```

- **refresh token 一次性轮换**：刷新后旧值即失效
- 因此全会话凭证只允许一处维护：`internal/welfare` 持有，其他模块（余额 / 用量）
  通过 `Client.GetRaw` 借道，避免各自续期互相作废
- 桌面客户端 `business-auth.bin`（safeStorage v10）里也是同一套字段

## 8. 验收记录（2026-12-11）

| 项 | 结果 |
|---|---|
| 签到 | +100,000，连续 1 天，重复签到正确识别为已签到 |
| 交互会话 46 秒 | `reported=46 / elapsed=50 / chats=3 / fails=0` |
| 交互会话 140 秒 | `reported=140 / elapsed=152 / chats=10 / fails=0`，上限不变式成立 |
| 任务达标 | `interact_3min` 进度 180 → `completed=true` 且 `rewarded=true` |
| 余额变化 | 100,000 → 130,000（+30,000，自动到账） |
| 邀请 | 码 `QE747H`、统计全 0、未绑码 |
| 面板 | `/admin` 200，福利页签可用 |
