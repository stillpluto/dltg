# `dltg` 本机常驻 Telegram 个人账号消息代理设计文档

## 1. 目标与边界（Goals & Non-Goals）

### 1.1 设计目标（Goals）

`dltg` 是一个运行在用户本机（macOS）的常驻后台守护进程（Daemon），用于代表**用户个人 Telegram 账号**（基于 MTProto Client API，而非 Telegram Bot API）向本机其他程序、脚本或 Agent 提供统一、极简、安全的本地消息发送接口：

1. **个人身份发送**：使用用户自己的 Telegram 账号登录 MTProto 会话，以用户本人身份发送消息（非 Bot 身份，无需目标先 `/start` 机器人）。
2. **单一目标强锁定**：在初始化/配置阶段预先绑定并二次确认**唯一一个目标接收账号**（记录 `user_id` 与 `access_hash`）；运行期发送接口不接受任意收件人参数，所有消息只能发往该固定账号。
3. **文本与单图/单文件发送**：支持纯文本、Markdown、HTML 文本发送（`POST /v1/messages`），以及单张图片或单个文件的上传发送（`POST /v1/media`）。
4. **本机代理与常驻高可用**：原生支持本机 SOCKS5 与 HTTP CONNECT 代理，通过 macOS `launchd` 托管常驻，维持 MTProto 连接与心跳保活，在断网或 macOS 休眠唤醒后自动重连。
5. **安全与风控优先**：本地访问强制鉴权，Session 与凭证严格本地隔离；内置串行队列、令牌桶限流、幂等去重与 `FLOOD_WAIT` 冷却保护，避免并发或异常调用触发 Telegram 风控封号。
6. **多方式易用接入**：同时提供本地 HTTP JSON API（`127.0.0.1` + Bearer Token，并支持 Unix Domain Socket `0600` 模式）和命令行客户端 `dltg send`，方便任意语言或 Shell 脚本集成。

### 1.2 非目标（Non-Goals，首期不做）

1. **不支持动态指定收件人**：不提供群发、按调用参数切换联系人/群组/频道的能力。
2. **不暴露读取或管理账号的能力**：首期不提供读取历史聊天记录、拉取联系人列表、修改个人资料或接收转发消息流（Webhook/长轮询）的接口。
3. **不对外网监听**：禁止绑定 `0.0.0.0` 或直接暴露到局域网/公网，仅服务本机调用方。
4. **不做复杂富媒体编排**：首期支持单图/单文件发送，暂不做多图相册、音视频转码与缩略图生成。

---

## 2. 整体架构

### 2.1 架构总览

```mermaid
flowchart LR
    Caller["本机调用方（脚本 / CLI / Agent / 服务）"] -->|"HTTP 127.0.0.1 + Bearer Token (或 UDS)"| API["Local API Server（鉴权 / 校验 / 幂等）"]
    CLI["dltg send 命令行"] -->|"读取本地文件并调用 Local API"| API
    API -->|"投递文本或媒体临时文件"| Queue["Send Queue & Pacer（串行队列 / 令牌桶 / FloodWait 冷却）"]
    Queue -->|"Invoke SendMessage / Upload+SendMedia"| Client["MTProto Client Manager（长连接 / 心跳 / 重连 / Peer 锁定）"]
    Client -->|"MTProto (直连或 SOCKS5/HTTP 代理)"| TG["Telegram MTProto Server"]
    Client <-->|"独占读写 (flock)"| State["State & Lock（~/.config/dltg & ~/.local/share/dltg）"]
    Setup["dltg login / target set"] -->|"登录鉴权 & 绑定唯一目标"| State
```

### 2.2 核心模块职责

