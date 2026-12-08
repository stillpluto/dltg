import {
  DEFAULT_BLACKLIST,
  DEFAULT_SETTINGS,
  normalizeBlacklist,
  normalizeSettings,
} from "./src/config.js";
import { cleanTitle, formatBrowseMessage } from "./src/filter.js";

const form = document.getElementById("settingsForm");
const testConnBtn = document.getElementById("testConnBtn");
const connStatus = document.getElementById("connStatus");
const autoEnabled = document.getElementById("autoEnabled");
const autoSilent = document.getElementById("autoSilent");
const manualSilent = document.getElementById("manualSilent");
const blockSearchEngines = document.getElementById("blockSearchEngines");
const dwellSeconds = document.getElementById("dwellSeconds");
const pageCooldownMinutes = document.getElementById("pageCooldownMinutes");
const globalMinIntervalSeconds = document.getElementById("globalMinIntervalSeconds");
const prefix = document.getElementById("prefix");
const maxTitleLength = document.getElementById("maxTitleLength");
const formatPreview = document.getElementById("formatPreview");
const blacklistText = document.getElementById("blacklistText");
const resetBlacklistBtn = document.getElementById("resetBlacklistBtn");
const saveMsg = document.getElementById("saveMsg");

function updatePreview() {
  const sample = "antigravity / dltg: 本机常驻 Telegram 个人账号消息代理";
  const maxLen = Number(maxTitleLength.value) || DEFAULT_SETTINGS.maxTitleLength;
  const cleaned = cleanTitle(sample, "github.com", maxLen) || sample;
  formatPreview.textContent = formatBrowseMessage(cleaned, "github.com", prefix.value || DEFAULT_SETTINGS.prefix);
}

function fillForm(rawSettings) {
  const s = normalizeSettings(rawSettings);
  autoEnabled.checked = s.autoEnabled;
  autoSilent.checked = s.autoSilent;
  manualSilent.checked = s.manualSilent;
  blockSearchEngines.checked = s.blockSearchEngines;
  dwellSeconds.value = String(s.dwellSeconds);
  pageCooldownMinutes.value = String(s.pageCooldownMinutes);
  globalMinIntervalSeconds.value = String(s.globalMinIntervalSeconds);
  prefix.value = s.prefix;
  maxTitleLength.value = String(s.maxTitleLength);
  blacklistText.value = s.blacklist.join("\n");
  updatePreview();
}

async function loadSettings() {
  const res = await chrome.storage.local.get("settings");
  fillForm(res.settings || DEFAULT_SETTINGS);
}

async function testConnection() {
  connStatus.className = "banner hidden";
  testConnBtn.disabled = true;
  const resp = await chrome.runtime.sendMessage({ type: "check_status" });
  testConnBtn.disabled = false;

  if (resp?.ok) {
    const target = resp.status?.target;
    const targetStr = target?.display_name
      ? `${target.display_name}${target.username ? ` (@${target.username})` : ""}`
      : `user_id=${target?.user_id || "?"}`;
    connStatus.textContent = `连接成功：MTProto=${resp.status?.mtproto_connected}，锁定目标=${targetStr}`;
    connStatus.className = "banner ok";
  } else {
    connStatus.textContent = `连接失败：${resp?.error?.message || "未知错误"}`;
    connStatus.className = "banner err";
  }
}

prefix.addEventListener("input", updatePreview);
maxTitleLength.addEventListener("input", updatePreview);
testConnBtn.addEventListener("click", () => {
  void testConnection();
});

resetBlacklistBtn.addEventListener("click", () => {
  blacklistText.value = DEFAULT_BLACKLIST.join("\n");
  saveMsg.textContent = "已填入默认黑名单，点击“保存设置”生效";
});

form.addEventListener("submit", async (e) => {
  e.preventDefault();
  const existing = (await chrome.storage.local.get("settings")).settings || DEFAULT_SETTINGS;
  const lines = blacklistText.value.split(/\r?\n/).map((s) => s.trim()).filter(Boolean);
  const next = normalizeSettings({
    ...existing,
    autoEnabled: autoEnabled.checked,
    autoSilent: autoSilent.checked,
    manualSilent: manualSilent.checked,
    blockSearchEngines: blockSearchEngines.checked,
    dwellSeconds: Number(dwellSeconds.value),
    pageCooldownMinutes: Number(pageCooldownMinutes.value),
    globalMinIntervalSeconds: Number(globalMinIntervalSeconds.value),
    prefix: prefix.value,
    maxTitleLength: Number(maxTitleLength.value),
    blacklist: normalizeBlacklist(lines),
  });

  await chrome.storage.local.set({ settings: next });
  fillForm(next);
  await chrome.runtime.sendMessage({ type: "settings_updated" });
  saveMsg.textContent = "设置已保存";
  setTimeout(() => {
    if (saveMsg.textContent === "设置已保存") {
      saveMsg.textContent = "";
    }
  }, 2500);
});

void loadSettings();
