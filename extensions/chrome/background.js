import { DEFAULT_SETTINGS, normalizeHostEntry, normalizeSettings } from "./src/config.js";
import { buildIdempotencyKey, evaluatePage, stripWWW } from "./src/filter.js";
import {
  DEFAULT_RUNTIME_STATE,
  evaluateAutoSend,
  normalizeRuntimeState,
  recordSendFailure,
  recordSendSuccess,
} from "./src/scheduler.js";

const NATIVE_HOST_NAME = "com.pluto.dltg";
const DWELL_ALARM = "dltg-dwell";
const PAUSE_ALARM = "dltg-pause-end";
const BADGE_RESET_ALARM = "dltg-badge-reset";

let dwellTimer = null;
let taskChain = Promise.resolve();

function enqueueTask(fn) {
  const run = taskChain.then(fn, fn);
  taskChain = run.catch(() => {});
  return run;
}

async function getSettings() {
  const res = await chrome.storage.local.get("settings");
  return normalizeSettings(res.settings || DEFAULT_SETTINGS);
}

async function saveSettings(nextSettings) {
  const normalized = normalizeSettings(nextSettings);
  await chrome.storage.local.set({ settings: normalized });
  return normalized;
}

async function getRuntimeState() {
  const res = await chrome.storage.session.get("runtimeState");
  return normalizeRuntimeState(res.runtimeState || DEFAULT_RUNTIME_STATE);
}

async function saveRuntimeState(nextState) {
  const normalized = normalizeRuntimeState(nextState);
  await chrome.storage.session.set({ runtimeState: normalized });
  return normalized;
}

async function getPendingDwell() {
  const res = await chrome.storage.session.get("pendingDwell");
  return res.pendingDwell || null;
}

async function setPendingDwell(pending) {
  if (!pending) {
    await chrome.storage.session.remove("pendingDwell");
    return;
  }
  await chrome.storage.session.set({ pendingDwell: pending });
}

async function callNative(payload) {
  try {
    const resp = await chrome.runtime.sendNativeMessage(NATIVE_HOST_NAME, payload);
    if (!resp || typeof resp !== "object") {
      return {
        ok: false,
        error: { code: "INVALID_RESPONSE", message: "Native Host 返回格式异常" },
      };
    }
    return resp;
  } catch (err) {
    const msg = err?.message || String(err || "unknown native messaging error");
    if (/specified native messaging host not found/i.test(msg) || /host not found/i.test(msg)) {
      return {
        ok: false,
        error: {
          code: "HOST_NOT_INSTALLED",
          message: "未安装 Native Messaging Host，请运行 dltg native-host --install",
        },
      };
    }
    return {
      ok: false,
      error: {
        code: "NATIVE_ERROR",
        message: msg,
      },
    };
  }
}

async function isPopupOpen() {
  try {
    if (typeof chrome.runtime.getContexts === "function") {
      const contexts = await chrome.runtime.getContexts({ contextTypes: ["POPUP"] });
      return Array.isArray(contexts) && contexts.length > 0;
    }
  } catch {
    // Ignore and fall back to window.focused
  }
  return false;
}

async function getActiveFocusedTab() {
  try {
    const [win, popupOpen] = await Promise.all([
      chrome.windows.getLastFocused({ populate: false, windowTypes: ["normal"] }),
      isPopupOpen(),
    ]);
    if (!win || win.id === chrome.windows.WINDOW_ID_NONE) {
      return null;
    }
    const tabs = await chrome.tabs.query({ active: true, windowId: win.id });
    if (!tabs || tabs.length === 0) {
      return null;
    }
    return { tab: tabs[0], windowFocused: Boolean(win.focused) || popupOpen };
  } catch {
    return null;
  }
}

async function getIdleStateSafe() {
  try {
    return await chrome.idle.queryState(60);
  } catch {
    return "active";
  }
}

