import json, os, subprocess, concurrent.futures, sys

K = os.environ.get("SOPHTEAM_API_KEY", "")
if not K:
    sys.exit("需要设置环境变量 SOPHTEAM_API_KEY")
URL = "https://www.sophnet.com/api/open-apis/v1/chat/completions"
models = [m["id"] for m in json.load(open("/tmp/key_models.json"))["data"]]

def probe(m):
    body = json.dumps({"model": m, "messages": [{"role":"user","content":"hi"}], "max_tokens": 1, "stream": False})
    p = subprocess.run(["curl","-s","-m","45","-X","POST",URL,
        "-H",f"Authorization: Bearer {K}","-H","Content-Type: application/json",
        "-d",body,"-w","\n%{http_code}"], capture_output=True, text=True)
    out = p.stdout.rsplit("\n", 1)
    code = out[-1].strip()
    payload = out[0]
    ok = code == "200"
    reason = ""
    if not ok:
        try:
            reason = json.loads(payload).get("error", {}).get("code") or payload[:60]
        except Exception:
            reason = payload[:60]
    return m, code, ok, reason

with concurrent.futures.ThreadPoolExecutor(max_workers=6) as ex:
    results = list(ex.map(probe, models))

ok = [r for r in results if r[2]]
bad = [r for r in results if not r[2]]
print(f"AVAILABLE ({len(ok)}):")
for m,_,_,_ in ok: print("  +", m)
import collections
print(f"\nUNAVAILABLE ({len(bad)}) reasons:")
for reason,c in collections.Counter(r[3] for r in bad).most_common():
    print(f"  {c:3d} x {reason}")
json.dump([{"model":m,"ok":o,"reason":r} for m,_,o,r in results], open("/tmp/model_scan.json","w"), indent=1)
