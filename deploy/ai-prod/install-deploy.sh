#!/usr/bin/env bash
# 安装/更新拉模式部署器：脚本 + systemd unit + 定时器（幂等）。
set -euo pipefail
SRC=$(cd "$(dirname "$0")" && pwd)
[ "$(id -u)" = 0 ] || { echo "需要 root" >&2; exit 1; }

install -m 755 "$SRC/deploy.sh" /usr/local/bin/sophteam2api-deploy
install -m 644 "$SRC/systemd/sophteam2api-deploy.service" /etc/systemd/system/
install -m 644 "$SRC/systemd/sophteam2api-deploy.timer" /etc/systemd/system/
systemctl daemon-reload
systemctl enable --now sophteam2api-deploy.timer
echo "installed; 立即跑一次（幂等）"
systemctl start sophteam2api-deploy.service
sleep 3
systemctl --no-pager --lines=8 status sophteam2api-deploy.service || true
systemctl list-timers sophteam2api-deploy.timer --no-pager || true
