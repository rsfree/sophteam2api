#!/usr/bin/env bash
# sophteam2api · ai-prod 域名入口一键落地（幂等；DNS 未就绪会拒绝执行）
#
# 用法（在 ai-prod 上跑，root）：
#   bash /opt/sophteam2api/nginx/apply-https.sh
#
# 它做什么：DNS 预检 → ACME 通道自检 → acme.sh 签发（HTTP-01 webroot）
#          → install-cert（含续期 reloadcmd）→ 投 :443 vhost → nginx -t + reload
#          → 打印验证矩阵并断言
set -euo pipefail

HOST="${HOST:-sophteam.1task.cn}"
IP_EXPECT="${IP_EXPECT:-154.40.45.22}"
APP_DIR="${APP_DIR:-/opt/sophteam2api}"
VHOST_DIR=/www/server/panel/vhost/nginx
CERT_DIR="/www/server/panel/vhost/cert/$HOST"
ACME=/root/.acme.sh/acme.sh
NGINX=/www/server/nginx/sbin/nginx

echo "== 1) DNS 预检：$HOST 必须已指向 $IP_EXPECT =="
GOT=""
for R in dns13.hichina.com dns14.hichina.com 8.8.8.8 1.1.1.1 223.5.5.5; do
  GOT=$(dig +short "$HOST" @"$R" +time=3 +tries=1 2>/dev/null | grep -E '^[0-9]+\.' | head -1 || true)
  [ "$GOT" = "$IP_EXPECT" ] && break
done
if [ "$GOT" != "$IP_EXPECT" ]; then
  echo "❌ DNS 未就绪：$HOST -> '${GOT:-<空>}'（期望 $IP_EXPECT）—— 先在万网加 A 记录，再跑本脚本"
  exit 2
fi
echo "✅ $HOST -> $GOT"

