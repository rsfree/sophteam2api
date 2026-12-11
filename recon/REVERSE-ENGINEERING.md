# SophTeam / SophCode 客户端逆向报告

- 目标：`/Applications/Sophteam.app`（v1.1.5，`com.sophcode.desktop`）
- 形态：Electron，`app.asar` 326 MB，主进程 `dist/main/index.js`
- 主体：北京算能科技（Sophgo），`sophnet.com`
- 逆向方式：asar 静态解包 + 本地凭证解密 + 真实接口探测

---

## 1. 结论摘要

客户端本身**不实现推理协议**。全部模型流量最终汇聚到一个标准网关：

```
POST https://www.sophnet.com/api/open-apis/v1/chat/completions
POST https://www.sophnet.com/api/open-apis/v1/messages      (Anthropic)
POST https://www.sophnet.com/api/open-apis/v1/responses     (OpenAI Responses)
GET  https://www.sophnet.com/api/open-apis/v1/models
```

鉴权为 `Authorization: Bearer <stkp-...>`。**该网关本身就是 OpenAI / Anthropic 双协议兼容的**，
`sophteam2api` 因此是一个薄封装：密钥池 + 本地鉴权 + 白名单 + 透传。

## 2. 双通道配置

主进程内硬编码（`sophcode-device-verification-*.js`）：

```js
const SERVICE_CHANNELS = Object.freeze({
  production: {
    apiBase:          "https://sophnet.com",
    teamOrigin:       "https://sophteam.sophnet.com",
    deviceNetworkHost:"sophcode.sophnet.com",
  },
  dev: {
    apiBase:          "https://dev-platform.fastmodels.cn",
    teamOrigin:       "https://sophteam.fastmodels.cn",
    deviceNetworkHost:"dev-platform.fastmodels.cn",
  },
});
```

- **平台侧**（账号、组织、密钥、发布包）：`sophnet.com`
- **团队侧**（会话、Agent、实时协作）：`sophteam.sophnet.com`
- **CLI / 运行时**（租约、SAT）：`www.sophnet.com/api/open-apis/sophcode-cli`

## 3. 认证体系

存在三套并行凭证，用途不同，**不可互换**。

### 3.1 设备码授权（OAuth Device Flow，CLI 与 headless 用法）

```
POST /api/open-apis/sophcode-cli/auth/device
     {"client":"sophcode-cli"}          # 或 "sophteam-headless"
  -> {"device_code","user_code","verification_uri","expires_in","interval"}

用户打开  https://sophnet.com/authorize.html?user_code=<user_code>

POST /api/open-apis/sophcode-cli/auth/device/token
     {"deviceCode":"..."}
  -> {"access_token","refresh_token","expires_in","sophnet_session":{...}}

POST /api/open-apis/sophcode-cli/auth/refresh
```

实测（匿名）：`auth/device` 返回 200，`user_code` 形如 `BM84-6EMV`，有效期 600s。

### 3.2 Web 会话 token（客户端登录态）

- 微信扫码 / 手机验证码 / 密码：`/api/sys/login/{wechat,code,password}`
- 刷新：`/api/sys/login/refresh`
- 载体：JWT，payload 含 `userId / tokenType=access_token / rti / exp`
- 用途：**只能调平台与团队业务接口**，调推理网关返回 `401 授权信息不正确`

### 3.3 OpenAPI 密钥（真正的推理凭证）

- 形态：`stkp-` + 长随机串（Coding Plan 专用）
- 用途：调 `/api/open-apis/v1/*` 推理端点
- 组织维度另有 key store：`{revision, orgs:{orgId:{key,capturedAt}}}`

### 3.4 设备网络凭据（mTLS 通道）

`sophteam/state.bin` 中保存 `enrollment.credential`（设备密钥）与
`runtime.token`（`dvt1.<jwt>`，20s 心跳），用于设备网络长连接，与推理无关。

## 4. 运行时租约（SophCode 引擎的真实调用链）

SophCode 引擎不直接使用密钥，而是领租约再换短期 SAT：

```
POST /api/open-apis/sophcode-cli/runtime/leases
     {"deviceId","instanceId","protocolVersion":2,"sessionId",
      "workspaceHash":<sha256 64hex>,"clientVersion":"1.1.5",
      "clientType":"desktop-code",
      "supportedCredentialModes":["SERVICE_ACCOUNT_CALLBACK"]}
  -> {leaseId, reservationId, expiresAt, credentialMode, ...}

POST /api/open-apis/sophcode-cli/runtime/leases/{leaseId}/qoder-token
  -> {token, expiresAt}                       # 短期 SAT

POST .../runtime/leases/{leaseId}/heartbeat   # 60s
POST .../runtime/leases/{leaseId}/reservations
POST .../runtime/leases/{leaseId}/reservations/{rid}/release
POST .../runtime/leases/{leaseId}/release
```

客户端随后在 `127.0.0.1:<随机端口>` 起一个**本地环回代理**（`opencode-sat-proxy`）：

- 入参只接受 `/v1/{chat/completions,messages,responses,models}`
- 用一次性 32 字节环回密钥做 Bearer / `x-api-key` 校验
- 把请求原样转发到 `relayBaseUrl`，注入 SAT

`relayBaseUrl` 常量：`const cF = "https://www.sophnet.com/api/open-apis"`。

**token 来源优先级**（`hj()`）：

1. 本地 OpenAPI key store（`openapis-key-store`，safeStorage 加密）
2. 环境变量 `SOPHNET_OPENAPIS_KEY`
3. Qoder service account（`fetchServiceAccountToken`）

