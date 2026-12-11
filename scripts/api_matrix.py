#!/usr/bin/env python3
"""SophNet 平台接口实测矩阵。

用法：
    cd /Users/macstudio/Desktop/wb/sophteam2api
    python3 scripts/api_matrix.py

凭据来源（优先级）：
    1) 环境变量 SOPHTEAM_SESSION_TOKEN
    2) 本目录上级 .env 中的 SOPHTEAM_SESSION_TOKEN

退出码：期望状态码与实际不符时返回 1，便于接入 CI。
"""

from __future__ import annotations

import json
import os
import re
import sys
import time
import urllib.error
import urllib.request
from pathlib import Path

BASE = "https://www.sophnet.com"
ROOT = Path(__file__).resolve().parents[1]


def load_env() -> dict[str, str]:
    env = {}
    f = ROOT / ".env"
    if f.is_file():
        for line in f.read_text(encoding="utf-8").splitlines():
            line = line.strip()
            if not line or line.startswith("#") or "=" not in line:
                continue
            k, _, v = line.partition("=")
            env[k.strip()] = v.strip().strip('"').strip("'")
    env.update({k: v for k, v in os.environ.items() if k.startswith("SOPHTEAM_")})
    return env


def call(method: str, path: str, token: str | None, body=None):
    headers = {
        "accept": "application/json, text/plain, */*",
        "content-type": "application/json",
        "x-requested-with": "XMLHttpRequest",
        "origin": BASE,
        "referer": f"{BASE}/coding-plan?section=pack",
        "user-agent": "Mozilla/5.0 Chrome/158.0.0.0",
    }
    if token:
        headers["authorization"] = "Bearer " + token
    if method == "POST":
        data = json.dumps(body).encode() if body is not None else b""
    else:
        data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(BASE + path, data=data, headers=headers, method=method)
    t0 = time.time()
    try:
        with urllib.request.urlopen(req, timeout=25) as r:
            return r.status, json.loads(r.read().decode()), int((time.time() - t0) * 1000)
    except urllib.error.HTTPError as e:
        try:
            payload = json.loads(e.read().decode())
        except Exception:
            payload = {}
        return e.code, payload, int((time.time() - t0) * 1000)
    except Exception as e:  # 网络层
        return 0, {"error": str(e)[:80]}, int((time.time() - t0) * 1000)


def describe(code: int, payload) -> str:
    if not isinstance(payload, dict):
        return str(payload)[:44]
    err = payload.get("error") or {}
    if isinstance(err, dict) and err.get("code"):
        return str(err["code"])
    res = payload.get("result")
    if isinstance(res, dict):
        return "ok keys=" + ",".join(list(res)[:4])
    if isinstance(res, list):
        return f"ok list={len(res)}"
    if res is not None:
        return str(res)[:40]
    return str(payload.get("message") or "")[:40]


def main() -> int:
    env = load_env()
    token = env.get("SOPHTEAM_SESSION_TOKEN", "").strip()
    org = env.get("SOPHTEAM_ORG_ID", "").strip()
    if not token:
        print("❌ 缺少 SOPHTEAM_SESSION_TOKEN（环境变量或 .env）", file=sys.stderr)
        return 2
    if not org:
        print("❌ 缺少 SOPHTEAM_ORG_ID", file=sys.stderr)
        return 2

    tp = f"/api/orgs/{org}/token-plan"
    # (方法, 路径, 期望 HTTP, 语义, 是否使用 token)
    cases = [
        ("GET",  f"{tp}/account", 200, "套餐账户", True),
        ("GET",  f"{tp}/packs", 200, "流量包", True),
        ("GET",  f"{tp}/plans", 200, "套餐档位", True),
        ("GET",  f"{tp}/keys", 200, "密钥列表(掩码)", True),
        ("GET",  f"{tp}/rewards", 200, "奖励进度", True),
        ("GET",  f"{tp}/rewards/records?pageNum=1&pageSize=5", 200, "奖励记录", True),
        ("GET",  f"{tp}/usage/daily", 200, "每日用量", True),
        ("GET",  f"{tp}/settings/prefer-pack", 200, "偏好套餐", True),
        ("GET",  f"{tp}/upgrade/preview", 500, "升级预览(上游 500，已知)", True),
        ("POST", f"{tp}/keys/reveal", 403, "取明文(需 sudo)", True),
        ("GET",  f"{tp}/orders/1", 200, "订单不存在仍 200", True),
        ("GET",  f"{tp}/nonexistent", 404, "不存在的路径", True),
        ("GET",  f"/api/orgs/999999/token-plan/account", 400, "错误 orgId", True),
        ("GET",  f"{tp}/account", 401, "无 token", False),
        # 账户与用量
        ("GET",  f"/api/orgs/{org}/balance", 200, "组织余额", True),
        ("GET",  f"/api/orgs/{org}/projects", 200, "项目列表", True),
        ("GET",  f"/api/orgs/{org}/member", 200, "成员列表", True),
        ("GET",  f"/api/orgs/joined-org", 200, "已加入组织", True),
        ("GET",  f"/api/usages/stats?orgId={org}", 200, "用量汇总", True),
        ("GET",  f"/api/usages/models?orgId={org}", 200, "按模型", True),
        ("GET",  f"/api/usages/apikeys?orgId={org}", 200, "按密钥", True),
        ("GET",  f"/api/usages/members?orgId={org}", 200, "按成员", True),
        ("GET",  f"/api/usages/detail?orgId={org}&pageNum=1&pageSize=3", 200, "用量明细", True),
    ]

    print(f"{'#':<3}{'方法':<6}{'路径':<56}{'HTTP':<6}{'期望':<6}{'耗时':<8}语义 / 结果")
    print("-" * 118)
    failed = []
    for i, (method, path, want, note, use_token) in enumerate(cases, 1):
        code, payload, ms = call(method, path, token if use_token else None)
        ok = "✓" if code == want else "✗"
        print(f"{i:<3}{method:<6}{path[:54]:<56}{code:<6}{want:<6}{ms:<8}{note} · {describe(code, payload)} {ok}")
        if code != want:
            failed.append((i, method, path, want, code))

    print()
    if failed:
        print(f"❌ {len(failed)} 项与期望不符：")
        for i, m, p, want, got in failed:
            print(f"   #{i} {m} {p} 期望 {want} 实际 {got}")
        return 1
    print(f"✅ 全部 {len(cases)} 项符合期望")
    return 0


if __name__ == "__main__":
    sys.exit(main())
