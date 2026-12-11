import re, glob, collections
files = glob.glob("renderer/*.js")
pat = re.compile(r'["\'`](/(?:api|v1|openapi|auth|sophnet)[A-Za-z0-9_\-/.]*)["\'`]')
cnt = collections.Counter()
for fp in files:
    src = open(fp, encoding="utf-8", errors="replace").read()
    for m in pat.finditer(src):
        cnt[m.group(1)] += 1
for p, c in cnt.most_common(120):
    print(f"{c:4d}  {p}")
