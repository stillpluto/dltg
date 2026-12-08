import { normalizeSettings } from "./config.js";
import { buildIdempotencyKey, evaluatePage } from "./filter.js";

export const DEFAULT_RUNTIME_STATE = {
  lastSentAt: 0,
  lastSentPageKey: "",
  lastSentTitle: "",
  pageCooldowns: {},
  backoffUntil: 0,
  recentHistory: [],
  lastError: null,
};

export function normalizeRuntimeState(raw) {
  const src = raw && typeof raw === "object" ? raw : {};
  return {
    lastSentAt: Number.isFinite(Number(src.lastSentAt)) ? Number(src.lastSentAt) : 0,
    lastSentPageKey: typeof src.lastSentPageKey === "string" ? src.lastSentPageKey : "",
    lastSentTitle: typeof src.lastSentTitle === "string" ? src.lastSentTitle : "",
    pageCooldowns: src.pageCooldowns && typeof src.pageCooldowns === "object" ? { ...src.pageCooldowns } : {},
    backoffUntil: Number.isFinite(Number(src.backoffUntil)) ? Number(src.backoffUntil) : 0,
    recentHistory: Array.isArray(src.recentHistory) ? [...src.recentHistory] : [],
    lastError: src.lastError && typeof src.lastError === "object" ? { ...src.lastError } : null,
  };
}

export function pruneCooldowns(pageCooldowns, nowMs, pageCooldownMinutes) {
  const ttlMs = Math.max(1, pageCooldownMinutes) * 60_000;
  const pruned = {};
  if (!pageCooldowns || typeof pageCooldowns !== "object") {
    return pruned;
  }
  for (const [key, ts] of Object.entries(pageCooldowns)) {
    if (Number.isFinite(ts) && nowMs - ts < ttlMs) {
      pruned[key] = ts;
    }
  }
  return pruned;
}

export function evaluateAutoSend(candidate, rawSettings, rawState, nowMs) {
  const settings = normalizeSettings(rawSettings);
  const state = normalizeRuntimeState(rawState);

  if (!settings.autoEnabled) {
    return { action: "skip", reason: "auto_disabled", detail: "自动上报已关闭" };
  }
  if (settings.pausedUntil > nowMs) {
    return { action: "skip", reason: "paused", detail: "自动上报暂停中" };
  }
  if (candidate?.incognito) {
    return { action: "skip", reason: "incognito", detail: "无痕窗口不自动上报" };
  }
  if (candidate?.idleState && candidate.idleState !== "active") {
    return { action: "skip", reason: "idle", detail: "系统空闲或锁屏中" };
  }
  if (state.backoffUntil > nowMs) {
    const waitSec = Math.ceil((state.backoffUntil - nowMs) / 1000);
    return {
      action: "skip",
      reason: "rate_limit_backoff",
      detail: `限流冷却中（约 ${waitSec}s）`,
    };
  }

  const pageEval = evaluatePage(candidate?.url, candidate?.title, settings, { mode: "auto" });
  if (!pageEval.ok) {
    return {
      action: "skip",
      reason: pageEval.reason,
      detail: pageEval.detail,
      displayHost: pageEval.displayHost,
      pageKey: pageEval.pageKey,
    };
  }

  if (state.lastSentPageKey === pageEval.pageKey && state.lastSentTitle === pageEval.title) {
    return {
      action: "skip",
      reason: "same_as_last_sent",
      detail: "仍停留在已上报页面",
      displayHost: pageEval.displayHost,
      pageKey: pageEval.pageKey,
    };
  }

  const cooldownMs = settings.pageCooldownMinutes * 60_000;
  const lastPageTs = state.pageCooldowns[pageEval.pageKey];
  if (Number.isFinite(lastPageTs) && nowMs - lastPageTs < cooldownMs) {
    const remMin = Math.max(1, Math.ceil((cooldownMs - (nowMs - lastPageTs)) / 60_000));
    return {
      action: "skip",
      reason: "page_cooldown",
      detail: `同页冷却中（约 ${remMin} 分钟）`,
      displayHost: pageEval.displayHost,
      pageKey: pageEval.pageKey,
    };
  }

  const globalMs = settings.globalMinIntervalSeconds * 1000;
  if (state.lastSentAt > 0 && nowMs - state.lastSentAt < globalMs) {
    const remSec = Math.max(1, Math.ceil((globalMs - (nowMs - state.lastSentAt)) / 1000));
    return {
      action: "skip",
      reason: "global_rate_limit",
      detail: `全局防刷屏间隔中（约 ${remSec}s）`,
      displayHost: pageEval.displayHost,
      pageKey: pageEval.pageKey,
    };
  }

  const bucket = Math.floor(nowMs / cooldownMs);
  return {
    action: "send",
    displayHost: pageEval.displayHost,
    pageKey: pageEval.pageKey,
    title: pageEval.title,
    text: pageEval.text,
    idempotencyKey: buildIdempotencyKey("auto", pageEval.pageKey, bucket),
  };
}

export function recordSendSuccess(rawState, info, nowMs, pageCooldownMinutes, options = {}) {
  const state = normalizeRuntimeState(rawState);
  const pruned = pruneCooldowns(state.pageCooldowns, nowMs, pageCooldownMinutes);
  pruned[info.pageKey] = nowMs;

  const entry = {
    ts: nowMs,
    mode: options.mode === "manual" ? "manual" : "auto",
    ok: true,
    displayHost: info.displayHost || "",
    title: info.title || "",
    text: info.text || "",
    deduplicated: Boolean(options.deduplicated),
  };

  return {
    lastSentAt: nowMs,
    lastSentPageKey: info.pageKey,
    lastSentTitle: info.title || "",
    pageCooldowns: pruned,
    backoffUntil: 0,
    recentHistory: [entry, ...state.recentHistory].slice(0, 10),
    lastError: null,
  };
}

export function recordSendFailure(rawState, info, errInfo, nowMs, options = {}) {
  const state = normalizeRuntimeState(rawState);
  const retryAfter = Number(errInfo?.retryAfterSeconds || 0);
  const backoffUntil = errInfo?.code === "RATE_LIMITED" && retryAfter > 0
    ? Math.max(state.backoffUntil, nowMs + retryAfter * 1000)
    : state.backoffUntil;

  const entry = {
    ts: nowMs,
    mode: options.mode === "manual" ? "manual" : "auto",
    ok: false,
    displayHost: info?.displayHost || "",
    title: info?.title || "",
    errorCode: errInfo?.code || "UNKNOWN",
    errorMessage: errInfo?.message || "发送失败",
  };

  return {
    ...state,
    backoffUntil,
    recentHistory: [entry, ...state.recentHistory].slice(0, 10),
    lastError: {
      ts: nowMs,
      code: entry.errorCode,
      message: entry.errorMessage,
    },
  };
}
