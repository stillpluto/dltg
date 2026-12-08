const daemonDot = document.getElementById("daemonDot");
const daemonLabel = document.getElementById("daemonLabel");
const daemonAlert = document.getElementById("daemonAlert");
const refreshBtn = document.getElementById("refreshBtn");
const optionsBtn = document.getElementById("optionsBtn");
const autoBadge = document.getElementById("autoBadge");
const previewText = document.getElementById("previewText");
const noteInput = document.getElementById("noteInput");
const sendBtn = document.getElementById("sendBtn");
const blacklistBtn = document.getElementById("blacklistBtn");
const actionFeedback = document.getElementById("actionFeedback");
const autoToggle = document.getElementById("autoToggle");
const pauseInfo = document.getElementById("pauseInfo");
const pauseBtn = document.getElementById("pauseBtn");
const historyList = document.getElementById("historyList");

let latestState = null;
let countdownTimer = null;
let refreshAfterZeroTimer = null;

function clearCountdownTimers() {
  if (countdownTimer !== null) {
    clearInterval(countdownTimer);
    countdownTimer = null;
  }
  if (refreshAfterZeroTimer !== null) {
    clearTimeout(refreshAfterZeroTimer);
    refreshAfterZeroTimer = null;
  }
}

function formatClock(ts) {
  const d = new Date(ts);
  const hh = String(d.getHours()).padStart(2, "0");
  const mm = String(d.getMinutes()).padStart(2, "0");
  return `${hh}:${mm}`;
}

function showFeedback(text, isError) {
  actionFeedback.textContent = text;
  actionFeedback.className = `feedback ${isError ? "err" : "ok"}`;
}

function renderDaemonStatus(daemonStatus) {
  daemonAlert.classList.add("hidden");
  daemonAlert.textContent = "";

  if (!daemonStatus || !daemonStatus.ok) {
    daemonDot.className = "dot err";
    daemonLabel.textContent = "dltg 未连接";
    daemonAlert.textContent = daemonStatus?.error?.message || "无法连接 dltg，请检查服务是否已启动";
    daemonAlert.classList.remove("hidden");
    return;
  }

  const st = daemonStatus.status;
  const target = st?.target;
  const targetLabel = target?.display_name
    ? `${target.display_name}${target.username ? ` (@${target.username})` : ""}`
    : "已连接 dltg";

  if (!st?.mtproto_connected || st?.auth_status !== "authenticated") {
    daemonDot.className = "dot warn";
    daemonLabel.textContent = `${targetLabel}（重连/待认证）`;
    return;
  }

  daemonDot.className = "dot ok";
  daemonLabel.textContent = `发送至 ${targetLabel}`;
}

function renderCurrentPage(currentPage) {
  if (!currentPage) {
    autoBadge.textContent = "无活动页";
    autoBadge.className = "badge";
    previewText.textContent = "当前没有可读取的网页标签";
    sendBtn.disabled = true;
    blacklistBtn.disabled = true;
    return;
  }

  sendBtn.disabled = !currentPage.manualOk;
  blacklistBtn.disabled = !currentPage.host;
  blacklistBtn.textContent = currentPage.isBlacklisted ? "取消屏蔽此域名" : "屏蔽此域名";
  previewText.textContent = currentPage.manualOk ? currentPage.previewText : currentPage.manualDetail;

  if (currentPage.autoAction === "send") {
    autoBadge.textContent = currentPage.pendingSeconds > 0
      ? `${currentPage.pendingSeconds}s 后自动上报`
      : "待自动上报";
    autoBadge.className = "badge ok";
  } else if (currentPage.autoReason === "paused" || currentPage.autoReason === "rate_limit_backoff") {
    autoBadge.textContent = currentPage.autoDetail;
    autoBadge.className = "badge warn";
  } else {
    autoBadge.textContent = currentPage.autoDetail;
    autoBadge.className = "badge";
  }
}

function renderControls(settings, now) {
  autoToggle.checked = settings.autoEnabled;
  if (settings.pausedUntil > now) {
    const mins = Math.max(1, Math.ceil((settings.pausedUntil - now) / 60_000));
    pauseInfo.textContent = `已暂停自动上报（约剩余 ${mins} 分钟）`;
    pauseBtn.textContent = "立即恢复自动上报";
  } else if (!settings.autoEnabled) {
    pauseInfo.textContent = "自动上报已关闭，仍可手动发送";
    pauseBtn.textContent = "暂停 1 小时";
    pauseBtn.disabled = true;
    return;
  } else {
    pauseInfo.textContent = `停留 ${settings.dwellSeconds}s 触发 · 同页冷却 ${settings.pageCooldownMinutes}m`;
    pauseBtn.textContent = "暂停 1 小时";
  }
  pauseBtn.disabled = false;
}