## 5. 本地 BFF 代理

主进程另起一个 HTTP 服务，把 renderer 的业务请求转发到团队域并注入凭证：

允许前缀（白名单，其余一律拒绝）：

```
/api/digital-employee
/api/sophteam/v1
/api/multiplayer/im
/api/avatars
/api/tickets/v1
```

允许透传的请求头（其余被剥离）：

```
accept, content-type, if-match, idempotency-key,
x-sophteam-org, x-file-name, x-filename, range
```

本地桥接端口：`43838`（prod）/ `43837`（dev），校验 `Host` 必须是 `127.0.0.1:<port>`、
`Origin` 必须是团队域，否则 403。

## 6. 团队域接口（实证响应）

```
GET https://sophteam.sophnet.com/api/user      (Bearer 会话 token)
 -> {"status":"ok","user_id":"...","display_name":"...","org_id":"srv_sophteam",
     "role":"member","presence":"online","timezone":"Asia/Shanghai", ...}

GET https://sophteam.sophnet.com/api/is_login
 -> {"status":"ok","signed_in":true,"user_id":"...","org_id":"srv_sophteam",
     "server_ids":["srv_sophteam","srv_sn_24489"]}
```

无凭证时统一返回：

```json
{"status":"error","error":"auth_required","message":"Authentication required","request_id":"..."}
```

其他已确认路径（来自客户端路由表）：

```
/api/sys/login/{code,password,wechat/info,wechat/callback,alipay/*,refresh}
/api/sys/re-auth/{options,code,verify}
/api/sys/user/me
/api/sys/user/prepaid-card/{info,recharge}
/api/orgs/joined-org
/api/models_config
/api/get_upload_image_url
/api/account/restore
/api/client-events
/api/proxy-pay/lookup
/api/sophteam/v1/realtime/tickets
/api/digital-employee/realtime/ws
```

## 7. 凭证存储

`~/Library/Application Support/@sophclaw/desktop/`

| 文件 | 内容 | 加密 |
|---|---|---|
| `business-auth.bin` | `{accessToken, refreshToken, expires, userInfo}` | Chromium safeStorage (`v10`) |
| `openapis-key-store` | `{schemaVersion, revision, orgs:{...}}` | 同上 |
| `sophteam/state.bin` | 设备注册、`enrollment.credential`、`runtime.token` | 同上 |

解密方式（macOS）：

```
Keychain service = "sophclaw-desktop Safe Storage"
key   = PBKDF2-SHA1(password, "saltysalt", 1003, 16)
cipher= AES-128-CBC, IV = 16 * 0x20, 密文 = 文件去掉前 3 字节 "v10"
```

## 8. 实测结果（密钥 `stkp-...`）

| 项 | 结果 |
|---|---|
| `GET /v1/models` | 200，**78 个模型** |
| `POST /v1/chat/completions` | 视模型而定，见下 |
| `POST /v1/messages` | 200，Anthropic 格式，`usage` 内嵌 `billing_usage` |
| `POST /v1/responses` | 200，含 `reasoning` 输出项 |
| 可用模型扫描（78 个逐个实测） | **仅 1 个通过：`GLM-5.2`**；其余 77 个均 `403 MODEL_NOT_IN_TOKEN_PLAN` |
| 会话 token 调推理 | 401 `授权信息不正确` |
| 会话 token 调 `/v1/models` | 200，但仅返回公开目录（2 个模型） |

`403` 响应体：

```json
{"status":44007,"message":"该模型未纳入 Token Plan 支持","result":null,
 "error":{"code":"MODEL_NOT_IN_TOKEN_PLAN","message":"该模型未纳入 Token Plan 支持"},
 "request_id":"..."}
```

原因：`stkp-` 密钥对应 **Coding Plan（Token Plan）** 套餐，权限按套餐白名单收敛。
官网当前标注「Coding Plan 已暂停新订阅，已有套餐可继续使用至到期」。

## 9. 关键陷阱

1. **`/v1/models` 不等于「可调用模型」**。它返回平台全量目录（78 个），
   与密钥套餐授权集合无关。必须以实际调用结果为准。
2. **`sophnet.com` 与 `www.sophnet.com` 不等价**。`/api/sys/*`、`/api/user` 走裸域，
   `/api/open-apis/*` 走 `www`；团队接口走 `sophteam.sophnet.com`。
   混用会得到 `404 资源不存在` 或 `401 auth_required`。
3. **`x-api-key` 不被推理网关识别**，只认 `Authorization: Bearer`。
   用 `x-api-key` 会返回 `10025 USER_LOGIN_REQUIRED`，误导性强。
4. **会话 token 不能调推理**，但能调团队全部业务接口。两者权限边界清晰。
5. **`runtime/leases` 的 `workspaceHash` 必须是 64 位 hex**，否则返回
   `400 must match "^[a-fA-F0-9]{64}$"`；且该接口只认 CLI 会话 token，不认 `stkp-` 密钥。
6. **`prepaid-card/info` 对新账号返回 500**（服务端异常），不代表密钥失效。

## 10. 对 sophteam2api 的影响

上游已是标准 OpenAI/Anthropic 协议，本项目无需做协议转换，只需：

- 密钥池与轮询（多 `stkp-` 账号聚合）
- 下游本地鉴权
- 模型白名单（把 `MODEL_NOT_IN_TOKEN_PLAN` 挡在本地）
- 错误与 `request_id` 原样透传，便于对账

真正的成本变量是**账号套餐**，不是协议适配。
