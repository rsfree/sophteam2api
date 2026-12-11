"""账号池：单一状态机（健康 / 冷却 / 熔断 / 连败降权 / 模型授权台账）+ 在途租约 + 加权挑选。

设计对照 workbuddy2api 的 `internal/pool`，但错误口径按 SophNet 上游重做：

  workbuddy2api                       sophteam2api
  ------------------------------      ------------------------------------------
  402 余额耗尽 → 冷却到次日 04:00      402 额度不足     → 硬冷却到次日 04:00
  6004 模型级限流 → 模型豁免            403 MODEL_NOT_IN_TOKEN_PLAN → 模型授权台账
  11128 通道校验失败 → 不罚号           403 其他         → 短冷却（不判死）
  401 invalid_token → 标记凭证失效      401 授权不正确   → 标记凭证失效并禁用
  5xx → 喂熔断计数                      5xx              → 喂熔断计数
  内容拦截 / prompt 超长 → 不罚号        400 参数错误     → 不罚号

核心差异：SophNet 的授权是**账号 × 模型**的二维矩阵（一个 key 只开通部分模型），
因此 `model_blocked` 是一等公民 —— 选号阶段就按模型过滤，绝不把注定 403 的
请求发到上游。
"""

from __future__ import annotations

import hashlib
import json
import os
import random
import threading
import time
from dataclasses import dataclass, field
from pathlib import Path
from typing import Iterable

# ---------------------------------------------------------------- 常量

WEIGHTED_RANDOM = "weighted_random"
ROUND_ROBIN = "round_robin"
SEQUENTIAL_EXHAUST = "sequential_exhaust"
VALID_STRATEGIES = (WEIGHTED_RANDOM, ROUND_ROBIN, SEQUENTIAL_EXHAUST)

COOL_HARD = "hard_credit"      # 额度耗尽，等次日恢复
COOL_SOFT = "soft_rate"        # 429 / 403，有界退避
COOL_NOTFOUND = "not_found"

MIN_PICK_GAP = 0.05            # 同一账号两次被选中的最小间隔（秒），防并发撞号
TOP_N = 5                      # 加权随机短名单长度

DAY_START_HOUR = 4             # 硬冷却对齐到次日该点


# ---------------------------------------------------------------- 账号