| 模块 | 职责说明 |
| --- | --- |
| **CLI 入口 (`cmd/dltg`)** | 统一二进制入口，提供 `dltg login`（交互配置 + 登录 + 目标绑定）、`dltg target set`（重新绑定目标）、`dltg serve`（常驻服务）、`dltg send`（发送文本或 `--file` 文件）、`dltg status`（查询状态）、`dltg plist`（生成/安装 macOS `launchd` 配置）。 |
| **Local API Server (`internal/httpapi`)** | 监听 `127.0.0.1:<port>` 或 `unix:///path/to/sock`（`0600`），负责常量时间 `Bearer Token` 鉴权、参数校验、接收 `multipart/form-data` 上传并落盘为 `0600` 临时文件，以及统一错误映射和响应头。 |
| **Send Queue & Pacer (`internal/service`)** | 维护有界串行发送队列、内存 TTL 幂等去重（支持并发同 key 合并，且失败不缓存）、令牌桶限流与 `FLOOD_WAIT` 冷却状态机，并统一托管媒体临时文件的生命周期清理。 |
| **MTProto Client Manager (`internal/tgclient`)** | 基于 `gotd/td` 管理个人账号会话：通过代理拨号连接 Telegram、启动时验证登录态与锁定目标（`user_id` + `access_hash`）、执行心跳 Ping 保活、断网/休眠唤醒自动指数退避重连，以及发送文本与上传媒体。 |
| **Network Proxy (`internal/netproxy`)** | 统一拨号器，支持直连、`socks5://` / `socks5h://`（含可选账号密码）以及 `http://` HTTP `CONNECT` 隧道（含 Basic 认证与预读缓冲连接 `bufferedConn`）。 |
| **Config & Lock (`internal/config`, `internal/lock`)** | 管理 `~/.config/dltg/config.toml` 与 `~/.local/share/dltg/session.json`（目录 `0700`、文件 `0600`，原子写入）；使用 `flock` 排他锁保证同一时间只有一个进程操作同一 Session。 |

---

## 3. 技术选型（已定稿）

项目采用 **Go + `gotd/td`** 实现：
- **单静态二进制**：无需维护 Python 虚拟环境或动态依赖，配合 macOS `launchd` 长期常驻更稳定。
- **原生并发与生命周期控制**：通过 `context.Context`、`goroutine` 与文件锁精确控制长连接、心跳、队列背压与 `SIGTERM` 优雅退出。
- **低资源占用**：常驻内存低（约 15–30 MB），内置 `telegram/uploader` 与 `telegram/message` 支持分片上传与图文发送。
- **代理原生适配**：通过 `dcs.PlainOptions.Dial` 无缝注入 SOCKS5 / HTTP CONNECT 拨号器，使登录态获取与常驻运行共用完全一致的代理链路。

---

## 4. 安全与账号风控设计

### 4.1 单一目标强锁定（Target Pinning）

- **接口无收件人参数**：`POST /v1/messages` 与 `POST /v1/media` 均不接收 `to` / `chat_id` / `username` 参数。
- **交互式二次确认**：`dltg login` 与 `dltg target set` 解析目标后展示完整 `display_name`、`@username`、`user_id`，经人工确认后写入 `target.user_id`、`target.access_hash` 与 `target.username_snapshot`。
- **防用户名易主劫持**：运行期优先用 `user_id` + `access_hash` 验证目标；若需通过 `username_snapshot` 回查 `access_hash`，必须严格断言返回的 `User.ID == target.user_id`，不一致立即切为 `target_mismatch` 并拒绝发送。

### 4.2 本地访问边界与文件安全

- **严禁绑定非回环地址**：仅允许 `127.0.0.1:<port>`、`[::1]:<port>`、`localhost:<port>` 或 `unix:///...`。
- **强制 Bearer Token 鉴权**：`/v1/*` 接口使用常量时间比较校验 `Authorization: Bearer <token>`，防止本地跨站请求（CSRF / DNS Rebinding）或非授权进程调用。
- **禁止服务端按任意路径读文件**：`POST /v1/media` 仅通过 `multipart/form-data` 接收调用方上传的字节流，服务端绝不直接读取参数里的任意本地路径，防止被误导发送 `~/.ssh/` 等敏感文件；`dltg send --file` 由客户端侧读取本地文件后上传给本机服务。
- **权限隔离**：配置目录 `0700`，配置文件、Session 文件、Unix Socket 与锁文件均为 `0600`。

### 4.3 防封号与异常处理策略

