# sophteam2api 反代（回环；鉴权在服务侧 SOPHTEAM_LOCAL_KEY，入口层不做认证）
proxy_pass http://127.0.0.1:39430;
proxy_http_version 1.1;
proxy_set_header Host              $host;
proxy_set_header X-Real-IP         $remote_addr;
proxy_set_header X-Forwarded-For   $proxy_add_x_forwarded_for;
proxy_set_header X-Forwarded-Proto $scheme;

# 推理请求是长连接：SSE 需要关缓冲 + 长读超时，否则"看着通其实断"
proxy_buffering off;
proxy_cache off;
proxy_read_timeout 600s;
proxy_send_timeout 600s;
proxy_connect_timeout 15s;

# 关掉 nginx 对上游的压缩协商，避免 SSE 被再次压缩导致浏览器端逐块可见性丢失
proxy_set_header Accept-Encoding "";

client_max_body_size 16m;
