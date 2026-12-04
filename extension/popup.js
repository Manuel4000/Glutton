const DEFAULTS = { enabled: true, port: 7171, token: "", minMB: 1 };
const $ = (id) => document.getElementById(id);

chrome.storage.local.get(Object.keys(DEFAULTS)).then((s) => {
  const c = Object.assign({}, DEFAULTS, s);
  $("enabled").checked = c.enabled;
  $("token").value = c.token;
  $("port").value = c.port;
  $("minMB").value = c.minMB;
});

$("enabled").addEventListener("change", () => chrome.storage.local.set({ enabled: $("enabled").checked }));

$("save").addEventListener("click", async () => {
  await chrome.storage.local.set({
    enabled: $("enabled").checked,
    token: $("token").value.trim(),
    port: +$("port").value || 7171,
    minMB: Math.max(0, +$("minMB").value || 0),
  });
  const st = $("status");
  st.className = "";
  st.textContent = "Testing…";
  chrome.runtime.sendMessage({ type: "test" }, (r) => {
    if (r && r.ok) { st.className = "ok"; st.textContent = "Connected. Downloads will open in Glutton."; }
    else if (r && r.status === 401) { st.className = "bad"; st.textContent = "Glutton rejected the key. Copy it again from Settings."; }
    else { st.className = "bad"; st.textContent = "Can’t reach Glutton. Start the app, then try again."; }
  });
});
