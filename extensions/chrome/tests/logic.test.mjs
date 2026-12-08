import test from "node:test";
import assert from "node:assert/strict";
import { DEFAULT_BLACKLIST, DEFAULT_SETTINGS, normalizeBlacklist, normalizeHostEntry, normalizeSettings } from "../src/config.js";
import {
  buildIdempotencyKey,
  buildPageKey,
  cleanTitle,
  evaluatePage,
  formatBrowseMessage,
  isHostBlacklisted,
  isPrivateOrLocalHost,
  isSearchEngineResultPage,
  isSensitivePath,
} from "../src/filter.js";
import {
  DEFAULT_RUNTIME_STATE,
  evaluateAutoSend,
  recordSendFailure,
  recordSendSuccess,
} from "../src/scheduler.js";

test("config normalization extracts hostnames and deduplicates blacklist", () => {
  assert.equal(normalizeHostEntry("https://Mail.Google.com/mail/u/0/#inbox"), "mail.google.com");
  assert.equal(normalizeHostEntry("*.www.Example.COM:8443/path"), "example.com");
  assert.equal(normalizeHostEntry("bad host with space"), "");

  const bl = normalizeBlacklist([
    "https://mail.google.com/mail",
    "mail.google.com",
    "www.alipay.com",
    "",
  ]);
  assert.deepEqual(bl, ["mail.google.com", "alipay.com"]);

  const settings = normalizeSettings({ dwellSeconds: 999, prefix: "   " });
  assert.equal(settings.dwellSeconds, 120);
  assert.equal(settings.prefix, DEFAULT_SETTINGS.prefix);
  assert.deepEqual(settings.blacklist, DEFAULT_BLACKLIST);
});

test("filter blocks private hosts, sensitive paths, search engines, and blacklisted subdomains", () => {
  assert.equal(isPrivateOrLocalHost("localhost"), true);
  assert.equal(isPrivateOrLocalHost("127.0.0.1"), true);
  assert.equal(isPrivateOrLocalHost("192.168.1.10"), true);
  assert.equal(isPrivateOrLocalHost("172.20.0.5"), true);
  assert.equal(isPrivateOrLocalHost("[::1]"), true);
  assert.equal(isPrivateOrLocalHost("github.com"), false);

  assert.equal(isSensitivePath("/oauth/authorize"), true);
  assert.equal(isSensitivePath("/user/login"), true);
  assert.equal(isSensitivePath("/repo/dltg"), false);

  assert.equal(isSearchEngineResultPage(new URL("https://www.google.com/search?q=secret")), true);
  assert.equal(isSearchEngineResultPage(new URL("https://www.baidu.com/s?wd=secret")), true);
  assert.equal(isSearchEngineResultPage(new URL("https://duckduckgo.com/?q=secret")), true);
  assert.equal(isSearchEngineResultPage(new URL("https://duckduckgo.com/")), false);

  assert.equal(isHostBlacklisted("sub.mail.google.com", DEFAULT_BLACKLIST), true);
  assert.equal(isHostBlacklisted("notalipay.com", DEFAULT_BLACKLIST), false);
});

test("buildPageKey preserves only safe content identifiers and strips query secrets", () => {
  assert.equal(
    buildPageKey(new URL("https://www.youtube.com/watch?v=dQw4w9WgXcQ&token=secret")),
    "youtube.com/watch?v=dQw4w9WgXcQ",
  );
  assert.equal(
    buildPageKey(new URL("https://www.bilibili.com/video/BV1xx411c7mD/?p=2&spm_id=xyz")),
    "bilibili.com/video/BV1xx411c7mD?p=2",
  );
  assert.equal(
    buildPageKey(new URL("https://github.com/pluto/dltg/?tab=readme#install")),
    "github.com/pluto/dltg",
  );
});

test("cleanTitle strips unread counts, rejects placeholders, and truncates long titles", () => {
  assert.equal(cleanTitle("(12) [3] •   GitHub - dltg\n", "github.com", 80), "GitHub - dltg");
  assert.equal(cleanTitle("Loading...", "github.com", 80), null);
  assert.equal(cleanTitle("https://github.com/pluto/dltg", "github.com", 80), null);
  assert.equal(cleanTitle("github.com", "github.com", 80), null);

  const long = "A".repeat(90);
  const cleaned = cleanTitle(long, "example.com", 20);
  assert.equal(Array.from(cleaned).length, 20);
  assert.ok(cleaned.endsWith("…"));

  assert.equal(formatBrowseMessage("Go 语言", "go.dev"), "我正在浏览 Go 语言 (go.dev)");
});

test("evaluatePage enforces strict auto rules and permissive manual mode", () => {
  const autoBlocked = evaluatePage("https://mail.google.com/mail/u/0/#inbox", "Inbox", DEFAULT_SETTINGS, { mode: "auto" });
  assert.equal(autoBlocked.ok, false);
  assert.equal(autoBlocked.reason, "blacklisted");

  const chromeInternal = evaluatePage("chrome://extensions", "Extensions", DEFAULT_SETTINGS, { mode: "auto" });
  assert.equal(chromeInternal.ok, false);
  assert.equal(chromeInternal.reason, "unsupported_protocol");

  const manualAllowed = evaluatePage("https://mail.google.com/mail/u/0/#inbox", "", DEFAULT_SETTINGS, { mode: "manual" });
  assert.equal(manualAllowed.ok, true);
  assert.equal(manualAllowed.text, "我正在浏览 mail.google.com (mail.google.com)");

  const key = buildIdempotencyKey("auto", "github.com/pluto/dltg", 100);
  assert.ok(key.length < 64);
  assert.match(key, /^chrome-auto-[0-9a-f]{16}-100$/);
});

