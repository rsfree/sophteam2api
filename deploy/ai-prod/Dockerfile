# sophteam2api · ai-prod
#
# 单二进制（Go，静态链接，CGO_ENABLED=0），alpine 即可运行。
# 构建上下文只含 artifacts/ 下的 linux-amd64 制品，不拉源码、不联网构建。
#
# 钉版本：artifacts/sophteam2api-linux-amd64 当前为 v0.3.3（客户端工具调用），
# 换版本时替换该文件并重建镜像，不在容器内 resolve "latest"。

FROM alpine:3.20

RUN apk add --no-cache ca-certificates tzdata libstdc++ \
 && addgroup -g 10001 -S app \
 && adduser  -u 10001 -S -G app app

# qodercli 是 Qoder 官方分发的跨平台 CLI（musl 版），供 /code 通道调用。
# 需 libstdc++；它在 alpine 上默认缺失，不装会报
# "Error loading shared library libstdc++.so.6"。
COPY artifacts/qodercli /usr/local/bin/qodercli
RUN chmod 0755 /usr/local/bin/qodercli

COPY artifacts/sophteam2api-linux-amd64 /usr/local/bin/sophteam2api
RUN chmod 0755 /usr/local/bin/sophteam2api

WORKDIR /app
# data/ 由 compose 以 bind mount 覆盖；预建并交权，便于首次启动直接落盘
RUN mkdir -p /app/data && chown -R 10001:10001 /app

ENV TZ=Asia/Shanghai \
    SOPHTEAM_HOST=0.0.0.0 \
    SOPHTEAM_PORT=8788 \
    SOPHTEAM_STATE_FILE=/app/data/pool.json

USER 10001:10001
EXPOSE 8788

ENTRYPOINT ["/usr/local/bin/sophteam2api"]
