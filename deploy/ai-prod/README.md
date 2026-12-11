# sophteam2api · ai-prod 部署

- 主机：`ai-prod`（`154.40.45.22`，经 jump 堡垒机 `ssh ai-prod`）
- 目录：`/opt/sophteam2api/`
- 镜像：本地构建自 `artifacts/sophteam2api-linux-amd64`（GitHub Release v0.2.0）
- 回环端口：`127.0.0.1:39430` → 容器 `8788`
- 公网入口：`https://sophteam.1task.cn`（nginx：`/v1/*`、`/healthz`、`/panel/`）
- 面板：`/panel/` 公网可达（与 workbuddy2api 对齐），接口要 Bearer 密钥；旧路径 `/admin` 仍 `return 404`

## 目录

```
/opt/sophteam2api/
├── Dockerfile
├── docker-compose.yml
├── .env                    # 含真实密钥，600，不入库
├── artifacts/              # linux-amd64 制品（钉版本）
├── data/                   # 号池状态（pool.json），属主 10001:10001
└── nginx/
    ├── sophteam.1task.cn.conf        # :80 → 301
    ├── sophteam.1task.cn-ssl.conf    # :443 → 反代，/panel/ 放行、/admin 404
    ├── sophteam-proxy.inc
    └── apply-https.sh                # DNS 预检 → ACME → 投 vhost → 断言
```

## 部署

```bash
# 1. 上传后（tar 管道，经堡垒机）
ssh ai-prod 'mkdir -p /opt/sophteam2api/{data,artifacts}'
#   本地：tar -czf - -C deploy/ai-prod . | ssh jump 'ssh ai-prod "tar -xzf - -C /opt/sophteam2api"'

# 2. 数据目录属于容器用户
ssh ai-prod 'chown -R 10001:10001 /opt/sophteam2api/data && chmod 600 /opt/sophteam2api/.env'

# 3. 构建并启动
ssh ai-prod 'cd /opt/sophteam2api && docker compose up -d --build'

# 4. 回环自检
ssh ai-prod 'curl -s --noproxy "*" http://127.0.0.1:39430/healthz'
```

## 入口

```bash
# 1. 投 :80 vhost（ACME 通道要先通）
ssh ai-prod 'cp /opt/sophteam2api/nginx/sophteam.1task.cn.conf \
             /www/server/panel/vhost/nginx/ && \
             cp /opt/sophteam2api/nginx/sophteam-proxy.inc \
             /www/server/panel/vhost/nginx/ && \
             /www/server/nginx/sbin/nginx -t && \
             /www/server/nginx/sbin/nginx -s reload'

# 2. DNS：sophteam.1task.cn A 154.40.45.22（万网 dns13/dns14.hichina.com）

# 3. 签发证书 + 投 :443
ssh ai-prod 'bash /opt/sophteam2api/nginx/apply-https.sh'
```

## 运维

```bash
# 号池面板：公网直接开 https://sophteam.1task.cn/panel/（要 admin 密钥）
# 需要走隧道时（例如入口层临时关闭）：
ssh -L 8788:127.0.0.1:39430 ai-prod
#   本地浏览器打开 http://127.0.0.1:8788/panel/

# 日志
ssh ai-prod 'docker logs -f sophteam2api-app-1'

# 状态
ssh ai-prod 'curl -s --noproxy "*" http://127.0.0.1:39430/healthz | python3 -m json.tool'
```

## 升级

替换 `artifacts/sophteam2api-linux-amd64` → 改 `docker-compose.yml` 的 image tag →
`docker compose up -d --build`。数据在 `data/`（bind mount），重建容器不丢。
