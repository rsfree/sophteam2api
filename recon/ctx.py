import re, sys, glob

pattern = sys.argv[1]
window = int(sys.argv[2]) if len(sys.argv) > 2 else 300
files = sys.argv[3:] or glob.glob("dist_main/*.js") + glob.glob("dist_preload/*.cjs")
seen = set()
for fp in files:
    src = open(fp, encoding="utf-8", errors="replace").read()
    for m in re.finditer(pattern, src):
        s = max(0, m.start()-window); e = min(len(src), m.end()+window)
        snippet = src[s:e].replace("\n", " ")
        key = snippet[:120]
        if key in seen: continue
        seen.add(key)
        print(f"\n--- {fp} @{m.start()} ---")
        print(snippet)