async function refreshBadge(settingsArg, stateArg) {
  const settings = settingsArg || (await getSettings());
  const state = stateArg || (await getRuntimeState());
  const now = Date.now();

  if (settings.pausedUntil > now) {
    await chrome.action.setBadgeText({ text: "II" });
    await chrome.action.setBadgeBackgroundColor({ color: "#D97706" });
    return;
  }
  if (!settings.autoEnabled) {
    await chrome.action.setBadgeText({ text: "OFF" });
    await chrome.action.setBadgeBackgroundColor({ color: "#64748B" });
    return;
  }
  if (state.lastError) {
    await chrome.action.setBadgeText({ text: "!" });
    await chrome.action.setBadgeBackgroundColor({ color: "#DC2626" });
    return;
  }
  await chrome.action.setBadgeText({ text: "" });
}

function clearLocalDwellTimer() {
  if (dwellTimer !== null) {
    clearTimeout(dwellTimer);
    dwellTimer = null;
  }
}

async function cancelPendingDwellImpl() {
  clearLocalDwellTimer();
  await chrome.alarms.clear(DWELL_ALARM);
  await setPendingDwell(null);
}

async function armDwellTimer(dueAt) {
  clearLocalDwellTimer();
  const delay = Math.max(0, dueAt - Date.now());
  if (delay === 0) {
    await fireDwellCheckImpl();
    return;
  }
  dwellTimer = setTimeout(() => {
    dwellTimer = null;
    void enqueueTask(() => fireDwellCheckImpl());
  }, delay);

  try {
    await chrome.alarms.create(DWELL_ALARM, { when: dueAt });
  } catch {
    // Ignore if alarms API restricts short durations
  }
}

async function scheduleEvaluationImpl() {
  const [settings, state, activeInfo, idleState] = await Promise.all([
    getSettings(),
    getRuntimeState(),
    getActiveFocusedTab(),
    getIdleStateSafe(),
  ]);

  await refreshBadge(settings, state);

  if (!activeInfo || !activeInfo.windowFocused || !activeInfo.tab) {
    await cancelPendingDwellImpl();
    return;
  }

  const { tab } = activeInfo;
  if (tab.incognito || !tab.url) {
    await cancelPendingDwellImpl();
    return;
  }

  const candidate = {
    url: tab.url,
    title: tab.title || "",
    incognito: Boolean(tab.incognito),
    idleState,
  };
  const decision = evaluateAutoSend(candidate, settings, state, Date.now());
  if (decision.action !== "send") {
    await cancelPendingDwellImpl();
    return;
  }

  const existing = await getPendingDwell();
  if (existing && existing.tabId === tab.id && existing.pageKey === decision.pageKey) {
    // Same tab & same pageKey: keep original dwell deadline, refresh latest title/text
    if (existing.title !== decision.title) {
      await setPendingDwell({
        ...existing,
        title: decision.title,
      });
    }
    if (existing.dueAt <= Date.now()) {
      await fireDwellCheckImpl();
    } else if (dwellTimer === null) {
      await armDwellTimer(existing.dueAt);
    }
    return;
  }

  await cancelPendingDwellImpl();
  const dwellMs = settings.dwellSeconds * 1000;
  const dueAt = Date.now() + dwellMs;
  await setPendingDwell({
    tabId: tab.id,
    windowId: tab.windowId,
    pageKey: decision.pageKey,
    title: decision.title,
    dueAt,
  });
  await armDwellTimer(dueAt);
}