test("scheduler implements page-level cooldown, global interval, pause, incognito, idle, and failure backoff", () => {
  const settings = normalizeSettings({
    pageCooldownMinutes: 15,
    globalMinIntervalSeconds: 30,
  });
  let state = { ...DEFAULT_RUNTIME_STATE };
  const t0 = 1_700_000_000_000;

  // 1. First page passes
  const d1 = evaluateAutoSend(
    { url: "https://www.bilibili.com/video/BV1abc", title: "视频 A", incognito: false, idleState: "active" },
    settings,
    state,
    t0,
  );
  assert.equal(d1.action, "send");
  assert.equal(d1.text, "我正在浏览 视频 A (bilibili.com)");

  state = recordSendSuccess(state, d1, t0, settings.pageCooldownMinutes);

  // 2. Staying on same page skips as same_as_last_sent even after 20 minutes
  const dSame = evaluateAutoSend(
    { url: "https://www.bilibili.com/video/BV1abc", title: "视频 A", incognito: false, idleState: "active" },
    settings,
    state,
    t0 + 20 * 60_000,
  );
  assert.equal(dSame.action, "skip");
  assert.equal(dSame.reason, "same_as_last_sent");

  // 3. Different page within 30s global interval skips with global_rate_limit
  const dTooSoon = evaluateAutoSend(
    { url: "https://www.bilibili.com/video/BV2xyz", title: "视频 B", incognito: false, idleState: "active" },
    settings,
    state,
    t0 + 10_000,
  );
  assert.equal(dTooSoon.action, "skip");
  assert.equal(dTooSoon.reason, "global_rate_limit");

  // 4. Different page on same site after 35s succeeds (Strategy B: page-level)
  const d2 = evaluateAutoSend(
    { url: "https://www.bilibili.com/video/BV2xyz", title: "视频 B", incognito: false, idleState: "active" },
    settings,
    state,
    t0 + 35_000,
  );
  assert.equal(d2.action, "send");
  state = recordSendSuccess(state, d2, t0 + 35_000, settings.pageCooldownMinutes);

  // 5. Returning to video A within 15 minutes skips as page_cooldown
  const dCooldown = evaluateAutoSend(
    { url: "https://www.bilibili.com/video/BV1abc", title: "视频 A", incognito: false, idleState: "active" },
    settings,
    state,
    t0 + 5 * 60_000,
  );
  assert.equal(dCooldown.action, "skip");
  assert.equal(dCooldown.reason, "page_cooldown");

  // 6. Returning to video A after 16 minutes succeeds
  const dRevisit = evaluateAutoSend(
    { url: "https://www.bilibili.com/video/BV1abc", title: "视频 A", incognito: false, idleState: "active" },
    settings,
    state,
    t0 + 16 * 60_000,
  );
  assert.equal(dRevisit.action, "send");

  // 7. Incognito, idle, paused, and RATE_LIMITED backoff all skip
  assert.equal(
    evaluateAutoSend(
      { url: "https://github.com/golang/go", title: "Go", incognito: true, idleState: "active" },
      settings,
      state,
      t0 + 16 * 60_000,
    ).reason,
    "incognito",
  );
  assert.equal(
    evaluateAutoSend(
      { url: "https://github.com/golang/go", title: "Go", incognito: false, idleState: "locked" },
      settings,
      state,
      t0 + 16 * 60_000,
    ).reason,
    "idle",
  );
  assert.equal(
    evaluateAutoSend(
      { url: "https://github.com/golang/go", title: "Go", incognito: false, idleState: "active" },
      { ...settings, pausedUntil: t0 + 20 * 60_000 },
      state,
      t0 + 16 * 60_000,
    ).reason,
    "paused",
  );

  // 8. Failure does not pollute pageCooldowns, and RATE_LIMITED activates backoff
  const failedState = recordSendFailure(
    state,
    dRevisit,
    { code: "RATE_LIMITED", message: "flood wait", retryAfterSeconds: 45 },
    t0 + 16 * 60_000,
  );
  assert.equal(
    evaluateAutoSend(
      { url: "https://github.com/golang/go", title: "Go", incognito: false, idleState: "active" },
      settings,
      failedState,
      t0 + 16 * 60_000 + 10_000,
    ).reason,
    "rate_limit_backoff",
  );
});

test("scheduler handles placeholder-to-real title transition and clears lastError on recovery", () => {
  const settings = normalizeSettings();
  const state = { ...DEFAULT_RUNTIME_STATE };
  const t0 = 1_700_000_000_000;

  const loadingDecision = evaluateAutoSend(
    { url: "https://news.ycombinator.com/item?id=42", title: "Loading...", incognito: false, idleState: "active" },
    settings,
    state,
    t0,
  );
  assert.equal(loadingDecision.action, "skip");
  assert.equal(loadingDecision.reason, "empty_or_placeholder_title");

  const readyDecision = evaluateAutoSend(
    { url: "https://news.ycombinator.com/item?id=42", title: "Show HN: dltg", incognito: false, idleState: "active" },
    settings,
    state,
    t0 + 2_000,
  );
  assert.equal(readyDecision.action, "send");
  assert.equal(readyDecision.text, "我正在浏览 Show HN: dltg (news.ycombinator.com)");

  const errState = recordSendFailure(
    state,
    readyDecision,
    { code: "DAEMON_UNREACHABLE", message: "offline" },
    t0 + 3_000,
  );
  assert.equal(errState.lastError.code, "DAEMON_UNREACHABLE");
  assert.equal(errState.pageCooldowns[readyDecision.pageKey], undefined);

  const recovered = recordSendSuccess(errState, readyDecision, t0 + 5_000, settings.pageCooldownMinutes);
  assert.equal(recovered.lastError, null);
  assert.equal(recovered.recentHistory[0].ok, true);
});
