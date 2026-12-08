import { normalizeSettings } from "./config.js";

const SENSITIVE_PATH_SEGMENTS = new Set([
  "login",
  "signin",
  "sign-in",
  "logout",
  "oauth",
  "oauth2",
  "authorize",
  "auth",
  "sso",
  "2fa",
  "mfa",
  "otp",
  "checkout",
  "payment",
  "pay",
  "billing",
  "reset-password",
  "forgot-password",
]);

const PLACEHOLDER_TITLES = new Set([
  "new tab",
  "新标签页",
  "untitled",
  "loading",
  "loading...",
  "loading…",
  "正在加载",
  "正在加载...",
  "正在加载…",
  "just a moment...",
  "attention required!",
]);

export function stripWWW(hostname) {
  return String(hostname || "")
    .trim()
    .toLowerCase()
    .replace(/^www\./, "");
}

function unbracketIPv6(hostname) {
  const lower = String(hostname || "").trim().toLowerCase();
  if (lower.startsWith("[") && lower.endsWith("]")) {
    return lower.slice(1, -1);
  }
  return lower;
}

export function isPrivateOrLocalHost(hostname) {
  const host = unbracketIPv6(hostname);
  if (!host) {
    return true;
  }
  if (host === "localhost" || host.endsWith(".localhost") || host.endsWith(".local")) {
    return true;
  }

  // IPv6 loopback / ULA (fc00::/7) / link-local (fe80::/10)
  if (host.includes(":")) {
    if (host === "::1" || host === "::" || host === "0:0:0:0:0:0:0:1") {
      return true;
    }
    if (/^(fc|fd)[0-9a-f]{2}:/i.test(host) || /^fe[89ab][0-9a-f]:/i.test(host)) {
      return true;
    }
    return false;
  }

  // IPv4 private / loopback / link-local
  const parts = host.split(".");
  if (parts.length === 4 && parts.every((p) => /^\d+$/.test(p))) {
    const nums = parts.map((p) => Number(p));
    if (nums.some((n) => n < 0 || n > 255)) {
      return false;
    }
    const [a, b] = nums;
    if (a === 127 || a === 10 || a === 0) {
      return true;
    }
    if (a === 192 && b === 168) {
      return true;
    }
    if (a === 172 && b >= 16 && b <= 31) {
      return true;
    }
    if (a === 169 && b === 254) {
      return true;
    }
  }
  return false;
}

export function isSensitivePath(pathname) {
  const segments = String(pathname || "")
    .toLowerCase()
    .split("/")
    .filter(Boolean);
  return segments.some((seg) => SENSITIVE_PATH_SEGMENTS.has(seg));
}

export function isSearchEngineResultPage(urlObj) {
  const host = stripWWW(urlObj.hostname);
  const path = urlObj.pathname.toLowerCase();
  const params = urlObj.searchParams;

  if ((host === "google.com" || host.startsWith("google.") || host.includes(".google.")) && path === "/search") {
    return true;
  }
  if ((host === "bing.com" || host.endsWith(".bing.com")) && path === "/search") {
    return true;
  }
  if (host === "baidu.com" && (path === "/s" || path === "/baidu")) {
    return true;
  }
  if (host === "duckduckgo.com" && path === "/" && params.has("q")) {
    return true;
  }
  if (host === "sogou.com" && path === "/web") {
    return true;
  }
  if (host === "so.com" && path === "/s") {
    return true;
  }
  if ((host === "yandex.com" || host.startsWith("yandex.")) && path.startsWith("/search")) {
    return true;
  }
  if (host === "perplexity.ai" && path.startsWith("/search")) {
    return true;
  }
  if (host === "search.yahoo.com" && path.startsWith("/search")) {
    return true;
  }
  return false;
}

export function isHostBlacklisted(hostname, blacklist) {
  const host = stripWWW(hostname);
  if (!host || !Array.isArray(blacklist)) {
    return false;
  }
  for (const rawEntry of blacklist) {
    const entry = stripWWW(rawEntry);
    if (!entry) {
      continue;
    }
    if (host === entry || host.endsWith("." + entry)) {
      return true;
    }
  }
  return false;
}

export function buildPageKey(urlObj) {
  const host = stripWWW(urlObj.hostname);
  let path = urlObj.pathname || "/";
  if (path.length > 1) {
    path = path.replace(/\/+$/, "");
    if (!path) {
      path = "/";
    }
  }

  let extra = "";
  if (host === "youtube.com" && path === "/watch") {
    const v = urlObj.searchParams.get("v");
    if (v) {
      extra = `?v=${v}`;
    }
  } else if (host === "news.ycombinator.com" && path === "/item") {
    const id = urlObj.searchParams.get("id");
    if (id) {
      extra = `?id=${id}`;
    }
  } else if (host === "bilibili.com" && path.startsWith("/video/")) {
    const p = urlObj.searchParams.get("p");
    if (p) {
      extra = `?p=${p}`;
    }
  }
  return `${host}${path}${extra}`;
}

