import sys
fp, start, end = sys.argv[1], int(sys.argv[2]), int(sys.argv[3])
src = open(fp, encoding="utf-8", errors="replace").read()
print(src[start:end])
