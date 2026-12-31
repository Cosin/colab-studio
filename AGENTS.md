# AGENTS.md — Colab Studio 开发者与 AI 协作指南

本文件记录 **Colab Studio**（`Golang + MyGo`）的仓库结构、核心技术决策、历史迭代脉络、Google Colab 底层协议要点与踩坑经验，以及版本发布规范，供后续人类开发者或 AI Agent 快速接手使用。

---

## 1. 项目定位与当前版本

- **应用名称**：Colab Studio（Go Module：`colab-gui`）
- **技术栈**：Go `1.27.4`（`CGO_ENABLED=0`） + [MyGo](https://github.com/egoist/mygo) (`v1.0.0-beta.15`，Windows 使用系统 WebView2) + 原生 HTML/CSS/JS（`//go:embed all:web`，零 Node 构建步骤）
- **当前版本**：`v1.0.4`
- **版本迭代规范**：遵循语义化版本；**后续小功能迭代与修复默认递增第三位补丁号**（`1.0.0` → `1.0.1` → `1.0.2` ...）。主/次版本号仅在重大架构变化时提升。
- **核心边界（明确做什么 / 不做什么）**：
  - **负责**：Google OAuth2 登录、Colab 机器申请（无超时持续抢卡 + 孤儿机接管）、算力 CCU 展示、定时保活、纯 Go 挂载/卸载 Google Drive、**运行指定本地 `.ipynb` Notebook（流式输出 + 环境变量注入 + Kernel 中断 + 申请后自动运行）**、多路复用 SSH 端口转发（`-L` / `-R`）、本地 SSH 代理网关与一键开终端、Tailscale OAuth 自动组网、Webhook 通知、本地配置与 HTTP 诊断日志落盘。
  - **暂不做**：不把具体大模型部署逻辑（vLLM / ComfyUI / TTS 等）硬编码进本软件；统一通过运行用户自己的 `.ipynb` 或外部 SSH 完成。
  - **不做自定义代理设置界面**：已移除应用内代理输入框与 `SetProxy` 配置，HTTP 客户端默认使用标准 `http.ProxyFromEnvironment` 跟随系统环境变量。

---

## 2. 架构决策：为什么采用「纯 Go 直连 Colab API」而非封装 `google-colab-cli`？

在项目启动前对比了封装官方 Python CLI (`google-colab-cli`) 与纯 Go 直接调用 Colab API 两条路线，最终选定**纯 Go 原生直连 API**，原因如下：

1. **单文件零外部依赖**：无需本机安装 Python、`uv`、`google-colab-cli`，甚至执行端口转发连系统 `ssh.exe` 都不需要。
2. **避免撞上 Colab SSH 并发上限（HTTP 429）**：使用 `golang.org/x/crypto/ssh` 跑在 `wss://<runtime>/colab/ssh` 之上，**每台机器仅维护 1 条共享 `*ssh.Client`**，多条 `-L`/`-R` 端口转发规则全部多路复用该连接，并实时统计活跃连接数与上下行流量。
3. **精细的保活与抢卡控制**：官方 CLI 已移除后台保活守护进程；原生 API 可统一实现 Tunnel Frontend HTTP Keep-Alive、Proxy Token 定时刷新、SSH 心跳联动、无超时持续抢卡与孤儿机自动接管。
4. **纯 Go 挂载 Google Drive**：无需 Python `jupyter-kernel-client`，直接通过 Go HTTP + WebSocket 驱动远程 Jupyter Kernel 完成 `drive.mount` 与 `dfs_ephemeral` 凭据传播。

---

## 3. 仓库目录结构

```text
colab-gui/
├── main.go                          # MyGo 入口：go:embed 前端与图标、mygo.Bind、事件广播、appVersion
├── main_test.go                     # 校验内嵌资源完整性与 mygo.Bind 签名合法性
├── go.mod / go.sum                  # Go 1.27.4 依赖清单
├── rsrc_windows_amd64.syso          # Windows PE 图标资源（go build 自动链接）
├── assets/
│   ├── icon.png                     # 256x256 应用图标（供 win.SetIcon 使用）
│   └── icon.ico                     # 多分辨率 Windows 图标（16..256px）
├── tools/genicon/main.go            # 矢量风抗锯齿 Logo 生成脚本（//go:build ignore）
├── .github/workflows/release.yml    # GitHub Actions：Windows amd64 编译、24h Artifact、自动 Release
├── internal/
│   ├── auth/
│   │   └── oauth.go                 # Google OAuth2（localhost 回调 + 手动授权码兜底）、自动刷新、持久化
│   ├── colab/
│   │   ├── client.go                # Colab Tunnel API：列表、二段 XSRF 申请/释放、持续重试与孤儿机接管、保活、CCU
│   │   ├── client_test.go           # Mock HTTP 单测（XSSI、XSRF、保活、503 孤儿机接管）
│   │   ├── drive.go                 # 纯 Go Jupyter Kernel WebSocket + dfs_ephemeral Drive 挂载/卸载
│   │   ├── drive_test.go            # Mock Kernel WebSocket + 交互授权挂载单测
│   │   ├── notebook.go              # 纯 Go .ipynb 解析、单连接多 Cell 顺序执行、流式输出、环境变量注入与 Kernel 中断
│   │   └── notebook_test.go         # .ipynb 解析、环境变量与多 Cell 流式执行单测
│   ├── keepalive/
│   │   ├── manager.go               # 按机器独立心跳协程、SSH 心跳联动、404 自动停止
│   │   └── manager_test.go          # 保活启停与 404 自动停止单测
│   ├── tailscale/
│   │   ├── client.go                # Tailscale OAuth 换 token + 签发一次性 Ephemeral Auth Key + Colab userspace 启动脚本
│   │   └── client_test.go           # OAuth 签发、状态解析与脚本安全性单测
│   ├── tunnel/
│   │   ├── key.go                   # 自动生成/加载 Ed25519 密钥，Windows 下自动 icacls 加固权限
│   │   ├── wsconn.go                # /colab/ssh WebSocket -> net.Conn 封装（严格不发 Origin 头）
│   │   ├── manager.go               # 单连接多路复用端口转发（-L/-R）、共享 SSH 执行命令、本地 SSH TCP 网关
│   │   └── manager_test.go          # 密钥与 WebSocket URL 单测
│   ├── notify/
│   │   ├── webhook.go               # Webhook 通知（自动识别飞书/钉钉/企微/Discord/Slack/通用 JSON）
│   │   └── webhook_test.go          # 格式识别与推送单测
│   └── service/
│       └── app.go                   # 暴露给 MyGo 前端的聚合服务 ColabApp、设置/别名持久化、落盘日志
└── web/
    ├── index.html                   # 桌面控制台页面（统一「⚙ 设置」弹窗、申请/Drive 授权弹窗）
    ├── styles.css                   # 深色/浅色主题样式
    ├── app.js                       # window.mygo.call / window.mygo.on 前端交互与 CCU 单价折算
    └── icon.png                     # 页面 Favicon 与顶部 Brand Logo
```

---

## 4. 对话迭代演进与核心踩坑记录（必读）

以下均为开发与真实 T4/L4 联调过程中验证过的关键事实，修改相关模块前请务必确认：

### 4.1 Colab API 协议细节
- **XSSI 前缀**：`https://colab.research.google.com/tun/m/...` 返回的 JSON 均带有 `)]}'\n` 前缀，必须先剥离再反序列化。
- **查询参数与请求头**：请求 `colab.research.google.com` 需带 `authuser=0`、`Accept: application/json`、`X-Colab-Client-Agent: colab-cli`、`Authorization: Bearer <token>`；无 body 的 `POST` 需传 `{}`（避免 Google 边缘节点返回 `411 Length Required`），且不要额外添加 `Content-Type: application/json` 以与官方 CLI 保持一致。
- **二段 XSRF 分配与释放**：
  - `GET /tun/m/assign?...` 阶段一返回的 `variant` 是**字符串**（如 `"GPU"`），而已存在或阶段二 `POST` 返回的 `variant` 是**整数**（`0/1/2`），因此解析时使用 `json.RawMessage` + `parseVariantInt` 兼容两种形态。
  - `shape=hm`（High-RAM）仅支持 **`NONE`（CPU）、`T4`、`A100`**；`L4 / G4 / H100 / V5E1 / V6E1` 传入 `shape=hm` 会触发 `HTTP 400`。
- **大卡 30 秒 HTTP 503、孤儿机接管与 `outcome=5` 防风控熔断**（参考 `googlecolab/google-colab-cli` PR #386 及社区风控经验）：
  - 实测申请 `L4` 时 `POST /tun/m/assign` 可能在 ~30.5s 触发 Google 前端网关 HTML 503 超时，而后端可能已完成分配；因此保留 `120s` 客户端超时与只读 `GET /tun/m/assignments` 孤儿机自动接管。
  - **默认采用「安全单次模式」（`Persistent: false`，0 自动重试，等价 `COLAB_CLI_ASSIGN_RETRIES=0`）**，持续抢卡改为手动显式勾选（最小间隔 `30s`）。
  - **全链路风控拦截**：在 Phase 1 (`GET`)、Phase 2 (`POST`)、HTTP 200 空 endpoint 及 `ExplainError` 中统一识别 `outcome=5` / `DENYLISTED`（含整型与字符串枚举），一旦命中**立刻中止所有重试**，抛出 `AccountRestrictedError` 强警示并可选触发 Webhook 风控告警；同时对**连续 2 次秒回 HTTP 503（耗时 <5s）**自动熔断停止。
- **CCU 算力与套餐过期时间（已核实官方文档与 schema）**：
  - 核查过 `googlecolab/colab-vscode`（v1 Zod schema 与 v2 OpenAPI 模型）及 `googlecolab/google-colab-cli`，以下三个接口均**不返回**付费 CCU 过期时间或 AI Pro 套餐到期日：
    1. `GET /tun/m/ccu-info`（仅返回 `currentBalance`、`consumptionRateHourly`、`assignmentsCount`、`eligibleGpus`/`ineligibleGpus`、`eligibleTpus`/`ineligibleTpus`）；
    2. `GET colab.pa.googleapis.com/v1/user-info?get_ccu_consumption_info=true`（仅含 `subscriptionTier` 枚举与免费额度 `nextRefillTimestampSec`）；
    3. `GET colaboratory.googleapis.com/v1beta/subscription`（仅含 `tier` 枚举）。
  - 因此**禁止瞎猜/探测不存在的过期时间字段**；申请界面中的各型号 CCU/h 单价为参考值（随 High-RAM 切换动态更新，并折算预计可用小时数）。

### 4.2 SSH 隧道与 Windows 私钥权限
- `/colab/ssh` WebSocket URL：`wss://<runtime_host>/colab/ssh?colab-runtime-proxy-token=<token>&colab-client-agent=colab-cli&colab-client-agent=ssh-mode-<mode>`。
- 握手请求头带 `X-Colab-Ssh-Pubkey` 和 `X-Colab-Client-Agent`，**严禁携带 `Origin` 头**（否则 Colab 判定跨站返回 `HTTP 403`）。
- Colab 拒绝 `ssh-rsa` 密钥，因此应用固定自动生成并管理 **Ed25519** 密钥对。
- **Windows OpenSSH 坑**：`os.WriteFile(..., 0o600)` 在 Windows 上会继承父目录 ACL，导致本机 `ssh.exe` 报 `UNPROTECTED PRIVATE KEY FILE` 拒绝使用。已在 [internal/tunnel/key.go](internal/tunnel/key.go) 中对 Windows 自动执行 `icacls <path> /inheritance:r /grant:r "<USERNAME>:(F)"`。

### 4.3 纯 Go 挂载 Google Drive
- 复用或启动 `/api/kernels` 的 `python3` kernel，连接 `wss://<runtime_host>/api/kernels/<id>/channels?session_id=...&colab-runtime-proxy-token=...` 执行 `drive.mount(...)`。
- 拦截 `msg_type == "colab_request"` 且 `authType == "dfs_ephemeral"` 的消息，依次调用 `/tun/m/credentials-propagation/<endpoint>`（`GET` 取 XSRF → `POST dryrun=true` 检查或返回 `unauthorized_redirect_uri` 引导浏览器授权 → `POST dryrun=false` 下发凭据），最后**无论成功失败都必须回发 `stdin` 通道的 `input_reply` (`type: "colab_reply"`)**，防止 Kernel 永久卡死。

### 4.4 Tailscale OAuth 自动组网（Colab Userspace 模式）
- 统一在顶部「⚙ 设置」中保存 Tailscale OAuth Client ID、Client Secret、ACL 标签（OAuth 签发 Auth Key 必填，如 `tag:colab`）、主机名前缀、是否开启 `--ssh` 与 `ephemeral`；
- 通过 `POST /api/v2/oauth/token` + `POST /api/v2/tailnet/-/keys` 动态签发**一次性、预授权、带标签的短期 Auth Key**，并通过共享 SSH 会话的 `stdin` 传给远端脚本（避免暴露在命令行参数与日志中）；
- 因 Google Colab 容器无 `/dev/net/tun` 且无 `systemd`，脚本从 `pkgs.tailscale.com/stable/?mode=json` 拉取最新 Linux amd64 静态二进制，并以 `tailscaled --tun=userspace-networking --socket=/tmp/tailscaled.sock` 后台常驻运行，支持申请成功后自动接入或对已有机器手动一键接入，上线后显示 Tailscale IP / MagicDNS 并可选发 Webhook 通知。

### 4.5 纯 Go 运行指定 `.ipynb` Notebook
- 在 [internal/colab/notebook.go](internal/colab/notebook.go) 解析 nbformat JSON（兼容字符串与字符串数组 `source`、提取 `#@title` / 注释作为 Cell 标题），跳过空单元和 Markdown 单元，在单条 Jupyter Kernel WebSocket 上顺序执行所有 `code` cell；
- 运行前支持注入自定义环境变量（`KEY=VALUE` 多行文本，通过静默 `os.environ.update(...)` 注入，替代 Colab 网页端无法外部读取的 Secrets）；
- 执行过程中实时流式推送 `stdout` / `stderr` / `display_data`（自动剥离 ANSI 颜色码并做 180ms 节流广播），支持随时通过 `POST /api/kernels/<id>/interrupt` 中断远端 Kernel；
- 若任意 Cell 调用 `drive.mount(...)`，自动拦截 `dfs_ephemeral` 并复用应用的 Google Drive 授权弹窗，无需改造原有 Colab Notebook；支持常用 `.ipynb` 收藏、申请机器成功后自动执行以及执行完成/失败自动推送 Webhook。

### 4.6 本地数据目录与日志
- 所有持久化数据位于 `os.UserConfigDir()/colab-gui`（Windows 默认为 `%AppData%\colab-gui\`）：
  - `token.json`：Google OAuth2 Token 与用户信息
  - `settings.json`：机器别名与 Webhook 配置
  - `colab-studio.log`：运行与 HTTP 诊断日志（>5MB 启动时自动轮转为 `.old`）
  - `ssh/id_ed25519` & `ssh/id_ed25519.pub`：自动管理的 Ed25519 密钥对
- 顶部栏提供「📂 配置目录」与统一「⚙ 设置」弹窗入口，可随时打开目录或复制公钥。

---

## 5. 开发、测试与发版命令

### 本地开发与测试
```powershell
$env:CGO_ENABLED = "0"
go vet ./...
go test -count=1 -v ./...
go run .
```

### 本地编译 Windows 无黑框单文件
```powershell
$env:CGO_ENABLED = "0"
go build -trimpath -ldflags="-s -w -H windowsgui -X main.appVersion=1.0.0" -o colab-studio.exe .
```

### 重新生成 Logo 与 Windows 图标资源（仅修改图标时执行）
```powershell
go run ./tools/genicon/main.go
go run github.com/akavel/rsrc@latest -arch amd64 -ico assets/icon.ico -o rsrc_windows_amd64.syso
```

### 版本发布流程（触发 GitHub Actions 自动编译与 Release）
小功能迭代递增第三位版本号（如 `v1.0.0` → `v1.0.1`）：
```powershell
git tag -a v1.0.1 -m "Release v1.0.1"
git push origin v1.0.1
```
推送 `v*` 标签后，`.github/workflows/release.yml` 会自动在 `windows-latest` 上：
1. 运行 `go vet ./...` 与 `go test -count=1 ./...`；
2. 编译 `colab-studio-windows-amd64.exe`、打包 `colab-studio-v<ver>-windows-amd64.zip` 并生成 `SHA256SUMS.txt`；
3. 上传 Actions Artifact（**24 小时过期**，`retention-days: 1`）；
4. 自动创建/更新对应的 GitHub Release 并附带构建产物。
