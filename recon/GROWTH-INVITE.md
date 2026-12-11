# Sophteam 增长（链式邀请）接口实测

- 落地页：`https://sophteam.sophnet.com/?invite=<code>`（也可 `?kol=<code>`、`/r/<campaign>`）
- 前端：`/assets/main-D0OjtdzH.js`（Vue SPA，增长模块与聊天/Agent 同包）
- 鉴权：**与团队域同一套 Web 会话 JWT**（`Authorization: Bearer <access_token>`），
  与推理侧 `stkp-` 互不通用
- 与福利中心是**两套完全独立的邀请体系**（见 §5）

## 1. 前端参数捕获（决定"链接怎么发"）

```js
// main-*.js
localStorage["sophteam.growth.ref.v1"] = {kind:"invite"|"kol", code, saved_at}
// TTL = 10080 分钟（7 天）；URL 里的 invite/kol 参数会被 history.replaceState 立即抹掉
// 校验正则 ^[A-Za-z0-9_-]{4,64}$
```

- `?invite=` → `kind=invite`（普通邀请）；`?kol=` → `kind=kol`（KOL 渠道，金额不同）
- `/r/<campaign>` → 另存 `sophteam.growth.campaign.v1`，走 `campaigns/*` 归因，不参与邀请奖励
- 已领过的码记在 `sophteam.growth.claimed.v1`（最多 50 条，防重复提交）

## 2. 接口清单

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/api/sophteam/v1/growth/me` | 本人增长档案：邀请码/链接、四档金额、邀请明细、发放记录 |
| POST | `/api/sophteam/v1/growth/claim` | body `{"kind":"invite"\|"kol","code":"..."}`，**新用户领取被邀请奖励（一次性、不可逆）** |
| POST | `/api/sophteam/v1/growth/welcome` | 老用户欢迎金（无 body） |
| POST | `/api/sophteam/v1/campaigns/{code}/clicks` | 活动点击埋点 |
| POST | `/api/sophteam/v1/campaigns/attribute` | 活动归因 |

错误口径（growth 域）：`401/403/404/409/422/503`；码不存在时 `404 + code=growth_code_not_found`，
前端视为"链接失效，本次不发奖励"并清掉本地码。

## 3. 金额与状态（前端常量 + 接口字段）

| 项 | 值 | 来源 |
|---|---|---|
| 邀请人奖励（老用户） | 30 元赠送金 | `inviter_reward_yuan`（缺省 30） |
| 被邀请人奖励（新用户） | 30 元赠送金 | `invitee_reward_yuan`（缺省 30） |
| KOL 渠道被邀请人 | 50 元 | `kol_invitee_reward_yuan`（缺省 50） |
| 老用户欢迎金 | 20 元 | `welcome_reward_yuan`（缺省 20） |

发放状态机：`pending`（待发）→ `granted`（已发）/ `pending_phone`（待手机号）/
`retrying`（失败重试）/ `cancelled`（不发放，含 `platform_duplicate` 平台已有发放记录）。

## 4. 拒绝原因码（`grant_reason`）—— 这就是"链"能走多远的边界

| code | 文案 | 含义 |
|---|---|---|
| `not_new_user` | 仅限新用户 | 被邀请人必须新用户 |
| `claim_expired` | 已超过领取时间 | 超过 `claim_until`（实测窗口 7 天） |
| `no_phone` | 待绑定手机号 | 未绑手机号不发 |
| `phone_digest_unavailable` | 待核验手机号 | 手机号摘要不可用 |
| `phone_reused` | 该手机号已领过 | **手机号维度去重** |
| `self_invite` | 不能邀请自己 | 邀请人/被邀请人手机号相同 |
| `inviter_not_member` | 邀请人未使用 Sophteam | 邀请人无有效团队身份 |
| `already_rewarded` | 已领过老用户欢迎金 | 欢迎金一生一次 |
| `email_account` | 邮箱注册账号不发奖励 | 必须手机号注册 |

另：登录侧对虚拟号段直接拒绝（`20123 暂不支持虚拟号段`）。

## 5. 与福利中心邀请的区别（易混，务必分清）

| | 福利域 `www.sophnet.com` | 增长域 `sophteam.sophnet.com` |
|---|---|---|
| 码字段 | `/api/sys/user/invite/code` → `inviteCode` | `/growth/me` → `invite_code` |
| 示例（账号 217041） | `QE747H` | `0OZF0W` |
| 奖励 | 福利 token（K 为单位） | 赠送金（元） |
| 绑定接口 | `GET /api/sys/user/invite/code/bind?inviteCode=` | `POST /growth/claim` |
| 可否解绑 | 否 | 否 |

**两套码不互通**：把福利码 `QE747H` 拼进 `sophteam.sophnet.com/?invite=` 的链接，
增长域大概率判 `growth_code_not_found` 或 `self_invite`（同一账号）。

## 6. 实测记录（2026-12-11 23:0x，账号 217041 / org 249796）

```json
GET /api/sophteam/v1/growth/me
{"status":"ok","invite_code":"0OZF0W",
 "invite_url":"https://sophteam.sophnet.com/?invite=0OZF0W",
 "inviter_reward_yuan":30,"invitee_reward_yuan":30,
 "kol_invitee_reward_yuan":50,"welcome_reward_yuan":20,
 "new_user":true,"claim_until":1797081915013,
 "attribution":null,
 "invited":{"total":0,"rewarded":0,"pending_phone":0},
 "rewards_yuan_total":0,"records":[],
 "credit":{"status":"done","limit":100}}
```

- `claim_until` = **2026-12-12 21:25:15**（本地时区），即该账号作为"新用户"领邀请奖励的截止时间
- `attribution: null` ⇒ 尚未被任何邀请码归因，仍可领取**一次**
- `new_user: true` 且邀请明细全 0 ⇒ 只当过被邀请人候选，还没拉过人

## 7. 结论（链式邀请 1→2→3 的真实约束）

1. **每一跳都需要一张独立的真实手机号**：`phone_reused` + `self_invite` + 虚拟号段拒绝，
   构成手机号维度的硬去重；同一手机号无法形成链。
2. **奖励对象是"人"不是"账号"**：赠送金按手机号摘要判重，注册多个账号不能重复领。
3. **老用户欢迎金一生一次**（`already_rewarded`），不能作为循环收益。
4. **领取不可逆**，且只有一次机会（`claim_until` 到期即作废）。
5. 因此"无成本自动链"不存在；本项目**不实现跨账号绑码/刷邀请**，
   只提供单账号只读档案 + 显式领取。
