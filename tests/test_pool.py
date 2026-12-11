"""号池关键行为自检。运行：uv run python tests/test_pool.py

覆盖：模型台账过滤、403 不罚号、402 硬冷却、429 退避、熔断、401 禁用、
400 不换号、三策略、加权分布、全冷却兜底、全池无权限。
"""
import sys, time, collections
sys.path.insert(0, str(__import__("pathlib").Path(__file__).resolve().parents[1] / "src"))
from sophteam2api.pool import Pool, COOL_HARD, COOL_SOFT

p = Pool(None, cfg={"max_in_flight": 4})
a = p.add("stkp-aaaa1111", "A")
b = p.add("stkp-bbbb2222", "B")
c = p.add("stkp-cccc3333", "C")
assert len(p.all()) == 3

# 1) 模型台账：A 对 M 无权限 → pick(M) 不应返回 A
p.note_error(a, "M", 403, '{"error":{"code":"MODEL_NOT_IN_TOKEN_PLAN"}}')
picked = {p.pick("M").id for _ in range(50)}
assert a.id not in picked, f"A 不应被选中: {picked}"
print("1) 模型台账过滤 OK ->", sorted(picked))

# 2) 403 不冷却账号：A 对其他模型仍可用
assert a.healthy(time.time()) and a.enabled
print("2) 403 未禁用/未冷却账号 OK")

# 3) 硬冷却：402 应冷却到次日 04:00
p.note_error(b, "M", 402, "余额不足")
assert b.cooldown_until > time.time() + 3600, b.cooldown_until
print("3) 402 硬冷却 OK ->", b.cooldown_kind, round((b.cooldown_until-time.time())/3600, 1), "h")

# 4) 429 指数退避且封顶
p.reset(b)
d1 = p._soft_duration(b, "")
p.note_error(b, "M", 429, "")
d2 = p._soft_duration(b, "")
assert d2 > d1, (d1, d2)
print("4) 429 退避增长 OK ->", d1, "->", d2)

# 5) 熔断：连续 5xx 达到阈值
p.reset(c)
for i in range(3):
    act = p.note_error(c, "M", 500, "boom")
assert c.breaker_until > time.time(), "熔断未触发"
print("5) 熔断 OK -> fails=", c.breaker_fails, "action=", act.get("breaker"))

# 6) 401 自动禁用
p.reset(c)
p.note_error(c, "M", 401, "授权信息不正确")
assert not c.enabled
print("6) 401 自动禁用 OK")

# 7) bad_request 不罚号
p.reset(c); c.enabled = True
act = p.note_error(c, "M", 400, "bad")
assert act["retry_other"] is False
print("7) 400 不换号 OK ->", act["retry_other"])

# 8) 三策略都能选出账号
p.reset(a); p.reset(b); p.reset(c)
for s in ("weighted_random", "round_robin", "sequential_exhaust"):
    p.set_strategy(s)
    got = collections.Counter(p.pick("X").id for _ in range(30))
    assert len(got) >= 1
    print(f"8) 策略 {s} OK -> 覆盖 {len(got)} 个账号")

# 9) 加权分布：等权重 + 闲置补偿应三号均沾
p.set_strategy("weighted_random")
dist = collections.Counter(p.pick("X").id for _ in range(300))
print("9) 分布 OK ->", {k: v for k, v in dist.items()})
assert len(dist) == 3, dist

# 10) 全部冷却 → 最早恢复者兜底
for x in (a, b, c):
    x.cooldown_until = time.time() + 100
    x.cooldown_kind = COOL_SOFT
a.cooldown_until = time.time() + 10
assert p.pick("X").id == a.id
print("10) 全冷却兜底 OK -> 选最早恢复的 A")

print("\n全部通过")

# 11) 回归：所有账号对模型 M 都无权限时，pick 必须返回 None（不能走冷却兜底碰运气）
p2 = Pool(None, cfg={})
x = p2.add("stkp-xxxx", "X")
y = p2.add("stkp-yyyy", "Y")
p2.note_error(x, "M2", 403, '{"error":{"code":"MODEL_NOT_IN_TOKEN_PLAN"}}')
p2.note_error(y, "M2", 403, '{"error":{"code":"MODEL_NOT_IN_TOKEN_PLAN"}}')
assert p2.pick("M2") is None, "全池无权限时不应返回账号"
print("11) 全池无权限 -> None OK")