1. **串行队列 + 令牌桶限流**：单消费者串行调用 MTProto，默认 **1 条 / 2 秒，突发 5 条，队列容量 32**；队列满时直接返回 `429 RATE_LIMITED`。
2. **FloodWait 冷却保护**：遇到 `FLOOD_WAIT_X` 不死循环重试，立即设置冷却截止时间 `cooldown_until = now + X + 1s`，冷却期内所有发送请求直接返回 `429 RATE_LIMITED` 并附带 `Retry-After` 头与 `retry_after_seconds`。
3. **会话失效保护（防止 `launchd` 无限重启循环）**：遇到 `AUTH_KEY_UNREGISTERED`、`AUTH_KEY_DUPLICATED`、`SESSION_REVOKED`、`USER_DEACTIVATED` 等致命鉴权错误时，守护进程保持 HTTP 服务存活并进入 `auth_required` 状态（`/v1/status` 告警，发送返回 `503 AUTH_REQUIRED`），等待用户重新执行 `dltg login`。
4. **单实例文件锁（`flock`）**：`dltg serve`、`dltg login` 与 `dltg target set` 共用 `session.lock`，阻止多进程并发读写同一 Session 触发 `AUTH_KEY_DUPLICATED`。
5. **幂等防重与日志脱敏**：支持 `idempotency_key`（24 小时内存 TTL，支持并发同 key 合并；仅缓存成功结果，失败允许重试）+ MTProto `random_id`；运行日志仅记录方法、状态码、耗时与 `message_id`，绝不打印 Token 或消息正文。

---

## 5. 接口设计

### 5.1 端点总览

| 方法与路径 | 鉴权要求 | 用途 |
| --- | --- | --- |
| `GET /healthz` | 无 | 轻量存活探针，返回 `{"ok":true}` |
| `GET /v1/status` | Bearer Token | 查看 MTProto 连接状态、登录状态、锁定目标摘要、队列与限流冷却状态 |
| `POST /v1/messages` | Bearer Token | 向预绑定唯一目标发送文本消息（JSON） |
| `POST /v1/media` | Bearer Token | 向预绑定唯一目标发送单张图片或单个文件（`multipart/form-data`） |

### 5.2 `GET /v1/status`

```json
{
  "ok": true,
  "auth_status": "authenticated",
  "mtproto_connected": true,
  "target": {
    "user_id": 123456789,
    "username": "example_user",
    "display_name": "Alice"
  },
  "queue": {
    "pending": 0,
    "capacity": 32
  },
  "rate_limit": {
    "cooling_down": false,
    "retry_after_seconds": 0
  }
}
```

### 5.3 `POST /v1/messages`

- **请求体（`application/json`）**：
  - `text`（string，必填，去空白非空，≤ **4096 UTF-16 码元**）
  - `parse_mode`（string，可选，`"plain"` \| `"markdown"` \| `"html"`，默认 `"plain"`）
  - `silent`（bool，可选，默认 `false`）
  - `disable_preview`（bool，可选，默认 `true`）
  - `idempotency_key`（string，可选，建议 ≤ 128 字符）
- **成功响应 (`200 OK`)**：

```json
{
  "ok": true,
  "message_id": 987654,
  "date": 1796731200,
  "deduplicated": false
}
```

### 5.4 `POST /v1/media`

- **请求格式**：`multipart/form-data`（默认单文件/请求体上限 **50 MiB**，可在配置中调整）
- **表单字段**：
  - `file`（文件字段，必填，非空）
  - `kind`（可选，`"auto"` \| `"photo"` \| `"document"`，默认 `"auto"`）：
    - `"auto"`：当 MIME 为 `image/jpeg`、`image/png`、`image/webp` 且文件 ≤ 10 MiB 时按 Telegram 图片（`photo`）发送，否则按原文件（`document`）发送；
    - `"photo"`：强制按图片发送（校验图片类型与 ≤ 10 MiB 上限，不满足返回 `400`）；
    - `"document"`：强制按原文件发送（保留原始文件名与 MIME，不压缩画质）。
  - `caption`（可选，文本说明，≤ **1024 UTF-16 码元**，对齐 Telegram 媒体说明长度限制）
  - `parse_mode`（可选，`"plain"` \| `"markdown"` \| `"html"`，默认 `"plain"`）
  - `silent`（可选，`"true"` \| `"false"`，默认 `"false"`）
  - `idempotency_key`（可选）