async function fireDwellCheckImpl() {
  const pending = await getPendingDwell();
  if (!pending) {
    return;
  }

  const now = Date.now();
  if (now + 250 < pending.dueAt) {
    if (dwellTimer === null) {
      await armDwellTimer(pending.dueAt);
    }
    return;
  }

  const [settings, state, activeInfo, idleState] = await Promise.all([
    getSettings(),
    getRuntimeState(),
    getActiveFocusedTab(),
    getIdleStateSafe(),
  ]);

  await cancelPendingDwellImpl();

  if (!activeInfo || !activeInfo.windowFocused || !activeInfo.tab) {
    return;
  }
  const { tab } = activeInfo;
  if (tab.id !== pending.tabId) {
    return;
  }

  const decision = evaluateAutoSend(
    {
      url: tab.url,
      title: tab.title || "",
      incognito: Boolean(tab.incognito),
      idleState,
    },
    settings,
    state,
    now,
  );
  if (decision.action !== "send" || decision.pageKey !== pending.pageKey) {
    return;
  }

  const resp = await callNative({
    action: "send_text",
    text: decision.text,
    parse_mode: "plain",
    silent: settings.autoSilent,
    disable_preview: true,
    idempotency_key: decision.idempotencyKey,
  });

  let nextState;
  if (resp.ok) {
    nextState = recordSendSuccess(state, decision, Date.now(), settings.pageCooldownMinutes, {
      mode: "auto",
      deduplicated: resp.deduplicated,
    });
  } else {
    nextState = recordSendFailure(
      state,
      decision,
      {
        code: resp.error?.code || "NATIVE_ERROR",
        message: resp.error?.message || "发送失败",
        retryAfterSeconds: resp.error?.retry_after_seconds || 0,
      },
      Date.now(),
      { mode: "auto" },
    );
  }
  await saveRuntimeState(nextState);
  await refreshBadge(settings, nextState);
}

async function performManualSendImpl({ tabId, note = "" } = {}) {
  const [settings, state] = await Promise.all([getSettings(), getRuntimeState()]);

  let tab = null;
  if (typeof tabId === "number") {
    try {
      tab = await chrome.tabs.get(tabId);
    } catch {
      tab = null;
    }
  }
  if (!tab) {
    const activeInfo = await getActiveFocusedTab();
    tab = activeInfo?.tab || null;
  }
  if (!tab || !tab.url) {
    return { ok: false, error: { code: "NO_ACTIVE_TAB", message: "未找到可发送的活动标签页" } };
  }

  const evalRes = evaluatePage(tab.url, tab.title || "", settings, { mode: "manual" });
  if (!evalRes.ok) {
    return { ok: false, error: { code: "UNSUPPORTED_PAGE", message: evalRes.detail } };
  }

  const cleanNote = typeof note === "string" ? note.trim() : "";
  const fullText = cleanNote ? `${evalRes.text}\n${cleanNote}` : evalRes.text;
  const bucket = Math.floor(Date.now() / 5000);
  const idempotencyKey = buildIdempotencyKey("manual", evalRes.pageKey, bucket);

  const resp = await callNative({
    action: "send_text",
    text: fullText,
    parse_mode: "plain",
    silent: settings.manualSilent,
    disable_preview: true,
    idempotency_key: idempotencyKey,
  });

  const info = {
    displayHost: evalRes.displayHost,
    pageKey: evalRes.pageKey,
    title: evalRes.title,
    text: fullText,
  };

  let nextState;
  if (resp.ok) {
    nextState = recordSendSuccess(state, info, Date.now(), settings.pageCooldownMinutes, {
      mode: "manual",
      deduplicated: resp.deduplicated,
    });
    await cancelPendingDwellImpl();
  } else {
    nextState = recordSendFailure(
      state,
      info,
      {
        code: resp.error?.code || "NATIVE_ERROR",
        message: resp.error?.message || "发送失败",
        retryAfterSeconds: resp.error?.retry_after_seconds || 0,
      },
      Date.now(),
      { mode: "manual" },
    );
  }

  await saveRuntimeState(nextState);
  await refreshBadge(settings, nextState);
  return { ...resp, runtimeState: nextState, sentText: fullText };
}

