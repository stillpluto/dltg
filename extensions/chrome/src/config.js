export const DEFAULT_BLACKLIST = [
  "mail.google.com",
  "outlook.live.com",
  "outlook.office.com",
  "mail.qq.com",
  "mail.163.com",
  "mail.proton.me",
  "1password.com",
  "bitwarden.com",
  "accounts.google.com",
  "appleid.apple.com",
  "login.microsoftonline.com",
  "alipay.com",
  "paypal.com",
  "stripe.com",
];

export const DEFAULT_SETTINGS = {
  autoEnabled: true,
  pausedUntil: 0,
  dwellSeconds: 10,
  pageCooldownMinutes: 15,
  globalMinIntervalSeconds: 30,
  autoSilent: true,
  manualSilent: false,
  prefix: "我正在浏览 ",
  maxTitleLength: 80,
  blockSearchEngines: true,
  blacklist: [...DEFAULT_BLACKLIST],
};

/**
 * Normalize a domain or pasted URL into a lowercase hostname without leading www. or *..
 */
export function normalizeHostEntry(raw) {
  if (typeof raw !== "string") {
    return "";
  }
  let text = raw.trim().toLowerCase();
  if (!text || /\s/.test(text)) {
    return "";
  }
  if (text.includes("://")) {
    try {
      text = new URL(text).hostname.toLowerCase();
    } catch {
      return "";
    }
  } else {
    text = text.replace(/^\*\./, "");
    const slashIdx = text.indexOf("/");
    if (slashIdx >= 0) {
      text = text.slice(0, slashIdx);
    }
    const colonIdx = text.indexOf(":");
    if (colonIdx >= 0 && !text.startsWith("[")) {
      text = text.slice(0, colonIdx);
    }
  }
  text = text.replace(/^\*\./, "").replace(/^www\./, "").replace(/\.+$/, "");
  if (!text || /[^a-z0-9.\-:\[\]]/.test(text)) {
    return "";
  }
  return text;
}

export function normalizeBlacklist(list) {
  if (!Array.isArray(list)) {
    return [...DEFAULT_BLACKLIST];
  }
  const seen = new Set();
  const out = [];
  for (const item of list) {
    const norm = normalizeHostEntry(item);
    if (norm && !seen.has(norm)) {
      seen.add(norm);
      out.push(norm);
    }
  }
  return out;
}

function clampInt(val, fallback, min, max) {
  const num = Number(val);
  if (!Number.isFinite(num)) {
    return fallback;
  }
  return Math.min(max, Math.max(min, Math.round(num)));
}

export function normalizeSettings(raw) {
  const src = raw && typeof raw === "object" ? raw : {};
  const prefix = typeof src.prefix === "string" && src.prefix.trim().length > 0
    ? src.prefix
    : DEFAULT_SETTINGS.prefix;
  const pausedUntil = Number.isFinite(Number(src.pausedUntil)) && Number(src.pausedUntil) > 0
    ? Math.floor(Number(src.pausedUntil))
    : 0;

  return {
    autoEnabled: typeof src.autoEnabled === "boolean" ? src.autoEnabled : DEFAULT_SETTINGS.autoEnabled,
    pausedUntil,
    dwellSeconds: clampInt(src.dwellSeconds, DEFAULT_SETTINGS.dwellSeconds, 3, 120),
    pageCooldownMinutes: clampInt(src.pageCooldownMinutes, DEFAULT_SETTINGS.pageCooldownMinutes, 1, 1440),
    globalMinIntervalSeconds: clampInt(src.globalMinIntervalSeconds, DEFAULT_SETTINGS.globalMinIntervalSeconds, 5, 600),
    autoSilent: typeof src.autoSilent === "boolean" ? src.autoSilent : DEFAULT_SETTINGS.autoSilent,
    manualSilent: typeof src.manualSilent === "boolean" ? src.manualSilent : DEFAULT_SETTINGS.manualSilent,
    prefix,
    maxTitleLength: clampInt(src.maxTitleLength, DEFAULT_SETTINGS.maxTitleLength, 20, 200),
    blockSearchEngines: typeof src.blockSearchEngines === "boolean"
      ? src.blockSearchEngines
      : DEFAULT_SETTINGS.blockSearchEngines,
    blacklist: src.blacklist === undefined ? [...DEFAULT_BLACKLIST] : normalizeBlacklist(src.blacklist),
  };
}
