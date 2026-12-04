// Glutton browser extension: hands downloads to the local Glutton app.
const DEFAULTS = { enabled: true, port: 7171, token: "", minMB: 1 };

async function cfg() {
  return Object.assign({}, DEFAULTS, await chrome.storage.local.get(Object.keys(DEFAULTS)));
}

async function cookieHeader(url) {
  try {
    const list = await chrome.cookies.getAll({ url });
    return list.map((c) => `${c.name}=${c.value}`).join("; ");
  } catch (e) {
    return "";
  }
}

async function sendToGlutton(url, referrer, filename) {
  const c = await cfg();
  if (!c.token) throw new Error("Set your Glutton key in the extension popup");
  const headers = {};
  const cookie = await cookieHeader(url);
  if (cookie) headers["Cookie"] = cookie;
  if (referrer) headers["Referer"] = referrer;
  headers["User-Agent"] = navigator.userAgent;
  const body = { urls: [url], headers };
  if (filename) body.filename = filename.split(/[\\/]/).pop();
  const r = await fetch(`http://127.0.0.1:${c.port}/api/downloads`, {
    method: "POST",
    headers: { "Content-Type": "application/json", "X-Glutton-Token": c.token },
    body: JSON.stringify(body),
  });
  if (!r.ok) throw new Error(`Glutton answered ${r.status}`);
  return r.json();
}

function badge(text, color) {
  chrome.action.setBadgeText({ text });
  chrome.action.setBadgeBackgroundColor({ color });
  setTimeout(() => chrome.action.setBadgeText({ text: "" }), 2500);
}

// Intercept browser downloads: pause first, hand over, then cancel only if Glutton accepted.
chrome.downloads.onCreated.addListener(async (item) => {
  const c = await cfg();
  if (!c.enabled || !/^https?:/i.test(item.url)) return;
  // Never intercept Glutton's own pages.
  const own = new RegExp(`^https?://(127\\.0\\.0\\.1|localhost):${c.port}/`, "i");
  if (own.test(item.url)) return;
  const size = item.totalBytes > 0 ? item.totalBytes : item.fileSize;
  if (size > 0 && size < c.minMB * 1048576) return;
  try { await chrome.downloads.pause(item.id); } catch (e) {}
  try {
    await sendToGlutton(item.finalUrl || item.url, item.referrer, item.filename);
    await chrome.downloads.cancel(item.id);
    await chrome.downloads.erase({ id: item.id });
    badge("✓", "#2E46D8");
  } catch (e) {
    // Glutton not running or rejected it: let the browser carry on.
    try { await chrome.downloads.resume(item.id); } catch (x) {}
    badge("!", "#B4480F");
  }
});

chrome.runtime.onInstalled.addListener(() => {
  chrome.contextMenus.create({ id: "glutton-link", title: "Download with Glutton", contexts: ["link", "video", "audio", "image"] });
});

chrome.contextMenus.onClicked.addListener(async (info, tab) => {
  const url = info.linkUrl || info.srcUrl;
  if (!url) return;
  try {
    await sendToGlutton(url, tab && tab.url);
    badge("✓", "#2E46D8");
  } catch (e) {
    badge("!", "#B4480F");
  }
});

chrome.runtime.onMessage.addListener((msg, _sender, reply) => {
  if (msg && msg.type === "test") {
    cfg().then(async (c) => {
      try {
        const r = await fetch(`http://127.0.0.1:${c.port}/api/settings`, { headers: { "X-Glutton-Token": c.token } });
        reply({ ok: r.ok, status: r.status });
      } catch (e) {
        reply({ ok: false, error: String(e) });
      }
    });
    return true;
  }
});