async function collectPopupSnapshotImpl() {
  let [settings, state, activeInfo, idleState, pendingDwell] = await Promise.all([
    getSettings(),
    getRuntimeState(),
    getActiveFocusedTab(),
    getIdleStateSafe(),
    getPendingDwell(),
  ]);

  const tab = activeInfo?.tab || null;
  let currentPage = null;
  if (tab && tab.url) {
    const manualEval = evaluatePage(tab.url, tab.title || "", settings, { mode: "manual" });
    let autoEval = evaluateAutoSend(
      {
        url: tab.url,
        title: tab.title || "",
        incognito: Boolean(tab.incognito),
        idleState,
      },
      settings,
      state,
      Date.now(),
    );

    if (
      activeInfo.windowFocused &&
      autoEval.action === "send" &&
      (!pendingDwell ||
        pendingDwell.tabId !== tab.id ||
        pendingDwell.pageKey !== autoEval.pageKey ||
        dwellTimer === null)
    ) {
      await scheduleEvaluationImpl();
      [state, pendingDwell] = await Promise.all([getRuntimeState(), getPendingDwell()]);
      autoEval = evaluateAutoSend(
        {
          url: tab.url,
          title: tab.title || "",
          incognito: Boolean(tab.incognito),
          idleState,
        },
        settings,
        state,
        Date.now(),
      );
    }

    let host = "";
    try {
      host = stripWWW(new URL(tab.url).hostname);
    } catch {
      host = "";
    }

    const isPendingThisTab = Boolean(
      pendingDwell && pendingDwell.tabId === tab.id && pendingDwell.dueAt > Date.now(),
    );
    const isBlacklisted = Boolean(
      host && settings.blacklist.some((entry) => host === entry || host.endsWith("." + entry)),
    );

    currentPage = {
      tabId: tab.id,
      windowFocused: Boolean(activeInfo.windowFocused),
      incognito: Boolean(tab.incognito),
      host,
      isBlacklisted,
      manualOk: manualEval.ok,
      manualDetail: manualEval.detail || "",
      previewText: manualEval.ok ? manualEval.text : "",
      autoAction: autoEval.action,
      autoReason: autoEval.reason || "",
      autoDetail: autoEval.detail || (isPendingThisTab
        ? `将在 ${Math.max(1, Math.ceil((pendingDwell.dueAt - Date.now()) / 1000))}s 后自动上报`
        : "符合自动上报条件"),
      pendingSeconds: isPendingThisTab
        ? Math.max(1, Math.ceil((pendingDwell.dueAt - Date.now()) / 1000))
        : 0,
    };
  }

  return {
    settings,
    runtimeState: state,
    currentPage,
    now: Date.now(),
  };
}

async function getPopupState() {
  const [daemonStatus, snapshot] = await Promise.all([
    callNative({ action: "status" }),
    enqueueTask(() => collectPopupSnapshotImpl()),
  ]);
  return {
    ...snapshot,
    daemonStatus,
  };
}

chrome.runtime.onInstalled.addListener(() => {
  void enqueueTask(async () => {
    const current = await chrome.storage.local.get("settings");
    if (!current.settings) {
      await saveSettings(DEFAULT_SETTINGS);
    }
    await refreshBadge();
    await scheduleEvaluationImpl();
  });
});

chrome.runtime.onStartup.addListener(() => {
  void enqueueTask(async () => {
    await refreshBadge();
    await scheduleEvaluationImpl();
  });
});

chrome.tabs.onActivated.addListener(() => {
  void enqueueTask(() => scheduleEvaluationImpl());
});

chrome.tabs.onUpdated.addListener((_tabId, changeInfo, tab) => {
  if (!tab.active) {
    return;
  }
  if (changeInfo.url || changeInfo.title || changeInfo.status === "complete") {
    void enqueueTask(() => scheduleEvaluationImpl());
  }
});

chrome.tabs.onRemoved.addListener((tabId) => {
  void enqueueTask(async () => {
    const pending = await getPendingDwell();
    if (pending && pending.tabId === tabId) {
      await cancelPendingDwellImpl();
    }
  });
});

chrome.windows.onFocusChanged.addListener(() => {
  void enqueueTask(() => scheduleEvaluationImpl());
});

chrome.idle.onStateChanged.addListener((newState) => {
  if (newState === "active") {
    void enqueueTask(() => scheduleEvaluationImpl());
  } else {
    void enqueueTask(() => cancelPendingDwellImpl());
  }
});

chrome.alarms.onAlarm.addListener((alarm) => {
  void enqueueTask(async () => {
    if (alarm.name === DWELL_ALARM) {
      await fireDwellCheckImpl();
    } else if (alarm.name === PAUSE_ALARM) {
      const settings = await getSettings();
      if (settings.pausedUntil && settings.pausedUntil <= Date.now()) {
        const next = await saveSettings({ ...settings, pausedUntil: 0 });
        await refreshBadge(next);
        await scheduleEvaluationImpl();
      }
    } else if (alarm.name === BADGE_RESET_ALARM) {
      await refreshBadge();
    }
  });
});

