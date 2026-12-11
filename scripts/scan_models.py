#!/usr/bin/env python3
"""模型权限探测：给定密钥，扫出该密钥实际能调用哪些模型。

为什么需要它：平台的模型目录（/v1/models）返回**全量 78 个模型**，与某把密钥
实际可调用的集合无关；套餐白名单也不在任何接口里暴露（/token-plan/models 等均为 404）。
唯一可靠口径是逐个真实调用、看上游判定。

用法：
    python3 scripts/scan_models.py --key stkp-xxxx
    python3 scripts/scan_models.py --key stkp-xxxx --concurrency 4
    python3 scripts/scan_models.py --key stkp-xxxx --model GLM-5.2 --model DeepSeek-Flash

退出码：0 = 至少有一个模型可用；1 = 一个都不可用；2 = 参数或网络错误。

判定口径：
    200                        → 可用
    403 MODEL_NOT_IN_TOKEN_PLAN → 不在该密钥的套餐内
    402 / 20109 INSUFFICIENT_BALANCE → 模型本身可见，但账户余额不足（与套餐无关）
    其他                       → 原样打印状态码与 code，由调用方判断
"""

from __future__ import annotations

import argparse
import concurrent.futures as cf
import json
import sys
import time
import urllib.error
import urllib.request

UPSTREAM = "https://www.sophnet.com/api/open-apis"
MAX_TOKENS = 1


def fetch_catalog(key: str) -> list[str]:
    req = urllib.request.Request(
        f"{UPSTREAM}/v1/models",
        headers={"Authorization": f"Bearer {key}", "Accept": "application/json"},
    )
    with urllib.request.urlopen(req, timeout=30) as r:
        doc = json.loads(r.read().decode())
    return sorted(m.get("id") for m in (doc.get("data") or []) if m.get("id"))


def probe(key: str, model: str) -> dict:
    body = json.dumps({
        "model": model,
        "messages": [{"role": "user", "content": "hi"}],
        "max_tokens": MAX_TOKENS,
    }).encode()
    req = urllib.request.Request(
        f"{UPSTREAM}/v1/chat/completions",
        data=body,
        headers={"Authorization": f"Bearer {key}", "Content-Type": "application/json"},
        method="POST",
    )
    t0 = time.time()
    try:
        with urllib.request.urlopen(req, timeout=45) as r:
            r.read()
            return {"model": model, "status": r.status, "code": "", "ms": int((time.time() - t0) * 1000)}
    except urllib.error.HTTPError as e:
        text = e.read().decode("utf-8", "replace")
        code, msg = "", ""
        try:
            j = json.loads(text)
            err = j.get("error") or {}
            code = str(err.get("code") or j.get("status") or "")
            msg = str(err.get("message") or j.get("message") or "")
        except Exception:
            msg = text[:120]
        return {"model": model, "status": e.code, "code": code, "msg": msg,
                "ms": int((time.time() - t0) * 1000)}
    except Exception as ex:
        return {"model": model, "status": 0, "code": type(ex).__name__,
                "msg": str(ex)[:100], "ms": int((time.time() - t0) * 1000)}


def main() -> int:
    ap = argparse.ArgumentParser(description="探测某把密钥可调用的模型集合")
    ap.add_argument("--key", required=True, help="上游密钥（stkp- / stak- / 普通项目 key）")
    ap.add_argument("--model", action="append", help="只测指定模型，可重复；缺省测全量目录")
    ap.add_argument("--concurrency", type=int, default=6, help="并发数，默认 6")
    args = ap.parse_args()

    key = args.key.strip()
    if not key:
        print("❌ --key 不能为空", file=sys.stderr)
        return 2

    try:
        catalog = fetch_catalog(key)
    except Exception as e:
        print(f"❌ 拉取模型目录失败：{e}", file=sys.stderr)
        return 2
    targets = args.model or catalog
    unknown = [m for m in targets if m not in catalog]
    if unknown:
        print(f"⚠️  {len(unknown)} 个模型不在平台目录中（仍会尝试）：{', '.join(unknown[:5])}"
              + (" …" if len(unknown) > 5 else ""))

    print(f"密钥前缀 {key[:10]}…  |  目录 {len(catalog)} 个模型  |  待测 {len(targets)} 个  |  并发 {args.concurrency}")
    print("-" * 92)

    results: list[dict] = []
    with cf.ThreadPoolExecutor(max_workers=max(1, args.concurrency)) as ex:
        for r in ex.map(lambda m: probe(key, m), targets):
            results.append(r)
            mark = "✓" if r["status"] == 200 else "✗"
            label = r["code"] or r.get("msg", "")
            print(f"{mark} {r['model'][:42]:<44}{r['status']:<5}{r['ms']:<7}{label[:40]}")

    ok = [r for r in results if r["status"] == 200]
    no_plan = [r for r in results if r["code"] == "MODEL_NOT_IN_TOKEN_PLAN"]
    no_balance = [r for r in results if r["code"] in ("INSUFFICIENT_BALANCE", "20109") or r["status"] == 402]
    other = [r for r in results if r not in ok and r not in no_plan and r not in no_balance]

    print("-" * 92)
    print(f"可用 {len(ok)} | 不在套餐 {len(no_plan)} | 余额不足 {len(no_balance)} | 其他 {len(other)}")
    if ok:
        print("可用模型：")
        for r in ok:
            print(f"  · {r['model']}  ({r['ms']}ms)")
    if no_balance:
        print("余额不足（模型可见，账户欠费）：")
        for r in no_balance[:10]:
            print(f"  · {r['model']}")
    if other:
        print("其他失败：")
        for r in other[:10]:
            print(f"  · {r['model']}  {r['status']} {r['code']} {r.get('msg','')[:60]}")

    out = "/tmp/scan_models_result.json"
    with open(out, "w", encoding="utf-8") as f:
        json.dump(results, f, ensure_ascii=False, indent=1)
    print(f"\n明细已写入 {out}")
    return 0 if ok else 1


if __name__ == "__main__":
    sys.exit(main())
