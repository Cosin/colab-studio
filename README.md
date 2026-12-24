# Colab Studio (`Go + MyGo`)

基于 **Golang + MyGo (`github.com/egoist/mygo`)** 的 Google Colab 轻量级跨平台桌面可视化管理工具。

## 架构选择：纯 Go 直接对接 Colab API

1. **单文件零外部依赖**：纯 Go 构建（`CGO_ENABLED=0`），无需安装 Python、`uv`、`google-colab-cli`，端口转发甚至不依赖本机 `ssh.exe`。
2. **多路复用 SSH 隧道，不撞 429 上限**：直接通过 Go WebSocket (`wss://<runtime>/colab/ssh`) + `golang.org/x/crypto/ssh` 建连，每台机器仅维护 **1 条共享 SSH 连接**，即可同时转发任意多个本地/远程端口（Jupyter 8888、TensorBoard 6006、WebUI 7860、vLLM 8000），避免触发 Colab 的 SSH 会话并发数限制（HTTP 429）。
3. **保活、挂载与抢卡更可控**：原生实现 Tunnel Frontend HTTP Keep-Alive（`GET /tun/m/{endpoint}/keep-alive/` + `X-Colab-Tunnel: Google`）、孤儿机自动接管、无超时持续申请、纯 Go Jupyter WebSocket 挂载 Google Drive 以及 Webhook 通知。
4. **Windows 开箱即用**：自动 localhost OAuth 回调（附手动授权码兜底）、自动生成并 `icacls` 加固 Ed25519 SSH 密钥（规避 Colab 拒绝 RSA 密钥与 Windows OpenSSH 权限告警），支持一键唤起系统终端或复制 VS Code Remote-SSH 配置。

## 核心功能

- **Google OAuth2 认证**：一键浏览器自动回调登录 + 手动授权码兜底，Token 自动刷新并持久化至 `%AppData%\colab-gui\`。
- **持续申请 & 机器管理**：支持 CPU / GPU（T4、L4、G4、A100、H100）/ TPU（v5e-1、v6e-1），展示显存、参考 CCU 单价与当前余额预计可用小时数；支持无超时持续抢卡、孤儿机自动接管、主页实时申请进度与随时取消。
- **机器定时保活**：按机器独立启停与自定义心跳间隔（60s ~ 300s），支持立即心跳、SSH 心跳联动与 404 自动停止。
- **挂载 Google Drive**：纯 Go 直连 Runtime Jupyter Kernel WebSocket，完整实现 `dfs_ephemeral` 凭据传播与交互授权挂载/卸载。
- **SSH 转发与端口转发**：支持共享单连接多路复用的本地转发 (`-L`) 与反向转发 (`-R`)，带连接数/上下行流量统计与常用服务预设；支持本地 SSH 代理入口、一键打开系统终端、复制 VS Code Remote-SSH 配置。
- **统一设置 & 日志落盘**：顶部「⚙ 设置」统一管理 Webhook 通知（自动识别飞书/钉钉/企微/Discord/Slack/通用 JSON，支持测试推送）与配置/密钥路径；所有操作与 HTTP 诊断日志实时落盘至 `colab-studio.log`。

## 运行与编译

需要 **Go 1.27.3+**（Windows 需系统自带 WebView2 Runtime）：

```powershell
# 开发直接运行
go run .

# 重新生成图标与 Windows .syso 资源（可选）
go run ./tools/genicon/main.go
go run github.com/akavel/rsrc@latest -arch amd64 -ico assets/icon.ico -o rsrc_windows_amd64.syso

# 编译为无黑框单文件 exe
$env:CGO_ENABLED = "0"
go build -ldflags="-s -w -H windowsgui" -o colab-studio.exe .
```
