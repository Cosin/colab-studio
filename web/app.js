(() => {
  const $ = (id) => document.getElementById(id);

  let state = {
    authenticated: false,
    loginPending: false,
    authUrl: "",
    user: null,
    webhook: { enabled: false, url: "", format: "auto" },
    tailscale: { enabled: false, clientId: "", clientSecret: "", tags: "tag:colab", hostnamePrefix: "colab", enableSsh: true, ephemeral: true },
    notebooks: [],
    notebookEnv: "",
    ccu: null,
    runtimes: [],
    pendingAssigns: [],
    lastAssignError: "",
    forwards: [],
    sshKeyPath: "",
    sshPublicKey: "",
    configDir: "",
    logFilePath: "",
    lastSyncAt: "",
    logs: [],
  };

  let activeTab = "runtimes";
  let selectedVariant = "GPU";
  let selectedAccelerator = "T4";
  const shownDriveAuthUrls = new Set();

  // Reference Colab Compute Units per hour (dynamic on Google side, refreshed for 2026).
  const ACCELERATORS = {
    GPU: [
      { id: "T4", label: "T4", vram: "16GB 显存", ccuStd: 1.07, ccuHigh: 1.27, desc: "免费/基础 · 支持高内存", highRam: true },
      { id: "L4", label: "L4", vram: "24GB 显存", ccuStd: 1.54, ccuHigh: 1.54, desc: "Ada 架构 · 性价比", highRam: false },
      { id: "G4", label: "G4", vram: "96GB 显存", ccuStd: 8.90, ccuHigh: 8.90, desc: "RTX PRO 6000 · Pro+", highRam: false },
      { id: "A100", label: "A100", vram: "40GB / 80GB 显存", ccuStd: 5.30, ccuHigh: 6.77, desc: "高内存配 80GB", highRam: true },
      { id: "H100", label: "H100", vram: "80GB 显存", ccuStd: 18.05, ccuHigh: 18.05, desc: "Hopper 旗舰算力", highRam: false },
    ],
    TPU: [
      { id: "V5E1", label: "v5e-1", vram: "16GB HBM", ccuStd: 2.92, ccuHigh: 2.92, desc: "TPU v5e 单芯片", highRam: false },
      { id: "V6E1", label: "v6e-1", vram: "32GB HBM", ccuStd: 4.08, ccuHigh: 4.08, desc: "Trillium 单芯片", highRam: false },
    ],
    DEFAULT: [
      { id: "NONE", label: "CPU", vram: "无独立显存", ccuStd: 0.07, ccuHigh: 0.11, desc: "通用实例 · 支持高内存", highRam: true },
    ],
  };

  const HARDWARE_VRAM = {
    T4: "16GB 显存",
    L4: "24GB 显存",
    G4: "96GB 显存",
    A100: "40GB/80GB 显存",
    H100: "80GB 显存",
    V5E1: "16GB HBM",
    V6E1: "32GB HBM",
  };

  function estimateHoursText(balance, rate) {
    if (balance === null || balance === undefined || !rate || rate <= 0) return "--";
    const hours = balance / rate;
    if (hours >= 1000) return `${Math.round(hours)}h`;
    if (hours >= 100) return `${hours.toFixed(0)}h`;
    return `${hours.toFixed(1)}h`;
  }

  function call(method, ...args) {
    return window.mygo.call("ColabApp." + method, ...args);
  }

  function toast(message, level = "info") {
    const stack = $("toastStack");
    const el = document.createElement("div");
    el.className = "toast " + level;
    el.textContent = message;
    stack.appendChild(el);
    setTimeout(() => {
      el.style.opacity = "0";
      setTimeout(() => el.remove(), 220);
    }, 3600);
  }

  function errMsg(err) {
    if (!err) return "未知错误";
    if (typeof err === "string") return err;
    return err.message || String(err);
  }

  function escapeHTML(str) {
    return String(str ?? "")
      .replace(/&/g, "&amp;")
      .replace(/</g, "&lt;")
      .replace(/>/g, "&gt;")
      .replace(/"/g, "&quot;");
  }

  function formatBytes(n) {
    n = Number(n || 0);
    if (n < 1024) return n + " B";
    if (n < 1024 * 1024) return (n / 1024).toFixed(1) + " KB";
    if (n < 1024 * 1024 * 1024) return (n / 1024 / 1024).toFixed(2) + " MB";
    return (n / 1024 / 1024 / 1024).toFixed(2) + " GB";
  }

  function formatDuration(sec) {
    sec = Math.max(0, Math.floor(Number(sec || 0)));
    const m = Math.floor(sec / 60);
    const s = sec % 60;
    if (m >= 60) {
      const h = Math.floor(m / 60);
      return `${h}h ${m % 60}m`;
    }
    if (m > 0) return `${m}m ${s}s`;
    return `${s}s`;
  }

  function formatTime(isoStr) {
    if (!isoStr) return "--";
    const d = new Date(isoStr);
    if (isNaN(d.getTime())) return "--";
    return d.toTimeString().slice(0, 8);
  }

  async function copyText(text, label = "内容") {
    try {
      await navigator.clipboard.writeText(text);
      toast(`已复制${label}到剪贴板`, "success");
    } catch {
      toast("复制失败，请手动选中复制", "warn");
    }
  }

  function applyState(next) {
    if (!next) return;
    state = next;
    render();
  }

  function render() {
    // Topbar settings & config dir indicators
    const whOn = Boolean(state.webhook?.enabled && state.webhook?.url);
    const tsOn = Boolean(state.tailscale?.enabled && state.tailscale?.clientId && state.tailscale?.clientSecret);
    $("settingsDot").className = "dot " + (whOn || tsOn ? "dot-green" : "");
    const activeHints = [];
    if (whOn) activeHints.push("Webhook 已开");
    if (tsOn) activeHints.push("Tailscale 自动接入已开");
    $("btnSettings").title = activeHints.length > 0
      ? `应用设置（${activeHints.join(" · ")}）`
      : "应用设置（Webhook 通知 / Tailscale OAuth / 配置目录）";
    if (state.configDir) {
      $("btnConfigDir").title = "打开配置与日志目录：" + state.configDir;
      $("settingsConfigDir").textContent = state.configDir;
    }
    if (state.sshKeyPath) {
      $("settingsKeyPath").textContent = state.sshKeyPath;
    }

    // Auth toggle
    $("loginView").classList.toggle("hidden", state.authenticated);
    $("workspaceView").classList.toggle("hidden", !state.authenticated);
    $("btnRefresh").classList.toggle("hidden", !state.authenticated);
    $("userChip").classList.toggle("hidden", !state.authenticated);

    if (!state.authenticated) {
      $("ccuPill").classList.add("hidden");
      $("loginPendingBox").classList.toggle("hidden", !state.loginPending);
      $("btnBrowserLogin").disabled = state.loginPending;
      return;
    }

    if (!$("assignModal").classList.contains("hidden")) {
      renderAcceleratorPicker();
    }

    // User chip
    const email = state.user?.email || "已登录";
    $("userEmail").textContent = email;
    $("userAvatar").textContent = (state.user?.name || email || "G").slice(0, 1).toUpperCase();

    // CCU balance
    if (state.ccu) {
      $("ccuPill").classList.remove("hidden");
      $("ccuText").textContent = `算力 ${state.ccu.currentBalance.toFixed(1)} CCU (${state.ccu.consumptionRateHourly.toFixed(2)}/h)`;
      $("ccuPill").title = `剩余 ${state.ccu.currentBalance.toFixed(2)} CCU · 当前消耗 ${state.ccu.consumptionRateHourly.toFixed(2)}/h`;
    } else {
      $("ccuPill").classList.add("hidden");
    }

    const runtimes = state.runtimes || [];
    const pendingAssigns = state.pendingAssigns || [];
    const forwards = state.forwards || [];
    const logs = state.logs || [];
    const keepActiveCount = runtimes.filter((r) => r.keepAlive && r.keepAlive.enabled).length;
    const bridgeCount = runtimes.filter((r) => r.sshBridge && r.sshBridge.running).length;

    $("tabCountRuntimes").textContent = pendingAssigns.length > 0
      ? `${runtimes.length}+${pendingAssigns.length}`
      : runtimes.length;
    $("tabCountForwards").textContent = forwards.length;
    $("tabCountLogs").textContent = logs.length;

    $("statRuntimes").textContent = runtimes.length;
    const pendingBadge = $("statPendingBadge");
    if (pendingAssigns.length > 0) {
      pendingBadge.textContent = `+${pendingAssigns.length} 申请中`;
      pendingBadge.classList.remove("hidden");
    } else {
      pendingBadge.classList.add("hidden");
    }
    $("statKeepAlive").textContent = keepActiveCount;
    $("statForwards").textContent = forwards.length;
    $("statBridges").textContent = bridgeCount;
    $("lastSyncText").textContent = state.lastSyncAt ? `最近同步 ${state.lastSyncAt}` : "尚未同步";

    const errBanner = $("assignErrorBanner");
    if (state.lastAssignError) {
      $("assignErrorText").textContent = state.lastAssignError;
      errBanner.classList.remove("hidden");
    } else {
      errBanner.classList.add("hidden");
    }

    if (state.logFilePath) {
      $("logFileHint").textContent = "持久化日志文件：" + state.logFilePath;
    }

    renderRuntimes(runtimes, pendingAssigns);
    renderTargetSelects(runtimes);
    renderForwards(forwards);
    renderBridges(runtimes);
    renderLogs(logs);
    renderSavedNotebooksUI();
    renderNotebookOutputModal();

    // Auto-open Drive authorization modal when a runtime enters awaiting_auth state.
    const authNeeded = runtimes.find((r) => r.drive?.status === "awaiting_auth" && r.drive?.authUrl);
    if (authNeeded) {
      const key = `${authNeeded.endpoint}:${authNeeded.drive.authUrl}`;
      if (!shownDriveAuthUrls.has(key)) {
        shownDriveAuthUrls.add(key);
        openDriveAuthModal(authNeeded);
      }
    } else if (!$("driveAuthModal").classList.contains("hidden")) {
      const curEp = $("driveAuthEndpoint").value;
      const curRt = runtimes.find((r) => r.endpoint === curEp);
      if (!curRt || curRt.drive?.status !== "awaiting_auth") {
        closeModal("driveAuthModal");
      }
    }
  }

  function renderRuntimes(runtimes, pendingAssigns = []) {
    const listEl = $("runtimesList");
    const emptyEl = $("runtimesEmpty");
    if (runtimes.length === 0 && pendingAssigns.length === 0) {
      listEl.innerHTML = "";
      emptyEl.classList.remove("hidden");
      return;
    }
    emptyEl.classList.add("hidden");

    const pendingHTML = pendingAssigns.map((p) => {
      const hwTagClass =
        p.variant === "GPU" ? "tag-gpu" : p.variant === "TPU" ? "tag-tpu" : "tag-cpu";
      const vram = HARDWARE_VRAM[p.hardware] ? ` · ${HARDWARE_VRAM[p.hardware]}` : "";
      const modeLabel = p.persistent ? "持续抢卡中 · 风控熔断已开" : "安全单次申请 · 0 重试";
      const title = p.alias
        ? `${p.alias}（正在申请 ${p.hardware}）`
        : `正在申请 ${p.hardware} 实例`;
      const attemptBadge = p.persistent ? `<span class="tag tag-green">第 ${p.attempt || 1} 次尝试</span>` : "";
      const subText = p.persistent
        ? `间隔 ${p.retryIntervalSec || 30}s · ${state.webhook?.enabled && state.webhook?.url ? "申请到/风控时自动推送 Webhook" : "未开启 Webhook 推送"}`
        : `${state.webhook?.enabled && state.webhook?.url ? "申请到/风控时自动推送 Webhook" : "单次请求，失败立即停止"}`;
      return `
        <article class="runtime-card pending-card" data-pending-id="${escapeHTML(p.id)}">
          <div class="rt-head">
            <div>
              <div class="rt-badges">
                <span class="tag tag-blue">${modeLabel}</span>
                ${attemptBadge}
                <span class="tag ${hwTagClass}">${escapeHTML(p.hardware + vram)}</span>
                <span class="tag ${p.highRam ? "tag-hm" : "tag-cpu"}">${p.highRam ? "High-RAM" : "Standard"}</span>
              </div>
              <div class="rt-title-row">
                <span class="rt-name">${escapeHTML(title)}</span>
              </div>
              <div class="rt-endpoint">${subText}</div>
            </div>
            <button class="btn btn-danger btn-sm" data-action="cancel-assign" data-id="${escapeHTML(p.id)}">取消申请</button>
          </div>
          <div class="pending-stage-box">
            <div class="spinner"></div>
            <div class="pending-stage-text">
              <div>${escapeHTML(p.stage || "正在请求 Colab 分配计算节点...")}</div>
              ${p.lastError ? `<div class="hint mt-6">最近返回：${escapeHTML(p.lastError)}</div>` : ""}
            </div>
            <div class="pending-elapsed" data-started-at="${escapeHTML(p.startedAt || "")}">已等待 ${formatDuration(p.elapsedSec)}</div>
          </div>
        </article>
      `;
    }).join("");

    const activeHTML = runtimes.map((rt) => {
      const hwTagClass =
        rt.variant === "GPU" ? "tag-gpu" : rt.variant === "TPU" ? "tag-tpu" : "tag-cpu";
      const vram = HARDWARE_VRAM[rt.hardware] ? ` · ${HARDWARE_VRAM[rt.hardware]}` : "";
      const ka = rt.keepAlive;
      const kaEnabled = Boolean(ka && ka.enabled);
      const kaInterval = ka?.intervalSec || 120;
      const kaDot = !kaEnabled ? "" : ka.lastResult === "error" ? "dot-red" : "dot-green";
      const kaLabel = !kaEnabled
        ? "保活未开启"
        : ka.lastResult === "error"
          ? `保活异常 (连续失败 ${ka.consecutiveFailures})`
          : `保活运行中 · 成功 ${ka.successCount} 次`;
      const displayName = rt.alias || rt.endpoint;
      const dr = rt.drive;
      const drStatus = dr?.status || "idle";
      const ts = rt.tailscale;
      const tsStatus = ts?.status || "idle";
      const nb = rt.notebook;
      const nbStatus = nb?.status || "idle";
      let driveBadge = "";
      if (drStatus === "mounted") {
        driveBadge = `<span class="tag tag-green">📁 Drive: ${escapeHTML(dr.mountPath || "/content/drive")}</span>`;
      } else if (drStatus === "mounting" || drStatus === "unmounting") {
        driveBadge = `<span class="tag tag-blue">📁 Drive 处理中</span>`;
      } else if (drStatus === "awaiting_auth") {
        driveBadge = `<span class="tag tag-hm">🔑 等待 Drive 授权</span>`;
      }

      let tsBadge = "";
      if (tsStatus === "connected" && ts.ip) {
        tsBadge = `<span class="tag tag-green" title="${escapeHTML(ts.dnsName || ts.hostname || "")}">🌐 TS: ${escapeHTML(ts.ip)}</span>`;
      } else if (tsStatus === "connecting") {
        tsBadge = `<span class="tag tag-blue">🌐 Tailscale 接入中</span>`;
      }

      let tsBarHTML = "";
      if (tsStatus === "connecting") {
        tsBarHTML = `
          <div class="drive-bar">
            <div class="inline-row">
              <div class="spinner" style="width:16px;height:16px;border-width:2px;margin:0"></div>
              <span>${escapeHTML(ts.stage || "正在安装并接入 Tailscale...")}</span>
            </div>
            <button class="btn btn-ghost btn-sm" data-action="ts-cancel" data-ep="${escapeHTML(rt.endpoint)}">取消</button>
          </div>
        `;
      } else if (tsStatus === "connected" && ts.ip) {
        tsBarHTML = `
          <div class="drive-bar">
            <div class="inline-row" style="flex-wrap:wrap">
              <span class="dot dot-green"></span>
              <strong>Tailscale：</strong>
              <code>${escapeHTML(ts.ip)}</code>
              ${ts.dnsName ? `<code title="MagicDNS">${escapeHTML(ts.dnsName)}</code>` : ""}
            </div>
            <div class="inline-row">
              <button class="btn btn-secondary btn-sm" data-action="ts-copy-ip" data-ip="${escapeHTML(ts.ip)}">复制 IP</button>
              ${ts.dnsName ? `<button class="btn btn-ghost btn-sm" data-action="ts-copy-dns" data-dns="${escapeHTML(ts.dnsName)}">复制域名</button>` : ""}
            </div>
          </div>
        `;
      } else if (tsStatus === "error" && ts.error) {
        tsBarHTML = `
          <div class="drive-bar drive-err">
            <span>Tailscale 接入失败：${escapeHTML(ts.error)}</span>
            <button class="btn btn-secondary btn-sm" data-action="ts-setup" data-ep="${escapeHTML(rt.endpoint)}">重试</button>
          </div>
        `;
      }

      let driveBarHTML = "";
      if (drStatus === "mounting" || drStatus === "unmounting") {
        driveBarHTML = `
          <div class="drive-bar">
            <div class="inline-row">
              <div class="spinner" style="width:16px;height:16px;border-width:2px;margin:0"></div>
              <span>${escapeHTML(dr.stage || "正在挂载 Google Drive...")}</span>
            </div>
            ${drStatus === "mounting" ? `<button class="btn btn-ghost btn-sm" data-action="drive-cancel" data-ep="${escapeHTML(rt.endpoint)}">取消</button>` : ""}
          </div>
        `;
      } else if (drStatus === "awaiting_auth") {
        driveBarHTML = `
          <div class="drive-bar drive-auth">
            <span>🔑 等待在浏览器批准 Google Drive 权限</span>
            <div class="inline-row">
              <button class="btn btn-primary btn-sm" data-action="drive-auth-open" data-ep="${escapeHTML(rt.endpoint)}">打开授权弹窗</button>
              <button class="btn btn-ghost btn-sm" data-action="drive-cancel" data-ep="${escapeHTML(rt.endpoint)}">取消</button>
            </div>
          </div>
        `;
      } else if (drStatus === "error" && dr.error) {
        driveBarHTML = `
          <div class="drive-bar drive-err">
            <span>Drive 挂载失败：${escapeHTML(dr.error)}</span>
            <button class="btn btn-secondary btn-sm" data-action="drive-mount" data-ep="${escapeHTML(rt.endpoint)}">重试</button>
          </div>
        `;
      }

      let nbBadge = "";
      if (nbStatus === "running") {
        nbBadge = `<span class="tag tag-blue">📓 运行中 ${nb.currentCell || 0}/${nb.totalCells || 0}</span>`;
      } else if (nbStatus === "completed") {
        nbBadge = `<span class="tag tag-green">📓 Notebook 完成</span>`;
      } else if (nbStatus === "error") {
        nbBadge = `<span class="tag tag-hm">📓 Notebook 失败</span>`;
      }

      let nbBarHTML = "";
      if (nb && nbStatus !== "idle") {
        const isRunning = nbStatus === "running";
        const barCls = nbStatus === "error" ? "drive-bar drive-err" : "drive-bar";
        const progressLabel = isRunning
          ? `正在运行 ${nb.notebookName} (Cell ${nb.currentCell || 0}/${nb.totalCells || 0}${nb.cellTitle ? " · " + nb.cellTitle : ""})`
          : nbStatus === "completed"
            ? `✓ ${nb.notebookName}：${nb.stage || "执行完成"}`
            : nbStatus === "canceled"
              ? `已停止 ${nb.notebookName}`
              : `✕ ${nb.notebookName} 失败：${nb.error || "执行异常"}`;
        nbBarHTML = `
          <div class="${barCls}">
            <div class="inline-row" style="min-width:0;flex:1">
              ${isRunning ? '<div class="spinner" style="width:16px;height:16px;border-width:2px;margin:0"></div>' : ""}
              <span style="overflow:hidden;text-overflow:ellipsis">${escapeHTML(progressLabel)}</span>
            </div>
            <div class="inline-row">
              <button class="btn btn-secondary btn-sm" data-action="nb-output" data-ep="${escapeHTML(rt.endpoint)}">查看输出</button>
              ${
                isRunning
                  ? `<button class="btn btn-danger btn-sm" data-action="nb-stop" data-ep="${escapeHTML(rt.endpoint)}">停止</button>`
                  : `<button class="btn btn-ghost btn-sm" data-action="nb-clear" data-ep="${escapeHTML(rt.endpoint)}">关闭</button>`
              }
            </div>
          </div>
        `;
      }

      return `
        <article class="runtime-card" data-ep="${escapeHTML(rt.endpoint)}">
          <div class="rt-head">
            <div>
              <div class="rt-badges">
                <span class="tag ${hwTagClass}">${escapeHTML(rt.hardware + vram)}</span>
                <span class="tag ${rt.shape === "High-RAM" ? "tag-hm" : "tag-cpu"}">${escapeHTML(rt.shape)}</span>
                ${rt.sshConnected ? '<span class="tag tag-green">SSH 隧道已连</span>' : ""}
                ${rt.sshBridge?.running ? `<span class="tag tag-blue">本地 SSH :${rt.sshBridge.localPort}</span>` : ""}
                ${driveBadge}
                ${tsBadge}
                ${nbBadge}
              </div>
              <div class="rt-title-row">
                <span class="rt-name">${escapeHTML(displayName)}</span>
                <button class="btn-link" data-action="rename" data-ep="${escapeHTML(rt.endpoint)}" data-alias="${escapeHTML(rt.alias || "")}">改名</button>
              </div>
              <div class="rt-endpoint">${escapeHTML(rt.endpoint)}</div>
            </div>
            <button class="btn btn-danger btn-sm" data-action="unassign" data-ep="${escapeHTML(rt.endpoint)}">释放机器</button>
          </div>

          <div class="rt-meta">
            <span>Proxy Token 剩余：<strong>${formatDuration(rt.tokenRemainingSec)}</strong></span>
            ${rt.tokenExpiresAt ? `<span>过期于 ${escapeHTML(rt.tokenExpiresAt)}</span>` : ""}
          </div>

          ${driveBarHTML}
          ${tsBarHTML}
          ${nbBarHTML}

          <div class="keepalive-bar">
            <div class="keepalive-top">
              <div class="keepalive-status">
                <span class="dot ${kaDot}"></span>
                <span>${escapeHTML(kaLabel)}</span>
              </div>
              <div class="keepalive-controls">
                <select data-role="ka-interval" data-ep="${escapeHTML(rt.endpoint)}">
                  ${[60, 120, 180, 300].map((sec) => `<option value="${sec}" ${kaInterval === sec ? "selected" : ""}>${sec}s</option>`).join("")}
                </select>
                ${
                  kaEnabled
                    ? `<button class="btn btn-danger btn-sm" data-action="ka-stop" data-ep="${escapeHTML(rt.endpoint)}">停止保活</button>`
                    : `<button class="btn btn-success btn-sm" data-action="ka-start" data-ep="${escapeHTML(rt.endpoint)}">开启保活</button>`
                }
                <button class="btn btn-ghost btn-sm" data-action="ka-ping" data-ep="${escapeHTML(rt.endpoint)}" title="立即发送一次保活请求">立即心跳</button>
              </div>
            </div>
            ${
              kaEnabled
                ? `<div class="keepalive-stats">
                    <span>上次心跳：${formatTime(ka.lastPingAt)}</span>
                    <span>下次心跳：${formatTime(ka.nextPingAt)}</span>
                    ${ka.sshHeartbeat ? "<span>✓ 同步 SSH 心跳</span>" : ""}
                    ${ka.lastError ? `<span style="color:#f87171">${escapeHTML(ka.lastError)}</span>` : ""}
                  </div>`
                : ""
            }
          </div>

          <div class="rt-actions">
            <div class="rt-actions-left">
              <button class="btn btn-secondary btn-sm" data-action="goto-forward" data-ep="${escapeHTML(rt.endpoint)}">⇄ 端口转发</button>
              <button class="btn btn-secondary btn-sm" data-action="open-term" data-ep="${escapeHTML(rt.endpoint)}">▸ SSH 终端</button>
              <button class="btn btn-ghost btn-sm" data-action="toggle-bridge" data-ep="${escapeHTML(rt.endpoint)}">
                ${rt.sshBridge?.running ? "关闭 SSH 入口" : "开启 SSH 入口"}
              </button>
              ${
                drStatus === "mounted"
                  ? `<button class="btn btn-ghost btn-sm" data-action="drive-mount" data-ep="${escapeHTML(rt.endpoint)}">🔄 重挂 Drive</button>
                     <button class="btn btn-ghost btn-sm" data-action="drive-unmount" data-ep="${escapeHTML(rt.endpoint)}">⏏ 卸载 Drive</button>`
                  : drStatus === "awaiting_auth"
                    ? `<button class="btn btn-primary btn-sm" data-action="drive-auth-open" data-ep="${escapeHTML(rt.endpoint)}">🔑 继续 Drive 授权</button>`
                    : `<button class="btn btn-secondary btn-sm" data-action="drive-mount" data-ep="${escapeHTML(rt.endpoint)}" ${drStatus === "mounting" || drStatus === "unmounting" ? "disabled" : ""}>📁 挂载 Drive</button>`
              }
              <button class="btn btn-secondary btn-sm" data-action="ts-setup" data-ep="${escapeHTML(rt.endpoint)}" ${tsStatus === "connecting" ? "disabled" : ""}>
                ${tsStatus === "connected" ? "🔄 重连 Tailscale" : "🌐 接入 Tailscale"}
              </button>
              <button class="btn btn-secondary btn-sm" data-action="nb-open" data-ep="${escapeHTML(rt.endpoint)}" ${nbStatus === "running" ? "disabled" : ""}>
                📓 运行 ipynb
              </button>
            </div>
          </div>
        </article>
      `;
    }).join("");

    listEl.innerHTML = pendingHTML + activeHTML;
  }

  function renderTargetSelects(runtimes) {
    const selects = [$("fwdEndpoint"), $("bridgeEndpoint")];
    for (const sel of selects) {
      const prev = sel.value;
      if (runtimes.length === 0) {
        sel.innerHTML = '<option value="">暂无可用机器（请先申请）</option>';
        continue;
      }
      sel.innerHTML = runtimes
        .map((rt) => {
          const title = rt.alias ? `${rt.alias} (${rt.hardware} · ${rt.endpoint})` : `${rt.endpoint} (${rt.hardware})`;
          return `<option value="${escapeHTML(rt.endpoint)}">${escapeHTML(title)}</option>`;
        })
        .join("");
      if (prev && runtimes.some((r) => r.endpoint === prev)) {
        sel.value = prev;
      }
    }
  }

  function renderForwards(forwards) {
    const box = $("forwardsContainer");
    if (forwards.length === 0) {
      box.innerHTML = '<div class="hint">暂无运行中的端口转发。可在上方选择预设或自定义端口后点击「启动转发」。</div>';
      return;
    }

    box.innerHTML = `
      <div class="table-wrap">
        <table>
          <thead>
            <tr>
              <th>状态 / 名称</th>
              <th>机器</th>
              <th>方向与映射</th>
              <th>连接数</th>
              <th>实时流量</th>
              <th>操作</th>
            </tr>
          </thead>
          <tbody>
            ${forwards.map((f) => {
              const isLocal = f.mode !== "remote";
              const mapping = isLocal
                ? `127.0.0.1:${f.localPort} → Colab:${f.remotePort}`
                : `Colab:${f.remotePort} → 127.0.0.1:${f.localPort}`;
              return `
                <tr>
                  <td>
                    <span class="dot ${f.running ? "dot-green" : "dot-red"}"></span>
                    <strong>${escapeHTML(f.name)}</strong>
                    ${f.error ? `<div class="hint" style="color:#f87171">${escapeHTML(f.error)}</div>` : ""}
                  </td>
                  <td class="mono">${escapeHTML(f.endpoint)}</td>
                  <td>
                    <span class="tag ${isLocal ? "tag-blue" : "tag-purple"}">${isLocal ? "-L" : "-R"}</span>
                    <span class="mono">${escapeHTML(mapping)}</span>
                  </td>
                  <td>活跃 ${f.activeConns} / 累计 ${f.totalConns}</td>
                  <td class="mono">↑ ${formatBytes(f.bytesSent)} · ↓ ${formatBytes(f.bytesRecv)}</td>
                  <td>
                    <div class="inline-row">
                      ${isLocal ? `<button class="btn btn-secondary btn-sm" data-action="open-url" data-url="http://127.0.0.1:${f.localPort}">浏览器打开</button>` : ""}
                      <button class="btn btn-danger btn-sm" data-action="stop-forward" data-id="${escapeHTML(f.id)}">停止</button>
                    </div>
                  </td>
                </tr>
              `;
            }).join("")}
          </tbody>
        </table>
      </div>
    `;
  }

  function renderBridges(runtimes) {
    if (state.sshKeyPath) {
      $("sshKeyInfo").textContent = "🔑 Ed25519: " + state.sshKeyPath;
      $("sshKeyInfo").title = state.sshKeyPath;
    }
    const bridges = runtimes.filter((r) => r.sshBridge && r.sshBridge.running);
    const box = $("bridgesContainer");
    if (bridges.length === 0) {
      box.innerHTML = '<div class="hint">尚未开启本地 SSH 代理入口。点击上方「开启本地 SSH 入口」或「一键打开终端」即可直连，无需安装 colab-cli。</div>';
      return;
    }

    box.innerHTML = bridges.map((rt) => {
      const b = rt.sshBridge;
      return `
        <div class="bridge-item">
          <div class="bridge-top">
            <div class="inline-row">
              <span class="dot dot-green"></span>
              <strong>${escapeHTML(rt.alias || rt.endpoint)}</strong>
              <span class="tag tag-blue">127.0.0.1:${b.localPort}</span>
              <span class="hint">活跃 ${b.activeConns} / 累计 ${b.totalConns}</span>
            </div>
            <div class="inline-row">
              <button class="btn btn-primary btn-sm" data-action="open-term" data-ep="${escapeHTML(rt.endpoint)}">打开终端</button>
              <button class="btn btn-secondary btn-sm" data-action="copy-ssh" data-ep="${escapeHTML(rt.endpoint)}">复制 SSH 命令</button>
              <button class="btn btn-secondary btn-sm" data-action="copy-vscode" data-ep="${escapeHTML(rt.endpoint)}">复制 VS Code 配置</button>
              <button class="btn btn-danger btn-sm" data-action="stop-bridge" data-ep="${escapeHTML(rt.endpoint)}">关闭</button>
            </div>
          </div>
          <div class="cmd-preview">${escapeHTML(b.sshCommand)}</div>
          ${b.lastError ? `<div class="hint" style="color:#f87171">最近错误：${escapeHTML(b.lastError)}</div>` : ""}
        </div>
      `;
    }).join("");
  }

  function renderSavedNotebooksUI() {
    const notebooks = state.notebooks || [];

    // 1. Update Assign modal dropdown
    const assignSel = $("assignAutoNotebook");
    if (assignSel) {
      const prev = assignSel.value;
      assignSel.innerHTML =
        '<option value="">不自动运行</option>' +
        notebooks
          .map(
            (nb) =>
              `<option value="${escapeHTML(nb.path)}">${escapeHTML(nb.name)} (${nb.cellCount} cells)</option>`
          )
          .join("");
      if (prev && notebooks.some((n) => n.path === prev)) {
        assignSel.value = prev;
      }
    }

    // 2. Update Run Notebook modal saved list
    const listBox = $("savedNotebooksList");
    if (!listBox) return;
    if (notebooks.length === 0) {
      listBox.innerHTML = '<div class="hint">暂无常用 Notebook，点击上方「浏览本地 .ipynb」添加。</div>';
      return;
    }
    const curPath = $("nbFilePath").value.trim();
    listBox.innerHTML = notebooks
      .map(
        (nb) => `
          <div class="nb-saved-item ${curPath === nb.path ? "active" : ""}" data-nb-select="${escapeHTML(nb.path)}">
            <div class="nb-saved-main">
              <div class="nb-saved-name">
                <span>📓 ${escapeHTML(nb.name)}</span>
                <span class="tag tag-cpu">${nb.cellCount} cells</span>
              </div>
              <div class="nb-saved-path" title="${escapeHTML(nb.path)}">${escapeHTML(nb.path)}</div>
            </div>
            <button type="button" class="btn-icon-close" data-nb-remove="${escapeHTML(nb.id)}" title="从常用列表移除">✕</button>
          </div>
        `
      )
      .join("");
  }

  function renderNotebookOutputModal() {
    const modal = $("notebookOutputModal");
    if (!modal || modal.classList.contains("hidden")) return;
    const ep = $("nbOutEndpoint").value;
    const rt = (state.runtimes || []).find((r) => r.endpoint === ep);
    const nb = rt?.notebook;
    if (!nb) return;

    $("nbOutTitle").textContent = `📓 ${nb.notebookName}`;
    $("nbOutSubtitle").textContent = `机器：${rt.alias ? `${rt.alias} (${ep})` : ep} · 路径：${nb.notebookPath}`;

    const isRunning = nb.status === "running";
    const statusText = isRunning
      ? `运行中 · Cell ${nb.currentCell || 0}/${nb.totalCells || 0}${nb.cellTitle ? " · " + nb.cellTitle : ""}`
      : nb.status === "completed"
        ? `✓ ${nb.stage || "全部执行完成"}`
        : nb.status === "canceled"
          ? "已手动停止"
          : `✕ 执行失败：${nb.error || ""}`;

    $("nbOutStatusBar").innerHTML = `
      <div class="inline-row">
        <span class="dot ${isRunning ? "dot-amber" : nb.status === "completed" ? "dot-green" : "dot-red"}"></span>
        <span>${escapeHTML(statusText)}</span>
      </div>
      <span class="hint">${nb.stage && isRunning ? escapeHTML(nb.stage) : ""}</span>
    `;

    const consoleEl = $("nbOutConsole");
    const nearBottom = consoleEl.scrollHeight - consoleEl.scrollTop - consoleEl.clientHeight < 60;
    consoleEl.textContent = nb.output || (isRunning ? "等待 Kernel 输出..." : "（无标准输出）");
    if (nearBottom) {
      consoleEl.scrollTop = consoleEl.scrollHeight;
    }

    $("btnNbOutStop").classList.toggle("hidden", !isRunning);
    $("btnNbOutRerun").classList.toggle("hidden", isRunning);
  }

  function openNotebookOutputModal(ep) {
    $("nbOutEndpoint").value = ep;
    openModal("notebookOutputModal");
    renderNotebookOutputModal();
    const consoleEl = $("nbOutConsole");
    consoleEl.scrollTop = consoleEl.scrollHeight;
  }

  function renderLogs(logs) {
    const box = $("logList");
    if (!logs || logs.length === 0) {
      box.innerHTML = '<div class="hint">暂无日志记录</div>';
      return;
    }
    box.innerHTML = logs
      .slice()
      .reverse()
      .map(
        (l) => `
          <div class="log-line">
            <span class="log-time">${escapeHTML(l.time)}</span>
            <span class="log-lvl ${escapeHTML(l.level)}">${escapeHTML(l.level)}</span>
            <span class="log-msg">${escapeHTML(l.message)}</span>
          </div>
        `
      )
      .join("");
  }

  // Assign Modal hardware picker
  function renderAcceleratorPicker() {
    const items = ACCELERATORS[selectedVariant] || ACCELERATORS.DEFAULT;
    if (!items.some((x) => x.id === selectedAccelerator)) {
      selectedAccelerator = items[0].id;
    }

    const cur = items.find((x) => x.id === selectedAccelerator) || items[0];
    const highRamBox = $("assignHighRam");
    if (!cur?.highRam) {
      highRamBox.checked = false;
      highRamBox.disabled = true;
      $("highRamHint").textContent = `${cur?.label || ""} 为固定内存规格`;
    } else {
      highRamBox.disabled = false;
      $("highRamHint").textContent = "支持 High-RAM 高内存";
    }

    const isHighRam = highRamBox.checked && !highRamBox.disabled;
    const balance = state.ccu ? state.ccu.currentBalance : null;
    const ineligible = new Set([
      ...(state.ccu?.ineligibleGpus || []),
      ...(state.ccu?.ineligibleTpus || []),
    ]);

    $("accGrid").innerHTML = items
      .map((item) => {
        const rate = item.highRam && isHighRam ? item.ccuHigh : item.ccuStd;
        const hrs = estimateHoursText(balance, rate);
        const notEligible = ineligible.has(item.id);
        return `
          <button type="button" class="acc-btn ${item.id === selectedAccelerator ? "active" : ""}" data-acc="${item.id}">
            <strong>${escapeHTML(item.label)}</strong>
            <span class="acc-vram">${escapeHTML(item.vram)}</span>
            <span class="acc-cost">≈ ${rate.toFixed(2)} CCU/h</span>
            <span class="acc-hours">${balance !== null ? `预计可用 ${hrs}` : "余额未同步"}</span>
            ${notEligible ? '<span class="acc-ineligible">账号暂不可用</span>' : ""}
            <span class="acc-desc">${escapeHTML(item.desc)}</span>
          </button>
        `;
      })
      .join("");

    // Update top CCU summary bar in assign modal
    if (balance !== null) {
      $("assignBalanceText").textContent = `${balance.toFixed(2)} CCU`;
      const curRate = cur.highRam && isHighRam ? cur.ccuHigh : cur.ccuStd;
      $("assignEstimateText").textContent = `${cur.label}${isHighRam ? " High-RAM" : ""} ≈ ${curRate.toFixed(2)} CCU/h · 预计可用 ${estimateHoursText(balance, curRate)}`;
    } else {
      $("assignBalanceText").textContent = "尚未同步";
      const curRate = cur.highRam && isHighRam ? cur.ccuHigh : cur.ccuStd;
      $("assignEstimateText").textContent = `${cur.label} 参考单价 ≈ ${curRate.toFixed(2)} CCU/h`;
    }

    // Update webhook & Tailscale hints inside modal
    const wh = state.webhook;
    if (wh && wh.enabled && wh.url) {
      $("assignWebhookStatus").textContent = `✓ 已启用 Webhook 通知（申请成功后自动推送）`;
    } else {
      $("assignWebhookStatus").textContent = "Webhook 通知未启用（申请成功后仅弹窗提示）";
    }
    const tsReady = Boolean(state.tailscale?.clientId && state.tailscale?.clientSecret && state.tailscale?.tags);
    const tsBox = $("assignAutoTailscale");
    tsBox.disabled = !tsReady;
    if (!tsReady) {
      tsBox.checked = false;
    }
  }

  function switchTab(tab) {
    activeTab = tab;
    document.querySelectorAll(".tab").forEach((b) => {
      b.classList.toggle("active", b.dataset.tab === tab);
    });
    document.querySelectorAll(".tab-panel").forEach((p) => {
      p.classList.toggle("active", p.id === "panel-" + tab);
    });
  }

  function openModal(id) {
    $(id).classList.remove("hidden");
  }
  function closeModal(id) {
    $(id).classList.add("hidden");
  }

  function openDriveAuthModal(rt) {
    $("driveAuthEndpoint").value = rt.endpoint;
    $("driveAuthAccount").textContent = state.user?.email || "当前 Google 账号";
    openModal("driveAuthModal");
  }

  // Event Bindings
  function bindEvents() {
    // Tabs
    document.querySelectorAll(".tab").forEach((btn) => {
      btn.addEventListener("click", () => switchTab(btn.dataset.tab));
    });

    // Modal close buttons
    document.querySelectorAll("[data-close]").forEach((btn) => {
      btn.addEventListener("click", () => closeModal(btn.dataset.close));
    });
    document.querySelectorAll(".modal-backdrop").forEach((bg) => {
      bg.addEventListener("click", (e) => {
        if (e.target === bg) bg.classList.add("hidden");
      });
    });

    // Theme toggle
    $("btnTheme").addEventListener("click", () => {
      const cur = document.documentElement.getAttribute("data-theme");
      const next = cur === "light" ? "dark" : "light";
      document.documentElement.setAttribute("data-theme", next);
      localStorage.setItem("colab-gui-theme", next);
    });
    const savedTheme = localStorage.getItem("colab-gui-theme");
    if (savedTheme) document.documentElement.setAttribute("data-theme", savedTheme);

    // Unified Settings modal
    const openSettingsModal = () => {
      const wh = state.webhook || {};
      $("webhookEnabled").checked = Boolean(wh.enabled);
      $("webhookUrl").value = wh.url || "";
      $("webhookFormat").value = wh.format || "auto";

      const ts = state.tailscale || {};
      $("tsEnabled").checked = Boolean(ts.enabled);
      $("tsClientId").value = ts.clientId || "";
      $("tsClientSecret").value = ts.clientSecret || "";
      $("tsTags").value = ts.tags || "tag:colab";
      $("tsHostnamePrefix").value = ts.hostnamePrefix || "colab";
      $("tsEnableSsh").checked = ts.enableSsh !== false;
      $("tsEphemeral").checked = ts.ephemeral !== false;

      if (state.configDir) $("settingsConfigDir").textContent = state.configDir;
      if (state.sshKeyPath) $("settingsKeyPath").textContent = state.sshKeyPath;
      openModal("settingsModal");
    };
    $("btnSettings").addEventListener("click", openSettingsModal);
    $("btnAssignOpenSettings").addEventListener("click", openSettingsModal);
    $("btnAssignOpenTailscale").addEventListener("click", openSettingsModal);

    // Open config & log directory
    const openConfigDir = async () => {
      try {
        await call("OpenConfigDir");
      } catch (err) {
        toast(errMsg(err), "error");
      }
    };
    $("btnConfigDir").addEventListener("click", openConfigDir);
    $("btnSettingsOpenConfigDir").addEventListener("click", openConfigDir);

    $("btnSettingsCopyPubKey").addEventListener("click", () => {
      if (state.sshPublicKey) copyText(state.sshPublicKey, "Ed25519 公钥");
    });

    const readTailscaleForm = () => ({
      enabled: $("tsEnabled").checked,
      clientId: $("tsClientId").value.trim(),
      clientSecret: $("tsClientSecret").value.trim(),
      tags: $("tsTags").value.trim() || "tag:colab",
      hostnamePrefix: $("tsHostnamePrefix").value.trim() || "colab",
      enableSsh: $("tsEnableSsh").checked,
      ephemeral: $("tsEphemeral").checked,
    });

    $("settingsForm").addEventListener("submit", async (e) => {
      e.preventDefault();
      try {
        await call("SetWebhook", {
          enabled: $("webhookEnabled").checked,
          url: $("webhookUrl").value.trim(),
          format: $("webhookFormat").value,
        });
        const next = await call("SetTailscale", readTailscaleForm());
        applyState(next);
        closeModal("settingsModal");
        toast("设置已保存", "success");
      } catch (err) {
        toast(errMsg(err), "error");
      }
    });

    $("btnTestTailscale").addEventListener("click", async () => {
      const btn = $("btnTestTailscale");
      btn.disabled = true;
      btn.textContent = "验证中...";
      try {
        const msg = await call("TestTailscaleOAuth", readTailscaleForm());
        toast(msg || "Tailscale OAuth 验证通过！", "success");
      } catch (err) {
        toast(errMsg(err), "error");
      } finally {
        btn.disabled = false;
        btn.textContent = "测试 OAuth 凭据";
      }
    });

    $("btnTestWebhook").addEventListener("click", async () => {
      const btn = $("btnTestWebhook");
      btn.disabled = true;
      btn.textContent = "发送中...";
      try {
        const res = await call("TestWebhook", {
          enabled: true,
          url: $("webhookUrl").value.trim(),
          format: $("webhookFormat").value,
        });
        toast(res || "测试通知发送成功！", "success");
      } catch (err) {
        toast(errMsg(err), "error");
      } finally {
        btn.disabled = false;
        btn.textContent = "发送测试通知";
      }
    });

    // Login actions
    $("btnBrowserLogin").addEventListener("click", async () => {
      try {
        applyState(await call("StartBrowserLogin"));
      } catch (err) {
        toast(errMsg(err), "error");
      }
    });
    $("btnCancelLogin").addEventListener("click", async () => {
      applyState(await call("CancelLogin"));
    });
    $("btnCopyAuthUrl").addEventListener("click", () => {
      if (state.authUrl) copyText(state.authUrl, "授权链接");
    });
    $("btnOpenAuthUrl").addEventListener("click", () => {
      if (state.authUrl) call("OpenURL", state.authUrl);
    });
    $("btnToggleManual").addEventListener("click", () => {
      $("manualLoginBox").classList.toggle("hidden");
    });
    $("btnOpenManualUrl").addEventListener("click", async () => {
      await call("GetManualAuthURL", true);
    });
    $("btnCopyManualUrl").addEventListener("click", async () => {
      const url = await call("GetManualAuthURL", false);
      copyText(url, "手动授权链接");
    });
    $("btnSubmitManualCode").addEventListener("click", async () => {
      const code = $("manualCodeInput").value.trim();
      if (!code) return toast("请先粘贴授权码", "warn");
      $("btnSubmitManualCode").disabled = true;
      try {
        applyState(await call("CompleteManualLogin", code));
        $("manualCodeInput").value = "";
        toast("Google 账号授权成功！", "success");
      } catch (err) {
        toast(errMsg(err), "error");
      } finally {
        $("btnSubmitManualCode").disabled = false;
      }
    });

    // Logout & Refresh
    $("btnLogout").addEventListener("click", async () => {
      applyState(await call("Logout"));
      toast("已退出登录", "info");
    });
    $("btnRefresh").addEventListener("click", async () => {
      $("btnRefresh").disabled = true;
      try {
        applyState(await call("Refresh"));
        toast("已同步 Colab 最新状态", "success");
      } catch (err) {
        toast(errMsg(err), "error");
      } finally {
        $("btnRefresh").disabled = false;
      }
    });

    // Assign modal
    const syncPersistentUI = () => {
      const on = $("assignPersistent").checked;
      $("assignRetryWrap").classList.toggle("hidden", !on);
      $("btnConfirmAssign").textContent = on ? "开始持续抢卡（带风控熔断）" : "确认申请（安全单次）";
      $("assignRetryHint").textContent = on
        ? "持续抢卡模式：最小间隔 30s，若收到 outcome=5 或连续 2 次秒回 HTTP 503（<5s）将立即熔断停止。"
        : "安全单次模式（等价 COLAB_CLI_ASSIGN_RETRIES=0）：仅请求 1 次，避免高频重试触发账号限制。";
    };
    $("assignPersistent").addEventListener("change", syncPersistentUI);

    const openAssign = () => {
      const tsReady = Boolean(state.tailscale?.clientId && state.tailscale?.clientSecret && state.tailscale?.tags);
      $("assignAutoTailscale").checked = Boolean(state.tailscale?.enabled && tsReady);
      $("assignPersistent").checked = false;
      syncPersistentUI();
      renderAcceleratorPicker();
      renderSavedNotebooksUI();
      openModal("assignModal");
    };
    $("btnAssignPickNotebook").addEventListener("click", async () => {
      try {
        const beforeLen = (state.notebooks || []).length;
        const next = await call("PickNotebookFile");
        applyState(next);
        const list = next.notebooks || [];
        if (list.length > 0 && (list.length > beforeLen || !$("assignAutoNotebook").value)) {
          $("assignAutoNotebook").value = list[list.length - 1].path;
        }
      } catch (err) {
        toast(errMsg(err), "error");
      }
    });
    $("btnOpenAssignModal").addEventListener("click", openAssign);
    $("btnEmptyAssign").addEventListener("click", openAssign);

    $("variantGroup").addEventListener("click", (e) => {
      const btn = e.target.closest(".seg-btn");
      if (!btn) return;
      selectedVariant = btn.dataset.variant;
      $("variantGroup").querySelectorAll(".seg-btn").forEach((b) => b.classList.toggle("active", b === btn));
      renderAcceleratorPicker();
    });
    $("accGrid").addEventListener("click", (e) => {
      const btn = e.target.closest(".acc-btn");
      if (!btn) return;
      selectedAccelerator = btn.dataset.acc;
      renderAcceleratorPicker();
    });
    $("assignHighRam").addEventListener("change", () => {
      renderAcceleratorPicker();
    });

    $("assignForm").addEventListener("submit", async (e) => {
      e.preventDefault();
      const submitBtn = $("btnConfirmAssign");
      submitBtn.disabled = true;
      try {
        const isPersistent = $("assignPersistent").checked;
        const next = await call("AssignRuntime", {
          alias: $("assignAlias").value.trim(),
          variant: selectedVariant,
          accelerator: selectedAccelerator,
          highRam: $("assignHighRam").checked,
          autoKeep: $("assignAutoKeep").checked,
          keepSec: Number($("assignKeepSec").value || 120),
          autoTailscale: $("assignAutoTailscale").checked,
          autoNotebookPath: $("assignAutoNotebook").value || "",
          persistent: isPersistent,
          retryIntervalSec: Number($("assignRetrySec").value || 30),
        });
        $("assignAlias").value = "";
        closeModal("assignModal");
        switchTab("runtimes");
        applyState(next);
        toast(isPersistent ? "已启动持续抢卡（已开启 outcome=5 / 秒回503 熔断）" : "已提交安全单次申请，可在主页查看进度", "info");
      } catch (err) {
        toast(errMsg(err), "error");
      } finally {
        submitBtn.disabled = false;
      }
    });

    $("btnViewErrorLog").addEventListener("click", () => {
      switchTab("logs");
      renderLogs(state.logs || []);
    });
    $("btnDismissAssignErr").addEventListener("click", async () => {
      applyState(await call("DismissAssignError"));
    });

    // Delegated runtime card actions
    $("runtimesList").addEventListener("click", async (e) => {
      const btn = e.target.closest("[data-action]");
      if (!btn) return;
      const action = btn.dataset.action;
      const ep = btn.dataset.ep;

      try {
        if (action === "cancel-assign") {
          btn.disabled = true;
          applyState(await call("CancelAssign", btn.dataset.id));
        } else if (action === "unassign") {
          if (!confirm(`确定要释放 Colab 机器 ${ep} 吗？机器上未保存的内存状态将丢失。`)) return;
          btn.disabled = true;
          applyState(await call("UnassignRuntime", ep));
          toast(`已释放机器 ${ep}`, "success");
        } else if (action === "ka-start") {
          const card = btn.closest(".runtime-card");
          const sec = Number(card.querySelector('[data-role="ka-interval"]').value || 120);
          applyState(await call("StartKeepAlive", ep, sec));
          toast(`已开启保活 (${sec}s)`, "success");
        } else if (action === "ka-stop") {
          applyState(await call("StopKeepAlive", ep));
          toast("已停止保活", "info");
        } else if (action === "ka-ping") {
          btn.disabled = true;
          applyState(await call("PingNow", ep));
          toast("保活心跳已发送成功", "success");
        } else if (action === "rename") {
          const nextAlias = prompt("输入机器别名（留空则清除）：", btn.dataset.alias || "");
          if (nextAlias !== null) {
            applyState(await call("SetRuntimeAlias", ep, nextAlias));
          }
        } else if (action === "goto-forward") {
          $("fwdEndpoint").value = ep;
          switchTab("tunnels");
        } else if (action === "open-term") {
          applyState(await call("OpenTerminal", ep));
          toast("已唤起系统 SSH 终端", "success");
        } else if (action === "toggle-bridge") {
          const rt = (state.runtimes || []).find((r) => r.endpoint === ep);
          if (rt?.sshBridge?.running) {
            applyState(await call("StopSSHBridge", ep));
            toast("已关闭本地 SSH 入口", "info");
          } else {
            applyState(await call("StartSSHBridge", ep, 0));
            toast("已开启本地 SSH 入口，可在「端口转发 & SSH 入口」查看命令", "success");
          }
        } else if (action === "drive-mount") {
          const rt = (state.runtimes || []).find((r) => r.endpoint === ep);
          $("driveTargetEndpoint").value = ep;
          $("driveTargetLabel").value = rt?.alias ? `${rt.alias} (${ep})` : ep;
          $("driveMountPath").value = rt?.drive?.mountPath || "/content/drive";
          $("driveForceRemount").checked = rt?.drive?.status === "mounted";
          openModal("driveMountModal");
        } else if (action === "drive-auth-open") {
          const rt = (state.runtimes || []).find((r) => r.endpoint === ep);
          if (rt) openDriveAuthModal(rt);
        } else if (action === "drive-cancel") {
          applyState(await call("CancelDriveMount", ep));
        } else if (action === "drive-unmount") {
          if (!confirm(`确定要卸载 ${ep} 上的 Google Drive 吗？`)) return;
          btn.disabled = true;
          applyState(await call("UnmountDrive", ep));
          toast("已卸载 Google Drive", "success");
        } else if (action === "ts-setup") {
          btn.disabled = true;
          applyState(await call("SetupTailscale", ep));
          toast("已开始为机器配置 Tailscale...", "info");
        } else if (action === "ts-cancel") {
          applyState(await call("CancelTailscale", ep));
        } else if (action === "ts-copy-ip") {
          copyText(btn.dataset.ip || "", "Tailscale IP");
        } else if (action === "ts-copy-dns") {
          copyText(btn.dataset.dns || "", "MagicDNS 域名");
        } else if (action === "nb-open") {
          const rt = (state.runtimes || []).find((r) => r.endpoint === ep);
          $("nbTargetEndpoint").value = ep;
          $("nbTargetLabel").value = rt?.alias ? `${rt.alias} (${ep})` : ep;
          const defaultPath = rt?.notebook?.notebookPath || state.notebooks?.[0]?.path || "";
          $("nbFilePath").value = defaultPath;
          $("nbEnvInput").value = state.notebookEnv || "";
          renderSavedNotebooksUI();
          openModal("notebookRunModal");
        } else if (action === "nb-output") {
          openNotebookOutputModal(ep);
        } else if (action === "nb-stop") {
          applyState(await call("StopNotebook", ep));
          toast("已发送停止信号并中断 Kernel", "info");
        } else if (action === "nb-clear") {
          applyState(await call("ClearNotebookRun", ep));
        }
      } catch (err) {
        toast(errMsg(err), "error");
      } finally {
        btn.disabled = false;
      }
    });

    // Drive mount modal submit
    $("driveMountForm").addEventListener("submit", async (e) => {
      e.preventDefault();
      const ep = $("driveTargetEndpoint").value;
      const mountPath = $("driveMountPath").value.trim() || "/content/drive";
      const force = $("driveForceRemount").checked;
      closeModal("driveMountModal");
      try {
        applyState(await call("MountDrive", ep, mountPath, force));
        toast("已开始挂载 Google Drive...", "info");
      } catch (err) {
        toast(errMsg(err), "error");
      }
    });

    // Notebook Run modal bindings
    $("btnPickNotebook").addEventListener("click", async () => {
      try {
        const next = await call("PickNotebookFile");
        applyState(next);
        const list = next.notebooks || [];
        if (list.length > 0) {
          $("nbFilePath").value = list[list.length - 1].path;
          renderSavedNotebooksUI();
        }
      } catch (err) {
        toast(errMsg(err), "error");
      }
    });

    $("savedNotebooksList").addEventListener("click", async (e) => {
      const rmBtn = e.target.closest("[data-nb-remove]");
      if (rmBtn) {
        e.stopPropagation();
        applyState(await call("RemoveNotebook", rmBtn.dataset.nbRemove));
        return;
      }
      const item = e.target.closest("[data-nb-select]");
      if (item) {
        $("nbFilePath").value = item.dataset.nbSelect;
        renderSavedNotebooksUI();
      }
    });

    $("notebookRunForm").addEventListener("submit", async (e) => {
      e.preventDefault();
      const ep = $("nbTargetEndpoint").value;
      const nbPath = $("nbFilePath").value.trim();
      const envText = $("nbEnvInput").value;
      if (!nbPath) return toast("请先选择或填写 .ipynb 文件路径", "warn");
      const btn = $("btnStartNotebook");
      btn.disabled = true;
      try {
        const next = await call("RunNotebook", ep, nbPath, envText);
        applyState(next);
        closeModal("notebookRunModal");
        openNotebookOutputModal(ep);
        toast("已开始运行 Notebook！", "info");
      } catch (err) {
        toast(errMsg(err), "error");
      } finally {
        btn.disabled = false;
      }
    });

    // Notebook Output Viewer buttons
    $("btnNbOutCopy").addEventListener("click", () => {
      const text = $("nbOutConsole").textContent || "";
      if (!text) return toast("暂无可复制的输出", "warn");
      copyText(text, "Notebook 输出");
    });
    $("btnNbOutStop").addEventListener("click", async () => {
      const ep = $("nbOutEndpoint").value;
      applyState(await call("StopNotebook", ep));
      toast("已发送停止信号并中断 Kernel", "info");
    });
    $("btnNbOutRerun").addEventListener("click", async () => {
      const ep = $("nbOutEndpoint").value;
      const rt = (state.runtimes || []).find((r) => r.endpoint === ep);
      if (!rt?.notebook?.notebookPath) return;
      try {
        applyState(await call("RunNotebook", ep, rt.notebook.notebookPath, state.notebookEnv || ""));
        toast("已重新开始运行 Notebook", "info");
      } catch (err) {
        toast(errMsg(err), "error");
      }
    });

    // Drive interactive authorization modal buttons
    $("btnDriveOpenAuth").addEventListener("click", () => {
      const ep = $("driveAuthEndpoint").value;
      const rt = (state.runtimes || []).find((r) => r.endpoint === ep);
      if (rt?.drive?.authUrl) call("OpenURL", rt.drive.authUrl);
    });
    $("btnDriveCopyAuth").addEventListener("click", () => {
      const ep = $("driveAuthEndpoint").value;
      const rt = (state.runtimes || []).find((r) => r.endpoint === ep);
      if (rt?.drive?.authUrl) copyText(rt.drive.authUrl, "Drive 授权链接");
    });
    $("btnDriveConfirmAuth").addEventListener("click", async () => {
      const ep = $("driveAuthEndpoint").value;
      closeModal("driveAuthModal");
      applyState(await call("ConfirmDriveAuth", ep));
      toast("已确认授权，正在完成挂载...", "info");
    });
    $("btnDriveCancelAuth").addEventListener("click", async () => {
      const ep = $("driveAuthEndpoint").value;
      closeModal("driveAuthModal");
      applyState(await call("CancelDriveMount", ep));
    });

    // Preset chips
    document.querySelectorAll(".chip[data-preset]").forEach((chip) => {
      chip.addEventListener("click", () => {
        const [name, lp, rp] = chip.dataset.preset.split(",");
        $("fwdName").value = name;
        $("fwdLocalPort").value = lp;
        $("fwdRemotePort").value = rp;
        $("fwdMode").value = "local";
      });
    });

    // Start forward form
    $("forwardForm").addEventListener("submit", async (e) => {
      e.preventDefault();
      const ep = $("fwdEndpoint").value;
      if (!ep) return toast("请先申请或选择一台在线机器", "warn");
      const btn = $("btnStartForward");
      btn.disabled = true;
      btn.textContent = "连接中...";
      try {
        applyState(
          await call("StartForward", {
            endpoint: ep,
            name: $("fwdName").value.trim(),
            mode: $("fwdMode").value,
            localPort: Number($("fwdLocalPort").value),
            remoteHost: "127.0.0.1",
            remotePort: Number($("fwdRemotePort").value),
          })
        );
        $("fwdName").value = "";
        toast("端口转发已启动！", "success");
      } catch (err) {
        toast(errMsg(err), "error");
      } finally {
        btn.disabled = false;
        btn.textContent = "启动转发";
      }
    });

    // Forwards table actions
    $("forwardsContainer").addEventListener("click", async (e) => {
      const btn = e.target.closest("[data-action]");
      if (!btn) return;
      const action = btn.dataset.action;
      if (action === "stop-forward") {
        applyState(await call("StopForward", btn.dataset.id));
        toast("已停止端口转发", "info");
      } else if (action === "open-url") {
        await call("OpenURL", btn.dataset.url);
      }
    });

    // Bridge actions
    $("btnStartBridge").addEventListener("click", async () => {
      const ep = $("bridgeEndpoint").value;
      if (!ep) return toast("请先选择一台机器", "warn");
      try {
        applyState(await call("StartSSHBridge", ep, Number($("bridgePort").value || 0)));
        toast("本地 SSH 入口已开启", "success");
      } catch (err) {
        toast(errMsg(err), "error");
      }
    });

    $("btnOpenTerminalQuick").addEventListener("click", async () => {
      const ep = $("bridgeEndpoint").value;
      if (!ep) return toast("请先选择一台机器", "warn");
      try {
        applyState(await call("OpenTerminal", ep));
        toast("已唤起系统 SSH 终端", "success");
      } catch (err) {
        toast(errMsg(err), "error");
      }
    });

    $("bridgesContainer").addEventListener("click", async (e) => {
      const btn = e.target.closest("[data-action]");
      if (!btn) return;
      const ep = btn.dataset.ep;
      const rt = (state.runtimes || []).find((r) => r.endpoint === ep);
      const b = rt?.sshBridge;
      try {
        if (btn.dataset.action === "open-term") {
          applyState(await call("OpenTerminal", ep));
        } else if (btn.dataset.action === "copy-ssh" && b) {
          copyText(b.sshCommand, "SSH 连接命令");
        } else if (btn.dataset.action === "copy-vscode" && b) {
          copyText(b.vscodeConfig, "VS Code Remote-SSH 配置");
        } else if (btn.dataset.action === "stop-bridge") {
          applyState(await call("StopSSHBridge", ep));
          toast("已关闭本地 SSH 入口", "info");
        }
      } catch (err) {
        toast(errMsg(err), "error");
      }
    });

    // Logs toolbar
    $("btnClearLogs").addEventListener("click", async () => {
      applyState(await call("ClearLogs"));
    });
    $("btnOpenLogDir").addEventListener("click", async () => {
      try {
        await call("OpenLogDir");
      } catch (err) {
        toast(errMsg(err), "error");
      }
    });
    $("btnCopyLogs").addEventListener("click", () => {
      const text = (state.logs || [])
        .map((l) => `[${l.time}] [${String(l.level || "info").toUpperCase()}] ${l.message}`)
        .join("\n");
      if (!text) return toast("当前没有可复制的日志", "warn");
      copyText(text, "全部日志");
    });
  }

  async function init() {
    bindEvents();

    window.mygo.on("state", (next) => applyState(next));
    window.mygo.on("notify", (n) => {
      if (n && n.message) toast(n.message, n.level || "info");
    });
    window.mygo.on("log", (entry) => {
      state.logs = [...(state.logs || []), entry].slice(-300);
      $("tabCountLogs").textContent = state.logs.length;
      if (activeTab === "logs") renderLogs(state.logs);
    });

    try {
      const initial = await call("GetState");
      applyState(initial);
      if (initial.authenticated) {
        call("Refresh").then(applyState).catch((err) => toast(errMsg(err), "warn"));
      }
    } catch (err) {
      toast("初始化失败: " + errMsg(err), "error");
    }

    // Smoothly tick pending assign elapsed timers every second in UI.
    setInterval(() => {
      document.querySelectorAll(".pending-elapsed[data-started-at]").forEach((el) => {
        const started = Date.parse(el.dataset.startedAt || "");
        if (!isNaN(started)) {
          const sec = Math.max(0, Math.floor((Date.now() - started) / 1000));
          el.textContent = "已等待 " + formatDuration(sec);
        }
      });
    }, 1000);

    // Periodically refresh local byte counters & token countdown every 5s when authenticated.
    setInterval(() => {
      if (state.authenticated) {
        call("GetState").then(applyState).catch(() => {});
      }
    }, 5000);
  }

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", init);
  } else {
    init();
  }
})();