function renderHistory(items) {
  historyList.textContent = "";
  if (!Array.isArray(items) || items.length === 0) {
    const li = document.createElement("li");
    li.className = "empty";
    li.textContent = "暂无发送记录";
    historyList.appendChild(li);
    return;
  }

  for (const item of items.slice(0, 5)) {
    const li = document.createElement("li");
    li.className = `history-item ${item.ok ? "" : "fail"}`;

    const main = document.createElement("span");
    main.className = "history-main";
    const prefix = item.mode === "manual" ? "[手动] " : "[自动] ";
    main.textContent = `${prefix}${item.title || item.displayHost || "未知页面"}`;
    main.title = item.text || item.errorMessage || "";

    const meta = document.createElement("span");
    meta.className = "history-meta";
    meta.textContent = item.ok
      ? formatClock(item.ts)
      : `${formatClock(item.ts)} 失败`;
    if (!item.ok && item.errorMessage) {
      meta.title = item.errorMessage;
    }

    li.appendChild(main);
    li.appendChild(meta);
    historyList.appendChild(li);
  }
}

function startCountdownIfNeeded(currentPage) {
  clearCountdownTimers();
  if (!currentPage || currentPage.autoAction !== "send" || currentPage.pendingSeconds <= 0) {
    return;
  }
  let remaining = currentPage.pendingSeconds;
  countdownTimer = setInterval(() => {
    remaining -= 1;
    if (remaining > 0) {
      autoBadge.textContent = `${remaining}s 后自动上报`;
      return;
    }
    clearCountdownTimers();
    autoBadge.textContent = "正在自动上报...";
    refreshAfterZeroTimer = setTimeout(() => {
      refreshAfterZeroTimer = null;
      void loadState();
    }, 600);
  }, 1000);
}

async function loadState() {
  try {
    const state = await chrome.runtime.sendMessage({ type: "get_popup_state" });
    if (!state || typeof state !== "object") {
      throw new Error("未收到后台状态响应");
    }
    latestState = state;
    renderDaemonStatus(state.daemonStatus);
    renderCurrentPage(state.currentPage);
    renderControls(state.settings, state.now);
    renderHistory(state.runtimeState?.recentHistory);
    startCountdownIfNeeded(state.currentPage);
  } catch (err) {
    clearCountdownTimers();
    daemonDot.className = "dot err";
    daemonLabel.textContent = "扩展状态异常";
    daemonAlert.textContent = err?.message || "无法读取扩展后台状态，请在 chrome://extensions 重载扩展";
    daemonAlert.classList.remove("hidden");
  }
}

refreshBtn.addEventListener("click", () => {
  void loadState();
});

optionsBtn.addEventListener("click", () => {
  void chrome.runtime.openOptionsPage();
});

sendBtn.addEventListener("click", async () => {
  if (!latestState?.currentPage?.manualOk) {
    return;
  }
  sendBtn.disabled = true;
  actionFeedback.className = "feedback hidden";
  const resp = await chrome.runtime.sendMessage({
    type: "send_manual",
    tabId: latestState.currentPage.tabId,
    note: noteInput.value,
  });
  sendBtn.disabled = false;
  if (resp?.ok) {
    noteInput.value = "";
    showFeedback(resp.deduplicated ? "已发送（幂等命中）" : "已发送到 Telegram", false);
  } else {
    showFeedback(resp?.error?.message || "发送失败", true);
  }
  await loadState();
});

noteInput.addEventListener("keydown", (e) => {
  if (e.key === "Enter" && !sendBtn.disabled) {
    sendBtn.click();
  }
});

blacklistBtn.addEventListener("click", async () => {
  const page = latestState?.currentPage;
  if (!page?.host) {
    return;
  }
  const type = page.isBlacklisted ? "unblacklist_host" : "blacklist_host";
  await chrome.runtime.sendMessage({ type, host: page.host });
  await loadState();
});

autoToggle.addEventListener("change", async () => {
  await chrome.runtime.sendMessage({ type: "toggle_auto", enabled: autoToggle.checked });
  await loadState();
});

pauseBtn.addEventListener("click", async () => {
  const settings = latestState?.settings;
  if (settings && settings.pausedUntil > Date.now()) {
    await chrome.runtime.sendMessage({ type: "resume_auto" });
  } else {
    await chrome.runtime.sendMessage({ type: "pause_auto", minutes: 60 });
  }
  await loadState();
});

void loadState();