export function cleanTitle(rawTitle, displayHost, maxLen = 80) {
  if (typeof rawTitle !== "string") {
    return null;
  }
  let text = rawTitle.replace(/\s+/g, " ").trim();
  if (!text) {
    return null;
  }

  // Strip repeated leading unread counters such as "(3) ", "[12] ", "• "
  for (let i = 0; i < 3; i += 1) {
    const next = text
      .replace(/^\(\d+\+?\)\s+/, "")
      .replace(/^\[\d+\+?\]\s+/, "")
      .replace(/^[•●·]\s+/, "")
      .trim();
    if (next === text) {
      break;
    }
    text = next;
  }

  if (!text) {
    return null;
  }
  const lower = text.toLowerCase();
  if (PLACEHOLDER_TITLES.has(lower)) {
    return null;
  }
  if (/^https?:\/\//i.test(text)) {
    return null;
  }
  const normalizedHost = stripWWW(displayHost);
  if (normalizedHost && (lower === normalizedHost || lower === `www.${normalizedHost}`)) {
    return null;
  }

  const chars = Array.from(text);
  if (chars.length > maxLen) {
    return chars.slice(0, Math.max(1, maxLen - 1)).join("").trimEnd() + "…";
  }
  return text;
}

export function formatBrowseMessage(title, displayHost, prefix = "我正在浏览 ") {
  const safePrefix = typeof prefix === "string" ? prefix : "我正在浏览 ";
  return `${safePrefix}${title} (${displayHost})`;
}

export function buildIdempotencyKey(mode, pageKey, bucketMs) {
  // 64-bit FNV-1a produces compact ASCII keys well under dltg's 128-char limit.
  let hash = 0xcbf29ce484222325n;
  const prime = 0x100000001b3n;
  const mask = 0xffffffffffffffffn;
  const encoder = new TextEncoder();
  for (const byte of encoder.encode(String(pageKey || ""))) {
    hash ^= BigInt(byte);
    hash = (hash * prime) & mask;
  }
  const hex = hash.toString(16).padStart(16, "0");
  return `chrome-${mode}-${hex}-${bucketMs}`;
}

export function evaluatePage(rawUrl, rawTitle, rawSettings, options = {}) {
  const mode = options.mode === "manual" ? "manual" : "auto";
  const settings = normalizeSettings(rawSettings);

  let urlObj;
  try {
    urlObj = new URL(String(rawUrl || ""));
  } catch {
    return { ok: false, reason: "invalid_url", detail: "无效的网页地址" };
  }

  if (urlObj.protocol !== "http:" && urlObj.protocol !== "https:") {
    return {
      ok: false,
      reason: "unsupported_protocol",
      detail: `不支持协议 ${urlObj.protocol}`,
    };
  }

  const displayHost = stripWWW(urlObj.hostname);
  const pageKey = buildPageKey(urlObj);

  if (mode === "manual") {
    const title = cleanTitle(rawTitle, displayHost, settings.maxTitleLength) || displayHost;
    return {
      ok: true,
      displayHost,
      pageKey,
      title,
      text: formatBrowseMessage(title, displayHost, settings.prefix),
    };
  }

  if (isPrivateOrLocalHost(urlObj.hostname)) {
    return {
      ok: false,
      reason: "private_host",
      detail: "本地或内网地址不自动上报",
      displayHost,
      pageKey,
    };
  }

  if (isSensitivePath(urlObj.pathname)) {
    return {
      ok: false,
      reason: "sensitive_path",
      detail: "登录/支付等敏感路径不自动上报",
      displayHost,
      pageKey,
    };
  }

  if (settings.blockSearchEngines && isSearchEngineResultPage(urlObj)) {
    return {
      ok: false,
      reason: "search_engine",
      detail: "搜索引擎结果页不自动上报",
      displayHost,
      pageKey,
    };
  }

  if (isHostBlacklisted(urlObj.hostname, settings.blacklist)) {
    return {
      ok: false,
      reason: "blacklisted",
      detail: `${displayHost} 在黑名单中`,
      displayHost,
      pageKey,
    };
  }

  const title = cleanTitle(rawTitle, displayHost, settings.maxTitleLength);
  if (!title) {
    return {
      ok: false,
      reason: "empty_or_placeholder_title",
      detail: "页面标题为空或尚未加载完成",
      displayHost,
      pageKey,
    };
  }

  return {
    ok: true,
    displayHost,
    pageKey,
    title,
    text: formatBrowseMessage(title, displayHost, settings.prefix),
  };
}