@dataclass
class Account:
    """一个 stkp- 密钥及其运行时状态。"""

    id: str
    api_key: str
    label: str = ""
    enabled: bool = True
    weight_scale: float = 1.0      # 手动权重倍率，面板可调
    max_in_flight: int = 8         # 0 = 不限

    # 运行时状态（不落盘的派生量除外）
    cooldown_until: float = 0.0
    cooldown_kind: str = ""
    cooldown_reason: str = ""
    breaker_until: float = 0.0
    breaker_fails: int = 0
    degrade_until: float = 0.0
    degrade_fails: int = 0
    model_blocked: dict[str, float] = field(default_factory=dict)  # model -> until
    model_ok: dict[str, float] = field(default_factory=dict)       # model -> last ok at

    in_flight: int = 0
    last_used: float = 0.0
    used_seq: int = 0

    requests: int = 0
    errors: int = 0
    prompt_tokens: int = 0
    completion_tokens: int = 0
    total_tokens: int = 0
    last_error: str = ""
    last_error_at: float = 0.0
    created_at: float = field(default_factory=time.time)

    # ---------------- 判定

    def healthy(self, now: float) -> bool:
        if not self.enabled:
            return False
        if self.cooldown_until > now:
            return False
        if self.breaker_until > now:
            return False
        if self.degrade_until > now:
            return False
        return True

    def healthy_for_model(self, now: float, model: str) -> bool:
        if model and self.model_blocked.get(model, 0.0) > now:
            return False
        return self.healthy(now)

    def in_flight_full(self) -> bool:
        return self.max_in_flight > 0 and self.in_flight >= self.max_in_flight

    def masked_key(self) -> str:
        k = self.api_key
        if len(k) <= 12:
            return k[:4] + "***"
        return f"{k[:8]}***{k[-4:]}"

    # ---------------- 视图

    def view(self) -> dict:
        now = time.time()
        return {
            "id": self.id,
            "label": self.label,
            "key": self.masked_key(),
            "enabled": self.enabled,
            "weight_scale": self.weight_scale,
            "max_in_flight": self.max_in_flight,
            "healthy": self.healthy(now),
            "in_flight": self.in_flight,
            "cooling": self.cooldown_until > now,
            "cooldown_until": self.cooldown_until or None,
            "cooldown_kind": self.cooldown_kind,
            "cooldown_reason": self.cooldown_reason,
            "breaker": self.breaker_until > now,
            "breaker_fails": self.breaker_fails,
            "degraded": self.degrade_until > now,
            "degrade_fails": self.degrade_fails,
            "model_blocked": {
                m: u for m, u in self.model_blocked.items() if u > now
            },
            "model_ok": {m: t for m, t in self.model_ok.items()},
            "requests": self.requests,
            "errors": self.errors,
            "total_tokens": self.total_tokens,
            "last_error": self.last_error,
            "last_error_at": self.last_error_at or None,
            "last_used": self.last_used or None,
            "created_at": self.created_at,
        }

    def to_state(self) -> dict:
        d = self.view()
        d.pop("key", None)
        d["api_key"] = self.api_key
        return d

    @classmethod
    def from_state(cls, d: dict) -> "Account":
        a = cls(id=str(d["id"]), api_key=str(d["api_key"]),
                label=str(d.get("label") or ""),
                enabled=bool(d.get("enabled", True)),
                weight_scale=float(d.get("weight_scale", 1.0) or 1.0),
                max_in_flight=int(d.get("max_in_flight", 8) or 0))
        a.cooldown_until = float(d.get("cooldown_until") or 0)
        a.cooldown_kind = str(d.get("cooldown_kind") or "")
        a.cooldown_reason = str(d.get("cooldown_reason") or "")
        a.breaker_until = float(d.get("breaker_until") or 0)
        a.breaker_fails = int(d.get("breaker_fails") or 0)
        a.degrade_until = float(d.get("degrade_until") or 0)
        a.degrade_fails = int(d.get("degrade_fails") or 0)
        a.model_blocked = {str(k): float(v) for k, v in (d.get("model_blocked") or {}).items()}
        a.model_ok = {str(k): float(v) for k, v in (d.get("model_ok") or {}).items()}
        a.requests = int(d.get("requests") or 0)
        a.errors = int(d.get("errors") or 0)
        a.prompt_tokens = int(d.get("prompt_tokens") or 0)
        a.completion_tokens = int(d.get("completion_tokens") or 0)
        a.total_tokens = int(d.get("total_tokens") or 0)
        a.last_error = str(d.get("last_error") or "")
        a.last_error_at = float(d.get("last_error_at") or 0)
        a.created_at = float(d.get("created_at") or time.time())
        return a


def account_id_for(api_key: str) -> str:
    return hashlib.sha256(api_key.encode()).hexdigest()[:12]


# ---------------------------------------------------------------- 错误分类

def classify(status: int, body: str) -> str:
    """把上游响应归到一组有限的错误种类上。"""
    text = body or ""
    lower = text.lower()
    if status == 401:
        return "creds_dead"
    if status == 402:
        return "hard_credit"
    if status == 403:
        if "model_not_in_token_plan" in lower or "未纳入 token plan" in text:
            return "model_not_entitled"
        return "forbidden"
    if status == 429:
        return "soft_rate"
    if status == 404:
        return "not_found"
    if status == 400:
        return "bad_request"
    if status >= 500:
        return "server"
    return "unknown"


# ---------------------------------------------------------------- 账号池

