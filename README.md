# `dltg` — 本机常驻 Telegram 个人账号消息代理

`dltg` 是一个运行在 macOS 本机后台的轻量守护进程：通过 **MTProto Client API** 登录你自己的 Telegram 账号，向本机其他脚本/服务/Agent 提供本地接口，**严格只向你预先绑定确认的那一个账号发送消息**（支持文本、Markdown/HTML、单张图片与单个文件，原生支持本机 SOCKS5 / HTTP 代理）。

详细架构与安全边界说明见 [设计文档](docs/design.md)。

---

## 1. 准备工作：申请 Telegram `api_id` 与 `api_hash`

1. 在浏览器打开 <https://my.telegram.org> 并使用你的个人 Telegram 手机号登录。
2. 点击 **API development tools**，填写任意 App title / Short name（如 `dltg-local`），平台选 Desktop/Other。
3. 记录生成的 **`App api_id`**（数字）与 **`App api_hash`**（十六进制字符串）。

---

## 2. 编译与安装

```bash
cd /Users/pluto/dltg
go build -o ~/.local/bin/dltg ./cmd/dltg
```

> 请确保 `~/.local/bin` 已加入你的 `PATH`（或直接写到 `/usr/local/bin/dltg`）。

---

## 3. 首次登录与绑定唯一目标账号

```bash
dltg login
```

交互流程会自动引导你完成：
1. 填写 `api_id`、`api_hash`、本机代理（例如 `socks5://127.0.0.1:7890` 或 `http://127.0.0.1:7890`）和本地监听地址（默认 `127.0.0.1:18787`），并自动生成强随机 `auth_token`；
2. 输入手机号、Telegram 验证码及（如有）两步验证密码；
3. 输入唯一接收人的 `@username`、`user_id` 或 `me`（发给自己 Saved Messages），核对姓名/ID 二次确认锁定；
4. 配置文件与 Session 会以 `0600` 权限原子保存到 `~/.config/dltg/config.toml` 与 `~/.local/share/dltg/session.json`。

后续如需更换唯一的接收账号，可先停止常驻服务，再运行：

```bash
dltg target set @new_target
```

---

## 4. 启动与 macOS 常驻 (`launchd`)

### 前台测试运行

```bash
dltg serve
```

### 安装为开机/登录自动常驻服务 (`LaunchAgent`)

```bash
# 1. 生成并安装 ~/Library/LaunchAgents/com.pluto.dltg.plist
dltg plist --bin ~/.local/bin/dltg --install

# 2. 立即加载并启动
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.pluto.dltg.plist

# 3. 检查运行状态
dltg status
```

常用管理命令：
- 重启：`launchctl kickstart -k gui/$(id -u)/com.pluto.dltg`
- 停止：`launchctl bootout gui/$(id -u) ~/Library/LaunchAgents/com.pluto.dltg.plist`
- 查看日志：`tail -f ~/Library/Logs/dltg/dltg.out.log`

---

## 5. 调用示例

### 5.1 命令行 `dltg send`

```bash
# 发送普通文本
dltg send "任务执行完成"

# 从管道发送 Markdown 消息并开启幂等去重
echo "**构建完成**，耗时 \`32s\`" | dltg send --parse-mode markdown --key "build-1024"

# 发送图片（auto 自动识别图片并以压缩图发送，附带说明）
dltg send --file ./screenshot.png --parse-mode markdown "**告警截图**"

# 强制按原文件发送（不压缩图片）
dltg send --file ./screenshot.png --kind document "原图归档"

# 发送任意文件（如 PDF / 日志压缩包）
dltg send --file ./report.pdf "每日报表"
```

### 5.2 HTTP API (`curl`)

从 `~/.config/dltg/config.toml` 读取 `auth_token`：

```bash
DLTG_TOKEN="$(awk -F'\"' '/^auth_token/{print $2}' ~/.config/dltg/config.toml)"

# 1. 查看状态
curl -fsS -H "Authorization: Bearer ${DLTG_TOKEN}" \
  http://127.0.0.1:18787/v1/status

# 2. 发送文本消息
curl -fsS -X POST http://127.0.0.1:18787/v1/messages \
  -H "Authorization: Bearer ${DLTG_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{
    "text": "<b>备份成功</b>",
    "parse_mode": "html",
    "idempotency_key": "backup-20261208"
  }'

# 3. 发送图片或文件
curl -fsS -X POST http://127.0.0.1:18787/v1/media \
  -H "Authorization: Bearer ${DLTG_TOKEN}" \
  -F "file=@./screenshot.png" \
  -F "kind=auto" \
  -F "caption=运行监控截图" \
  -F "idempotency_key=shot-20261208"
```

---

## 6. Codex / Antigravity 新会话通知 Hook

### 6.1 Codex Hook

仓库内置了 Codex Hook 脚本 [hooks/codex_new_session_tg.py](hooks/codex_new_session_tg.py)：当你在 Codex 中**新建会话**（`SessionStart(startup)`）并提交第一条消息时，会原封不动地将提问加上前缀 `我正在问 codex：` 通过 `dltg send` 发送到绑定的 Telegram 目标（同会话后续追问及恢复旧会话不会重复发送；发送失败仅记脱敏日志，不阻塞 Codex 对话）。

安装与注册方式：

```bash
chmod +x /Users/pluto/dltg/hooks/codex_new_session_tg.py
ln -sf /Users/pluto/dltg/hooks/codex_new_session_tg.py ~/.codex/hooks/codex-new-session-tg.py
```

并在 `~/.codex/hooks.json` 的 `SessionStart`（`matcher: "startup"`）和 `UserPromptSubmit`（建议 `async: true`）中注册调用 `/usr/bin/python3 /Users/pluto/.codex/hooks/codex-new-session-tg.py`。

### 6.2 Antigravity Hook

仓库同时内置了 Antigravity Hook 脚本 [hooks/antigravity_new_session_tg.py](hooks/antigravity_new_session_tg.py)：在 Antigravity 中**新建会话**时，捕获首次用户输入并加上前缀 `我正在问 antigravity：`，通过脱离父进程的后台子进程异步调用 `dltg send` 发送到 Telegram（主 Hook 立即返回 `{}`，不阻塞对话循环）。

安装与注册方式：

```bash
mkdir -p ~/.gemini/config/hooks
chmod +x /Users/pluto/dltg/hooks/antigravity_new_session_tg.py
ln -sf /Users/pluto/dltg/hooks/antigravity_new_session_tg.py ~/.gemini/config/hooks/antigravity-new-session-tg.py
```

并在 `~/.gemini/config/hooks.json` 中注册 `SessionStart` 与 `PreInvocation` 两个生命周期事件。

