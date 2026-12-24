"use strict";
const $ = (id) => document.getElementById(id);

// ---- HTML safety ----------------------------------------------------------
// Everything that reaches the page from an app, a device or a run (tweak
// names and values, log lines, state, verify prompts, file paths) is text
// somebody else wrote. The only way this file turns a string into markup is
// setHTML(el, html`...`), and html escapes every ${value} unless it is
// itself the result of html`...` or raw(). dashboard_xss_test.go fails the
// build on any other write to innerHTML, and the page's Content-Security-
// Policy refuses inline script, so a slip here still cannot run code.
const RAW = Symbol("raw html");
function esc(s) {
  return String(s).replace(/[&<>"']/g, c => ({"&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;"}[c]));
}
function raw(s) { return {[RAW]: String(s)}; }
function htmlPart(v) {
  if (v === null || v === undefined || v === false) return "";
  if (Array.isArray(v)) return v.map(htmlPart).join("");
  if (typeof v === "object" && v[RAW] !== undefined) return v[RAW];
  return esc(v);
}
function html(strings, ...vals) {
  let out = strings[0];
  for (let i = 0; i < vals.length; i++) out += htmlPart(vals[i]) + strings[i + 1];
  return raw(out);
}
function setHTML(el, h) {
  if (typeof h !== "object" || h === null || h[RAW] === undefined) throw new Error("setHTML wants html`...`");
  el.innerHTML = h[RAW];
}
// An image URL the page may show: an image data URI the dashboard built or a
// verify run saved. Anything else (a script or remote URL an app made up)
// becomes an empty image.
const IMG_URI = /^data:image\/(png|jpe?g|webp|gif);base64,[A-Za-z0-9+\/=]*$/;
function safeImg(u) { return typeof u === "string" && IMG_URI.test(u) ? u : ""; }

// What unlocks the owner's actions is a session: a token of this page's own,
// kept in this origin's localStorage, where only the daemon's own pages can
// read it. The page never holds the owner's credential. It gets a session
// for a passkey, or for the code `spyder dashboard` opens it with
// (#ticket=...). The code works once, for a minute, so it does not matter
// that the browser's history keeps the address. Without a session the
// dashboard's reads still work.
const AUTH_KEY = "spyder-session";
const PASSKEY_KEY = "spyder-passkey"; // the id of the passkey this browser has
const LOCK_KEY = "spyder-locked"; // written by Lock, so that other tabs lock too
const AUTH_HEADER = "X-Spyder-Local-Auth";
// Older versions kept the credential itself here.
try { localStorage.removeItem("spyder-local-auth"); } catch (e) {}
// Owner calls wait for a code that is being swapped for a session.
let redeeming = null;
function takeTicketFromFragment() {
  const parts = location.hash.slice(1).split("&");
  const rest = parts.filter(p => !/^(auth|ticket)=/.test(p));
  if (rest.length === parts.length) return;
  history.replaceState(null, "", location.pathname + location.search + (rest.length ? "#" + rest.join("&") : ""));
  const ticket = parts.find(p => /^ticket=[0-9a-f]{64}$/.test(p));
  if (ticket) redeeming = redeem(ticket.slice("ticket=".length));
}
async function redeem(ticket) {
  try {
    const {session} = await authPost("/auth/redeem", {ticket});
    const old = storedAuth();
    localStorage.setItem(AUTH_KEY, session);
    // The session this one replaces is nobody's now: end it, rather than
    // leave it good for a month.
    if (old) fetch("/auth/lock", {method: "POST", keepalive: true, headers: ownerHeaders({}, old)}).catch(() => {});
  } catch (e) {
    // A tab that was unlocked before stays so.
    if (!storedAuth()) {
      $("authbar").classList.remove("hidden");
      authFailed("Not unlocked: " + sentence(e.message));
      loadPasskeys();
      restartVerifyWS();
      return;
    }
  } finally { redeeming = null; }
  unlocked();
}
takeTicketFromFragment();
// A session arrived after the page was built: what was refused without
// it can be asked for again.
function onUnlock() {
  $("authbar").classList.add("hidden");
  verifyLinkedMisses.clear();
  restartVerifyWS();
}
// Registered before the tab router's own hashchange listener, so a
// fragment that arrives in an open page is taken before the router reads it.
window.addEventListener("hashchange", takeTicketFromFragment);
function storedAuth() {
  let cred = null;
  try { cred = localStorage.getItem(AUTH_KEY); } catch (e) {}
  return /^[0-9a-f]{64}$/.test(cred || "") ? cred : null;
}
function ownerHeaders(h, cred = storedAuth()) {
  if (cred) h[AUTH_HEADER] = cred;
  return h;
}
// The daemon refuses a call for want of the credential with HTTP 403 and
// {"error":"owner_credential_required"}. That status is the only thing that
// says so: an app, a device or a log line can write the same words into text
// the page shows, and the browser cannot tell a refused connection from a
// daemon that is down, so neither may take the credential out of storage.
async function isOwnerRefusal(res) {
  if (res.status !== 403) return false;
  try { return (await res.clone().json()).error === "owner_credential_required"; } catch (e) { return false; }
}
// Every owner request goes through ownerFetch, which holds a refusal against
// the credential that request carried. If another has been stored since (a
// second tab unlocked while this one waited), the refusal is out of date:
// ask once more with the new one. A refused call ran nothing, so asking again
// is safe. Once only: tabs holding different credentials can swap the stored
// one back and forth for as long as they are open.
async function ownerFetch(url, opts = {}) {
  const send = (cred) => fetch(url, {...opts, headers: ownerHeaders({...opts.headers}, cred)});
  await redeeming;
  let cred = storedAuth();
  let res = await send(cred);
  if (!(await isOwnerRefusal(res))) return res;
  const now = storedAuth();
  if (now && now !== cred) {
    cred = now;
    res = await send(cred);
    if (!(await isOwnerRefusal(res))) return res;
  }
  noteOwnerRefusal(cred);
  return res;
}
// A refusal for want of the credential shows the banner. The stored
// credential is dropped only if it is the one the daemon refused (the daemon
// made a new one); one stored since has not been tried.
function noteOwnerRefusal(refused) {
  try { if (storedAuth() === refused) localStorage.removeItem(AUTH_KEY); } catch (e) {}
  if ($("authbar").classList.contains("hidden")) loadPasskeys();
  $("authbar").classList.remove("hidden");
  // A table still waiting for its first answer will not get one.
  for (const td of document.querySelectorAll("td.loading")) { td.textContent = LOCKED; td.classList.remove("loading"); }
  renderAuth();
}
// What an owner control says in place while the tab is locked; the bar at
// the top carries the one thing to do.
const LOCKED = "Locked. See the bar at the top.";
$("auth-copy").onclick = async () => {
  try {
    await navigator.clipboard.writeText($("auth-cmd").textContent);
    $("auth-copy").textContent = "Copied";
  } catch (e) {
    getSelection().selectAllChildren($("auth-cmd"));
    $("auth-copy").textContent = "Press \u2318C";
  }
};
// Another tab of this dashboard was unlocked: this one can use what it
// stored, so it unlocks too without a reload.
// A tab that was locked starts again, so that nothing of the owner's stays
// on screen.
window.addEventListener("storage", (ev) => {
  if (ev.key === LOCK_KEY) location.reload();
  else if (ev.key === AUTH_KEY && storedAuth()) unlocked();
});
// Lock ends this browser's session, at the daemon and here. Review notes not
// yet sent go first, while there is still a session to send them with.
$("lock").onclick = async () => {
  $("lock").disabled = true;
  await sendPendingReviews();
  const cred = storedAuth();
  let failed = "";
  try {
    await authPost("/auth/lock", null, (url, opts) => fetch(url, {...opts, headers: ownerHeaders({}, cred)}));
  } catch (e) { failed = e.message; }
  try {
    localStorage.removeItem(AUTH_KEY);
    localStorage.setItem(LOCK_KEY, String(Date.now()));
  } catch (e) {}
  if (!failed) return location.reload();
  // With no daemon a reload would only show the browser's error page.
  $("lock").disabled = false;
  noteOwnerRefusal(cred);
  authFailed("Locked in this browser, but spyder did not confirm that it ended the session: " + sentence(failed));
};
function unlocked() {
  $("auth-msg").classList.add("hidden");
  onUnlock();
  loadPasskeys();
  showTab(curTab, true);
}

// ---- passkeys -------------------------------------------------------------
// A passkey of this browser's own unlocks a locked tab in one step. The page
// that `spyder dashboard` opens may add one, for ten minutes.
let passkeys = {available: false, reason: "", ids: [], canRegister: false};
const toB64 = (buf) => btoa(String.fromCharCode(...new Uint8Array(buf))).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
const fromB64 = (s) => Uint8Array.from(atob(s.replace(/-/g, "+").replace(/_/g, "/")), c => c.charCodeAt(0));
async function loadPasskeys() {
  await redeeming;
  const cred = storedAuth();
  let next = {available: false, reason: "", ids: [], canRegister: false};
  try {
    const st = await (await fetch("/auth/status", {cache: "no-store", headers: ownerHeaders({}, cred)})).json();
    const here = !!window.PublicKeyCredential && location.hostname === "localhost";
    next = {available: here && !!st.available, ids: st.ids || [], canRegister: !!st.can_register,
      reason: st.reason || (here ? "" : "this browser cannot use one here")};
  } catch (e) {}
  if (cred !== storedAuth()) return; // the call made for the new session answers
  passkeys = next;
  renderAuth();
}
// The id of the key this browser registered, while the daemon still has it.
function myPasskey() {
  let id = null;
  try { id = localStorage.getItem(PASSKEY_KEY); } catch (e) {}
  return passkeys.available && passkeys.ids.includes(id) ? id : null;
}
// Locked: the passkey button when this browser has a key, and the Terminal
// command always. Unlocked in a browser with no key: the offer to add one.
function renderAuth() {
  const mine = !!myPasskey();
  $("auth-passkey").classList.toggle("hidden", !mine);
  $("auth-how").textContent = mine ? "Or run this in Terminal:" : "This tab is locked. To unlock it, run this in Terminal:";
  $("auth-off").classList.toggle("hidden", !passkeys.reason);
  $("auth-off").textContent = passkeys.reason && "Passkeys are off: " + passkeys.reason + ".";
  const open = !!storedAuth();
  $("setupbar").classList.toggle("hidden", !(open && passkeys.available && passkeys.canRegister && !mine));
  $("keys-open").classList.toggle("hidden", !open);
  $("lock").classList.toggle("hidden", !open);
  if (!open) $("keysbar").classList.add("hidden");
}
function sentence(s) { return s.replace(/\.?$/, "."); }
function authFailed(what) {
  $("auth-msg").textContent = what;
  $("auth-msg").classList.remove("hidden");
}
async function authPost(path, body, post = fetch) {
  const res = await post(path, {method: "POST", cache: "no-store", body: body && JSON.stringify(body)});
  let out = {};
  try { out = await res.json(); } catch (e) {}
  if (res.status === 403 && out.error === "owner_credential_required") throw new Error(LOCKED);
  if (!res.ok) throw new Error(out.error || ("HTTP " + res.status));
  return out;
}
$("auth-unlock").onclick = async () => {
  $("auth-msg").classList.add("hidden");
  try {
    const {challenge} = await authPost("/auth/unlock/challenge");
    const got = await navigator.credentials.get({publicKey: {
      challenge: fromB64(challenge), rpId: "localhost", userVerification: "required",
      allowCredentials: [{type: "public-key", id: fromB64(myPasskey())}],
    }});
    const {session} = await authPost("/auth/unlock", {
      id: toB64(got.rawId), client_data: toB64(got.response.clientDataJSON),
      auth_data: toB64(got.response.authenticatorData), signature: toB64(got.response.signature),
    });
    localStorage.setItem(AUTH_KEY, session);
    unlocked();
  } catch (e) {
    // The browser does not say which of the three it was.
    authFailed(e.name === "NotAllowedError"
      ? "Not unlocked: it was cancelled, it timed out, or this browser no longer has the passkey."
      : "Not unlocked: " + sentence(e.message));
  }
};
function browserName() {
  const m = /(Edg|Firefox|Chrome|Safari)\//.exec(navigator.userAgent.replace(/Chrome(?=.*Edg\/)/, ""));
  return m ? m[1].replace("Edg", "Edge") : "Browser";
}
$("auth-setup").onclick = async () => {
  try {
    const {challenge} = await authPost("/auth/register/challenge", null, ownerFetch);
    // A user id of its own for each key: a password manager that several
    // browsers share would replace a key that has the same one.
    const made = await navigator.credentials.create({publicKey: {
      challenge: fromB64(challenge), rp: {id: "localhost", name: "spyder"},
      user: {id: crypto.getRandomValues(new Uint8Array(16)), name: "spyder dashboard", displayName: "spyder dashboard"},
      pubKeyCredParams: [{type: "public-key", alg: -7}], attestation: "none",
      authenticatorSelection: {authenticatorAttachment: "platform", userVerification: "required", residentKey: "preferred"},
    }});
    const id = toB64(made.rawId);
    await authPost("/auth/register", {
      id, name: browserName(), client_data: toB64(made.response.clientDataJSON),
      auth_data: toB64(made.response.getAuthenticatorData()), public_key: toB64(made.response.getPublicKey()),
    }, ownerFetch);
    localStorage.setItem(PASSKEY_KEY, id);
    await loadPasskeys();
    if (!$("keysbar").classList.contains("hidden")) loadKeys();
    toast("Passkey set up. It unlocks this browser from now on.");
  } catch (e) {
    $("setup-msg").textContent = e.name === "NotAllowedError"
      ? "Not set up: it was cancelled, or it timed out." : "Not set up: " + sentence(e.message);
  }
};
// The registered keys, each with a way to remove it.
async function loadKeys() {
  const list = $("keys-list");
  try {
    const res = await ownerFetch("/auth/keys", {cache: "no-store"});
    const out = await res.json();
    if (!res.ok) throw new Error(out.message || out.error);
    list.replaceChildren();
    if (!out.keys.length) list.textContent = "No passkeys.";
    for (const k of out.keys) {
      const row = document.createElement("div");
      row.className = "authrow keyrow";
      const day = new Date(k.added).toLocaleString([], {dateStyle: "medium", timeStyle: "short"});
      setHTML(row, html`<span>${k.name || "Browser"}, added ${day}${k.id === myPasskey() ? " (this browser)" : ""}</span><button type="button" class="sm">Remove</button>`);
      row.querySelector("button").onclick = async () => {
        try {
          await authPost("/auth/keys/remove", {id: k.id}, ownerFetch);
          await loadPasskeys();
          await loadKeys();
          toast("Passkey removed. It no longer unlocks spyder.");
        } catch (e) {
          toast("Not removed: " + e.message, true);
          await loadPasskeys();
          await loadKeys(); // it may have been removed elsewhere
        }
      };
      list.appendChild(row);
    }
  } catch (e) { list.textContent = "Passkeys not loaded: " + e.message; }
  $("keys-note").textContent = passkeys.reason ? "Passkeys are off: " + passkeys.reason + "."
    : "To add one for a browser, run spyder dashboard in Terminal and set it up in the page that opens.";
}
$("keys-open").onclick = () => {
  if (!$("keysbar").classList.toggle("hidden")) loadKeys();
};
// One authenticated read of an owner route: "refused" (the daemon said 403
// owner_credential_required), "up" (it answered anything else) or "down"
// (no answer at all: the daemon is restarting or the network is out).
async function probeOwner() {
  try {
    const res = await ownerFetch("/stream/stats", {cache: "no-store"});
    return (await isOwnerRefusal(res)) ? "refused" : "up";
  } catch (e) { return "down"; }
}
let sel = null;         // selected session_id
let curTab = "tweaks";
let logTimer = null;
let shotTimer = null;
const shotBusy = new Set(); // session_ids with an auto screenshot outstanding
let battTimer = null, battWin = "1h";
let battFocus = null;
const shots = {};       // session_id -> {url, w, h, at} last screenshot (shared by thumb + panel)
const BATT_PALETTE = ["#5ac8fa","#ff7b72","#7ee787","#d2a8ff","#ffa657","#79c0ff","#e3b341","#f778ba","#56d4dd","#ffa198"];

function toast(msg, isErr) {
  const t = $("toast");
  t.textContent = msg;
  t.className = "toast" + (isErr ? " err" : "");
  clearTimeout(t._h);
  t._h = setTimeout(() => t.classList.add("hidden"), isErr ? 6000 : 2500);
}

// ---- late answers ---------------------------------------------------------
// An answer can arrive long after its question: the owner has picked another
// app, slice or window, or a later request has already painted. context()
// names what the question is about; if it has changed by the time the answer
// (or the error) is in, or a request made after this one has painted the same
// slot, whenCurrent drops the answer and returns false. A slow poll still
// paints: only a later answer beats it.
//
// The rule: dropping is safe only for a read that changes nothing and whose
// newer answer shows everything the older one would have, to the same single
// consumer. Otherwise the answer must not go through whenCurrent as it is:
//  - a read that consumes (log lines leave the app when read) is never
//    dropped: one outstanding read per source, stored under that source
//    whatever is on screen (readLog);
//  - consumers that share a result (thumbnail and screen panel) share the
//    cache, not a slot: each answers its own request from the newest entry
//    (grabScreenshot);
//  - a request with a side effect the newer one may not include (a battery
//    sample) asks again if it was dropped (loadBattery);
//  - a repaint or follow-up applies only to what was acted on, and never
//    overwrites what the owner has typed since (loadTweaks).
//
// What a late answer is compared against has to move whenever what it was
// read from changes, not only when the owner looks elsewhere. So a write the
// app accepts advances the session's revision, which is part of the context of
// the reads it makes stale (they ask again), and each edit of a field advances
// that field's generation: equal text is not the same edit. A new session of
// an app is a new id, and one that has left the app list is marked as gone
// (reconcileSessions).
const revisions = new Map(); // session_id -> writes it has accepted
const revision = (id) => revisions.get(id) || 0;
const wrote = (id) => revisions.set(id, revision(id) + 1);
const fieldKey = (id, name) => id + "\n" + name;
const edits = new Map(); // fieldKey -> edit generation
const editGen = (id, name) => edits.get(fieldKey(id, name)) || 0;
let writeSeq = 0;              // orders writes by when they were sent
const resetDone = new Map();   // session_id -> writeSeq of its last Reset all that succeeded
let asked = 0;
const painted = new Map(); // slot -> number of the request now showing
async function whenCurrent(slot, context, request, use, fail) {
  const n = ++asked, was = context();
  let value, err, failed = false;
  try { value = await request(); } catch (e) { err = e; failed = true; }
  if (context() !== was || n < (painted.get(slot) || 0)) return false;
  painted.set(slot, n);
  if (!failed) {
    try { use(value); return true; } catch (e) { err = e; }
  }
  fail(err);
  return true;
}
const selectedApp = () => sel;
const anyContext = () => "";
const selectedRevision = () => sel + "\n" + revision(sel);

// callTool POSTs to the spyder REST surface and returns the tool's result. If
// any content block is an image (e.g. app_screenshot returns a text summary
// AND an image block), it's returned as {image}. Otherwise the first text
// block is parsed as JSON. Throws on tool/transport error.
async function callTool(tool, args) {
  const res = await ownerFetch("/api/v1/" + tool, {
    method: "POST", headers: {"Content-Type": "application/json"},
    body: JSON.stringify(args || {}),
  });
  if (!res.ok) {
    if (await isOwnerRefusal(res)) {
      const err = new Error(LOCKED);
      err.ownerRefused = true;
      throw err;
    }
    throw new Error(tool + ": HTTP " + res.status + " " + (await res.text()).trim());
  }
  const body = await res.json();
  const blocks = body.content || [];
  if (body.isError) {
    const text = (blocks[0] || {}).text || "error";
    // An app that lacks a method is a fact about that build, not a fault.
    if (/rpc error -32001: app does not support /.test(text)) {
      const err = new Error("This build of " + appName(args && args.session_id) + " can't do that.");
      err.unsupported = true;
      throw err;
    }
    throw new Error(tool + ": " + text);
  }
  const img = blocks.find(b => b.type === "image");
  if (img) return {image: img, text: (blocks.find(b => b.type === "text") || {}).text};
  const txt = (blocks.find(b => b.type === "text") || {}).text || "";
  try { return JSON.parse(txt); } catch { return txt; }
}

// ---- what each app can do --------------------------------------------------
// An app names the methods it serves when it connects. A panel that needs a
// method the app lacks says so in one line and does not call it.
const appInfo = new Map(); // session_id -> session from app_channel_list
function appName(id) { const s = appInfo.get(id || sel); return (s && s.app_name) || "this app"; }
function lacks(method, id) {
  const s = appInfo.get(id || sel);
  return !!s && !(s.methods || []).includes(method);
}
function markUnsupportedTabs() {
  const na = {tweaks: "tweak_list", state: "state_query"};
  for (const t of document.querySelectorAll(".tab")) {
    const m = na[t.dataset.tab];
    if (m) t.classList.toggle("na", !!sel && lacks(m));
  }
}

// ---- app list -------------------------------------------------------------
function refreshApps() {
  return whenCurrent("apps", anyContext, () => callTool("app_channel_list", {}), (r) => {
    const sessions = [];
    for (const l of (r.listeners || [])) for (const s of (l.sessions || [])) sessions.push(s);
    $("conn").textContent = sessions.length + " app" + (sessions.length === 1 ? "" : "s");
    showApps(sessions);
    reconcileSessions();
  }, () => { $("conn").textContent = "offline"; showApps([]); });
}
function showApps(sessions) {
  appInfo.clear();
  for (const s of sessions) appInfo.set(s.session_id, s);
  markUnsupportedTabs();
  const box = $("apps");
  if (!sessions.length) { setHTML(box, html`<div class="empty">No apps connected.<br>Launch a ge app with SPYDER_APP_CHANNEL set.</div>`); return; }
  box.replaceChildren();
  for (const s of sessions) {
    const el = document.createElement("div");
    el.className = "app" + (s.session_id === sel ? " sel" : "");
    const tweakable = (s.methods || []).includes("tweak_list");
    const cached = shots[s.session_id];
    const thumb = cached
      ? html`<img class="thumb" src="${safeImg(cached.url)}">`
      : html`<div class="thumb empty">no image</div>`;
    setHTML(el, html`${thumb}<div style="min-width:0">
      <div class="name">${s.app_name || "app"}</div>
      <div class="meta">${String(s.session_id).slice(0,12)}</div>
      <div class="badge">${tweakable ? "tweaks • " : ""}${(s.methods||[]).length} methods</div></div>`);
    el.onclick = () => selectApp(s.session_id);
    box.appendChild(el);
    if (curTab !== "verify" && (s.methods || []).includes("screenshot_app") && shouldThumb(s.session_id)) grabScreenshot(s.session_id, true);
  }
}

// A session that a successful list no longer names has gone: an app that
// restarts comes back as a new one. What is kept of it is marked as such, and
// only the newest of the gone sessions' logs are held on to.
const GONE_LOGS_KEEP = 8;
const gone = new Set(); // session_ids no longer listed, oldest first
let logsDiscarded = 0;  // gone sessions whose kept lines were let go
function reconcileSessions() {
  for (const id of appInfo.keys()) gone.delete(id);
  for (const id of [sel, ...logs.keys(), ...Object.keys(shots)]) if (id && !appInfo.has(id)) gone.add(id);
  let held = 0;
  for (const id of [...gone].reverse()) {
    if (id === sel) continue; // still on screen
    delete shots[id];
    const l = logs.get(id);
    if (l && l.busy) continue; // its read has lines to put somewhere
    if (l && l.lines.length) {
      if (++held <= GONE_LOGS_KEEP) continue;
      logsDiscarded++;
    }
    logs.delete(id);
    gone.delete(id);
  }
  paintGone();
}
function paintGone() {
  const perSession = curTab === "tweaks" || curTab === "logs" || curTab === "state";
  $("gone").classList.toggle("hidden", !(perSession && gone.has(sel)));
  if (logs.has(logShown)) showLogStat(logs.get(logShown));
}

function selectApp(id) {
  sel = id;
  markUnsupportedTabs();
  refreshApps();
  $("none").classList.add("hidden");
  showTab(curTab, true);
}

// ---- tabs -----------------------------------------------------------------
// On a narrow screen the tab strip scrolls; keep the selected tab in view,
// also when the window is resized or rotated.
function keepTabInView() {
  const t = document.querySelector(".tab.sel");
  if (!t) return;
  const strip = t.parentElement;
  const left = t.offsetLeft - strip.offsetLeft, right = left + t.offsetWidth;
  if (right > strip.scrollLeft + strip.clientWidth) strip.scrollLeft = right - strip.clientWidth + 12;
  else if (left < strip.scrollLeft) strip.scrollLeft = Math.max(0, left - 12);
}
window.addEventListener("resize", keepTabInView);

function showTab(tab, force) {
  if (tab !== "stream" && tab !== "battery" && tab !== "network" && tab !== "idle" && tab !== "verify" && !sel) return;
  curTab = tab;
  paintGone();
  for (const t of document.querySelectorAll(".tab")) t.classList.toggle("sel", t.dataset.tab === tab);
  keepTabInView();
  for (const p of document.querySelectorAll(".tabpane")) p.classList.add("hidden");
  $("tab-" + tab).classList.remove("hidden");
  $("none").classList.add("hidden");
  const shot = document.querySelector(".shotpanel");
  if (shot) shot.classList.toggle("hidden", tab === "battery" || tab === "network" || tab === "idle" || tab === "verify");
  stopLogPoll();
  stopBattPoll();
  stopNetPoll();
  stopIdlePoll();
  stopBwPoll();
  if (tab === "verify") stopShotPoll();
  else if (sel) startShotPoll();
  if (tab === "battery" || tab === "network" || tab === "idle") {
    if (location.hash !== "#" + tab) history.replaceState(null, "", "#" + tab);
  } else if (tab === "verify") {
    if (!location.hash.startsWith("#verify")) history.replaceState(null, "", "#verify");
  } else if (location.hash === "#battery" || location.hash === "#network" || location.hash === "#idle" || location.hash.startsWith("#verify")) {
    history.replaceState(null, "", location.pathname + location.search);
  }
  if (tab === "tweaks") loadTweaks();
  else if (tab === "logs") startLogPoll();
  else if (tab === "state") loadSlices();
  else if (tab === "stream") { loadStreamServers(); startBwPoll(); }
  else if (tab === "battery") startBattPoll(true);
  else if (tab === "network") startNetPoll();
  else if (tab === "idle") startIdlePoll();
}
for (const t of document.querySelectorAll(".tab")) t.onclick = () => showTab(t.dataset.tab);

// ---- tweaks ---------------------------------------------------------------
// loadTweaks paints the selected app's tweaks. A repaint keeps what the owner
// has typed since this load was asked for. A first load clears the table, so
// anything in it by then was typed since; a reload after Reset all (over:
// the edit generation of each unsent field at the click, which the reset
// discards) keeps the table up and carries over only what was edited after.
// A write accepted while the list was being read makes it stale: read again,
// keeping the table.
async function loadTweaks(over) {
  const body = $("tw-body");
  if (!over) body.replaceChildren();
  const none = (absent) => {
    $("tw-empty").textContent = "This build of " + appName() + " has no tweaks.";
    $("tw-empty").classList.toggle("hidden", !absent);
    for (const id of ["tw-table", "tw-refresh", "tw-reset-all"]) $(id).classList.toggle("hidden", absent);
  };
  if (lacks("tweak_list")) { none(true); return; }
  none(false);
  const id = sel, was = revision(id);
  const current = await whenCurrent("tweaks", selectedRevision, () => callTool("app_tweak_list", {session_id: id}), (list) => {
    none(!list.length);
    const typed = new Map();
    for (const [name, value] of unsentTweaks()) if (!over || over.get(name) !== editGen(id, name)) typed.set(name, value);
    body.replaceChildren();
    for (const tw of list) {
      const tr = document.createElement("tr");
      setHTML(tr, html`<td class="name">${tw.name}</td><td></td>
        <td class="def">${fmt(tw.default)}</td><td></td>`);
      const inp = document.createElement("input");
      inp.className = "tw"; inp.dataset.name = tw.name;
      inp.value = typed.has(tw.name) ? typed.get(tw.name) : fmt(tw.value);
      if (typed.has(tw.name)) inp.classList.add("dirty");
      inp.oninput = () => { edits.set(fieldKey(id, tw.name), editGen(id, tw.name) + 1); inp.classList.add("dirty"); };
      inp.onkeydown = (e) => { if (e.key === "Enter") setTweak(tw.name, inp); };
      tr.children[1].appendChild(inp);
      const b = document.createElement("button");
      b.className = "sm"; b.textContent = "Set"; b.onclick = () => setTweak(tw.name, inp);
      tr.children[3].appendChild(b);
      body.appendChild(tr);
    }
  }, (e) => { if (e.unsupported) none(true); else toast(e.message, true); });
  if (!current && sel === id && revision(id) !== was) await loadTweaks(over || new Map());
}
function unsentTweaks() {
  return new Map([...$("tw-body").querySelectorAll("input.dirty")].map(i => [i.dataset.name, i.value]));
}
async function setTweak(name, inp) {
  const id = sel, sent = inp.value, gen = editGen(id, name), at = ++writeSeq;
  let value = sent.trim();
  try { value = JSON.parse(value); } catch { /* keep as string */ }
  try {
    await callTool("app_tweak_set", {session_id: id, name, value});
    wrote(id);
    toast("set " + name);
    // The table may have been redrawn since, or be another app's by now; and
    // a Reset all sent later has replaced what this set.
    if (sel !== id || resetDone.get(id) > at) return;
    const now = [...$("tw-body").querySelectorAll("input.tw")].find(i => i.dataset.name === name);
    if (!now) return;
    if (editGen(id, name) === gen) now.value = sent;
    if (now.value === sent) now.classList.remove("dirty");
    now.classList.add("ok");
    setTimeout(() => now.classList.remove("ok"), 900);
  } catch (e) { toast(e.message, true); }
}
$("tw-refresh").onclick = () => loadTweaks();
$("tw-reset-all").onclick = async () => {
  const id = sel, at = ++writeSeq;
  const over = new Map([...unsentTweaks().keys()].map((name) => [name, editGen(id, name)]));
  try {
    await callTool("app_tweak_reset", {session_id: id, all: true});
    wrote(id);
    resetDone.set(id, Math.max(at, resetDone.get(id) || 0));
    toast("reset all");
    // The owner may have moved to another app, whose table this is not about.
    if (sel === id) loadTweaks(over);
  } catch (e) { toast(e.message, true); }
};

// ---- logs -----------------------------------------------------------------
// Reading a line takes it from the app, so what is read is kept, per app, and
// the tab shows the kept lines. One read per app is outstanding at a time,
// whatever the tab does meanwhile, so lines stay in order.
const LOG_KEEP = 5000;
const logs = new Map(); // session_id -> {lines, dropped, trimmed, locked, busy}
let logShown = null;    // session_id whose lines are in #log-body
function logFor(id) {
  if (!logs.has(id)) logs.set(id, {lines: [], dropped: 0, trimmed: false, locked: false, busy: false});
  return logs.get(id);
}
function showLogStat(l) {
  const notes = [];
  if (gone.has(logShown)) notes.push("lines kept from a disconnected session");
  if (l.dropped) notes.push("(" + l.dropped + " dropped)");
  if (l.trimmed) notes.push("(older lines trimmed)");
  if (logsDiscarded) notes.push("(logs of " + logsDiscarded + " disconnected session" + (logsDiscarded === 1 ? "" : "s") + " discarded)");
  $("log-stat").textContent = l.locked ? LOCKED : notes.join(" ");
}
async function readLog(id) {
  const l = logFor(id);
  if (l.busy) return;
  l.busy = true;
  try {
    const r = await callTool("app_log_get", {session_id: id});
    const got = r.lines || [];
    l.locked = false;
    l.dropped += (r.dropped_lines || 0);
    if (l.lines.length + got.length > LOG_KEEP) l.trimmed = true;
    l.lines = l.lines.concat(got).slice(-LOG_KEEP);
    if (id === logShown) for (const ln of got) appendLog(ln);
  } catch (e) {
    // The log is the app's to give once: reading it takes the lines, so
    // it is the owner's. Anything else is transient.
    if (e.ownerRefused) l.locked = true;
  } finally { l.busy = false; }
  if (id === logShown) showLogStat(l);
}
function startLogPoll() {
  const id = sel;
  logShown = id;
  $("log-body").replaceChildren();
  for (const ln of logFor(id).lines) appendLog(ln);
  showLogStat(logFor(id));
  const tick = () => readLog(id);
  tick();
  logTimer = setInterval(tick, 1500);
}
function stopLogPoll() { if (logTimer) { clearInterval(logTimer); logTimer = null; } }
const LOG_LEVELS = new Set(["info", "debug", "warn", "warning", "error", "err"]);
function appendLog(ln) {
  const div = document.createElement("div");
  // The level is the app's own word: only the names the stylesheet knows
  // reach a class.
  const lvl = String(ln.level || "info").toLowerCase();
  div.className = "logline lvl-" + (LOG_LEVELS.has(lvl) ? lvl : "info");
  const ts = ln.timestamp ? new Date(ln.timestamp * (ln.timestamp > 1e12 ? 1 : 1000)).toLocaleTimeString() : "";
  const sub = ln.subsystem ? html`<span class="sub">[${ln.subsystem}]</span> ` : "";
  setHTML(div, html`<span class="ts">${ts}</span> ${sub}${renderFmt(ln)}`);
  const box = $("log-body");
  box.appendChild(div);
  while (box.childElementCount > LOG_KEEP) box.firstElementChild.remove();
  if ($("log-follow").checked) box.scrollTop = box.scrollHeight;
}
function renderFmt(ln) {
  let s = ln.format || "";
  if (ln.args && ln.args.length) s += "  " + ln.args.map(fmt).join(" ");
  return s;
}
$("log-clear").onclick = () => {
  if (logShown) {
    const l = logFor(logShown);
    l.lines = [];
    l.trimmed = false;
    showLogStat(l);
  }
  $("log-body").replaceChildren();
};

// ---- state ----------------------------------------------------------------
let stateApp = null, curSlice = null; // whose state the tab shows, and which slice
async function loadSlices() {
  const box = $("state-slices"); box.replaceChildren();
  const body = $("state-body");
  if (stateApp !== sel) { stateApp = sel; curSlice = null; body.textContent = "Pick a slice."; }
  const id = sel;
  const show = (slices) => {
    $("state-refresh").classList.toggle("hidden", !slices.length);
    body.classList.toggle("hidden", !slices.length);
    if (!slices.length) { setHTML(box, html`<span class="muted">This build of ${appName()} has no state to show.</span>`); return; }
    box.replaceChildren();
    for (const sl of slices) {
      const name = typeof sl === "string" ? sl : sl.name;
      const el = document.createElement("div");
      el.className = "slice" + (name === curSlice ? " sel" : ""); el.textContent = name;
      el.onclick = () => { for (const x of box.children) x.classList.remove("sel"); el.classList.add("sel"); loadState(name); };
      box.appendChild(el);
    }
  };
  await whenCurrent("slices", selectedApp,
    async () => lacks("state_query") ? [] : (await callTool("app_state_slices", {session_id: id})).slices || [],
    show, (e) => {
      if (e.unsupported) { show([]); return; }
      toast(e.message, true);
      body.classList.remove("hidden");
      body.textContent = e.message;
    });
}
function loadState(slice) {
  curSlice = slice;
  const body = $("state-body");
  body.textContent = "…";
  return whenCurrent("state", () => sel + "\n" + curSlice, () => callTool("app_state", {session_id: sel, slice}),
    (r) => { body.textContent = JSON.stringify(r, null, 2); }, (e) => { body.textContent = e.message; });
}
$("state-refresh").onclick = loadSlices;

// ---- screenshots (thumbnail + right panel) --------------------------------
// grabScreenshot fetches one frame for a session and caches it. isThumb=true
// only updates the sidebar thumbnail; otherwise it also fills the panel. Both
// share one cache of the newest frame per app: a panel request is answered by
// its own frame or a newer one a thumbnail brought in meanwhile, and a
// thumbnail never moves the panel (Auto may be off).
function shouldThumb(id) {
  const c = shots[id];
  return !c || (Date.now() - c.at) > 8000; // refresh sidebar thumbs at most ~8s
}
async function grabScreenshot(id, isThumb) {
  // Verify's owner gates use workflow-captured physical screenshots. An app
  // screenshot here can disturb the game while the owner is inspecting it.
  if (curTab === "verify" || lacks("screenshot_app", id)) return;
  // inline: the dashboard renders the frame as a data: URL, so it
  // needs the image bytes, not the daemon-side saved-file path that
  // app_screenshot returns by default (T114). A frame is cached under its
  // own app; only the panel and its errors belong to the selected one.
  const n = ++asked;
  const newer = () => !!shots[id] && shots[id].n > n;
  const panel = () => { if (!isThumb && id === sel) paintPanel(id); };
  try {
    const r = await callTool("app_screenshot", {session_id: id, inline: true});
    if (!r.image) return;
    const url = safeImg("data:" + r.image.mimeType + ";base64," + r.image.data);
    if (!url) return;
    let w = 0, h = 0;
    const m = /(\d+)x(\d+)/.exec(r.text || "");
    if (m) { w = +m[1]; h = +m[2]; }
    if (!newer()) {
      shots[id] = {url, w, h, at: Date.now(), n};
      // update the sidebar thumbnail in place (no full re-render / flicker)
      for (const el of document.querySelectorAll(".app")) {
        if (el.querySelector(".meta") && el.querySelector(".meta").textContent === id.slice(0,12)) {
          const t = el.querySelector(".thumb");
          if (t) { const img = document.createElement("img"); img.className = "thumb"; img.src = safeImg(url); t.replaceWith(img); }
        }
      }
    }
    panel();
  } catch (e) {
    if (newer()) panel();
    else if (!isThumb && id === sel) toast(e.message, true);
  }
}
function paintPanel(id) {
  const c = shots[id];
  const unsupported = lacks("screenshot_app", id);
  $("shot-auto").disabled = $("shot-take").disabled = unsupported;
  $("shot-meta").textContent = "—";
  if (unsupported) { setHTML($("shot-wrap"), html`<div class="muted">This build of ${appName(id)} can't send screenshots.</div>`); return; }
  if (!c) { setHTML($("shot-wrap"), html`<div class="muted">No image.</div>`); return; }
  setHTML($("shot-wrap"), html`<img src="${safeImg(c.url)}">`);
  const dims = c.w ? `${c.w}×${c.h}` : "";
  $("shot-meta").textContent = `${dims}  ·  ${new Date(c.at).toLocaleTimeString()}`;
}
function startShotPoll() {
  stopShotPoll();
  if (curTab === "verify") return;
  paintPanel(sel);
  const tick = async () => {
    const id = sel; // one outstanding per app: a hung one must not stall the next
    if (!id || shotBusy.has(id) || !$("shot-auto").checked) return;
    shotBusy.add(id);
    try { await grabScreenshot(id, false); } finally { shotBusy.delete(id); }
  };
  tick();
  shotTimer = setInterval(tick, 2000);
}
function stopShotPoll() { if (shotTimer) { clearInterval(shotTimer); shotTimer = null; } }
$("shot-take").onclick = () => { if (sel) grabScreenshot(sel, false); };

// ---- helpers --------------------------------------------------------------
function fmt(v) { return typeof v === "object" ? JSON.stringify(v) : String(v); }

// ---- stream (WebCodecs H.264 player, 🎯T92.2) -----------------------------
const K_VIDEO = 0x53503256;  // "SP2V" server→player H.264
const K_SDLEVT = 0x53503249; // "SP2I" player→server SDL_Event
let streamWS = null, streamDec = null, streamCfg = false, streamFrames = 0;

function loadStreamServers() {
  const box = $("stream-server");
  return whenCurrent("servers", anyContext, () => fetch("/stream/servers").then(x => x.json()), (r) => {
    const servers = r.servers || [];
    const prev = box.value;
    box.replaceChildren();
    for (const s of servers) {
      const o = document.createElement("option");
      o.value = s.name; o.textContent = `${s.name} (${s.sessions} watching)`;
      box.appendChild(o);
    }
    if (prev) box.value = prev;
    $("stream-stat").textContent = servers.length
      ? `${servers.length} streaming server(s)` : "no streaming servers (launch a game with a stream server via spyder)";
  }, () => { $("stream-stat").textContent = "offline"; });
}

// ---- stream bandwidth (🎯T283) ---------------------------------------------
let bwTimer = null;
function stopBwPoll() { if (bwTimer) { clearInterval(bwTimer); bwTimer = null; } }
function startBwPoll() {
  loadBandwidth();
  stopBwPoll();
  bwTimer = setInterval(() => { if (curTab === "stream") loadBandwidth(); }, 5000);
}
function bwDur(ms) {
  const s = Math.max(0, Math.round(ms / 1000));
  return s < 120 ? s + " s" : Math.floor(s / 60) + " min " + (s % 60) + " s";
}
function bwKB(b) { return (b / 1000).toFixed(b < 10000 ? 1 : 0) + " KB"; }
function loadBandwidth() {
  const body = $("bw-body");
  const note = (msg) => setHTML(body, html`<tr><td colspan="12" class="muted">${msg}</td></tr>`);
  // The bandwidth table is the owner's: it needs the credential.
  const read = async () => {
    const resp = await ownerFetch("/stream/stats");
    return (await isOwnerRefusal(resp)) ? null : resp.json();
  };
  return whenCurrent("bw", anyContext, read, (r) => {
    if (!r) { note(LOCKED); return; }
    showBandwidth(r.sessions || []);
  }, () => note("offline"));
}
function showBandwidth(rows) {
  const body = $("bw-body");
  if (!rows.length) {
    setHTML(body, html`<tr><td colspan="12" class="muted">No stream sessions yet.</td></tr>`);
    return;
  }
  setHTML(body, html`${rows.map(s => {
    const b = s.relay || {}, m = b.mbps_s2p || {}, f = b.fps_sent || {}, bpf = b.bytes_per_frame || {};
    const end = s.ended_at ? Date.parse(s.ended_at) : Date.now();
    const state = s.live ? html`<span class="net-state ok">live</span>` : "ended " + new Date(s.ended_at).toLocaleTimeString();
    return html`<tr data-session="${s.session_id}"><td>${s.session_id}</td><td>${s.server}</td><td>${state}</td>
      <td>${bwDur(end - Date.parse(s.started_at))}</td><td><b>${m.p50 ?? 0}</b></td><td>${m.p90 ?? 0}</td><td>${m.max ?? 0}</td>
      <td>${f.p50 ?? 0}</td><td>${bwKB(bpf.p50 || 0)}</td><td>${bwKB(b.max_frame_bytes || 0)}</td>
      <td>${((b.bytes_s2p || 0) / 1e6).toFixed(1)} MB</td><td>${s.player_path_class || ""}</td></tr>`;
  })}`);
}

function stopStream() {
  if (streamWS) { try { streamWS.close(); } catch {} streamWS = null; }
  if (streamDec) { try { streamDec.close(); } catch {} streamDec = null; }
  streamCfg = false; streamFrames = 0;
}

function connectStream() {
  stopStream();
  const server = $("stream-server").value;
  if (!server) { $("stream-stat").textContent = "no server selected"; return; }
  if (!("VideoDecoder" in window)) { $("stream-stat").textContent = "this browser lacks WebCodecs"; return; }
  const canvas = $("stream-canvas");
  const cctx = canvas.getContext("2d");
  const dec = new VideoDecoder({
    output: (frame) => {
      if (canvas.width !== frame.displayWidth) canvas.width = frame.displayWidth;
      if (canvas.height !== frame.displayHeight) canvas.height = frame.displayHeight;
      cctx.drawImage(frame, 0, 0);
      frame.close();
    },
    error: (e) => { if (streamDec === dec) $("stream-stat").textContent = "decode error: " + e.message; },
  });
  streamDec = dec;
  const ws = new WebSocket(`ws://${location.host}/stream/player/${encodeURIComponent(server)}`);
  streamWS = ws;
  // A stopped or replaced stream still reports its close; only the current
  // one may say anything.
  const say = (msg) => { if (streamWS === ws) $("stream-stat").textContent = msg; };
  streamWS.binaryType = "arraybuffer";
  streamWS.onopen = () => { say("watching " + server); canvas.focus(); };
  streamWS.onclose = () => say("stream closed");
  streamWS.onerror = () => say("stream error");
  streamWS.onmessage = (ev) => onStreamMsg(new Uint8Array(ev.data), new DataView(ev.data));
  installStreamInput(canvas);
}

function onStreamMsg(buf, dv) {
  if (buf.length < 8 || dv.getUint32(0, true) !== K_VIDEO) return; // skip SessionConfig etc.
  if (buf.length <= 13) return;
  const keyframe = (buf[8] & 1) === 1;
  const avcc = buf.subarray(13); // header(8) + flags(1) + seq(4)
  if (!streamCfg) {
    if (!keyframe) return;               // wait for a keyframe (carries SPS/PPS)
    const codec = codecFromAVCC(avcc);
    if (!codec) return;
    try { streamDec.configure({ codec, optimizeForLatency: true }); streamCfg = true; }
    catch (e) { $("stream-stat").textContent = "configure failed: " + e.message; return; }
  }
  try {
    streamDec.decode(new EncodedVideoChunk({
      type: keyframe ? "key" : "delta",
      timestamp: (streamFrames++) * 16666,
      data: avccToAnnexB(avcc),
    }));
  } catch (e) { /* drop a frame */ }
}

// AVCC (4-byte BE length + NAL) → Annex-B (00 00 00 01 + NAL). SPS/PPS ride
// keyframes inline, so no out-of-band decoder description is needed.
function avccToAnnexB(a) {
  const out = [];
  for (let i = 0; i + 4 <= a.length;) {
    const len = (a[i] << 24) | (a[i+1] << 16) | (a[i+2] << 8) | a[i+3];
    i += 4;
    if (len <= 0 || i + len > a.length) break;
    out.push(0, 0, 0, 1);
    for (let j = 0; j < len; j++) out.push(a[i + j]);
    i += len;
  }
  return new Uint8Array(out);
}

// Codec string "avc1.PPCCLL" from the SPS NAL (type 7) in an AVCC buffer.
function codecFromAVCC(a) {
  for (let i = 0; i + 4 <= a.length;) {
    const len = (a[i] << 24) | (a[i+1] << 16) | (a[i+2] << 8) | a[i+3];
    i += 4;
    if (i + len > a.length || len < 4) break;
    if ((a[i] & 0x1f) === 7) {
      const h = (n) => n.toString(16).padStart(2, "0");
      return "avc1." + h(a[i+1]) + h(a[i+2]) + h(a[i+3]);
    }
    i += len;
  }
  return null;
}

// Input: canvas mouse/keyboard → SDL_Event bytes → relay → game. tiltbuggy is
// driven by Shift+drag (AccelSynth). SDL_Event is a 128-byte union; we pack the
// leading common fields for the few event types the game reads.
const SDL = { KEY_DOWN: 0x300, KEY_UP: 0x301, MOUSE_MOTION: 0x400,
  MOUSE_DOWN: 0x401, MOUSE_UP: 0x402, SCANCODE_LSHIFT: 225, KMOD_LSHIFT: 0x0002 };
function sendSDL(build) {
  if (!streamWS || streamWS.readyState !== 1) return;
  const ev = new ArrayBuffer(128), v = new DataView(ev);
  build(v);
  const msg = new Uint8Array(8 + 128);
  const mv = new DataView(msg.buffer);
  mv.setUint32(0, K_SDLEVT, true); mv.setUint32(4, 128, true);
  msg.set(new Uint8Array(ev), 8);
  streamWS.send(msg);
}
function gameXY(canvas, e) {
  const r = canvas.getBoundingClientRect();
  return [ (e.clientX - r.left) / r.width * canvas.width,
           (e.clientY - r.top) / r.height * canvas.height ];
}
function installStreamInput(canvas) {
  let px = null, py = null;
  canvas.onmousemove = (e) => { const [x,y]=gameXY(canvas,e);
    const xrel = px === null ? 0 : x - px, yrel = py === null ? 0 : y - py;
    px = x; py = y;
    sendSDL(v => {
    v.setUint32(0, SDL.MOUSE_MOTION, true); v.setUint32(16, 1, true);
    v.setUint32(24, (e.buttons & 1) ? 1 : 0, true);
    v.setFloat32(28, x, true); v.setFloat32(32, y, true);
    v.setFloat32(36, xrel, true); v.setFloat32(40, yrel, true); }); }; // AccelSynth uses xrel/yrel
  canvas.onmousedown = (e) => { const [x,y]=gameXY(canvas,e); sendSDL(v => {
    v.setUint32(0, SDL.MOUSE_DOWN, true); v.setUint32(16, 1, true);
    v.setUint8(28, 1); v.setUint8(30, 1); v.setFloat32(32, x, true); v.setFloat32(36, y, true); }); };
  canvas.onmouseup = (e) => { const [x,y]=gameXY(canvas,e); sendSDL(v => {
    v.setUint32(0, SDL.MOUSE_UP, true); v.setUint32(16, 1, true);
    v.setUint8(28, 1); v.setUint8(30, 0); v.setFloat32(32, x, true); v.setFloat32(36, y, true); }); };
  const key = (type, down) => (e) => { if (e.key !== "Shift") return; e.preventDefault(); sendSDL(v => {
    v.setUint32(0, type, true); v.setUint32(16, 1, true);
    v.setUint32(24, SDL.SCANCODE_LSHIFT, true); v.setUint16(32, SDL.KMOD_LSHIFT, true);
    v.setUint8(36, down ? 1 : 0); }); };
  canvas.onkeydown = key(SDL.KEY_DOWN, true);
  canvas.onkeyup = key(SDL.KEY_UP, false);
}
$("stream-connect").onclick = connectStream;
$("stream-stop").onclick = () => { stopStream(); $("stream-stat").textContent = "stopped"; };

// ---- battery fleet (🎯T137) -----------------------------------------------
const BATT_WIN = {
  "1h":  { since: "-1h",   bucket: 0,   ms: 3600 * 1000 },
  "6h":  { since: "-6h",   bucket: 0,   ms: 6 * 3600 * 1000 },
  "24h": { since: "-24h",  bucket: 300, ms: 24 * 3600 * 1000 },
  "7d":  { since: "-168h", bucket: 900, ms: 168 * 3600 * 1000 },
};
// ---- network (🎯T260) ----------------------------------------------------
// Wi-Fi reachability from the `lan` field of each devices row; Probe now
// runs lan_check, Reconnect runs wifi_reconnect.
let netTimer = null;
const NET_STATE_LABEL = {ok: "ok", one_way: "one way", dark: "dark", no_wifi: "no Wi-Fi", off_lan: "other network", unknown: "unknown"};
function stopNetPoll() { if (netTimer) { clearInterval(netTimer); netTimer = null; } }
function startNetPoll() {
  loadNetwork();
  stopNetPoll();
  netTimer = setInterval(() => { if (curTab === "network") loadNetwork(); }, 15000);
}
function netAgo(iso) {
  const t = Date.parse(iso);
  if (!t) return "";
  const s = Math.max(0, Math.round((Date.now() - t) / 1000));
  if (s < 90) return s + " s ago";
  if (s < 5400) return Math.round(s / 60) + " min ago";
  return Math.round(s / 3600) + " h ago";
}
function renderNetwork(devs) {
  const rows = devs.filter(d => d.platform === "android" || d.lan);
  if (!rows.length) {
    setHTML($("net-body"), html`<tr><td colspan="9" class="muted">No Android devices attached.</td></tr>`);
    return;
  }
  setHTML($("net-body"), html`${rows.map(d => {
    const l = d.lan;
    const name = d.alias || d.name || d.uuid;
    if (!l) return html`<tr><td>${name}</td><td class="muted" colspan="8">not probed yet</td></tr>`;
    const w = l.wifi || {};
    const wifi = [w.ssid, w.band, w.frequency_mhz ? w.frequency_mhz + " MHz" : "", w.rssi ? w.rssi + " dBm" : ""].filter(Boolean).join(" · ");
    const p = l.player_paths;
    const player = p ? `${p.lan} LAN / ${p.relay} relay${p.lan_dial_failed ? ` (${p.lan_dial_failed} LAN dial failed)` : ""}` : "—";
    // The detail sentence gets its own line under the row: as a column it
    // pushed the table off the right edge.
    return html`<tr data-device="${d.uuid}" class="${l.detail ? "net-main" : ""}">
      <td>${name}</td>
      <td><span class="net-state ${l.state}">${NET_STATE_LABEL[l.state] || l.state}</span></td>
      <td>${l.to_device}</td><td>${l.from_device}</td>
      <td>${wifi || "—"}</td><td class="name">${w.bssid || "—"}</td>
      <td>${player}</td>
      <td title="checked ${netAgo(l.checked_at)}">${netAgo(l.since)}</td>
      <td><button class="sm net-reconnect" data-device="${d.uuid}" data-name="${name}">Reconnect</button></td></tr>${
      l.detail ? html`<tr data-detail-for="${d.uuid}"><td></td><td class="net-detail" colspan="8">${l.detail}</td></tr>` : ""}`;
  })}`);
  for (const b of document.querySelectorAll(".net-reconnect")) b.onclick = () => netReconnect(b.dataset.device, b.dataset.name, b);
}
function loadNetwork() {
  $("net-stat").textContent = "loading…";
  return whenCurrent("net", anyContext, () => callTool("devices", {platform: "all"}), (body) => {
    renderNetwork(Array.isArray(body) ? body : (body.devices || []));
    $("net-stat").textContent = "";
  }, (e) => { $("net-stat").textContent = e.message; });
}
// ---- idle halt (🎯T308) ---------------------------------------------------
let idleTimer = null;
function stopIdlePoll() { if (idleTimer) { clearInterval(idleTimer); idleTimer = null; } }
function startIdlePoll() {
  loadIdle();
  stopIdlePoll();
  idleTimer = setInterval(() => { if (curTab === "idle") loadIdle(); }, 15000);
}
function idleName(d) { return d.name ? `${d.name} (${d.id})` : d.id; }
function renderIdle(st) {
  const devs = st.devices || [];
  $("idle-stat").textContent = `limit ${st.idle_after}${st.enabled ? "" : " · halting disabled"}${st.pressure ? " · host under pressure: " + st.pressure : ""}${st.probe_error ? " · " + st.probe_error : ""}`;
  setHTML($("idle-body"), devs.length ? html`${devs.map(d => {
    const key = d.kind === "emulator" ? (d.name || d.id) : d.id;
    const cls = d.verdict === "in_use" ? "ok" : (String(d.verdict).startsWith("halt") ? "bad" : "");
    return html`<tr><td>${idleName(d)}</td><td>${d.kind}${d.headless ? " · headless" : ""}</td>
      <td><span class="net-state ${cls}">${d.verdict}</span></td>
      <td>${d.cpu_cores < 0 ? "—" : Number(d.cpu_cores).toFixed(2)}</td>
      <td title="resident ${d.rss_mb} MB">${d.mem_mb} MB</td>
      <td>${d.idle_for}</td><td>${d.last_use_by}</td><td>${d.halt_after || "—"}</td>
      <td><button class="sm idle-keep" data-device="${key}">Keep 2h</button></td></tr>`;
  })}` : html`<tr><td colspan="9" class="muted">No emulators or simulators running.</td></tr>`);
  const keeps = st.keep_alive || [];
  setHTML($("idle-keeps"), keeps.length ? html`${keeps.map(k => html`<tr><td>${k.device}</td>
      <td>${k.until ? new Date(k.until).toLocaleString() : "forever"}</td><td>${k.reason || ""}</td>
      <td><button class="sm idle-unkeep" data-device="${k.device}">Remove</button></td></tr>`)}`
    : html`<tr><td colspan="4" class="muted">None.</td></tr>`);
  const halts = (st.recent_halts || []).slice().reverse();
  setHTML($("idle-halts"), halts.length ? html`${halts.map(h => html`<tr><td>${netAgo(h.at)}</td>
      <td>${idleName(h.device)}</td><td>${h.error ? "failed: " + h.error : h.reason}</td>
      <td>${h.last_use_by}</td><td>${h.started_by || ""}</td></tr>`)}`
    : html`<tr><td colspan="5" class="muted">None since the daemon started.</td></tr>`);
  for (const b of document.querySelectorAll(".idle-keep")) b.onclick = () => idleKeep("keep", b.dataset.device);
  for (const b of document.querySelectorAll(".idle-unkeep")) b.onclick = () => idleKeep("unkeep", b.dataset.device);
}
function loadIdle() {
  return whenCurrent("idle", anyContext, () => callTool("idle_halt", {}), renderIdle,
    (e) => { $("idle-stat").textContent = e.message; });
}
async function idleKeep(action, device) {
  try {
    const args = {action, device};
    if (action === "keep") Object.assign(args, {for: "2h", reason: "dashboard", owner: "dashboard"});
    await callTool("idle_halt", args);
  } catch (e) {
    toast(e.message, true);
    return;
  }
  await loadIdle();
}
$("idle-refresh").onclick = () => loadIdle();

async function netProbeNow() {
  $("net-stat").textContent = "probing…";
  try {
    await callTool("lan_check", {});
  } catch (e) {
    toast(e.message, true);
  }
  await loadNetwork();
}
async function netReconnect(id, name, btn) {
  if (!confirm(`Toggle Wi-Fi on ${name}? It drops off Wi-Fi for a few seconds.`)) return;
  btn.disabled = true;
  btn.textContent = "Reconnecting…";
  try {
    const r = await callTool("wifi_reconnect", {device: id});
    if (r.error) toast(`${name}: ${r.error}`, true);
    else toast(`${name}: ${(r.after && NET_STATE_LABEL[r.after.state]) || "reconnected"}`);
  } catch (e) {
    toast(e.message, true);
  }
  await loadNetwork();
}
$("net-refresh").onclick = netProbeNow;

function stopBattPoll() { if (battTimer) { clearInterval(battTimer); battTimer = null; } }
function startBattPoll(sampleNow) {
  loadBattery(!!sampleNow);
  stopBattPoll();
  battTimer = setInterval(() => { if (curTab === "battery") loadBattery(false); }, 30000);
}
async function loadBattery(sampleNow) {
  const spec = BATT_WIN[battWin] || BATT_WIN["6h"];
  $("batt-stat").textContent = sampleNow ? "sampling…" : "loading…";
  const args = { since: spec.since };
  if (spec.bucket) args.bucket_s = spec.bucket;
  // Sampling the devices now is an owner verb; without the credential the
  // daemon refuses the whole call, so ask for the stored history alone.
  if (sampleNow && storedAuth()) args.sample = true;
  const shown = await whenCurrent("battery", () => battWin, () => callTool("battery_history", args), (body) => {
    const samples = body.samples || [];
    const latest = body.latest || [];
    renderBattChart(samples, spec.ms, spec.bucket || 60);
    const nDev = latest.length;
    $("batt-stat").textContent = nDev
      ? (nDev + " device" + (nDev === 1 ? "" : "s") + " · " + samples.length + " samples")
      : "No samples yet. The daemon records charge every minute while devices are connected.";
  }, (e) => {
    $("batt-stat").textContent = e.message;
    toast(e.message, true);
  });
  // The read that overtook this one may have run before its sample was stored.
  if (!shown && args.sample) await loadBattery(false);
}
function battLabel(s) { return s.alias || s.device_id || "?"; }
function battColor(id) {
  let h = 0;
  for (let i = 0; i < id.length; i++) h = (h * 33 + id.charCodeAt(i)) >>> 0;
  return BATT_PALETTE[h % BATT_PALETTE.length];
}
function battSplitGaps(pts, bucketS) {
  const deltas = [];
  for (let i = 1; i < pts.length; i++) deltas.push(Date.parse(pts[i].ts) - Date.parse(pts[i - 1].ts));
  deltas.sort((a, b) => a - b);
  const median = deltas.length ? deltas[Math.floor(deltas.length / 2)] : 1000 * (bucketS || 60);
  const gapMs = 2.5 * Math.max(median, 1000 * (bucketS || 60));
  const segs = [[]];
  for (const p of pts) {
    const cur = segs[segs.length - 1];
    if (cur.length && Date.parse(p.ts) - Date.parse(cur[cur.length - 1].ts) > gapMs) segs.push([]);
    segs[segs.length - 1].push(p);
  }
  return segs.filter(s => s.length);
}
function battApplyFocus() {
  const svg = $("batt-chart");
  for (const el of svg.querySelectorAll("[data-series]")) {
    const id = el.getAttribute("data-series");
    el.classList.toggle("dim", !!(battFocus && battFocus !== id));
    el.classList.toggle("hi", battFocus === id);
  }
}
function battSpreadYs(desired, minY, maxY, gap) {
  const items = desired.map((y, i) => ({ i, y })).sort((a, b) => a.y - b.y);
  const ys = items.map(it => it.y);
  for (let i = 1; i < ys.length; i++) {
    if (ys[i] < ys[i - 1] + gap) ys[i] = ys[i - 1] + gap;
  }
  if (ys.length && ys[ys.length - 1] > maxY) {
    ys[ys.length - 1] = maxY;
    for (let i = ys.length - 2; i >= 0; i--) {
      if (ys[i] > ys[i + 1] - gap) ys[i] = ys[i + 1] - gap;
    }
  }
  if (ys.length && ys[0] < minY) {
    ys[0] = minY;
    for (let i = 1; i < ys.length; i++) {
      if (ys[i] < ys[i - 1] + gap) ys[i] = ys[i - 1] + gap;
    }
  }
  const out = new Array(desired.length);
  items.forEach((it, k) => { out[it.i] = ys[k]; });
  return out;
}
function battBolt(x, y, color) {
  const p = "M7.1 0.4 1.2 8.2h3.7L3.3 15.6 10.8 7.1H6.9L7.1 0.4z";
  return html`<g transform="translate(${x},${y})" fill="${color}"><path d="${p}" transform="scale(0.85)"/></g>`;
}
function battBolts(x, y, color) {
  const p = "M7.1 0.4 1.2 8.2h3.7L3.3 15.6 10.8 7.1H6.9L7.1 0.4z";
  return html`<g transform="translate(${x},${y})" fill="${color}">
    <path d="${p}" transform="translate(-2.2,1.5) scale(0.62)"/>
    <path d="${p}" transform="translate(3.2,1.5) scale(0.62)"/>
  </g>`;
}
function battDrop(x, y, color) {
  return html`<g transform="translate(${x},${y})" fill="${color}">
    <path d="M6 1.2C6 1.2 1.6 7.2 1.6 10.2a4.4 4.4 0 0 0 8.8 0C10.4 7.2 6 1.2 6 1.2z"/>
  </g>`;
}
function battCell(x, y, color) {
  return html`<g transform="translate(${x},${y})" fill="${color}" stroke="${color}">
    <rect x="3.6" y="0.2" width="4.2" height="1.8" rx="0.4" stroke="none"/>
    <rect x="2.2" y="2" width="7" height="12.6" rx="1.3" fill="none" stroke-width="1.15"/>
    <rect x="3.7" y="3.6" width="4" height="9.4" rx="0.5" stroke="none"/>
  </g>`;
}
function battCurrentmA(d) {
  if (!d) return null;
  if (typeof d.InstantAmperage === "number") return d.InstantAmperage;
  const cn = d["current now"];
  if (typeof cn === "number") return Math.abs(cn) > 10000 ? cn / 1000 : cn;
  const max = d["Max charging current"];
  if (typeof max === "number" && max > 0) return max / 1000;
  return null;
}
function battChargeKind(s) {
  if (!s.charging) return "idle";
  const d = s.details || {};
  const ma = battCurrentmA(d);
  if (ma != null) {
    const mag = Math.abs(ma);
    if (mag < 800) return "slow";
    if (mag >= 2500) return "fast";
    return "normal";
  }
  if (d["USB powered"] === true && d["AC powered"] !== true && d["Wireless powered"] !== true) return "slow";
  if (d["AC powered"] === true || d["quick charging"] === 1) return "fast";
  return "normal";
}
function battChargeIcon(x, y, color, kind) {
  if (kind === "slow") return battDrop(x, y, color);
  if (kind === "fast") return battBolts(x, y, color);
  if (kind === "normal") return battBolt(x, y, color);
  return battCell(x, y, color);
}
function renderBattChart(samples, winMs, bucketS) {
  const svg = $("batt-chart");
  const box = svg.parentElement;
  const W = Math.max(Math.floor(box && box.clientWidth || svg.clientWidth || 800), 480);
  const H = Math.max(Math.floor(box && box.clientHeight || svg.clientHeight || 420), 260);
  svg.setAttribute("width", W);
  svg.setAttribute("height", H);
  svg.setAttribute("viewBox", `0 0 ${W} ${H}`);
  const pad = { l: 44, r: 210, t: 16, b: 32 };
  const iw = W - pad.l - pad.r, ih = H - pad.t - pad.b;
  const byDev = {};
  for (const s of samples) {
    if (s.battery_level == null || !s.ts) continue;
    const id = s.device_id || battLabel(s);
    (byDev[id] || (byDev[id] = { id, label: battLabel(s), pts: [] })).pts.push(s);
  }
  const series = Object.values(byDev).map(s => {
    const pts = s.pts.slice().sort((a, b) => Date.parse(a.ts) - Date.parse(b.ts));
    return { ...s, pts, last: pts[pts.length - 1] };
  }).filter(s => s.last);
  let t1 = 0;
  for (const s of series) {
    const ts = Date.parse(s.last.ts);
    if (ts > t1) t1 = ts;
  }
  if (!t1) t1 = Date.now();
  const span = Math.max(winMs || 3600 * 1000, 1);
  const t0 = t1 - span;
  const x = (ts) => pad.l + (Date.parse(ts) - t0) / span * iw;
  const y = (pct) => pad.t + (1 - pct / 100) * ih;
  const grid = [0, 25, 50, 75, 100];
  const g = [];
  for (const p of grid) {
    const yy = y(p).toFixed(1);
    g.push(html`<line x1="${pad.l}" y1="${yy}" x2="${pad.l + iw}" y2="${yy}" stroke="var(--line)" />`);
    g.push(html`<text x="${pad.l - 6}" y="${(+yy + 4).toFixed(1)}" text-anchor="end" fill="var(--dim)" font-size="11">${p}%</text>`);
  }
  const ticks = 4;
  for (let i = 0; i <= ticks; i++) {
    const ts = t0 + span * i / ticks;
    const xx = (pad.l + iw * i / ticks).toFixed(1);
    const lab = new Date(ts).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
    g.push(html`<text x="${xx}" y="${H - 10}" text-anchor="middle" fill="var(--dim)" font-size="11">${lab}</text>`);
  }
  const desired = series.map(s => y(s.last.battery_level));
  const labelYs = battSpreadYs(desired, pad.t + 6, pad.t + ih - 6, 18);
  const labelX = pad.l + iw + 22;
  const elbowX = pad.l + iw + 10;

  for (const s of series) {
    const color = battColor(s.id);
    const last = s.last;
    for (const seg of battSplitGaps(s.pts, bucketS)) {
      if (seg.length === 1) {
        if (seg[0] === last) continue;
        const p = seg[0];
        g.push(html`<circle class="series" data-series="${s.id}" cx="${x(p.ts).toFixed(1)}" cy="${y(p.battery_level).toFixed(1)}" r="1.5" fill="none" stroke="${color}" />`);
        continue;
      }
      const d = seg.map(p => `${x(p.ts).toFixed(1)},${y(p.battery_level).toFixed(1)}`).join(" ");
      g.push(html`<polyline class="series" data-series="${s.id}" stroke="${color}" points="${d}" />`);
    }
    const cx = x(last.ts), cy = y(last.battery_level);
    const fill = last.charging ? color : "var(--bg)";
    g.push(html`<circle data-series="${s.id}" cx="${cx.toFixed(1)}" cy="${cy.toFixed(1)}" r="2.5" fill="${fill}" stroke="${color}" stroke-width="1.25" />`);
  }
  series.forEach((s, i) => {
    const color = battColor(s.id);
    const last = s.last;
    const cx = x(last.ts), cy = y(last.battery_level);
    const ly = labelYs[i];
    const pct = last.battery_level != null ? last.battery_level + "%" : "—";
    g.push(html`<path class="leader" data-series="${s.id}" stroke="${color}" d="M ${(cx + 3.5).toFixed(1)} ${cy.toFixed(1)} L ${elbowX} ${ly.toFixed(1)} L ${(labelX - 2).toFixed(1)} ${ly.toFixed(1)}" />`);
    const icon = battChargeIcon(labelX, ly - 8, color, battChargeKind(last));
    g.push(html`<g class="batt-label" data-series="${s.id}">${icon}
      <text x="${labelX + 14}" y="${(ly + 4).toFixed(1)}" fill="${color}" font-size="12">
        <tspan font-weight="600">${s.label}</tspan>
        <tspan dx="6" font-variant-numeric="tabular-nums">${pct}</tspan>
      </text>
    </g>`);
  });
  setHTML(svg, html`${g}`);
  svg.setAttribute("viewBox", `0 0 ${W} ${H}`);
  for (const el of svg.querySelectorAll("[data-series]")) {
    const id = el.getAttribute("data-series");
    el.onmouseenter = () => { battFocus = id; battApplyFocus(); };
    el.onmouseleave = () => { battFocus = null; battApplyFocus(); };
  }
  battApplyFocus();
}
for (const el of $("batt-windows").children) {
  el.onclick = () => {
    battWin = el.dataset.win;
    for (const x of $("batt-windows").children) x.classList.toggle("sel", x === el);
    loadBattery(false);
  };
}
$("batt-refresh").onclick = () => loadBattery(true);

// ---- verify (🎯T138/🎯T139/🎯T149) ----------------------------------------
// One run is visible at a time behind per-run tabs. Snapshots never change the
// selected tab or step; a run that needs the owner draws attention through
// its tab badge. Step evidence loads on demand through verify_detail.
const verifyRuns = new Map();       // run_id -> latest RunView
let verifyNowRuns = [];             // Verify Now runs, shown in their entry's review box
const verifyTabEls = new Map();     // run_id -> tab button
const verifyStepSel = new Map();    // run_id -> selected step id
const verifyDrafts = new Map();     // "run:gate" -> unsent owner comment
let verifySelected = null;
let verifySeen = null;
let verifyWS = null;
let verifyCard = null;
let verifyDetailKey = "";
const verifyFinalShots = new Map(); // run_id -> {status, uri} for finished runs
function blinkVerifyBadge() {
  const el = $("verify-badge");
  el.classList.remove("blink");
  void el.offsetWidth;
  el.classList.add("blink");
  el.addEventListener("animationend", () => el.classList.remove("blink"), {once: true});
}
function verifyHashRun() {
  const m = /^#verify\/(.+)$/.exec(location.hash);
  return m ? decodeURIComponent(m[1]) : null;
}
// verifyLinkedRuns holds runs opened by a direct #verify/<run_id> link that
// are not (or no longer) on the live dashboard: dismissed runs, or runs from
// a previous daemon lifetime (🎯T147). They are read from
// /verify/runs/<id>/report.json on demand, rendered read-only alongside the
// live tabs, and never sent back to the hub — opening one does not retain
// it there. verifyLinkedMisses remembers an id that was not found, so a
// stale link does not refetch on every live snapshot.
const verifyLinkedRuns = new Map();  // run_id -> RunView-shaped, read-only
const verifyLinkedMisses = new Set();
let lastLiveRuns = [];
function applyVerifySnapshot(snap) {
  const all = snap.runs || [];
  verifyNowRuns = all.filter(r => r.focus_source);
  lastLiveRuns = all.filter(r => !r.focus_source);
  renderVerifyAll(lastLiveRuns);
}
function renderVerifyAll(liveRuns) {
  const linked = [...verifyLinkedRuns.values()].filter(r => !liveRuns.some(x => x.run_id === r.run_id));
  const runs = liveRuns.concat(linked);
  const running = liveRuns.filter(r => r.status === "running");
  const asking = liveRuns.filter(r => r.gate);
  const badge = $("verify-badge");
  badge.textContent = String(running.length);
  badge.classList.toggle("hidden", running.length === 0);
  if (verifySeen) {
    for (const r of liveRuns) {
      if (r.run_id && !verifySeen.has(r.run_id)) { blinkVerifyBadge(); break; }
    }
  }
  verifySeen = new Set(liveRuns.map(r => r.run_id).filter(Boolean));
  verifyRuns.clear();
  for (const r of runs) verifyRuns.set(r.run_id, r);
  const review = liveRuns.filter(r => r.status !== "running" && r.pending_review).length;
  const stat = [];
  if (running.length) stat.push(`${running.length} active`);
  if (asking.length) stat.push(`${asking.length} asking you`);
  if (review) stat.push(`${review} awaiting review`);
  if (liveRuns.length > running.length) stat.push(`${liveRuns.length - running.length} finished`);
  $("verify-stat").textContent = stat.length ? stat.join(" · ") : "no runs";

  if (verifySelected && !verifyRuns.has(verifySelected)) verifySelected = null;
  if (!verifySelected && runs.length) {
    // Only an empty selection is ever filled in; a chosen tab is never moved.
    const wanted = verifyHashRun();
    const pick = (wanted && verifyRuns.get(wanted)) || asking[0] || runs[runs.length - 1];
    verifySelected = pick.run_id;
  }
  renderVerifyTabs(runs);
  const host = $("verify-runs");
  if (!runs.length) {
    setHTML(host, html`<div class="empty">No verification runs.</div>`);
    verifyCard = null;
    maybeOpenHashRun();
    return;
  }
  if (!verifyCard) {
    host.replaceChildren();
    verifyCard = createVerifyCard();
    host.appendChild(verifyCard.el);
  }
  renderVerifyRun(verifyRuns.get(verifySelected), verifyCard);
  maybeOpenHashRun();
}
function refreshVerifyView() { renderVerifyAll(lastLiveRuns); }
// A direct link to a run the live snapshot does not carry (dismissed, or
// from a prior daemon lifetime) is opened read-only from its disk-backed
// report (🎯T147) instead of falling back to whatever tab happens to be
// selected.
async function maybeOpenHashRun() {
  const id = verifyHashRun();
  if (!id || verifyRuns.has(id) || verifyLinkedMisses.has(id)) return;
  let rep;
  try {
    const resp = await ownerFetch("/verify/runs/" + encodeURIComponent(id) + "/report.json");
    if (!resp.ok) { verifyLinkedMisses.add(id); return; }
    rep = await resp.json();
  } catch (e) { verifyLinkedMisses.add(id); return; }
  verifyLinkedRuns.set(id, {
    run_id: rep.run_id, workflow: rep.workflow, status: rep.status, owner: rep.owner,
    device: (rep.params || {}).device || "", reason: rep.reason, report_dir: rep.report_dir,
    log: rep.log || [], groups: rep.groups || [],
    steps: (rep.steps || []).map(sd => sd.step || {id: sd.step_id}),
    screenshot: rep.screenshot || "", linked: true,
  });
  if (verifyHashRun() === id) verifySelected = id;
  refreshVerifyView();
}
function renderVerifyTabs(runs) {
  const strip = $("verify-tabs");
  const wanted = new Set(runs.map(r => r.run_id));
  for (const [id, el] of verifyTabEls) {
    if (!wanted.has(id)) { el.remove(); verifyTabEls.delete(id); }
  }
  runs.forEach((run, index) => {
    let el = verifyTabEls.get(run.run_id);
    if (!el) {
      el = document.createElement("button");
      el.type = "button";
      el.className = "vtab";
      el.setAttribute("role", "tab");
      el.dataset.runId = run.run_id;
      el.onclick = () => selectVerifyRun(run.run_id);
      verifyTabEls.set(run.run_id, el);
    }
    if (strip.children[index] !== el) strip.insertBefore(el, strip.children[index] || null);
    const selected = run.run_id === verifySelected;
    el.classList.toggle("sel", selected);
    el.classList.toggle("attn", !!run.gate && !selected);
    el.setAttribute("aria-selected", selected ? "true" : "false");
    const badges = [];
    if (run.gate) badges.push(html`<span class="vbadge gate" title="An owner question is open on this run">● asks you</span>`);
    if (run.pending_review) badges.push(html`<span class="vbadge review" title="Entries awaiting your review">${run.pending_review} to review</span>`);
    if (run.needs_in_game) badges.push(html`<span class="vbadge ingame" title="Entries you marked for an in-game check">${run.needs_in_game} in game</span>`);
    setHTML(el, html`<span class="vtab-name">${run.workflow || "workflow"}</span>
      <span class="vtab-meta">${run.device || ""}${run.device ? " · " : ""}<span class="vstatus ${run.status || ""}">${run.status || ""}</span></span>
      ${badges.length ? html`<span class="vtab-badges">${badges}</span>` : ""}`);
  });
}
function selectVerifyRun(id) {
  if (!verifyRuns.has(id)) return;
  verifySelected = id;
  history.replaceState(null, "", "#verify/" + encodeURIComponent(id));
  renderVerifyTabs([...verifyRuns.values()]);
  renderVerifyRun(verifyRuns.get(id), verifyCard);
}
function createVerifyCard() {
  const el = document.createElement("section");
  el.className = "verify-run";
  el.setAttribute("role", "tabpanel");
  setHTML(el, html`<div class="verify-run-head"><h3 data-v="title"></h3><span data-v="status" class="vstatus"></span><span data-v="device" class="muted"></span><span data-v="owner" class="muted"></span></div>
    <p data-v="reason" class="muted vreason hidden"></p>
    <div data-v="gate-banner" class="gate-banner hidden"><span>This run is asking you a question.</span><button data-v="to-gate" class="sm" type="button">Show the question</button></div>
    <div class="verify-grid"><div class="vcol" data-v="steps-col"><div class="vsteps-head"><h2>Steps</h2><button type="button" data-v="next-top" class="vnext-top" aria-label="Next unassessed entry" title="Next unassessed entry">↓</button></div><div data-v="timeline"></div></div>
    <div data-v="live" class="vcol"><h2>Live</h2><p data-v="shot-empty" class="muted">No screenshot yet.</p>
    <img data-v="shot" class="verify-shot hidden" alt="Latest screenshot from this run">
    <h2>Log</h2><div data-v="log" class="verify-log"></div>
    <div data-v="gate" class="gate-sheet hidden" role="dialog" aria-label="Owner verification question">
      <h3 data-v="gate-prompt"></h3><p data-v="gate-meta" class="muted"></p>
      <p data-v="gate-hint" class="muted"></p>
      <div data-v="gate-precondition" class="vpre bad hidden"></div>
      <div data-v="gate-appraisal" class="gate-appraisal hidden"></div>
      <div data-v="gate-choices"></div>
      <label data-v="comment-wrap" class="hidden">Comment<textarea data-v="comment" class="verify-gate-comment"></textarea></label>
      <p data-v="gate-error" class="muted"></p><button data-v="abort" class="sm" type="button">Abort the run</button>
    </div></div>
    <div data-v="detail" class="vcol vdetail hidden"><div class="row"><button data-v="back" class="sm" type="button">← Live view</button></div>
      <h3 data-v="d-title"></h3><p data-v="d-meta" class="muted"></p><div data-v="d-body"></div></div>
    </div>`);
  const get = name => el.querySelector(`[data-v="${name}"]`);
  const card = {el, title: get("title"), status: get("status"), device: get("device"), owner: get("owner"),
    reason: get("reason"), banner: get("gate-banner"), timeline: get("timeline"), live: get("live"),
    shotEmpty: get("shot-empty"), shot: get("shot"), log: get("log"), logKey: "",
    gate: get("gate"), gatePrompt: get("gate-prompt"), gateMeta: get("gate-meta"), gateHint: get("gate-hint"),
    gateAppraisal: get("gate-appraisal"), gatePrecondition: get("gate-precondition"), choices: get("gate-choices"), commentWrap: get("comment-wrap"),
    comment: get("comment"), error: get("gate-error"), gateKey: "", currentGate: null,
    detail: get("detail"), dTitle: get("d-title"), dMeta: get("d-meta"), dBody: get("d-body")};
  get("abort").onclick = async () => {
    if (!card.currentGate) return;
    try {
      await callTool("verify_abort", {run_id: card.currentGate.run_id, reason: "aborted from the dashboard"});
      toast("aborted");
    } catch (e) { toast(e.message, true); }
  };
  get("back").onclick = () => selectVerifyStep(verifySelected, null);
  get("next-top").onclick = () => nextUnassessed(verifySelected, verifyStepSel.get(verifySelected) || null);
  get("to-gate").onclick = () => selectVerifyStep(verifySelected, null);
  card.comment.oninput = () => { if (card.gateKey) verifyDrafts.set(card.gateKey, card.comment.value); };
  return card;
}
function renderVerifyRun(run, card) {
  if (!run || !card) return;
  card.title.textContent = run.workflow || "workflow";
  card.status.textContent = run.status || "";
  card.status.className = "vstatus " + (run.status || "");
  card.device.textContent = run.device ? `device ${run.device}` : "";
  card.owner.textContent = run.owner ? `created by ${run.owner}` : "";
  card.reason.textContent = run.reason ? `${run.reason}${run.report_dir ? " · " + run.report_dir : ""}` : (run.report_dir || "");
  card.reason.classList.toggle("hidden", !card.reason.textContent);
  const stepID = verifyStepSel.get(run.run_id) || null;
  renderVerifyTimeline(run, card.timeline, stepID);
  const lines = run.log || [];
  const logKey = run.run_id + ":" + lines.length + ":" + (lines[lines.length - 1] || "");
  if (logKey !== card.logKey) {
    card.log.textContent = lines.join("\n");
    card.log.scrollTop = card.log.scrollHeight;
    card.logKey = logKey;
  }
  paintVerifyNow(card);
  const gate = run.gate || null;
  let shot = run.screenshot || (gate && gate.screenshot) || "";
  if (!shot && run.status !== "running") {
    const cached = verifyFinalShots.get(run.run_id);
    if (cached && cached.status === run.status) shot = cached.uri;
    else loadVerifyFinalShot(run, card);
  }
  shot = safeImg(shot);
  if (shot && shot !== card.shot.src) card.shot.src = shot;
  card.shot.classList.toggle("hidden", !shot);
  card.shotEmpty.classList.toggle("hidden", !!shot);
  renderVerifyGate(gate, card);
  card.banner.classList.toggle("hidden", !(gate && stepID));
  card.live.classList.toggle("hidden", !!stepID);
  card.detail.classList.toggle("hidden", !stepID);
  if (stepID) {
    const step = (run.steps || []).find(s => s.id === stepID);
    if (step) loadVerifyDetail(run, step, card);
  }
}
// A finished run's snapshot carries no image; fetch its last screenshot once.
async function loadVerifyFinalShot(run, card) {
  verifyFinalShots.set(run.run_id, {status: run.status, uri: ""});
  try {
    const d = await callTool("verify_detail", {run_id: run.run_id});
    verifyFinalShots.set(run.run_id, {status: run.status, uri: d.screenshot || ""});
    if (verifySelected === run.run_id) renderVerifyRun(verifyRuns.get(run.run_id), card);
  } catch (e) { verifyFinalShots.delete(run.run_id); }
}
function selectVerifyStep(runID, stepID) {
  if (!runID) return;
  if (stepID) verifyStepSel.set(runID, stepID); else verifyStepSel.delete(runID);
  verifyDetailKey = "";
  renderVerifyRun(verifyRuns.get(runID), verifyCard);
  // On a phone the detail pane stacks below the steps; bring it into view.
  // Step detail loads asynchronously, so it scrolls once it has rendered.
  verifyScrollToDetail = !!stepID && verifyPhone();
  if (!verifyPhone()) (stepID ? verifyCard.detail : verifyCard.live).scrollTop = 0;
  if (!stepID && verifyPhone()) verifyCard.live.scrollIntoView({block: "start"});
}
let verifyScrollToDetail = false;
function verifyPhone() { return window.matchMedia("(max-width: 720px)").matches; }
let verifyWSFails = 0;       // connections that closed before they opened
let verifyWSTimer = null;
// 1 s after the first failure, doubling to a cap, so a daemon that is down
// for a few seconds is found again soon and one that is down for long is not
// knocked at.
const VERIFY_RETRY_BASE_MS = 1000, VERIFY_RETRY_CAP_MS = 4000;
function verifyRetryDelay(fails) {
  return Math.min(VERIFY_RETRY_CAP_MS, VERIFY_RETRY_BASE_MS * 2 ** Math.max(0, fails - 1));
}
function restartVerifyWS() {
  verifyWSFails = 0;
  clearTimeout(verifyWSTimer);
  if (verifyWS) { const old = verifyWS; verifyWS = null; try { old.close(); } catch (e) {} }
  startVerifyWS();
}
function startVerifyWS() {
  // The live feed is the owner's (it carries what verify_status does). A
  // WebSocket cannot send a header, so the session rides as a second
  // subprotocol, which the daemon takes out before it answers.
  // With no session the daemon refuses it, unless its gate is off.
  const cred = storedAuth();
  const protocols = ["spyder.verify.v1"];
  if (cred) protocols.push("spyder-auth." + cred);
  const proto = location.protocol === "https:" ? "wss:" : "ws:";
  const ws = new WebSocket(proto + "//" + location.host + "/ws/verify", protocols);
  verifyWS = ws;
  let opened = false;
  ws.onopen = () => { opened = true; verifyWSFails = 0; };
  ws.onmessage = (ev) => {
    try { applyVerifySnapshot(JSON.parse(ev.data)); }
    catch (e) { $("verify-stat").textContent = "bad snapshot"; console.error(e); }
  };
  ws.onclose = async () => {
    if (verifyWS !== ws) return;
    if (!opened) {
      // A browser cannot tell a refused upgrade (403) from a daemon that is
      // not there: both are a close before open. Ask an owner route. Only
      // its 403 says the credential is missing or stale (the daemon made a
      // new one); then stop knocking. Anything else is an outage: keep the
      // credential and retry.
      verifyWSFails++;
      if (await probeOwner() === "refused") {
        if (verifyWS !== ws) return;
        $("verify-stat").textContent = LOCKED;
        return;
      }
      if (verifyWS !== ws) return;
    }
    $("verify-stat").textContent = "offline";
    verifyWSTimer = setTimeout(startVerifyWS, verifyRetryDelay(verifyWSFails));
  };
}
function verifyWho(s) {
  const mark = verifyWhoMark(s);
  if (!s.review) return mark;
  if (s.review === "in_game") return html`${mark}<span class="vwho ingame" title="Owner review: needs an in-game check">🎮 in game</span>`;
  const cls = s.reviewed ? "owner" : "owed";
  const title = s.reviewed ? "Owner review" : "Owner review incomplete (notes required)";
  return html`${mark}<span class="vwho ${cls}" title="${title}">✍ ${s.review}</span>`;
}
// A precondition the model says was not met makes the entry untrustworthy:
// the screen it was judged on may not have been the expected one.
function verifyUntrusted(s) {
  if (!s.untrusted) return html``;
  const why = s.precondition === "not_met" ? "Precondition not met" : "Precondition could not be checked";
  return html`<span class="vuntrusted" title="${why}: this entry may not show the expected screen, so its evidence and review may be untrustworthy">?</span>`;
}
function verifyWhoMark(s) {
  // 🤖 marks model evaluation; 👤 an owner answer; automation has no marker.
  if (s.evaluator === "owner" || s.evaluator === "preset") {
    const who = s.evaluator === "owner" ? "👤" : "⚙︎";
    const review = s.model_review === "confirmed" ? " 🤖✓" : s.model_review === "overridden" ? " 🤖✗" : "";
    const title = (s.evaluator === "owner" ? "Answered by the owner" : "Answered by a preset") +
      (review ? (s.model_review === "confirmed" ? ", confirming the model" : ", overriding the model") : "");
    return html`<span class="vwho ${s.evaluator}" title="${title}">${who}${review}</span>`;
  }
  if (s.appraised || s.evaluator === "model") {
    const title = s.type === "model" ? "Model step" : `Model appraisal${s.verdict ? ": " + s.verdict : ""}, awaiting owner confirmation`;
    const doubt = s.untrusted ? "?" : "";
    return html`<span class="vwho model${s.untrusted ? " doubt" : ""}" title="${title + (s.untrusted ? " (untrustworthy: precondition not met)" : "")}">🤖${s.verdict && s.type !== "model" ? " " + s.verdict : ""}${doubt}</span>`;
  }
  if (s.type === "human_gate" && s.status === "deferred" && !s.review) return html`<span class="vwho owed" title="Needs the owner">👤?</span>`;
  return html``;
}
function renderVerifyTimeline(run, host, selectedStep) {
  host.replaceChildren();
  const groups = new Map();
  for (const g of (run.groups || [])) {
    const details = document.createElement("details");
    details.className = "group";
    details.open = true;
    details.dataset.groupId = g.id;
    const summary = document.createElement("summary");
    summary.textContent = g.label || g.id;
    const body = document.createElement("div");
    body.className = "group-body";
    details.append(summary, body);
    groups.set(g.id, { id: g.id, parent: g.parent || "", el: details, summary, body, label: g.label || g.id, number: g.number || "" });
  }
  // Children are appended in outline order ("1.2" before "1.10"), so
  // subgroups and steps interleave as the flow runs.
  const placed = [];
  groups.forEach(rec => placed.push({number: rec.number, el: rec.el, into: (rec.parent && groups.get(rec.parent)) ? groups.get(rec.parent).body : host}));
  const stepEls = [];
  for (const s of (run.steps || [])) {
    const item = document.createElement("div");
    item.className = "vstep " + (s.status || "pending") + (s.id === selectedStep ? " sel" : "");
    item.dataset.stepId = s.id;
    item.dataset.groupId = s.group || "";
    item.tabIndex = 0;
    item.setAttribute("role", "button");
    item.setAttribute("aria-pressed", s.id === selectedStep ? "true" : "false");
    const mark = document.createElement("span");
    mark.className = "vmark";
    const text = document.createElement("div");
    text.className = "vtext";
    setHTML(text, html`<div>${verifyUntrusted(s)}${s.number ? html`<span class="vnum">${s.number}</span>` : ""}${s.label || s.id} ${verifyWho(s)}</div><div class="vid">${s.id}${s.choice_id ? " · choice=" + s.choice_id : ""}${s.status === "deferred" ? " · deferred" : ""}</div>`);
    item.append(mark, text);
    const pick = () => selectVerifyStep(run.run_id, s.id === selectedStep ? null : s.id);
    item.onclick = pick;
    item.onkeydown = (ev) => { if (ev.key === "Enter" || ev.key === " ") { ev.preventDefault(); pick(); } };
    const g = s.group && groups.get(s.group);
    placed.push({number: s.number || "", el: item, into: g ? g.body : host});
    stepEls.push(item);
  }
  const order = n => (n || "").split(".").map(x => x.padStart(6, "0")).join(".");
  placed.map((p, i) => ({...p, i}))
    .sort((a, b) => (a.number && b.number) ? (order(a.number) < order(b.number) ? -1 : order(a.number) > order(b.number) ? 1 : a.i - b.i) : a.i - b.i)
    .forEach(p => p.into.append(p.el));
  for (const rec of groups.values()) {
    const ids = new Set([rec.id]);
    let grew = true;
    while (grew) {
      grew = false;
      for (const other of groups.values()) {
        if (other.parent && ids.has(other.parent) && !ids.has(other.id)) {
          ids.add(other.id); grew = true;
        }
      }
    }
    const kids = stepEls.filter(el => ids.has(el.dataset.groupId || ""));
    const done = kids.length > 0 && kids.every(el => el.classList.contains("ok") || el.classList.contains("skipped"));
    const active = kids.some(el => el.classList.contains("running") || el.classList.contains("waiting_human") || el.classList.contains("sel"));
    rec.el.classList.toggle("done", done);
    rec.el.open = active || !done;
    const ok = kids.filter(el => el.classList.contains("ok") || el.classList.contains("skipped")).length;
    rec.summary.textContent = (rec.number ? rec.number + "  " : "") + rec.label + (kids.length ? `  ${ok}/${kids.length}` : "");
  }
}
async function loadVerifyDetail(run, step, card) {
  // Review fields are deliberately absent: a save must not re-render the
  // pane (and drop focus) while the owner is typing.
  const key = [run.run_id, step.id, step.status, step.evaluator, step.choice_id, step.model_review, step.verdict].join(":");
  if (key === verifyDetailKey) return;
  verifyDetailKey = key;
  card.dTitle.textContent = (step.number ? step.number + "  " : "") + (step.label || step.id);
  card.dMeta.textContent = "Loading…";
  card.dBody.replaceChildren();
  await whenCurrent("detail", () => verifyDetailKey,
    () => callTool("verify_detail", {run_id: run.run_id, step_id: step.id}),
    (d) => showVerifyDetail(run, step, card, d),
    (e) => { card.dMeta.textContent = e.message; verifyDetailKey = ""; });
}
function showVerifyDetail(run, step, card, d) {
  const meta = [step.id, step.type, step.status];
  if (step.judgment && step.type === "human_gate") meta.push(step.judgment + " judgment");
  if (step.duration_ms) meta.push(step.duration_ms + "ms");
  card.dMeta.textContent = meta.join(" · ");
  const parts = [];
  let hasSlot = false;
  const pre = d.precondition;
  if (pre) {
    const thumb = (d.precondition_images || []).find(i => i.data_uri);
    const img = thumb ? html`<img class="vdetail-img vpre-thumb" src="${safeImg(thumb.data_uri)}" alt="Frame the precondition check saw">` : "";
    if (pre.status === "met") {
      parts.push(html`<div class="vpre good">✓ Precondition met: ${pre.expected}${img}</div>`);
    } else {
      const head = pre.status === "not_met" ? "Precondition not met" : "Precondition could not be checked";
      const why = pre.status === "not_met" ? "Model: " + (pre.reason || "the screen did not match") : (pre.reason || "model error or timeout");
      parts.push(html`<div class="vpre bad"><span class="vpre-mark">?</span><div><b>${head}: this review may not be trustworthy.</b>
        <div>Expected: ${pre.expected}</div><div class="muted">${why} (${pre.attempts} checks)</div></div>${img}</div>`);
    }
  }
  if (d.prompt) {
    parts.push(html`<p class="vq">${d.prompt}</p>`);
    if (d.hint) parts.push(html`<p class="muted">${d.hint}</p>`);
  }
  for (const rec of (d.records || [])) {
    if (!rec.choice_id && !rec.comment) continue;
    const who = rec.answered_by === "owner" ? "Owner" : rec.answered_by === "preset" ? "Preset answer" : "Answer";
    const review = rec.model_review ? ` (${rec.model_review === "confirmed" ? "confirms" : "overrides"} the model)` : "";
    parts.push(html`<p><b>${who}:</b> ${rec.choice_id || ""}${review}${rec.comment ? " — " + rec.comment : ""}</p>`);
  }
  const a = d.appraisal;
  if (a) {
    let verdict;
    if (a.verdict) {
      const choice = (d.choices || []).find(c => c.id === a.verdict);
      verdict = html`<span class="vverdict ${a.outcome === "investigate" || a.verdict === "rejected" ? "bad" : "good"}">${a.verdict}</span>${choice ? " — " + choice.label : ""}`;
    } else {
      verdict = html`<span class="vverdict bad">no verdict</span>`;
    }
    const pending = step.type === "human_gate" && step.status === "deferred" ? html`<p class="muted">Pending owner confirmation; this is not an owner answer.</p>` : "";
    const doubt = step.untrusted ? html` <span class="vpre-mark" title="The model may have judged the wrong screen: its precondition was not met">?</span> <span class="vdoubt">untrustworthy: the precondition was ${step.precondition === "not_met" ? "not met" : "not checked"}</span>` : "";
    parts.push(html`<div class="vappraisal${step.untrusted ? " untrusted" : ""}"><div class="vappraisal-head">🤖 Model verdict: ${verdict}${doubt}</div>
      <p class="muted">${[a.provider, a.model].filter(Boolean).join(" / ") || "model unknown"}${a.duration_ms ? " · " + a.duration_ms + "ms" : ""}</p>${pending}
      ${a.error ? html`<p class="verr">${a.error}</p>` : ""}
      ${a.report ? html`<h2>Report</h2><pre class="vreport">${a.report}</pre>` : ""}</div>`);
    if (d.review_options) { parts.push(html`<div data-review-slot></div>`); hasSlot = true; }
    const imgs = d.images || [];
    if (imgs.length) parts.push(html`<h2>What the model reviewed</h2>`);
    for (const img of imgs) {
      parts.push(img.data_uri
        ? html`<figure class="vfig"><img class="vdetail-img" src="${safeImg(img.data_uri)}" alt="Image the model reviewed for ${step.id}"><figcaption class="vid">${img.path}</figcaption></figure>`
        : html`<p class="verr">${img.path}: ${img.error || "unavailable"}</p>`);
    }
  } else if (!parts.length) {
    parts.push(html`<p class="muted">Automated step. See the log for its output.</p>`);
  }
  if (d.review_options && !hasSlot) parts.push(html`<div data-review-slot></div>`);
  setHTML(card.dBody, html`${parts}`);
  const slot = card.dBody.querySelector("[data-review-slot]");
  if (slot) slot.replaceWith(renderVerifyReview(run.run_id, step, d));
  if (verifyScrollToDetail) {
    verifyScrollToDetail = false;
    card.detail.scrollIntoView({block: "start"});
  }
  for (const img of card.dBody.querySelectorAll(".vdetail-img")) {
    img.title = "Click to enlarge";
    img.onclick = () => {
      const box = $("verify-lightbox");
      box.querySelector("img").src = safeImg(img.src);
      box.classList.remove("hidden");
    };
  }
}
// Owner review of a model result or a pending owner gate. Saves while the
// owner types, Nagle-style: the first change goes out after a short
// coalescing pause; while a save is in flight, later changes accumulate and
// only the latest goes out when it returns. The database is the record.
const verifyReviewDrafts = new Map();   // "run:step" -> {finding, notes} not yet acknowledged
const verifyReviewSync = new Map();     // "run:step" -> {inflight, pending, timer, statusEl}
const REVIEW_COALESCE_MS = 400;
function renderVerifyReview(runID, step, d) {
  const key = runID + ":" + step.id;
  const saved = d.review || {};
  const draft = verifyReviewDrafts.get(key);
  const state = {finding: draft ? draft.finding : (saved.finding || ""), notes: draft ? draft.notes : (saved.notes || "")};
  const box = document.createElement("section");
  box.className = "vreview" + (step.untrusted ? " untrusted" : "");
  setHTML(box, html`<h2>${step.untrusted ? html`<span class="vpre-mark" title="Precondition not met or not checked: the screen may not have been right">?</span> ` : ""}Your review${step.number ? " of " + step.number : ""}</h2>
    ${step.stageable ? html`<div class="vnow" data-now-run="${runID}" data-now-step="${step.id}">
      <button type="button" class="vnow-btn" title="Put the app back into this entry's state on the device, without reassessing anything">▶ Verify now</button>
      <span class="vnow-status muted"></span></div>` : ""}
    <div class="vreview-findings" role="radiogroup" aria-label="Finding"></div>
    <label class="vreview-label">Notes<textarea class="vreview-notes" rows="5" placeholder="What you saw, what should change…"></textarea></label>
    <p class="vreview-status muted"></p>
    <button type="button" class="vreview-next" aria-label="Next unassessed entry" title="Next unassessed entry">↓</button>`);
  box.querySelector(".vreview-next").onclick = () => nextUnassessed(runID, step.id);
  const nowBtn = box.querySelector(".vnow-btn");
  if (nowBtn) nowBtn.onclick = async () => {
    nowBtn.disabled = true;
    box.querySelector(".vnow-status").textContent = "Starting…";
    try { await callTool("verify_now", {run_id: runID, step_id: step.id}); }
    catch (e) {
      // The pane may have been redrawn for another entry meanwhile.
      if (!box.isConnected) { toast("Verify now did not start: " + e.message, true); return; }
      box.querySelector(".vnow-status").textContent = "Could not start: " + e.message;
      nowBtn.disabled = false;
    }
  };
  setTimeout(() => paintVerifyNow(verifyCard), 0);
  const findings = box.querySelector(".vreview-findings");
  const notes = box.querySelector(".vreview-notes");
  const status = box.querySelector(".vreview-status");
  notes.value = state.notes;
  const hint = () => {
    const choice = (d.review_options || []).find(c => c.id === state.finding);
    return choice && choice.comment === "required" && !state.notes.trim() ? "Notes are required for this finding." : "";
  };
  const paint = () => {
    for (const b of findings.children) {
      const on = b.dataset.finding === state.finding;
      b.classList.toggle("sel", on);
      b.setAttribute("aria-checked", on ? "true" : "false");
    }
  };
  for (const c of (d.review_options || [])) {
    const b = document.createElement("button");
    b.type = "button";
    b.className = "vreview-finding" + (c.id === "other" ? " other" : c.id === "in_game" ? " ingame" : c.outcome === "investigate" || c.id === "fail" ? " bad" : c.id === "pass" ? " good" : "");
    b.dataset.finding = c.id;
    b.setAttribute("role", "radio");
    b.textContent = c.label || c.id;
    b.onclick = () => {
      state.finding = state.finding === c.id ? "" : c.id;
      paint();
      queueVerifyReview(runID, step.id, state, status, hint);
    };
    findings.appendChild(b);
  }
  paint();
  notes.oninput = () => {
    state.notes = notes.value;
    queueVerifyReview(runID, step.id, state, status, hint);
  };
  const sync = verifyReviewSync.get(key);
  if (sync) sync.statusEl = status;
  status.textContent = draft ? "Saving…" : saved.updated_at ? "Saved " + new Date(saved.updated_at).toLocaleString() : "Not reviewed yet. Changes save as you type.";
  if (hint()) status.textContent += " " + hint();
  return box;
}
// paintVerifyNow shows the latest Verify Now attempt for the entry in the
// open review box. Staging is best effort: on failure, check by hand.
function paintVerifyNow(card) {
  if (!card) return;
  const box = card.dBody.querySelector(".vnow");
  if (!box) return;
  const btn = box.querySelector(".vnow-btn");
  const status = box.querySelector(".vnow-status");
  const attempts = verifyNowRuns.filter(r => r.focus_source === box.dataset.nowRun && r.focus === box.dataset.nowStep);
  const run = attempts[attempts.length - 1];
  if (!run) {
    // Keep a just-clicked button disabled until its run appears.
    if (status.textContent !== "Starting…") btn.disabled = false;
    return;
  }
  // The entry's own device, not the run's default (an iPad gate in a run
  // whose device parameter is the phone).
  const focus = (run.steps || []).find(s => s.id === run.focus) || {};
  const target = focus.device || run.device;
  const device = target ? " on " + target : "";
  if (run.status === "running") {
    const current = (run.steps || []).find(s => s.status === "running");
    btn.disabled = true;
    status.textContent = "Staging" + device + "…" + (current ? " (" + (current.label || current.id) + ")" : "");
  } else if (run.status === "staged") {
    btn.disabled = false;
    btn.textContent = "▶ Verify again";
    status.textContent = "Ready" + device + ": the app is in this state now.";
  } else {
    btn.disabled = false;
    status.textContent = "Staging failed" + (run.reason ? ": " + run.reason : "") + ". Check it by hand.";
  }
}
// nextUnassessed selects the next entry awaiting review that the owner has not
// settled, in outline order after stepID, wrapping to the top.
function nextUnassessed(runID, stepID) {
  const run = verifyRuns.get(runID);
  if (!run) return;
  const order = n => (n || "").split(".").map(x => x.padStart(6, "0")).join(".");
  const steps = (run.steps || []).slice().sort((a, b) => order(a.number) < order(b.number) ? -1 : order(a.number) > order(b.number) ? 1 : 0);
  const here = steps.findIndex(s => s.id === stepID);
  for (let i = 1; i <= steps.length; i++) {
    const s = steps[(here + i + steps.length) % steps.length];
    if (s.id === stepID) continue;
    if (s.reviewable && !s.reviewed) {
      selectVerifyStep(runID, s.id);
      const row = document.querySelector(`.vstep[data-step-id="${CSS.escape(s.id)}"]`);
      if (row) row.scrollIntoView({block: "nearest"});
      return;
    }
  }
  toast("Nothing else awaits your review");
}
function queueVerifyReview(runID, stepID, state, statusEl, hint) {
  const key = runID + ":" + stepID;
  verifyReviewDrafts.set(key, {finding: state.finding, notes: state.notes});
  let st = verifyReviewSync.get(key);
  if (!st) { st = {inflight: false, pending: null, timer: 0, statusEl}; verifyReviewSync.set(key, st); }
  st.statusEl = statusEl;
  st.hint = hint;
  st.pending = {run_id: runID, step_id: stepID, finding: state.finding, notes: state.notes};
  statusEl.textContent = "Editing…";
  if (!st.inflight && !st.timer) st.timer = setTimeout(() => flushVerifyReview(key), REVIEW_COALESCE_MS);
}
async function flushVerifyReview(key) {
  const st = verifyReviewSync.get(key);
  st.timer = 0;
  if (!st.pending || st.inflight) return;
  const body = st.pending;
  st.pending = null;
  st.inflight = true;
  if (st.statusEl) st.statusEl.textContent = "Saving…";
  try {
    await callTool("verify_review", body);
    if (!st.pending) {
      verifyReviewDrafts.delete(key);
      if (st.statusEl) st.statusEl.textContent = "Saved " + new Date().toLocaleTimeString() + (st.hint && st.hint() ? " " + st.hint() : "");
    }
  } catch (e) {
    // Keep the draft. If the daemon was unreachable (a restart), retry on
    // its own; a refused review waits for the owner's next change.
    st.pending = st.pending || body;
    st.inflight = false;
    const unreachable = e instanceof TypeError || /HTTP 5\d\d/.test(e.message);
    if (st.statusEl) st.statusEl.textContent = unreachable ? "Not saved yet: daemon unreachable, retrying…" : "Not saved: " + e.message;
    if (unreachable && !st.timer) st.timer = setTimeout(() => flushVerifyReview(key), 2000);
    return;
  }
  st.inflight = false;
  if (st.pending) flushVerifyReview(key); // send what accumulated in flight
}
// sendPendingReviews sends what is waiting for a pause in the typing, and
// waits, briefly, for it to arrive.
async function sendPendingReviews() {
  for (let i = 0; i < 20; i++) {
    const waiting = [...verifyReviewSync].filter(([, st]) => st.pending || st.inflight);
    if (!waiting.length) return;
    for (const [key, st] of waiting) {
      if (st.inflight) continue;
      clearTimeout(st.timer);
      flushVerifyReview(key);
    }
    await new Promise(done => setTimeout(done, 100));
  }
}
// Leaving the page sends any unsent review without waiting for a pause.
window.addEventListener("pagehide", () => {
  for (const st of verifyReviewSync.values()) {
    if (!st.pending) continue;
    fetch("/api/v1/verify_review", {method: "POST", keepalive: true,
      headers: ownerHeaders({"Content-Type": "application/json"}), body: JSON.stringify(st.pending)});
  }
});
function renderVerifyGate(gate, card) {
  if (!gate) {
    card.gate.classList.add("hidden");
    card.gateKey = "";
    card.currentGate = null;
    card.comment.value = "";
    return;
  }
  card.gate.classList.remove("hidden");
  card.currentGate = gate;
  const key = `${gate.run_id}:${gate.step_id}`;
  if (key === card.gateKey) return;
  card.gateKey = key;
  card.comment.value = verifyDrafts.get(key) || "";
  card.error.textContent = "";
  card.gatePrompt.textContent = gate.prompt || "Check the device";
  const meta = [];
  if (gate.workflow) meta.push("workflow " + gate.workflow);
  if (gate.device) meta.push("device " + gate.device);
  const gateStep = ((verifyRuns.get(gate.run_id) || {}).steps || []).find(s => s.id === gate.step_id);
  if (gate.step_id) meta.push((gateStep && gateStep.number ? gateStep.number + " " : "") + gate.step_id);
  card.gateMeta.textContent = meta.join(" · ");
  card.gateHint.textContent = gate.hint || "";
  const p = gate.precondition;
  const doubtful = p && p.status !== "met";
  card.gatePrecondition.classList.toggle("hidden", !doubtful);
  if (doubtful) {
    setHTML(card.gatePrecondition, html`<span class="vpre-mark">?</span><div><b>${p.status === "not_met" ? "The model thinks this may not be the expected screen." : "The expected screen could not be checked."}</b>
      <div>Expected: ${p.expected}</div><div class="muted">${p.reason || ""}</div></div>`);
  }
  const a = gate.appraisal;
  card.gateAppraisal.classList.toggle("hidden", !a);
  if (a) {
    setHTML(card.gateAppraisal, html`<div>🤖 The model said <b>${a.verdict || "nothing usable"}</b>. Confirm it by choosing the same answer, or override it.</div>
      ${a.report ? html`<pre class="vreport">${a.report}</pre>` : ""}${a.error ? html`<p class="verr">${a.error}</p>` : ""}
      <button class="sm" type="button">See what the model reviewed</button>`);
    card.gateAppraisal.querySelector("button").onclick = () => selectVerifyStep(gate.run_id, gate.step_id);
  }
  const needs = gate.allow_comment || (gate.choices || []).some(c => c.comment === "required");
  card.commentWrap.classList.toggle("hidden", !needs);
  card.choices.replaceChildren();
  for (const c of (gate.choices || [])) {
    const b = document.createElement("button");
    b.type = "button";
    b.className = "gate-choice" + (a && a.verdict === c.id ? " model-pick" : "");
    b.textContent = (c.label || c.id) + (a && a.verdict === c.id ? "  🤖" : "");
    b.onclick = () => answerVerifyGate(gate, c, card);
    card.choices.appendChild(b);
  }
}
async function answerVerifyGate(gate, choice, card) {
  // An answer only ever goes to the run whose tab is selected.
  if (gate.run_id !== verifySelected) {
    card.error.textContent = "This question belongs to another run. Select its tab first.";
    return;
  }
  const required = choice.comment === "required";
  const text = card.comment.value.trim();
  if (required && !text) {
    card.error.textContent = "A comment is required for this answer.";
    return;
  }
  card.error.textContent = "";
  const key = `${gate.run_id}:${gate.step_id}`;
  try {
    await callTool("verify_answer", {
      run_id: gate.run_id, gate_id: gate.step_id, choice_id: choice.id, comment: text
    });
    verifyDrafts.delete(`${gate.run_id}:${gate.step_id}`);
    toast("answered " + choice.id);
  } catch (e) {
    // By now the card may be asking something else.
    if (card.gateKey === key) card.error.textContent = e.message;
    else toast("Answer not sent: " + e.message, true);
  }
}

refreshApps();
setInterval(refreshApps, 5000);
if (!redeeming) loadPasskeys();
$("verify-lightbox").onclick = () => $("verify-lightbox").classList.add("hidden");
document.addEventListener("keydown", (ev) => { if (ev.key === "Escape") $("verify-lightbox").classList.add("hidden"); });
if (!redeeming) startVerifyWS();
if (location.hash.startsWith("#verify")) showTab("verify");
else if (location.hash === "#battery") showTab("battery");
else if (location.hash === "#network") showTab("network");
else if (location.hash === "#idle") showTab("idle");
window.addEventListener("hashchange", () => {
  if (location.hash.startsWith("#verify")) {
    showTab("verify");
    const id = verifyHashRun();
    if (id && id !== verifySelected) {
      if (verifyRuns.has(id)) selectVerifyRun(id);
      else maybeOpenHashRun();
    }
  } else if (location.hash === "#battery") showTab("battery");
  else if (location.hash === "#network") showTab("network");
  else if (location.hash === "#idle") showTab("idle");
});