chrome.commands.onCommand.addListener((command) => {
  void enqueueTask(async () => {
    if (command === "send-current-page") {
      const res = await performManualSendImpl({});
      if (res.ok) {
        await chrome.action.setBadgeText({ text: "OK" });
        await chrome.action.setBadgeBackgroundColor({ color: "#16A34A" });
        await chrome.alarms.create(BADGE_RESET_ALARM, { when: Date.now() + 3000 });
      }
    } else if (command === "toggle-auto-report") {
      const settings = await getSettings();
      const next = await saveSettings({
        ...settings,
        autoEnabled: !settings.autoEnabled,
        pausedUntil: 0,
      });
      await chrome.alarms.clear(PAUSE_ALARM);
      await refreshBadge(next);
      await scheduleEvaluationImpl();
    }
  });
});

chrome.runtime.onMessage.addListener((msg, _sender, sendResponse) => {
  (async () => {
    switch (msg?.type) {
      case "get_popup_state":
        return await getPopupState();

      case "send_manual":
        return await enqueueTask(() => performManualSendImpl({ tabId: msg.tabId, note: msg.note }));

      case "toggle_auto":
        return await enqueueTask(async () => {
          const settings = await getSettings();
          const next = await saveSettings({
            ...settings,
            autoEnabled: Boolean(msg.enabled),
            pausedUntil: Boolean(msg.enabled) ? 0 : settings.pausedUntil,
          });
          if (next.pausedUntil === 0) {
            await chrome.alarms.clear(PAUSE_ALARM);
          }
          await refreshBadge(next);
          await scheduleEvaluationImpl();
          return { ok: true, settings: next };
        });

      case "pause_auto":
        return await enqueueTask(async () => {
          const minutes = Math.max(1, Number(msg.minutes || 60));
          const pausedUntil = Date.now() + minutes * 60_000;
          const settings = await getSettings();
          const next = await saveSettings({ ...settings, pausedUntil });
          await cancelPendingDwellImpl();
          await chrome.alarms.create(PAUSE_ALARM, { when: pausedUntil });
          await refreshBadge(next);
          return { ok: true, settings: next };
        });

      case "resume_auto":
        return await enqueueTask(async () => {
          const settings = await getSettings();
          const next = await saveSettings({ ...settings, pausedUntil: 0 });
          await chrome.alarms.clear(PAUSE_ALARM);
          await refreshBadge(next);
          await scheduleEvaluationImpl();
          return { ok: true, settings: next };
        });

      case "blacklist_host":
        return await enqueueTask(async () => {
          const host = normalizeHostEntry(msg.host);
          if (!host) {
            return { ok: false, error: "无效域名" };
          }
          const settings = await getSettings();
          const next = await saveSettings({
            ...settings,
            blacklist: [...settings.blacklist, host],
          });
          await scheduleEvaluationImpl();
          return { ok: true, settings: next };
        });

      case "unblacklist_host":
        return await enqueueTask(async () => {
          const host = normalizeHostEntry(msg.host);
          const settings = await getSettings();
          const next = await saveSettings({
            ...settings,
            blacklist: settings.blacklist.filter((item) => item !== host && !host.endsWith("." + item)),
          });
          await scheduleEvaluationImpl();
          return { ok: true, settings: next };
        });

      case "check_status":
        return await callNative({ action: "status" });

      case "settings_updated":
        return await enqueueTask(async () => {
          const settings = await getSettings();
          if (!settings.pausedUntil) {
            await chrome.alarms.clear(PAUSE_ALARM);
          }
          await refreshBadge(settings);
          await scheduleEvaluationImpl();
          return { ok: true, settings };
        });

      default:
        return { ok: false, error: "未知消息类型" };
    }
  })()
    .then(sendResponse)
    .catch((err) => sendResponse({ ok: false, error: err?.message || String(err) }));
  return true;
});
