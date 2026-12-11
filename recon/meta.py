import json, struct, sys
path = "/Applications/Sophteam.app/Contents/Resources/app.asar"
with open(path, "rb") as f:
    head = f.read(16)
    json_size = struct.unpack("<I", head[12:16])[0]
    header = json.loads(f.read(json_size).decode("utf-8"))
node = header
for p in sys.argv[1].split("/"):
    node = node["files"][p]
print(json.dumps(node, indent=1)[:600])
