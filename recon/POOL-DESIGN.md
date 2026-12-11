# 号池设计（对照 workbuddy2api）

本文记录 `sophteam2api` 号池的设计来源与在上游口径上的重新映射。
参考实现：`~/WorkBuddy/workbuddy2api/internal/pool`（Go）。

---

## 1. 参考实现抽出的四条原则

| 原则 | workbuddy2api 的做法 | 为什么值得照搬 |
|---|---|---|
| **单一状态机** | `entry` 上聚合 cooldown / breaker / degrade / modelCooldowns，`healthy()` 一处判定 | 状态分散会导致"某处放行、某处拦截"的不一致 |
| **先过滤后抽签** | 候选过滤（tried / healthy / 保底 / 在途）→ 权重 → 短名单 → 加权随机 | 把"不该用"和"用谁更好"分开，避免用权重表达硬约束 |
| **错误分类处置** | 402 冷却到次日、429 精确对齐 reset、11128 不罚号、401 标死 | 不是所有错误都是账号的错；一刀切会把号池快速打空 |
| **失败可换号** | 请求级 `tried` 集合 + 多账号重试 | 单号偶发失败不该暴露给调用方 |

`sophteam2api` 全部沿用，仅替换错误口径。

## 2. 与上游的映射

SophNet 的错误面比 WorkBuddy 窄，但多了一个 WorkBuddy 没有的维度：
**授权是「账号 × 模型」的二维矩阵**（`stkp-` 密钥的套餐只开通部分模型）。

因此 `model_blocked` 在 `sophteam2api` 里是**一等公民**，而不是 WorkBuddy 里的
"6004 模型级冷却"（那是限流，会自愈）。这里记录的是**权限缺失**，TTL 更长（默认 24h）。

| 上游响应 | 归类 | 处置 | 换号 |
|---|---|---|---|
| `401 授权信息不正确` | creds_dead | 禁用账号 | 是 |
| `402` 额度不足 | hard_credit | 冷却到次日 04:00 | 是 |
| `403 MODEL_NOT_IN_TOKEN_PLAN` | model_not_entitled | **只对「账号×模型」打标，不禁号不冷却** | 是 |
| `403` 其他 | forbidden | 软冷却（指数退避） | 是 |
| `429` | soft_rate | 软冷却（支持 `Retry-After`） | 是 |
| `404` | not_found | 固定 30s 冷却 | 是 |
| `400` | bad_request | 不罚账号 | **否** |
| `5xx` | server | 熔断计数，达阈值熔断 | 是 |

关键差异：`403 MODEL_NOT_IN_TOKEN_PLAN` 若按 `forbidden` 处理，一个只开通 GLM-5.2 的
账号调 DeepSeek 就会把自己冷却掉——而它其实完全健康。这是本设计里最容易踩的坑。

## 3. 选号链路

```
pick(model, tried)
├── 候选 = { a | a.id ∉ tried
│               ∧ a.healthy_for_model(now, model)   # 含 model_blocked
│               ∧ ¬a.in_flight_full() }
├── 候选为空 → 兜底（同样按 model_blocked 过滤）→ 仍为空返回 None
├── 策略 ≠ weighted_random → 有序游标（round_robin / sequential_exhaust）
└── weighted_random
    ├── weight = (1 + min(闲置小时×0.5, 5)) × weight_scale
    ├── 按权重降序取 Top5
    ├── 优先选距上次使用 ≥ MIN_PICK_GAP(50ms) 的
    └── 全部刚用过 → 全候选取 used_seq 最小（严格全序，不依赖时钟精度）
```

权重公式与 workbuddy2api 的差异：去掉 credits 项（SophNet 无余额查询接口），
保留 1.0 基数与闲置补偿，增加手动 `weight_scale` 便于面板调权。

### 三种策略

| 策略 | 语义 | 适用 |
|---|---|---|
| `weighted_random` | Top5 内加权随机，打散热点 | 默认，多号均衡 |
| `round_robin` | 按 id 顺序轮转 | 需要确定性分摊 |
| `sequential_exhaust` | 固定用一个号，直到它不可用才推进 | 集中消耗单号额度 |

## 4. 关键不变式

1. **模型台账在选号阶段生效**，绝不把注定 403 的请求发到上游。
   实测：修复前 385ms 打穿一次上游，修复后 3.6ms 本地拒绝。
2. **403 模型未开通不改变账号健康度**。测试：A 号打上 M 的台账后，
   `pick(M)` 50 次均不返回 A，而 A 对其他模型仍可用。
3. **全冷却兜底必须仍遵守模型台账**，否则会退化成"每次请求都白交一次 403 学费"。
4. **在途租约在流式响应结束才释放**，避免长连接占满槽位后又立刻被选走同一账号。
5. **禁用/凭证失效账号永不参与兜底**。

## 5. 自检覆盖

`tests/test_pool.py`（11 项）：

```
1) 模型台账过滤      2) 403 不禁用账号     3) 402 硬冷却
4) 429 指数退避      5) 熔断              6) 401 自动禁用
7) 400 不换号        8) 三策略可选         9) 加权分布均沾
10) 全冷却兜底      11) 全池无权限 → None
```

## 6. 未移植的部分

| workbuddy2api 能力 | 是否需要 | 原因 |
|---|---|---|
| 出口隔离（egress 多 IP / SOCKS5 池） | 暂不需要 | SophNet 未见 IP 级风控；需要时再加 |
| 会话粘性（session_sticky） | 可选 | 当前按请求轮换；Agent 长会话需要时再引入 |
| 签到 / 保活 / 余额刷新定时任务 | 不需要 | SophNet 是 API 计费，无签到任务 |
| 风控熔断（批量封号叫停） | 建议 | 若出现批量 401，可复用 `mark_creds_dead` 计数 |
| 成本分层（实测免费优先） | 不需要 | 无等价的上游成本观测 |
| 积分保底（credit_floor） | 不需要 | 无余额查询接口 |
