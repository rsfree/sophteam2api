import json, struct, sys

path = "/Applications/Sophteam.app/Contents/Resources/app.asar"
with open(path, "rb") as f:
    head = f.read(16)
    json_size = struct.unpack("<I", head[12:16])[0]
    header = json.loads(f.read(json_size).decode("utf-8"))

def walk(node, depth=0, maxdepth=2):
    files = node.get("files", {})
    for name, meta in sorted(files.items()):
        isdir = "files" in meta
        size = meta.get("size", 0)
        print(f"{'  '*depth}{name}{'/' if isdir else ''}  {'' if isdir else size}")
        if isdir and depth < maxdepth - 1:
            walk(meta, depth+1, maxdepth)

walk(header, 0, int(sys.argv[1]) if len(sys.argv) > 1 else 1)
