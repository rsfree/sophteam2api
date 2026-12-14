#!/usr/bin/env bash
# sophteam2api · 拉模式部署（ai-prod）
#
# 设计取向：
#   · 无入站连接、无 CI 密钥：本机只出网拉 GitHub Release（assets 带 sha256 digest）
#   · 幂等：healthz 的 version 与 latest tag 相同直接退出；--force 才强制重装
#   · 可回滚：换文件前备份二进制与 compose；healthz 断言失败自动回滚
#   · 单飞：flock 串行，避免 timer 与手动执行撞车
#
# 用法：
#   sophteam2api-deploy            # timer 调用的默认行为
#   sophteam2api-deploy --check    # 只报告 latest / current
#   sophteam2api-deploy --force    # 同版本也重装（验证链路用）
set -euo pipefail

APP_DIR=${APP_DIR:-/opt/sophteam2api}
REPO=${REPO:-rsfree/sophteam2api}
ASSET=${ASSET:-sophteam2api-linux-amd64}
PORT=${PORT:-39430}
HEALTH=${HEALTH:-http://127.0.0.1:${PORT}/healthz}
LOCK=${LOCK:-/run/sophteam2api-deploy.lock}
KEEP=${KEEP:-5}

FORCE=0
CHECK=0
for a in "$@"; do
  case "$a" in
    --force) FORCE=1 ;;
    --check) CHECK=1 ;;
    *) echo "unknown arg: $a" >&2; exit 2 ;;
  esac
done

log() { printf '%s %s\n' "$(date '+%F %T')" "$*"; }

mkdir -p "$APP_DIR"
exec 9>"$LOCK"
flock -n 9 || { log "another deploy is running, skip"; exit 0; }

api_get() {
  curl -fsSL --retry 3 --retry-delay 2 -m 30 \
    -H 'Accept: application/vnd.github+json' -H 'User-Agent: sophteam2api-deploy' "$@"
}

release_json=$(api_get "https://api.github.com/repos/${REPO}/releases/latest")
read -r tag url digest < <(printf '%s' "$release_json" | python3 -c '
import json,sys
d=json.load(sys.stdin)
t=d.get("tag_name","")
for a in d.get("assets",[]):
    if a.get("name")=="'"$ASSET"'":
        print(t, a.get("browser_download_url",""), a.get("digest","") or "-")
        break
else:
    print(t,"","-")
')
[ -n "${tag:-}" ] || { log "ERROR 无法解析 latest release"; exit 1; }
ver=${tag#v}
[ -n "${url:-}" ] || { log "ERROR release ${tag} 缺资产 ${ASSET}"; exit 1; }

current() {
  curl -fsS -m 5 "$HEALTH" 2>/dev/null |
    python3 -c 'import json,sys;print((json.load(sys.stdin).get("version") or "").lstrip("v"))' 2>/dev/null || true
}
cur=$(current)

log "latest=${ver} current=${cur:-unknown}"
if [ "$CHECK" = 1 ]; then
  exit 0
fi
if [ "${cur:-}" = "$ver" ] && [ "$FORCE" = 0 ]; then
  log "already up to date"
  exit 0
fi

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

log "download ${ASSET} (${ver})"
curl -fsSL --retry 3 --retry-delay 2 -m 300 -o "$tmp/bin" "$url"

if [ "$digest" != "-" ] && [ -n "$digest" ]; then
  want=${digest#sha256:}
  got=$(sha256sum "$tmp/bin" | awk '{print $1}')
  if [ "$want" != "$got" ]; then
    log "ERROR 校验失败: want=${want} got=${got}"
    exit 1
  fi
  log "sha256 ok (${got:0:16}…)"
else
  log "WARN release 未提供 digest，跳过校验（不建议）"
fi

cd "$APP_DIR"
[ -f artifacts/sophteam2api-linux-amd64 ] || { log "ERROR 找不到现有二进制"; exit 1; }
[ -f docker-compose.yml ] || { log "ERROR 找不到 docker-compose.yml"; exit 1; }

old_tag=$(grep -oE 'sophteam2api:[0-9A-Za-z._-]+' docker-compose.yml | head -1 || true)
[ -n "$old_tag" ] || { log "ERROR compose 未钉 image tag"; exit 1; }
new_tag="sophteam2api:${ver}"
backup="artifacts/sophteam2api-linux-amd64.bak.${cur:-unknown}.$(date +%H%M%S)"

log "backup -> ${backup}"
cp -a artifacts/sophteam2api-linux-amd64 "$backup"
cp -a docker-compose.yml "docker-compose.yml.bak.dep-$(date +%H%M%S)"

install -m 755 "$tmp/bin" artifacts/sophteam2api-linux-amd64
if [ "$old_tag" != "$new_tag" ]; then
  sed -i "s/${old_tag}/${new_tag}/" docker-compose.yml
fi
log "image ${old_tag} -> ${new_tag}; docker compose up -d --build"
if ! docker compose up -d --build 2>&1 | tail -5; then
  log "ERROR compose 失败，回滚二进制与 compose"
  cp -a "$backup" artifacts/sophteam2api-linux-amd64
  sed -i "s/${new_tag}/${old_tag}/" docker-compose.yml
  docker compose up -d --build >/dev/null 2>&1 || true
  exit 1
fi

ok=0
for _ in $(seq 1 30); do
  sleep 2
  if [ "$(current)" = "$ver" ]; then ok=1; break; fi
done
if [ "$ok" != 1 ]; then
  log "ERROR healthz 未回到 ${ver}（当前 $(current)），回滚"
  cp -a "$backup" artifacts/sophteam2api-linux-amd64
  sed -i "s/${new_tag}/${old_tag}/" docker-compose.yml
  docker compose up -d --build >/dev/null 2>&1 || true
  exit 1
fi

log "OK deployed ${ver}"
ls -1t artifacts/sophteam2api-linux-amd64.bak.* 2>/dev/null | tail -n +$((KEEP + 1)) | xargs -r rm -f