class Pool:
    """线程安全的账号池。选号路径只用一把锁，短临界区。"""

    def __init__(self, state_path: Path | None = None, cfg: dict | None = None):
        self._lock = threading.RLock()
        self._by_id: dict[str, Account] = {}
        self._pick_seq = 0
        self._cursors: dict[str, tuple[str, str]] = {}   # key -> (strategy, account_id)
        self._state_path = state_path
        self._dirty = False

        c = cfg or {}
        self.strategy = str(c.get("strategy") or WEIGHTED_RANDOM).lower()
        if self.strategy not in VALID_STRATEGIES:
            self.strategy = WEIGHTED_RANDOM
        self.idle_weight_per_hour = float(c.get("idle_weight_per_hour", 0.5))
        self.idle_weight_max = float(c.get("idle_weight_max", 5.0))
        self.breaker_threshold = int(c.get("breaker_threshold", 3))
        self.breaker_cooldown = float(c.get("breaker_cooldown", 30 * 60))
        self.breaker_cooldown_max = float(c.get("breaker_cooldown_max", 6 * 3600))
        self.degrade_threshold = int(c.get("degrade_threshold", 5))
        self.degrade_cooldown = float(c.get("degrade_cooldown", 10 * 60))
        self.soft_rate = float(c.get("soft_rate", 60))
        self.soft_rate_max = float(c.get("soft_rate_max", 2 * 3600))
        self.model_block_ttl = float(c.get("model_block_ttl", 24 * 3600))
        self.default_max_in_flight = int(c.get("max_in_flight", 8))

    # ---------------- 增删改

    def add(self, api_key: str, label: str = "", **kw) -> Account:
        api_key = api_key.strip()
        if not api_key:
            raise ValueError("api_key 不能为空")
        aid = account_id_for(api_key)
        with self._lock:
            existing = self._by_id.get(aid)
            if existing:
                existing.api_key = api_key
                if label:
                    existing.label = label
                for k in ("enabled", "weight_scale", "max_in_flight"):
                    if k in kw and kw[k] is not None:
                        setattr(existing, k, kw[k])
                self._dirty = True
                return existing
            a = Account(id=aid, api_key=api_key, label=label or aid[:6],
                        weight_scale=float(kw.get("weight_scale") or 1.0),
                        max_in_flight=int(kw.get("max_in_flight") or self.default_max_in_flight))
            if kw.get("enabled") is not None:
                a.enabled = bool(kw["enabled"])
            self._by_id[aid] = a
            self._dirty = True
            return a

    def remove(self, aid: str) -> bool:
        with self._lock:
            ok = self._by_id.pop(aid, None) is not None
            if ok:
                self._dirty = True
            return ok

    def get(self, aid: str) -> Account | None:
        with self._lock:
            return self._by_id.get(aid)

    def all(self) -> list[Account]:
        with self._lock:
            return list(self._by_id.values())

    def update(self, aid: str, **fields) -> Account | None:
        allowed = {"label", "enabled", "weight_scale", "max_in_flight"}
        with self._lock:
            a = self._by_id.get(aid)
            if not a:
                return None
            for k, v in fields.items():
                if k in allowed and v is not None:
                    setattr(a, k, v)
            self._dirty = True
            return a

    def reset(self, aid: str | Account) -> Account | None:
        """清空冷却 / 熔断 / 降级 / 模型台账，保留统计。

        接受账号 id 或 Account 对象：管理面传 id，内部恢复流程传对象。
        """
        with self._lock:
            a = aid if isinstance(aid, Account) else self._by_id.get(str(aid))
            if not a:
                return None
            a.cooldown_until = 0.0
            a.cooldown_kind = ""
            a.cooldown_reason = ""
            a.breaker_until = 0.0
            a.breaker_fails = 0
            a.degrade_until = 0.0
            a.degrade_fails = 0
            a.model_blocked.clear()
            self._dirty = True
            return a

    def set_strategy(self, strategy: str) -> None:
        s = strategy.lower()
        if s not in VALID_STRATEGIES:
            raise ValueError(f"未知策略 {strategy}")
        with self._lock:
            self.strategy = s
            self._cursors.clear()
            self._dirty = True

    # ---------------- 选号

    def pick(self, model: str = "", tried: Iterable[str] | None = None) -> Account | None:
        """按过滤链 + 策略选一个账号；无可用返回 None。"""
        tried_set = set(tried or ())
        now = time.time()
        with self._lock:
            cands = [
                a for a in self._by_id.values()
                if a.id not in tried_set
                and a.healthy_for_model(now, model)
                and not a.in_flight_full()
            ]
            if not cands:
                return self._pick_earliest_expiry(now, tried_set, model)

            if self.strategy != WEIGHTED_RANDOM:
                return self._pick_ordered(cands, model, now)

            # 权重预计算：短名单截断与抽签共享同一基准
            scored = [(a, self._weight(a, now)) for a in cands]
            scored.sort(key=lambda x: (-x[1], x[0].id))
            shortlist = scored[:TOP_N]

            # 防撞号：优先选距上次使用已超过 MIN_PICK_GAP 的号
            eligible = [a for a, _ in shortlist if now - a.last_used >= MIN_PICK_GAP]
            if not eligible:
                # 短名单全刚用过 → 全候选里取最久未用（used_seq 保证全序）
                return min(cands, key=lambda a: (a.used_seq, a.id))

            return self._pick_weighted(eligible)

    def _weight(self, a: Account, now: float) -> float:
        w = 1.0
        if a.last_used <= 0:
            w += self.idle_weight_max
        else:
            idle = (now - a.last_used) / 3600.0 * self.idle_weight_per_hour
            w += max(0.0, min(idle, self.idle_weight_max))
        return w * max(0.01, a.weight_scale)

    def _pick_weighted(self, cands: list[Account]) -> Account:
        total = sum(self._weight(a, time.time()) for a in cands)
        if total <= 0:
            return random.choice(cands)
        r = random.uniform(0, total)
        upto = 0.0
        for a in cands:
            upto += self._weight(a, time.time())
            if upto >= r:
                return a
        return cands[-1]

    def _pick_ordered(self, cands: list[Account], model: str, now: float) -> Account:
        cands = sorted(cands, key=lambda a: a.id)
        key = f"{model}\x1f{self.strategy}"
        cursor = self._cursors.get(key)
        selected = None
        if cursor and cursor[0] == self.strategy and self.strategy == SEQUENTIAL_EXHAUST:
            selected = next((a for a in cands if a.id == cursor[1]), None)
        if selected is None:
            if cursor and cursor[0] == self.strategy:
                selected = next((a for a in cands if a.id > cursor[1]), cands[0])
            else:
                selected = cands[0]
        self._cursors[key] = (self.strategy, selected.id)
        self._dirty = True
        return selected

    def _pick_earliest_expiry(self, now: float, tried: set[str], model: str) -> Account | None:
        """全冷却兜底：从冷却账号里挑最早恢复的一个。禁用/凭证失效的不参与。

        模型授权台账必须在这里同样生效：否则「所有账号都对模型 M 无权限」会被
        误判成「只是都在冷却」，每来一个 M 请求就白打一次上游 403。
        """
        cands = [
            a for a in self._by_id.values()
            if a.id not in tried
            and a.enabled
            and not (model and a.model_blocked.get(model, 0.0) > now)
        ]
        if not cands:
            return None
        if self.strategy != WEIGHTED_RANDOM:
            return None  # 有序策略等待恢复，不提前试探
        return min(cands, key=lambda a: max(a.cooldown_until, a.breaker_until, a.degrade_until))

    # ---------------- 在途

    def acquire(self, a: Account) -> bool:
        with self._lock:
            if a.max_in_flight > 0 and a.in_flight >= a.max_in_flight:
                return False
            a.in_flight += 1
            self._pick_seq += 1
            a.last_used = time.time()
            a.used_seq = self._pick_seq
            a.requests += 1
            return True

    def release(self, a: Account) -> None:
        with self._lock:
            if a.in_flight > 0:
                a.in_flight -= 1

    # ---------------- 结果记账

    def note_success(self, a: Account, model: str = "", usage: dict | None = None) -> None:
        with self._lock:
            a.breaker_fails = 0
            a.degrade_fails = 0
            if model:
                a.model_ok[model] = time.time()
                a.model_blocked.pop(model, None)
            if isinstance(usage, dict):
                pt = int(usage.get("prompt_tokens") or 0)
                ct = int(usage.get("completion_tokens") or 0)
                tt = int(usage.get("total_tokens") or (pt + ct))
                a.prompt_tokens += pt
                a.completion_tokens += ct
                a.total_tokens += tt
            self._dirty = True

    def note_error(self, a: Account, model: str, status: int, body: str) -> dict:
        """按错误种类施加冷却/熔断/台账，返回处置摘要（供日志与响应头）。"""
        kind = classify(status, body)
        now = time.time()
        action: dict = {"kind": kind, "status": status, "retry_other": True}

        with self._lock:
            a.errors += 1
            a.last_error = f"{status} {kind}"
            a.last_error_at = now

            if kind == "model_not_entitled":
                # 账号本身健康，只是该模型未开通：写模型台账，长期跳过该模型
                a.model_blocked[model or "*"] = now + self.model_block_ttl
                a.model_ok.pop(model, None)
                action.update(retry_other=True, cooldown=None,
                              note=f"model '{model}' 未在套餐内，已对账号 {a.label} 打 24h 跳过标记")
                self._dirty = True
                return action

            if kind == "creds_dead":
                a.enabled = False
                a.cooldown_reason = "凭证失效（401）"
                action.update(retry_other=True, cooldown=None, disabled=True,
                              note=f"账号 {a.label} 凭证失效，已自动禁用")
                self._dirty = True
                return action

            if kind == "hard_credit":
                until = _next_day_at(now, DAY_START_HOUR)
                a.cooldown_until = until
                a.cooldown_kind = COOL_HARD
                a.cooldown_reason = "额度不足"
                action.update(cooldown=COOL_HARD, until=until)
                self._dirty = True
                return action

            if kind in ("soft_rate", "forbidden"):
                d = self._soft_duration(a, retry_after=body)
                a.cooldown_until = max(a.cooldown_until, now + d)
                a.cooldown_kind = COOL_SOFT
                a.cooldown_reason = "429 限流" if kind == "soft_rate" else "403 拒绝"
                action.update(cooldown=COOL_SOFT, until=a.cooldown_until)
                self._dirty = True
                return action

            if kind == "not_found":
                a.cooldown_until = max(a.cooldown_until, now + 30)
                a.cooldown_kind = COOL_NOTFOUND
                a.cooldown_reason = "上游 404"
                action.update(cooldown=COOL_NOTFOUND, until=a.cooldown_until)
                self._dirty = True
                return action

            if kind == "bad_request":
                # 请求本身的问题，不罚账号
                action.update(retry_other=False, note="参数错误，不换号")
                return action

            if kind == "server":
                a.breaker_fails += 1
                if a.breaker_fails >= self.breaker_threshold:
                    d = min(self.breaker_cooldown * (2 ** (a.breaker_fails - self.breaker_threshold)),
                            self.breaker_cooldown_max)
                    a.breaker_until = now + d
                    action.update(breaker=True, until=a.breaker_until)
                self._dirty = True
                return action

            # unknown：只记计数
            self._dirty = True
            return action

    def _soft_duration(self, a: Account, retry_after: str = "") -> float:
        if retry_after:
            try:
                v = float(retry_after.strip())
                if v > 0:
                    return min(v, self.soft_rate_max)
            except Exception:
                pass
        streak = max(0, a.degrade_fails)
        d = min(self.soft_rate * (2 ** min(streak, 8)), self.soft_rate_max)
        a.degrade_fails = streak + 1
        return d

    # ---------------- 统计

    def stats(self) -> dict:
        now = time.time()
        with self._lock:
            accts = list(self._by_id.values())
            healthy = [a for a in accts if a.healthy(now)]
            return {
                "accounts": len(accts),
                "healthy": len(healthy),
                "cooling": len([a for a in accts if a.cooldown_until > now]),
                "breaker": len([a for a in accts if a.breaker_until > now]),
                "disabled": len([a for a in accts if not a.enabled]),
                "in_flight": sum(a.in_flight for a in accts),
                "requests": sum(a.requests for a in accts),
                "errors": sum(a.errors for a in accts),
                "total_tokens": sum(a.total_tokens for a in accts),
                "strategy": self.strategy,
                "models_seen": sorted({m for a in accts for m in a.model_ok}),
            }

    def view(self) -> list[dict]:
        with self._lock:
            return [a.view() for a in sorted(self._by_id.values(), key=lambda x: x.id)]

    def model_matrix(self) -> dict[str, list[str]]:
        """账号 × 模型 授权矩阵：model -> [可用账号 label]。"""
        now = time.time()
        out: dict[str, list[str]] = {}
        with self._lock:
            for a in self._by_id.values():
                if not a.enabled:
                    continue
                for m in a.model_ok:
                    if a.model_blocked.get(m, 0) > now:
                        continue
                    out.setdefault(m, []).append(a.label or a.id)
        return out

    # ---------------- 持久化

    def load(self) -> None:
        if not self._state_path or not self._state_path.is_file():
            return
        try:
            data = json.loads(self._state_path.read_text(encoding="utf-8"))
        except Exception:
            return
        with self._lock:
            for d in data.get("accounts") or []:
                try:
                    a = Account.from_state(d)
                    self._by_id[a.id] = a
                except Exception:
                    continue
            if data.get("strategy"):
                s = str(data["strategy"]).lower()
                if s in VALID_STRATEGIES:
                    self.strategy = s
            self._dirty = False

    def save(self, force: bool = False) -> None:
        if not self._state_path:
            return
        with self._lock:
            if not (self._dirty or force):
                return
            payload = {
                "version": 1,
                "saved_at": time.time(),
                "strategy": self.strategy,
                "accounts": [a.to_state() for a in self._by_id.values()],
            }
            self._dirty = False
        tmp = self._state_path.with_suffix(".tmp")
        tmp.parent.mkdir(parents=True, exist_ok=True)
        tmp.write_text(json.dumps(payload, ensure_ascii=False, indent=1), encoding="utf-8")
        os.replace(tmp, self._state_path)

    def bootstrap_from_env(self, raw: str) -> int:
        """从逗号分隔的密钥串初始化；已存在的账号不覆盖运行时状态。"""
        n = 0
        for k in (raw or "").split(","):
            k = k.strip()
            if k:
                self.add(k)
                n += 1
        return n


def _next_day_at(now: float, hour: int) -> float:
    lt = time.localtime(now)
    target = time.mktime((lt.tm_year, lt.tm_mon, lt.tm_mday, hour, 0, 0, 0, 0, -1))
    if target <= now:
        target += 86400
    return target
