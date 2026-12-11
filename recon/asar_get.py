import json, struct, sys, os

path = "/Applications/Sophteam.app/Contents/Resources/app.asar"
with open(path, "rb") as f:
    head = f.read(16)
    json_size = struct.unpack("<I", head[12:16])[0]
    header = json.loads(f.read(json_size).decode("utf-8"))
    base = 16 + json_size
    node = header
    for p in sys.argv[1].split("/"):
        node = node["files"][p]
    out = sys.argv[2]
    os.makedirs(os.path.dirname(out) or ".", exist_ok=True)
    f.seek(base + int(node["offset"]))
    with open(out, "wb") as g:
        g.write(f.read(node["size"]))
    print(f"{node['size']} bytes -> {out}")
