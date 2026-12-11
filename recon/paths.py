import re, glob, sys, collections

files = glob.glob("dist_main/*.js") + glob.glob("dist_preload/*.cjs")
pat = re.compile(r'["\'`]((?:/api|/v1|/openapi|/oauth|/auth)[A-Za-z0-9_\-/{}.$:]*?)["\'`]')
cnt = collections.Counter()
where = {}
for fp in files:
    src = open(fp, encoding="utf-8", errors="replace").read()
    for m in pat.finditer(src):
        p = m.group(1)
        if len(p) < 3: continue
        cnt[p] += 1
        where.setdefault(p, fp)
for p, c in cnt.most_common(200):
    print(f"{c:4d}  {p:60s}  {where[p].split('/')[-1]}")
