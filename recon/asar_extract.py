import json, struct, sys, os

path = "/Applications/Sophteam.app/Contents/Resources/app.asar"
with open(path, "rb") as f:
    head = f.read(16)
    json_size = struct.unpack("<I", head[12:16])[0]
    header = json.loads(f.read(json_size).decode("utf-8"))
    base_offset = 16 + json_size

def find(node, parts):
    cur = node
    for p in parts:
        cur = cur["files"][p]
    return cur

def listdir(parts):
    node = find(header, parts)
    for name, meta in sorted(node.get("files", {}).items()):
        isdir = "files" in meta
        print(f"{name}{'/' if isdir else ''}  {meta.get('size','') if not isdir else ('items=%d' % len(meta['files']))}")

def extract(parts, outdir):
    node = find(header, parts)
    with open(path, "rb") as f:
        def rec(n, currel):
            for name, meta in n.get("files", {}).items():
                rel = os.path.join(currel, name)
                if "files" in meta:
                    os.makedirs(os.path.join(outdir, rel), exist_ok=True)
                    rec(meta, rel)
                else:
                    outp = os.path.join(outdir, rel)
                    os.makedirs(os.path.dirname(outp), exist_ok=True)
                    f.seek(base_offset + int(meta["offset"]))
                    data = f.read(meta["size"])
                    with open(outp, "wb") as g:
                        g.write(data)
        rec(node, "")
    print("extracted to", outdir)

if sys.argv[1] == "ls":
    listdir(sys.argv[2].strip("/").split("/") if len(sys.argv) > 2 else [])
elif sys.argv[1] == "cat":
    node = find(header, sys.argv[2].strip("/").split("/"))
    with open(path, "rb") as f:
        f.seek(base_offset + int(node["offset"]))
        sys.stdout.write(f.read(node["size"]).decode("utf-8", "replace"))
elif sys.argv[1] == "get":
    extract(sys.argv[2].strip("/").split("/"), sys.argv[3])
