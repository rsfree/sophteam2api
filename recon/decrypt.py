import hashlib, subprocess, json, sys
from cryptography.hazmat.primitives.ciphers import Cipher, algorithms, modes

pw = subprocess.run(["security","find-generic-password","-s","sophclaw-desktop Safe Storage","-w"],
                    capture_output=True, text=True).stdout.strip()
key = hashlib.pbkdf2_hmac("sha1", pw.encode(), b"saltysalt", 1003, 16)
iv = b" " * 16

def dec(path):
    raw = open(path, "rb").read()
    assert raw[:3] == b"v10", raw[:5]
    ct = raw[3:]
    d = Cipher(algorithms.AES(key), modes.CBC(iv)).decryptor()
    out = d.update(ct) + d.finalize()
    pad = out[-1]
    if 0 < pad <= 16:
        out = out[:-pad]
    return out

base = "/Users/macstudio/Library/Application Support/@sophclaw/desktop/"
for name in ["business-auth.bin", "openapis-key-store", "sophteam/state.bin"]:
    try:
        pt = dec(base + name)
        print(f"=== {name} ({len(pt)} bytes) ===")
        print(pt.decode("utf-8", "replace")[:2000])
        print()
    except Exception as e:
        print(f"!!! {name}: {e}")