- **成功响应 (`200 OK`)**：同 `POST /v1/messages`，返回 `message_id`、`date`、`deduplicated`。

### 5.5 错误响应规范

```json
{
  "ok": false,
  "error": {
    "code": "RATE_LIMITED",
    "message": "telegram flood wait active",
    "retry_after_seconds": 18
  }
}
```

| HTTP 状态码 | 错误码 (`error.code`) | 触发场景 |
| --- | --- | --- |
| `400` | `INVALID_REQUEST` | JSON/表单格式错误、缺必填字段、超长度上限、非法 `parse_mode` / `kind`、非图片用于 `kind=photo` |
| `401` | `UNAUTHORIZED` | 缺少或错误的 Bearer Token |
| `413` | `INVALID_REQUEST` | 上传媒体体积超过 `max_media_bytes` 上限 |
| `429` | `RATE_LIMITED` | 队列满或处于 `FLOOD_WAIT` 冷却期（响应头同时返回 `Retry-After`） |
| `503` | `TG_UNAVAILABLE` | MTProto 正在重连中或代理不可达 |
| `503` | `AUTH_REQUIRED` | 会话失效或目标锁定校验失败，需人工处理 |
| `500` | `INTERNAL_ERROR` | 非预期内部错误 |

---

## 6. 配置、生命周期与 macOS 常驻（`launchd`）

### 6.1 配置文件（`~/.config/dltg/config.toml`，权限 `0600`）

```toml
listen = "127.0.0.1:18787"
auth_token = "replace-with-strong-random-hex-token"
max_media_bytes = 52428800

[telegram]
api_id = 12345678
api_hash = "0123456789abcdef0123456789abcdef"
proxy_url = "socks5://127.0.0.1:7890"
session_path = "/Users/pluto/.local/share/dltg/session.json"

[target]
user_id = 987654321
access_hash = 112233445566778899
username_snapshot = "target_username"
display_name = "Alice"

[rate_limit]
interval_seconds = 2
burst = 5
queue_capacity = 32
```

### 6.2 生命周期与 macOS `launchd`

- **休眠与断网恢复**：每 45 秒执行一次有界 `Ping`（10 秒超时）；若网络中断或 macOS 合盖休眠唤醒导致连接异常，监督协程以 1s -> 2s -> 4s ... 上限 30s 指数退避重连，并在连接重建后重新校验锁定目标。
- **优雅退出**：收到 `SIGTERM` / `SIGINT` 后停止接收新 HTTP/UDS 连接 -> 有界等待（5 秒）在途发送完成 -> 关闭 MTProto 客户端 -> 删除 Unix Socket（若有）-> 释放 `session.lock`。
- **LaunchAgent 部署**：`dltg plist --install` 自动生成并写入 `~/Library/LaunchAgents/com.pluto.dltg.plist`（配置 `RunAtLoad=true`、`KeepAlive=true`、`ThrottleInterval=10` 与 `~/Library/Logs/dltg/` 日志路径）。

---

## 7. 目录结构

```text
dltg/
├── cmd/dltg/main.go                 # CLI 入口（login / target / serve / send / status / plist）
├── deploy/com.pluto.dltg.plist.tmpl # macOS launchd plist 参考模板
├── docs/design.md                   # 本文档
├── internal/
│   ├── config/                      # 配置加载、强校验、0600 原子保存
│   ├── lock/                        # flock 排他文件锁
│   ├── netproxy/                    # 直连 / SOCKS5 / HTTP CONNECT 拨号器
│   ├── service/                     # 串行队列、令牌桶/冷却、幂等去重、领域错误
│   ├── tgclient/                    # gotd/td 生命周期、目标锁定、格式转换、图文发送
│   └── httpapi/                     # HTTP/UDS 服务端、Bearer 鉴权、Client SDK
├── go.mod
└── README.md
```