echo "== 2) ACME 通道自检（挑战文件名必须能经本 vhost 取回）=="
mkdir -p /www/wwwroot/acme/.well-known/acme-challenge
echo "preflight-$$" > /www/wwwroot/acme/.well-known/acme-challenge/preflight
CODE=$(curl -s -o /dev/null -w '%{http_code}' -H "Host: $HOST" http://127.0.0.1/.well-known/acme-challenge/preflight)
if [ "$CODE" != "200" ]; then
  echo "❌ 挑战路径返回 $CODE（应 200）—— 检查 $VHOST_DIR/$HOST.conf 的 ^~ location 与 nginx 是否已 reload"
  exit 3
fi
echo "✅ 挑战路径 200"

echo "== 3) 签发证书（已存在则跳过）=="
if [ -d "/root/.acme.sh/${HOST}_ecc" ]; then
  echo "· 证书已存在，跳过签发"
else
  "$ACME" --issue -d "$HOST" --webroot /www/wwwroot/acme --keylength ec-256
fi
mkdir -p "$CERT_DIR"
"$ACME" --install-cert -d "$HOST" --ecc \
  --key-file       "$CERT_DIR/privkey.pem" \
  --fullchain-file "$CERT_DIR/fullchain.pem" \
  --reloadcmd      "$NGINX -s reload"
echo "✅ 证书就位：$CERT_DIR"

echo "== 4) 投 :443 vhost 并 reload（幂等）=="
SSL_CONF="$VHOST_DIR/$HOST-ssl.conf"
if [ ! -f "$SSL_CONF" ]; then
  cp "$APP_DIR/nginx/$HOST-ssl.conf" "$SSL_CONF"
  echo "· 已写入 $SSL_CONF"
else
  echo "· $SSL_CONF 已存在，跳过（如需更新请先手动备份删除）"
fi

# 分两行：set -e 对 AND-OR 列表的首命令不生效，写成一行会把 -t 的失败吞掉
"$NGINX" -t
"$NGINX" -s reload
sleep 2   # reload 是异步的，老 worker 会继续服务片刻

echo "== 5) 验证矩阵 =="
KEY=$(grep '^SOPHTEAM_LOCAL_KEY=' "$APP_DIR/.env" | cut -d= -f2-)
C80=$(curl -s -o /dev/null -w '%{http_code}' -H "Host: $HOST" http://127.0.0.1/healthz)
C443=$(curl -s -o /dev/null -w '%{http_code}' -H "Host: $HOST" --resolve "$HOST:443:127.0.0.1" -k "https://$HOST/healthz")
CADMIN=$(curl -s -o /dev/null -w '%{http_code}' -H "Host: $HOST" --resolve "$HOST:443:127.0.0.1" -k "https://$HOST/admin")
CPANEL=$(curl -s -o /dev/null -w '%{http_code}' -H "Host: $HOST" --resolve "$HOST:443:127.0.0.1" -k "https://$HOST/panel/")
CPANELAPI=$(curl -s -o /dev/null -w '%{http_code}' -H "Host: $HOST" --resolve "$HOST:443:127.0.0.1" -k "https://$HOST/panel/api/sessions")
CNOKEY=$(curl -s -o /dev/null -w '%{http_code}' -X POST -H "Host: $HOST" --resolve "$HOST:443:127.0.0.1" -k \
         -H 'Content-Type: application/json' -d '{"model":"GLM-5.2","messages":[{"role":"user","content":"hi"}],"max_tokens":4}' \
         "https://$HOST/v1/chat/completions")
CKEY=$(curl -s -o /dev/null -w '%{http_code}' -H "Host: $HOST" --resolve "$HOST:443:127.0.0.1" -k \
       -H "Authorization: Bearer $KEY" "https://$HOST/v1/models")
CBADHOST=$(curl -s -o /dev/null -w '%{http_code}' -H 'Host: nope.example.com' http://127.0.0.1/healthz)

printf '%-28s %s\n' ":80 /healthz → 301"      "$C80"
printf '%-28s %s\n' ":443 /healthz"           "$C443"
printf '%-28s %s\n' ":443 /admin → 404"       "$CADMIN"
printf '%-28s %s\n' ":443 /panel/ → 200"      "$CPANEL"
printf '%-28s %s\n' "/panel/api 无 Key → 401" "$CPANELAPI"
printf '%-28s %s\n' "无 Key → 401"            "$CNOKEY"
printf '%-28s %s\n' "带 Key /v1/models"       "$CKEY"
printf '%-28s %s\n' "未登记 Host → 404"       "$CBADHOST"
echo
echo "证书：$(openssl x509 -in "$CERT_DIR/fullchain.pem" -noout -subject -dates 2>/dev/null | tr '\n' ' ')"

echo "== 6) 终态断言 =="
FAIL=0
[ "$C80" = "301" ]      || { echo "❌ :80 未跳转（$C80）"; FAIL=1; }
[ "$C443" = "200" ]     || { echo "❌ HTTPS /healthz 非 200（$C443）"; FAIL=1; }
[ "$CADMIN" = "404" ]   || { echo "❌ /admin 未在入口层挡掉（$CADMIN）"; FAIL=1; }
[ "$CPANEL" = "200" ]    || { echo "❌ /panel/ 公网不可达（$CPANEL）"; FAIL=1; }
[ "$CPANELAPI" = "401" ] || { echo "❌ /panel/api 未鉴权（$CPANELAPI）"; FAIL=1; }
[ "$CNOKEY" = "401" ]   || { echo "❌ 无 Key 未拒绝（$CNOKEY）"; FAIL=1; }
[ "$CKEY" = "200" ]     || { echo "❌ 带 Key 取模型失败（$CKEY）"; FAIL=1; }
[ "$CBADHOST" = "404" ] || { echo "❌ 未登记 Host 未拒绝（$CBADHOST）"; FAIL=1; }
if [ "$FAIL" -ne 0 ]; then
  echo "❌ 验证矩阵存在失败项，入口未达终态"
  exit 4
fi
echo "✅ 完成：https://$HOST"
