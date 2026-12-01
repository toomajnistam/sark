"use strict";
// Minimal vanilla-JS client. No inline handlers (strict CSP).

const $ = (s, el = document) => el.querySelector(s);
const $$ = (s, el = document) => [...el.querySelectorAll(s)];
const S = {
  okModels: new Set(), // models whose last test passed (shown with ✓ in dropdowns)
  name: "agent", csrf: "agent", me: null,
  providers: [], projects: [], chats: [], servers: [], settings: null,
  sel: null,        // {type:'chat'|'project', id}
  chat: null,       // current chat object
  es: null,         // EventSource
  streamEl: null,   // streaming assistant body
  streamText: "",
  toolEls: {},      // call_id -> details element
  traceAfter: 0,
  running: false,
};

// ---------- helpers ----------
async function api(method, path, body) {
  const opt = { method, headers: { "X-Requested-With": S.csrf }, credentials: "same-origin" };
  if (body !== undefined) { opt.headers["Content-Type"] = "application/json"; opt.body = JSON.stringify(body); }
  const r = await fetch(path, opt);
  let data = null;
  try { data = await r.json(); } catch { /* empty */ }
  if (r.status === 401 && path !== "/api/login") { showLogin(); throw new Error("not logged in"); }
  if (!r.ok) throw new Error((data && data.error) || r.statusText);
  return data;
}
function h(tag, attrs = {}, ...kids) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v == null || v === false) continue;
    if (k === "class") el.className = v;
    else if (k.startsWith("on")) el.addEventListener(k.slice(2), v);
    else if (k === "text") el.textContent = v;
    else el.setAttribute(k, v === true ? "" : v);
  }
  for (const c of kids.flat()) if (c != null) el.append(c.nodeType ? c : document.createTextNode(String(c)));
  return el;
}
const esc = s => String(s).replace(/[&<>"']/g, c => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));
const money = v => "$" + (v || 0).toFixed(v >= 1 ? 2 : 4);
const fmtN = n => (n || 0).toLocaleString("en-US");
const show = (el, on = true) => el.classList.toggle("hidden", !on);

// Tiny, safe markdown: escape first, then format.
// Direction per paragraph: Persian text that starts with an English word
// ("Slint یک فریمورک…") must still read right-to-left.
const RTL_RE = /[\u0590-\u08FF\uFB1D-\uFDFF\uFE70-\uFEFF]/g, LTR_RE = /[A-Za-z\u00C0-\u024F]/g;
function textDir(t) {
  const r = (t.match(RTL_RE) || []).length, l = (t.match(LTR_RE) || []).length;
  if (!r && !l) return "";
  return r >= l * 0.3 ? "rtl" : "ltr";
}
function fixDir(root) {
  root.querySelectorAll("p,li,h1,h2,h3,h4,h5,h6,blockquote,td,th,ul,ol,table").forEach(el => {
    const d = textDir(el.textContent); if (d) el.dir = d;
  });
  return root;
}
function md(src) {
  const blocks = [];
  let s = String(src || "").replace(/```([\w+-]*)\n?([\s\S]*?)```/g, (_, lang, code) => {
    blocks.push(`<pre><code>${esc(code.replace(/\n$/, ""))}</code></pre>`);
    return `\u0000${blocks.length - 1}\u0000`;
  });
  s = esc(s);
  s = s.replace(/`([^`\n]+)`/g, "<code>$1</code>")
       .replace(/\*\*([^*\n]+)\*\*/g, "<strong>$1</strong>")
       .replace(/(^|[\s(])_([^_\n]+)_(?=[\s).,!?]|$)/g, "$1<em>$2</em>")
       .replace(/\[([^\]]+)\]\((https?:\/\/[^)\s]+)\)/g, '<a href="$2" target="_blank" rel="noopener noreferrer">$1</a>');
  const out = [];
  let list = null;
  for (const line of s.split("\n")) {
    const m = line.match(/^\s*([-*]|\d+\.)\s+(.*)$/);
    if (m) {
      const t = /\d/.test(m[1]) ? "ol" : "ul";
      if (!list || list.t !== t) { if (list) out.push(`</${list.t}>`); list = { t }; out.push(`<${t}>`); }
      out.push(`<li>${m[2]}</li>`); continue;
    }
    if (list) { out.push(`</${list.t}>`); list = null; }
    const hm = line.match(/^(#{1,3})\s+(.*)$/);
    if (hm) { out.push(`<h${hm[1].length}>${hm[2]}</h${hm[1].length}>`); continue; }
    out.push(line === "" ? "\n" : line + "<br>");
  }
  if (list) out.push(`</${list.t}>`);
  let html = out.join("").replace(/(<br>)+\n/g, "</p><p>").replace(/\n+/g, "</p><p>");
  html = "<p>" + html + "</p>";
  html = html.replace(/<p>(<\/?(ul|ol|h\d|pre)[^>]*>)/g, "$1").replace(/(<\/(ul|ol|h\d|pre)>)<\/p>/g, "$1").replace(/<p><\/p>/g, "");
  return html.replace(/\u0000(\d+)\u0000/g, (_, i) => blocks[+i]);
}

// ---------- theme / direction ----------
function applyPrefs() {
  const t = localStorage.getItem("theme") || "auto";
  if (t === "auto") document.documentElement.removeAttribute("data-theme");
  else document.documentElement.setAttribute("data-theme", t);
  document.documentElement.dir = localStorage.getItem("dir") || "ltr";
}
$("#btnTheme").addEventListener("click", () => {
  const order = ["auto", "light", "dark"];
  const cur = localStorage.getItem("theme") || "auto";
  localStorage.setItem("theme", order[(order.indexOf(cur) + 1) % 3]);
  applyPrefs();
});
$("#btnDir").addEventListener("click", () => {
  localStorage.setItem("dir", document.documentElement.dir === "rtl" ? "ltr" : "rtl");
  applyPrefs();
});
applyPrefs();

// ---------- auth ----------
function showLogin() { show($("#login"), true); show($("#app"), false); }
$("#loginForm").addEventListener("submit", async e => {
  e.preventDefault();
  const f = e.target;
  $("#loginError").textContent = "";
  try {
    await api("POST", "/api/login", { username: f.username.value, password: f.password.value });
    f.password.value = "";
    await boot();
  } catch (err) { $("#loginError").textContent = err.message; }
});
$("#btnLogout").addEventListener("click", async () => { await api("POST", "/api/logout"); location.reload(); });

// ---------- data loading ----------
async function loadAll() {
  [S.providers, S.projects, S.chats, S.servers, S.settings] = await Promise.all([
    api("GET", "/api/providers"), api("GET", "/api/projects"), api("GET", "/api/chats"),
    api("GET", "/api/servers"), api("GET", "/api/settings"),
  ]);
  renderNav();
}

function renderNav() {
  const nav = $("#navList");
  nav.replaceChildren();
  const chatItem = c => h("div", {
    class: "nav-item" + (S.sel && S.sel.type === "chat" && S.sel.id === c.id ? " active" : ""),
    title: c.title, onclick: () => openChat(c.id),
  }, c.state === "running" ? h("span", { class: "dot" }) : null, h("span", { class: "t", dir: "auto", text: c.title }),
    h("button", { class: "x", title: "Delete chat", onclick: ev => { ev.stopPropagation(); deleteChat(c.id); } }, "✕"));
  if (S.projects.length) {
    nav.append(h("h4", { text: "Projects" }));
    for (const p of S.projects) {
      nav.append(h("div", {
        class: "nav-item project" + (S.sel && S.sel.type === "project" && S.sel.id === p.id ? " active" : ""),
        onclick: () => openProject(p.id),
      }, h("span", { text: "▸" }), h("span", { class: "t", dir: "auto", text: p.name })));
      const kids = S.chats.filter(c => c.project_id === p.id);
      if (kids.length) nav.append(h("div", { class: "nav-children" }, kids.map(chatItem)));
    }
  }
  const loose = S.chats.filter(c => !c.project_id || !S.projects.some(p => p.id === c.project_id));
  nav.append(h("h4", { text: "Chats" }));
  if (!loose.length) nav.append(h("div", { class: "muted small", style: "padding:4px 8px", text: "No chats yet" }));
  loose.forEach(c => nav.append(chatItem(c)));
}

function closeStream() { if (S.es) { S.es.close(); S.es = null; } }

function setView(v) {
  show($("#empty"), v === "empty");
  show($("#chatView"), v === "chat");
  show($("#projectView"), v === "project");
  $("#sidebar").classList.remove("open");
}

// ---------- projects ----------
async function openProject(id) {
  closeStream();
  S.sel = { type: "project", id }; S.chat = null;
  const p = S.projects.find(x => x.id === id);
  if (!p) return;
  setView("project");
  const f = $("#projectForm");
  f.name.value = p.name; f.workdir.value = p.workdir; f.instructions.value = p.instructions;
  f.github_repo.value = p.github_repo || ""; f.github_branch.value = p.github_branch || ""; f.github_mode.value = p.github_mode || "pr";
  $("#ghProjectMsg").textContent = ""; ghProjectHint();
  fillServerSelect(f.server_id, p.server_id);
  $("#projectMsg").textContent = "";
  $("#projectTitle").textContent = p.name;
  renderNav();
  resetTrace();
  setProjectTab(S.ptab || "files");
}
function setProjectTab(t) {
  S.ptab = t;
  $$("#projectTabs button").forEach(b => b.classList.toggle("on", b.dataset.ptab === t));
  show($("#filesPane"), t === "files");
  show($("#projectForm"), t === "settings");
  $("#projectView").classList.toggle("files-mode", t === "files");
  if (t === "files") filesOpen(S.sel.id);
}
$$("#projectTabs button").forEach(b => b.addEventListener("click", () => setProjectTab(b.dataset.ptab)));
function fillServerSelect(sel, value) {
  sel.replaceChildren(h("option", { value: "0", text: "— none —" }), ...S.servers.map(s => h("option", { value: s.id, text: s.name })));
  sel.value = String(value || 0);
}
$("#btnNewProject").addEventListener("click", async () => {
  const name = prompt("Project name");
  if (!name) return;
  try {
    const p = await api("POST", "/api/projects", { name });
    await loadAll(); openProject(p.id);
  } catch (e) { alert(e.message); }
});
$("#projectForm").addEventListener("submit", async e => {
  e.preventDefault();
  const f = e.target;
  try {
    await api("PUT", "/api/projects/" + S.sel.id, { name: f.name.value, workdir: f.workdir.value, server_id: +f.server_id.value, instructions: f.instructions.value,
      github_repo: f.github_repo.value, github_branch: f.github_branch.value, github_mode: f.github_mode.value });
    $("#projectMsg").textContent = "Saved."; await loadAll();
  } catch (err) { $("#projectMsg").textContent = err.message; }
});
function ghProjectHint() {
  const f = $("#projectForm");
  const repo = f.github_repo.value.trim();
  let t = "";
  if (repo) {
    t = f.workdir.value.trim() ? "Checkout: the working directory above." : "Checkout: a folder for this repo inside the sark workspace (or set a working directory above).";
    if (f.github_mode.value === "push") t += " Push mode: every publish goes straight to the base branch and asks for your approval unless the host approval mode is Autonomous.";
    else t += " PR mode: each chat gets its own branch and pull request; nothing reaches the base branch until you merge.";
  }
  $("#ghProjectHint").textContent = t;
}
for (const n of ["github_repo", "github_mode", "workdir"]) $("#projectForm")[n].addEventListener("input", ghProjectHint);
$("#btnProjectGhTest").addEventListener("click", async () => {
  const f = $("#projectForm"), msg = $("#ghProjectMsg");
  msg.textContent = "Saving and testing…";
  try {
    await api("PUT", "/api/projects/" + S.sel.id, { name: f.name.value, workdir: f.workdir.value, server_id: +f.server_id.value, instructions: f.instructions.value,
      github_repo: f.github_repo.value, github_branch: f.github_branch.value, github_mode: f.github_mode.value });
    await loadAll();
    const r = await api("POST", "/api/projects/" + S.sel.id + "/github-test");
    msg.textContent = `✓ ${r.repo} (${r.private ? "private" : "public"}, default branch ${r.default_branch})` + (r.can_push ? "" : " — warning: your account cannot push to it");
  } catch (err) { msg.textContent = "✗ " + err.message; }
});
$("#btnProjectDelete").addEventListener("click", async () => {
  if (!confirm("Delete this project? Its chats are kept.")) return;
  await api("DELETE", "/api/projects/" + S.sel.id);
  S.sel = null; await loadAll(); setView("empty");
});
$("#btnProjectNewChat").addEventListener("click", () => newChat(S.sel.id));

// ---------- chats ----------
async function deleteChat(id) {
  const c = S.chats.find(x => x.id === id);
  if (!confirm(`Delete chat "${c ? c.title : id}"? Its messages and history are removed for good.`)) return;
  try {
    await api("DELETE", "/api/chats/" + id);
    if (S.sel && S.sel.type === "chat" && S.sel.id === id) { closeStream(); S.sel = null; S.chat = null; setView("empty"); }
    await loadAll();
  } catch (e) { alert(e.message); }
}
$("#btnChatDelete").addEventListener("click", () => { if (S.sel && S.sel.type === "chat") deleteChat(S.sel.id); });
async function newChat(projectId = 0) {
  try {
    const c = await api("POST", "/api/chats", { project_id: projectId || 0 });
    await loadAll(); openChat(c.id); $("#input").focus();
  } catch (e) { alert(e.message); }
}
$("#btnNewChat").addEventListener("click", () => newChat(S.sel && S.sel.type === "project" ? S.sel.id : 0));

async function openChat(id) {
  closeStream();
  S.running = false; workingLine(false);
  S.sel = { type: "chat", id };
  const data = await api("GET", "/api/chats/" + id);
  S.chat = data.chat; S.priced = data.priced;
  setView("chat");
  renderNav();
  renderChatHead();
  S.undoTurns = null;
  renderMessages(data.messages);
  markUndo(data.undo_turns); renderPlan(data.plan);
  resetTrace();
  setRunning(data.running);
  updateBanner();
  if (data.running) connectStream();
}

function renderChatHead() {
  const c = S.chat;
  $("#chatTitle").value = c.title;
  show($("#btnChatFiles"), !!c.project_id);
  $("#chatCap").value = c.cost_cap;
  updateCost(c.cost);
  setState(c.state);
  const ps = $("#chatProvider");
  ps.replaceChildren(...S.providers.map(p => h("option", { value: p.id, text: p.name })));
  if (!S.providers.length) ps.append(h("option", { value: "0", text: "No providers — add in Settings" }));
  ps.value = String(c.provider_id || (S.providers[0] && S.providers[0].id) || 0);
  const pj = $("#chatProject");
  pj.replaceChildren(h("option", { value: "0", text: "No project" }), ...S.projects.map(p => h("option", { value: p.id, text: p.name })));
  pj.value = String(c.project_id || 0);
  loadModels(+ps.value);
}
// Model pickers: a <select> filled from the provider's model list, keeping the
// current value even if it isn't listed, plus "Other…" to type any model id.
const OTHER = "__other__";
function fillModelSelect(sel, models, current, emptyText) {
  const list = [...(models || [])];
  if (current && !list.includes(current)) list.unshift(current);
  sel.replaceChildren(
    h("option", { value: "", text: emptyText || (list.length ? "— choose a model —" : "— no models listed —") }),
    ...list.map(m => h("option", { value: m, text: S.okModels.has(m) ? "✓ " + m : m })),
    h("option", { value: OTHER, text: "Other (type model id)…" }));
  sel.value = current || "";
  sel.dataset.prev = sel.value;
}
// Returns the chosen model id, asking for one on "Other…"; null = cancelled.
function pickedModel(sel) {
  if (sel.value !== OTHER) { sel.dataset.prev = sel.value; return sel.value; }
  const v = (prompt("Model id:", sel.dataset.prev || "") || "").trim();
  if (!v) { sel.value = sel.dataset.prev || ""; return null; }
  if (![...sel.options].some(o => o.value === v)) sel.insertBefore(h("option", { value: v, text: v }), sel.options[1]);
  sel.value = v; sel.dataset.prev = v;
  return v;
}
async function providerModelList(pid) {
  if (!pid) return [];
  try {
    const r = await api("GET", `/api/providers/${pid}/models?detail=1`);
    (r.ok || []).forEach(m => S.okModels.add(m));
    return r.models || [];
  } catch { return []; }
}
async function loadModels(pid) {
  const sel = $("#chatModel");
  const cur = S.chat ? S.chat.model : "";
  fillModelSelect(sel, [], cur, "Loading models…");
  const models = await providerModelList(pid);
  if (S.chat && S.chat.model === cur) fillModelSelect(sel, models, cur);
}
function updateTokens() {
  const c = S.chat || {};
  const tin = c.tokens_in || 0, tout = c.tokens_out || 0;
  $("#chatTokens").textContent = `${fmtTok(tin + tout)} tokens · in ${fmtTok(tin)} / out ${fmtTok(tout)}`;
  $("#chatTokens").title = `Total tokens used in this chat: ${fmtN(tin + tout)} (input ${fmtN(tin)}, output ${fmtN(tout)})`;
}
function fmtTok(n) {
  if (n >= 1e6) return (n / 1e6).toFixed(n >= 1e7 ? 0 : 1) + "M";
  if (n >= 1e3) return (n / 1e3).toFixed(n >= 1e4 ? 0 : 1) + "k";
  return String(n);
}
function updateCost(total) {
  if (S.chat) S.chat.cost = total;
  updateTokens();
  $("#chatCost").textContent = money(total) + (S.priced === false ? " (unpriced model)" : "");
}
function setState(st) {
  const b = $("#chatState");
  b.textContent = st || "idle";
  b.className = "badge " + (st || "");
  if (S.chat) S.chat.state = st;
}
async function patchChat(body) {
  if (!S.chat) return;
  S.chat = await api("PUT", "/api/chats/" + S.chat.id, body);
  const i = S.chats.findIndex(c => c.id === S.chat.id);
  if (i >= 0) S.chats[i] = S.chat;
}
$("#chatTitle").addEventListener("change", async e => { await patchChat({ title: e.target.value }); renderNav(); });
$("#chatCap").addEventListener("change", async e => { await patchChat({ cost_cap: +e.target.value }); updateBanner(); });
$("#chatProvider").addEventListener("change", async e => {
  const p = S.providers.find(x => x.id === +e.target.value);
  await patchChat({ provider_id: +e.target.value, model: (p && p.default_model) || "" });
  loadModels(+e.target.value);
});
$("#chatModel").addEventListener("change", async e => {
  const m = pickedModel(e.target);
  if (m === null) return;
  await patchChat({ model: m });
  S.priced = undefined; updateCost(S.chat.cost);
});
$("#btnMakeDefault").addEventListener("click", async e => {
  if (!S.chat || !S.chat.model) { alert("Pick a model first."); return; }
  const pid = S.chat.provider_id || +$("#chatProvider").value;
  const all = confirm(`Make ${S.chat.model} the default model for new chats.\n\nOK = also switch every existing chat to it\nCancel = only new chats`);
  try {
    const r = await api("POST", "/api/default-model", { provider_id: pid, model: S.chat.model, all_chats: all });
    S.settings = await api("GET", "/api/settings");
    if (all) { S.chats = await api("GET", "/api/chats"); }
    e.target.textContent = all ? `★ Default (${r.chats_updated} chats)` : "★ Default set";
    setTimeout(() => { e.target.textContent = "★ Make default"; }, 2500);
  } catch (err) { alert(err.message); }
});
$("#chatProject").addEventListener("change", async e => { await patchChat({ project_id: +e.target.value }); renderNav(); });

// ---------- plan & undo ----------
function renderPlan(items) {
  const box = $("#planBox");
  if (!items || !items.length) { show(box, false); return; }
  const done = items.filter(i => i.status === "done").length;
  const cur = items.find(i => i.status === "in_progress");
  const open = box.querySelector("details") ? box.querySelector("details").open : false;
  const icon = st => st === "done" ? "✓" : st === "in_progress" ? "▶" : "○";
  box.replaceChildren(h("details", { open },
    h("summary", { dir: "auto" }, h("b", { text: `Plan ${done}/${items.length}` }), cur ? " · " + cur.text : (done === items.length ? " · done" : "")),
    h("ol", {}, ...items.map(i => h("li", { class: "plan-" + i.status, dir: "auto" }, h("span", { class: "pi", text: icon(i.status) }), " " + i.text)))));
  show(box, true);
}
// Undo buttons on user messages whose turn (or a later one) changed files.
function markUndo(turns) {
  S.undoTurns = turns || {};
  const ids = Object.keys(S.undoTurns).map(Number);
  document.querySelectorAll("#messages .msg.user").forEach(el => {
    const id = +el.dataset.id; let btn = el.querySelector(".undo-btn");
    const n = ids.filter(t => t >= id).reduce((a, t) => a + S.undoTurns[t], 0);
    if (!n || !ids.includes(id)) { if (btn) btn.remove(); return; }
    if (!btn) {
      btn = h("button", { class: "undo-btn small", type: "button" });
      btn.addEventListener("click", async () => {
        if (!confirm("Put back every file sark changed from this message on? (Only changes made with its file tools; shell commands are not undone.)")) return;
        try {
          const r = await api("POST", `/api/chats/${S.chat.id}/undo`, { from: id });
          notice("↺ Restored: " + r.files.join(", ") + (r.error ? " — some failed: " + r.error : ""));
          await refreshChatExtras();
        } catch (err) { notice(err.message, true); }
      });
      el.append(btn);
    }
    btn.textContent = `↺ Undo file changes (${n})`;
    btn.title = "Restore the files sark changed from this message on";
  });
}
async function refreshChatExtras() {
  if (!S.chat) return;
  try { const d = await api("GET", "/api/chats/" + S.chat.id); markUndo(d.undo_turns); renderPlan(d.plan); } catch { /* ignore */ }
}

// ---------- messages ----------
function renderMessages(msgs) {
  const box = $("#messages");
  box.replaceChildren();
  S.toolEls = {}; S.streamEl = null; S.streamText = "";
  rendered.clear();
  for (const m of msgs) { rendered.add(m.id); appendMessage(m); }
  scrollDown(true);
}
function scrollDown(force) {
  const box = $("#messages");
  if (force || box.scrollHeight - box.scrollTop - box.clientHeight < 160) box.scrollTop = box.scrollHeight;
}
function argPreview(name, args) {
  if (!args) return "";
  return args.command || args.path || JSON.stringify(args);
}
function toolBlock(tc) {
  let args = tc.args;
  if (typeof args === "string") { try { args = JSON.parse(args); } catch { /* keep */ } }
  const el = h("details", { class: "tool" },
    h("summary", {}, h("span", { class: "tname", text: tc.name }),
      tc.server || (args && args.server) ? h("span", { class: "muted", text: "@" + (args.server || "") }) : null,
      h("span", { class: "targ", text: argPreview(tc.name, args) }),
      h("span", { class: "tstat", text: "…" })),
    h("pre", { text: JSON.stringify(args, null, 2) }));
  S.toolEls[tc.id] = el;
  return el;
}
function appendMessage(sm) {
  const m = sm.msg, box = $("#messages");
  if (m.role === "user") {
    let text = m.content || "", note = null;
    const END = "[/Editor changes]";
    if (text.startsWith("[Editor changes]") && text.includes(END)) {
      const i = text.indexOf(END);
      const block = text.slice("[Editor changes]".length, i).trim();
      const files = (block.match(/^\+\+\+ b\/(.+)$/gm) || []).map(x => x.slice(6));
      note = h("details", { class: "editor-note" }, h("summary", { text: "✎ Your editor changes" + (files.length ? ": " + files.join(", ") : "") }), h("pre", { dir: "ltr", text: block }));
      text = text.slice(i + END.length).trim();
    }
    let undoNote = null;
    if (text.startsWith("[Undo]")) {
      const lines = text.split("\n"), keep = [];
      let notes = [];
      for (const l of lines) (l.startsWith("[Undo]") && !keep.length ? notes : keep).push(l);
      undoNote = h("div", { class: "editor-note muted small", text: "↺ Earlier file changes were undone" });
      text = keep.join("\n").trim();
    }
    const imgs = (m.images || []).length ? h("div", { class: "msg-images" }, ...m.images.map(im => h("img", { src: `data:${im.mime};base64,${im.data}`, alt: "attached image", onclick: ev => window.open().document.write(`<img src="${ev.target.src}" style="max-width:100%">`) }))) : null;
    if (text === "(image attached)") text = "";
    const att = []; // collapse attached text files into a details block
    text = text.replace(/\n*\[Attached file: ([^\]]+)\]\n```\n([\s\S]*?)\n```/g, (_, name, body) => { att.push(h("details", { class: "editor-note" }, h("summary", { text: "📄 " + name }), h("pre", { dir: "ltr", text: body }))); return ""; }).trim();
    const el = h("div", { class: "msg user", "data-id": sm.id }, h("div", { class: "body", dir: "auto" }, undoNote, note, imgs, ...att, text));
    box.append(el);
    if (S.undoTurns) markUndo(S.undoTurns);
  } else if (m.role === "assistant") {
    if (S.streamEl) { S.streamEl.closest(".msg").remove(); S.streamEl = null; S.streamText = ""; }
    const body = h("div", { class: "body", dir: "auto" });
    body.innerHTML = md(m.content || ""); fixDir(body);
    const wrap = h("div", { class: "msg assistant" + ((m.content || "").trim() ? "" : " steps-only") }, body);
    (m.tool_calls || []).forEach(tc => wrap.append(toolBlock(tc)));
    if (sm.input_tokens || sm.output_tokens || sm.cost) {
      wrap.append(h("div", { class: "usage", dir: "ltr", text: `in ${fmtN(sm.input_tokens)} · out ${fmtN(sm.output_tokens)} · ${money(sm.cost)}${sm.model ? " · " + sm.model : ""}` }));
    }
    box.append(wrap);
  } else if (m.role === "tool") {
    const el = S.toolEls[m.tool_call_id];
    const out = h("div", {}, h("pre", { class: "out", text: m.content }),
      ...(m.images || []).map(im => h("img", { class: "shot", src: `data:${im.mime};base64,${im.data}`, alt: "screenshot" })));
    if (el) {
      el.append(out);
      const st = $(".tstat", el);
      st.textContent = m.is_error ? "error" : "done";
      st.className = "tstat " + (m.is_error ? "err" : "ok");
    } else {
      box.append(h("details", { class: "tool" }, h("summary", {}, h("span", { class: "tname", text: m.tool_name || "tool" }), h("span", { class: "targ", text: "result" })), out));
    }
  }
  scrollDown();
}
function notice(text, err) {
  $("#messages").append(h("div", { class: "notice" + (err ? " err" : ""), dir: "auto", text }));
  scrollDown();
}
function onDelta(t) {
  if (!S.streamEl) {
    if (S.running) { const w = $("#workingBtn .wl-text"); if (w) w.textContent = "Writing"; }
    S.streamEl = h("div", { class: "body streaming", dir: "auto" });
    $("#messages").append(h("div", { class: "msg assistant" }, S.streamEl));
    S.streamText = "";
  }
  S.streamText += t;
  S.streamEl.innerHTML = md(S.streamText); fixDir(S.streamEl);
  scrollDown();
}
function approvalCard(d) {
  const card = h("div", { class: "approval", id: "appr-" + d.call_id },
    h("div", {}, h("strong", { text: "Approval needed: " }), h("code", { text: d.name }), d.args && d.args.server ? h("span", { class: "muted", text: " on " + d.args.server }) : null),
    h("pre", { text: d.args && d.args.command ? d.args.command : JSON.stringify(d.args, null, 2) }),
    h("div", { class: "row" },
      h("button", { class: "primary", onclick: () => answer(d.call_id, true) }, "Approve"),
      h("button", { title: "Approve this and everything else until this task ends", onclick: () => api("POST", `/api/chats/${S.chat.id}/approve`, { all: true }) }, "Approve all"),
      h("button", { class: "danger", onclick: () => answer(d.call_id, false) }, "Deny")));
  $("#messages").append(card);
  scrollDown(true);
}
async function answer(callId, ok) {
  await api("POST", `/api/chats/${S.chat.id}/approve`, { call_id: callId, approved: ok });
}

// ---------- run control ----------
function setRunning(on) {
  S.running = on;
  show($("#btnSend"), !on);
  show($("#btnStop"), on);
  show($("#btnPause"), on);
  const st = S.chat && S.chat.state;
  show($("#btnResume"), !on && ["paused", "capped", "stopped", "error"].includes(st));
  $("#chatProvider").disabled = on; $("#chatModel").disabled = on;
}
function updateBanner() {
  const b = $("#banner"), c = S.chat;
  if (!c) return show(b, false);
  let t = "";
  if (c.state === "capped" || (c.cost_cap > 0 && c.cost >= c.cost_cap)) t = `Cost cap reached (${money(c.cost)} of ${money(c.cost_cap)}). Raise the cap above, then Resume.`;
  else if (c.state === "paused") t = "Paused. You can switch the model, then Resume to continue the same conversation.";
  b.textContent = t; show(b, !!t && !S.running);
}
function connectStream() {
  closeStream();
  const id = S.chat.id;
  const es = new EventSource(`/api/chats/${id}/stream`);
  S.es = es;
  es.onmessage = ev => {
    if (!S.chat || S.chat.id !== id) { es.close(); return; }
    handleEvent(JSON.parse(ev.data));
  };
  es.onerror = () => {
    // connection dropped without an "end" event: reload the chat and re-attach
    es.close();
    if (S.es === es) S.es = null;
    setTimeout(() => { if (S.chat && S.chat.id === id && !S.es) openChat(id); }, 1500);
  };
}
// Message ids already on screen. The server replays the whole run on every
// (re)connect, so replayed messages are skipped here.
const rendered = new Set();
function handleEvent(e) {
  switch (e.type) {
    case "delta": onDelta(e.data); break;
    case "message":
      if (rendered.has(e.data.id)) {
        if (e.data.msg.role === "assistant" && S.streamEl) { S.streamEl.closest(".msg").remove(); S.streamEl = null; S.streamText = ""; }
        break;
      }
      rendered.add(e.data.id);
      appendMessage(e.data); break;
    case "approval": if (!document.getElementById("appr-" + e.data.call_id)) approvalCard(e.data); break;
    case "approval_done": { const el = document.getElementById("appr-" + e.data.call_id); if (el) el.replaceWith(h("div", { class: "notice step-note", text: e.data.approved ? "Approved" : "Denied" })); break; }
    case "tool_start": { const el = S.toolEls[e.data.call_id]; if (el) $(".tstat", el).textContent = "running…"; workingLine(toolLabel(e.data.name || (el && $(".tname", el)?.textContent))); break; }
    case "cost": S.priced = e.data.priced; if (S.chat) { S.chat.cost_cap = e.data.cap; S.chat.tokens_in = e.data.tokens_in; S.chat.tokens_out = e.data.tokens_out; } updateCost(e.data.total); break;
    case "state": setState(e.data); setRunning(e.data === "running"); S.running = e.data === "running"; if (S.running) workingLine(); else { workingLine(false); refreshChatExtras(); } break;
    case "plan": renderPlan(e.data); break;
    case "title": if (S.chat) { S.chat.title = e.data; $("#chatTitle").value = e.data; const c = S.chats.find(x => x.id === S.chat.id); if (c) c.title = e.data; renderNav(); } break;
    case "notice": notice(e.data); break;
    case "model_switch": if (S.chat) { S.chat.provider_id = e.data.provider_id; S.chat.model = e.data.model; const c = S.chats.find(x => x.id === S.chat.id); if (c) { c.provider_id = e.data.provider_id; c.model = e.data.model; } renderChatHead(); } break;
    case "summary": notice("Older context was summarized."); break;
    case "error": notice("Error: " + e.data, true); break;
    case "trace": addTrace(e.data); break;
    case "end":
      S.running = false; workingLine(false);
      closeStream();
      if (S.streamEl) S.streamEl.classList.remove("streaming");
      setState(e.data.state); setRunning(false); updateBanner();
      api("GET", "/api/chats").then(cs => { S.chats = cs; renderNav(); });
      break;
  }
}

// ---- attachments: images (resized in the browser) and text files ----
S.files = [];
function renderAttach() {
  const box = $("#attachList");
  box.replaceChildren(...S.files.map((f, i) => h("span", { class: "attach-chip" },
    f.mime.startsWith("image/") ? h("img", { src: `data:${f.mime};base64,${f.data}`, alt: "" }) : h("span", { text: "📄" }),
    h("span", { class: "an", text: f.name }),
    h("button", { type: "button", title: "Remove", onclick: () => { S.files.splice(i, 1); renderAttach(); } }, "✕"))));
  show(box, S.files.length > 0);
}
function readAs(file, how) {
  return new Promise((res, rej) => { const r = new FileReader(); r.onload = () => res(r.result); r.onerror = rej; r[how](file); });
}
async function shrinkImage(file) {
  const url = await readAs(file, "readAsDataURL");
  const img = await new Promise((res, rej) => { const i = new Image(); i.onload = () => res(i); i.onerror = rej; i.src = url; });
  const k = Math.min(1, 1600 / Math.max(img.width, img.height));
  if (k === 1 && file.size < 1.5e6 && file.type !== "image/gif") return { mime: file.type, data: url.split(",")[1] };
  const c = document.createElement("canvas"); c.width = Math.round(img.width * k); c.height = Math.round(img.height * k);
  c.getContext("2d").drawImage(img, 0, 0, c.width, c.height);
  return { mime: "image/jpeg", data: c.toDataURL("image/jpeg", 0.85).split(",")[1] };
}
async function addFiles(list) {
  for (const f of list) {
    try {
      if (f.type.startsWith("image/")) { const im = await shrinkImage(f); S.files.push({ name: f.name || "image", ...im }); }
      else {
        if (f.size > 300 * 1024) { notice(`${f.name} is larger than 300 KB; put it in the project folder instead.`, true); continue; }
        const url = await readAs(f, "readAsDataURL");
        S.files.push({ name: f.name, mime: f.type || "text/plain", data: url.split(",")[1] || "" });
      }
    } catch (err) { notice(`Could not read ${f.name}: ${err.message || err}`, true); }
  }
  renderAttach();
}
$("#btnAttach").addEventListener("click", () => $("#fileInput").click());
$("#fileInput").addEventListener("change", async e => { await addFiles([...e.target.files]); e.target.value = ""; });
$("#input").addEventListener("paste", e => {
  const fs = [...(e.clipboardData && e.clipboardData.files || [])];
  if (fs.length) { e.preventDefault(); addFiles(fs); }
});
for (const ev of ["dragover", "drop"]) $("#chatView") && $("#chatView").addEventListener(ev, e => {
  if (!e.dataTransfer || ![...e.dataTransfer.types].includes("Files")) return;
  e.preventDefault();
  if (ev === "drop") addFiles([...e.dataTransfer.files]);
});

$("#composer").addEventListener("submit", async e => {
  e.preventDefault();
  const text = $("#input").value;
  if ((!text.trim() && !S.files.length) || !S.chat) return;
  try {
    await api("POST", `/api/chats/${S.chat.id}/send`, { text, files: S.files });
    $("#input").value = ""; $("#input").dispatchEvent(new Event("input")); S.files = []; renderAttach();
    setRunning(true); show($("#banner"), false);
    connectStream();
  } catch (err) { notice(err.message, true); }
});
$("#input").addEventListener("keydown", e => {
  // Enter sends; Shift+Enter adds a new line. Ignore Enter while an IME is composing.
  // On touch phones Enter makes a new line; the Send button sends.
  if (e.key === "Enter" && !e.shiftKey && !e.isComposing && e.keyCode !== 229 && !TOUCH) { e.preventDefault(); $("#composer").requestSubmit(); }
});
$("#btnStop").addEventListener("click", () => api("POST", `/api/chats/${S.chat.id}/stop`));
$("#btnPause").addEventListener("click", () => api("POST", `/api/chats/${S.chat.id}/pause`));
$("#btnResume").addEventListener("click", async () => {
  try {
    await api("POST", `/api/chats/${S.chat.id}/resume`);
    setRunning(true); show($("#banner"), false); connectStream();
  } catch (err) { notice(err.message, true); }
});

// ---------- trace panel ----------
function traceOpen() { return !$("#trace").classList.contains("hidden"); }
$$("[data-toggle-trace]").forEach(b => b.addEventListener("click", () => {
  const on = !traceOpen();
  show($("#trace"), on); localStorage.setItem("trace", on ? "1" : "0");
  if (on) resetTrace();
}));
$$("[data-toggle-sidebar]").forEach(b => b.addEventListener("click", () => $("#sidebar").classList.toggle("open")));
$("#btnTraceRefresh").addEventListener("click", resetTrace);
function resetTrace() {
  S.traceAfter = 0;
  $("#traceList").replaceChildren();
  if (traceOpen()) loadTraces();
}
async function loadTraces() {
  if (!S.sel) return;
  const q = S.sel.type === "chat" ? "chat_id=" + S.sel.id : "project_id=" + S.sel.id;
  const sel = S.sel;
  for (;;) {
    const ts = await api("GET", `/api/traces?${q}&after=${S.traceAfter}`);
    if (S.sel !== sel) return;
    ts.forEach(addTrace);
    if (ts.length < 500) break;
  }
  if (!$("#traceList").children.length) $("#traceList").append(h("div", { class: "muted small", text: "Nothing yet. System prompt, model requests/responses and tool calls appear here." }));
}
function addTrace(t) {
  if (!traceOpen() || t.id <= S.traceAfter) return;
  S.traceAfter = t.id;
  const list = $("#traceList");
  const ph = $(".muted", list); if (ph && list.children.length === 1) ph.remove();
  let label = "";
  const d = t.data || {};
  if (t.kind === "tool_call" || t.kind === "tool_result") label = d.name || "";
  if (t.kind === "request") label = (d.model || "") + " · " + ((d.messages || []).length) + " msgs";
  if (t.kind === "response" && d.body && d.body.usage) label = `in ${fmtN(d.body.usage.input_tokens)} / out ${fmtN(d.body.usage.output_tokens)}` + (d.body.usage.cache_read ? ` · ${fmtN(d.body.usage.cache_read)} cached` : "") + (d.error ? " · error" : "");
  const pre = h("pre");
  const el = h("details", { class: "tr" },
    h("summary", {}, h("span", { class: "k " + t.kind, text: t.kind }), h("span", { class: "muted", text: label }),
      h("span", { class: "spacer" }), h("span", { class: "muted", text: (S.sel && S.sel.type === "project" ? "#" + t.chat_id + " " : "") + new Date(t.created * 1000).toLocaleTimeString() })),
    pre);
  el.addEventListener("toggle", () => {
    if (el.open && !pre.textContent) {
      let v = d;
      if (t.kind === "system_prompt") v = d.system;
      pre.textContent = typeof v === "string" ? v : JSON.stringify(v, null, 2);
    }
  });
  const atBottom = list.scrollHeight - list.scrollTop - list.clientHeight < 60;
  list.append(el);
  if (atBottom) list.scrollTop = list.scrollHeight; // follow new items only when already at the bottom
}

// ---------- settings ----------
$("#btnSettings").addEventListener("click", openSettings);
$("#btnCloseSettings").addEventListener("click", async () => { show($("#settings"), false); await loadAll(); if (S.chat) renderChatHead(); });
$$(".tabs button").forEach(b => b.addEventListener("click", () => {
  $$(".tabs button").forEach(x => x.classList.toggle("active", x === b));
  $$(".tab").forEach(t => show(t, t.id === "tab-" + b.dataset.tab));
}));
async function openSettings() {
  await loadAll();
  show($("#settings"), true);
  const s = S.settings, f = $("#generalForm");
  for (const k of ["approval_mode", "remote_approval_mode", "agent_style", "summarize_level", "default_cost_cap", "shell_timeout_sec", "max_steps", "max_output_tokens", "custom_instructions"]) f[k].value = s[k] ?? "";
  f.context_budget.value = String(s.context_budget || 0);
  if (f.context_budget.value === "" || f.context_budget.selectedIndex < 0) { f.context_budget.append(h("option", { value: s.context_budget, text: s.context_budget + " tokens" })); f.context_budget.value = String(s.context_budget); }
  f.default_provider_id.replaceChildren(h("option", { value: "0", text: "— first provider —" }), ...S.providers.map(p => h("option", { value: p.id, text: p.name })));
  f.default_provider_id.value = String(s.default_provider_id || 0);
  loadDefaultModels(s.default_model || "");
  renderFallbacks(s.fallback_models || []);
  f.switch_after_sec.value = String(s.silence_switch_sec ?? 1800);
  if (f.switch_after_sec.selectedIndex < 0) { f.switch_after_sec.append(h("option", { value: s.silence_switch_sec, text: Math.round(s.silence_switch_sec / 60) + " minutes" })); f.switch_after_sec.value = String(s.silence_switch_sec); }
  f.allowed_dirs.value = (s.allowed_dirs || []).join("\n");
  $("#sandboxNote").textContent = S.me && S.me.sandbox
    ? "Sandbox: bubblewrap is active — shell commands can only write inside allowed directories."
    : "Sandbox: bubblewrap not available — shell commands rely on the restricted user's permissions only. Install the 'bubblewrap' package for stronger isolation.";
  renderProviders(); renderServers(); renderPricing(); renderHostInfo(); renderGitHub(); renderMemories(); renderBrowser(); renderTelegram(); renderPersona();
}
async function renderHostInfo() {
  const box = $("#hostInfo");
  let i;
  try { i = await api("GET", "/api/host-info"); } catch (err) { box.textContent = err.message; return; }
  const row = (k, v) => h("div", { class: "hi-row" }, h("span", { class: "muted", text: k }), h("code", { dir: "ltr", text: v }));
  const modes = { autonomous: "runs every command without asking", safe: "read-only commands run freely, others ask you first", all: "asks before every command and file change" };
  box.replaceChildren(
    h("h3", { text: "This server (where sark itself runs)" }),
    h("p", { class: "muted small", text: "When the agent is not using one of your SSH servers, it works here. Files it creates go into the working directory below (or the project's own directory)." }),
    row("Default working directory", i.workspace),
    row("Allowed directories", (i.allowed_dirs || []).join(", ")),
    row("Runs as user", `${i.user || "?"} (uid ${i.uid || "?"})${i.is_root ? " — root!" : ""}`),
    row("Groups", (i.groups || []).join(", ") || "—"),
    row("sudo / root", i.is_root ? "yes (running as root)" : "no — cannot use sudo or change system files"),
    row("Sandbox", i.sandbox ? "bubblewrap on: commands can write only inside allowed directories; sark's own data is hidden" : "off: commands are limited only by the user's own permissions"),
    row("Approvals here", modes[i.approval_mode] || i.approval_mode),
    h("p", { class: "muted small", text: "To give it more room, add directories to “Allowed directories” below (the sark user also needs Linux permission on them, e.g. chown -R sark:sark /path)." }));
}
async function loadDefaultModels(current) {
  const f = $("#generalForm");
  let pid = +f.default_provider_id.value || (S.providers[0] && S.providers[0].id) || 0;
  fillModelSelect(f.default_model, [], current, "Loading models…");
  fillModelSelect(f.default_model, await providerModelList(pid), current, "— provider's default model —");
}
$("#generalForm").default_provider_id.addEventListener("change", () => loadDefaultModels(""));
$("#generalForm").default_model.addEventListener("change", e => pickedModel(e.target));
$("#generalForm").addEventListener("submit", async e => {
  e.preventDefault();
  const f = e.target;
  const body = { ...S.settings,
    approval_mode: f.approval_mode.value, remote_approval_mode: f.remote_approval_mode.value,
    agent_style: f.agent_style.value, summarize_level: f.summarize_level.value, context_budget: +f.context_budget.value,
    default_cost_cap: +f.default_cost_cap.value, shell_timeout_sec: +f.shell_timeout_sec.value,
    max_steps: +f.max_steps.value, max_output_tokens: +f.max_output_tokens.value,
    default_provider_id: +f.default_provider_id.value, default_model: f.default_model.value === OTHER ? "" : f.default_model.value,
    custom_instructions: f.custom_instructions.value, fallback_models: collectFallbacks(), silence_switch_sec: +f.switch_after_sec.value,
    allowed_dirs: f.allowed_dirs.value.split("\n").map(x => x.trim()).filter(Boolean) };
  try {
    S.settings = await api("PUT", "/api/settings", body);
    let msg = "Saved.";
    if (f.apply_all.checked && body.default_model) {
      const pid = body.default_provider_id || (S.providers[0] && S.providers[0].id);
      const r = await api("POST", "/api/default-model", { provider_id: pid, model: body.default_model, all_chats: true });
      msg = `Saved. ${r.chats_updated} chats now use ${body.default_model}.`;
      f.apply_all.checked = false; S.chats = await api("GET", "/api/chats"); renderNav();
    }
    $("#generalMsg").textContent = msg; renderHostInfo();
  }
  catch (err) { $("#generalMsg").textContent = err.message; }
});

// providers
function renderProviders() {
  const list = $("#providerList");
  list.replaceChildren();
  if (!S.providers.length) list.append(h("p", { class: "muted", text: "No providers yet. Add Anthropic, OpenAI, Google Gemini, or any OpenAI-compatible endpoint (OpenRouter: https://openrouter.ai/api/v1, Ollama: http://127.0.0.1:11434/v1)." }));
  for (const p of S.providers) {
    const res = h("div", { class: "result" });
    const panel = h("div", { class: "model-panel hidden" });
    list.append(h("div", { class: "list-item" },
      h("div", { class: "meta" }, h("strong", { text: p.name }), " ", h("span", { class: "muted small", text: `${p.kind} · ${p.base_url || "default URL"} · ${p.has_key ? "key saved" : "no key"} · ${p.default_model || "no default model"}` })),
      h("button", { onclick: async () => {
        res.textContent = "Testing…"; res.className = "result";
        try {
          const r = await api("POST", `/api/providers/${p.id}/test`);
          res.className = "result " + (r.ok ? "ok-text" : "err-text");
          res.textContent = r.ok ? `✓ Connected (${r.latency_ms} ms) — ${r.models.length} models: ${r.models.slice(0, 12).join(", ")}${r.models.length > 12 ? "…" : ""}` : "✗ " + r.error;
        } catch (err) { res.className = "result err-text"; res.textContent = "✗ " + err.message; }
      } }, "Test connection"),
      h("button", { onclick: () => toggleModelCards(p, panel) }, "Models"),
      h("button", { onclick: () => editProvider(p) }, "Edit"),
      h("button", { class: "danger", onclick: async () => { if (confirm("Delete provider " + p.name + "?")) { await api("DELETE", "/api/providers/" + p.id); await loadAll(); renderProviders(); } } }, "Delete"),
      res, panel));
  }
}
// ---- model cards: every model as a card; test it (green/red) and activate it.
// Active models are the ones offered in the chat's model dropdown.
async function toggleModelCards(p, panel, refresh) {
  if (!refresh && !panel.classList.contains("hidden")) { show(panel, false); return; }
  show(panel, true);
  panel.replaceChildren(h("div", { class: "muted small", text: "Loading models…" }));
  let data;
  try { data = await api("GET", `/api/providers/${p.id}/model-cards${refresh ? "?refresh=1" : ""}`); }
  catch (err) { panel.replaceChildren(h("div", { class: "err-text small", text: "✗ " + err.message })); return; }
  const models = data.models || [];
  const grid = h("div", { class: "model-grid" });
  const filter = h("input", { type: "search", placeholder: "Filter models…", dir: "ltr" });
  const onlyActive = h("input", { type: "checkbox" });
  const count = h("span", { class: "muted small" });
  const onlyWorking = h("input", { type: "checkbox" });
  const sortSel = h("select", { class: "mc-sort", title: "Order of the cards" },
    h("option", { value: "working", text: "Working first" }), h("option", { value: "name", text: "By name" }));
  sortSel.value = localStorage.getItem("sark.modelSort") || "working";
  // a single tick or test keeps the card where it is (re-sorting moved it to the top and lost your place)
  const cards = models.map(m => modelCard(p, m, () => updateCount()));
  let bulk = false;
  const rank = m => m.status === "ok" ? (m.enabled ? 0 : 1) : m.status === "fail" ? 3 : 2;
  function sortCards() {
    const idx = models.map((_, i) => i);
    if (sortSel.value === "working") idx.sort((a, b) => rank(models[a]) - rank(models[b]) || models[a].model.localeCompare(models[b].model));
    else idx.sort((a, b) => models[a].model.localeCompare(models[b].model));
    grid.append(...idx.map(i => cards[i]));
  }
  sortSel.addEventListener("change", () => { localStorage.setItem("sark.modelSort", sortSel.value); sortCards(); });
  const activateWorking = h("button", { title: "Tick Active on every model that passed its test", onclick: async () => {
    const todo = cards.filter((c, i) => models[i].status === "ok" && !models[i].enabled);
    if (!todo.length) { alert("No working model left to activate. Test some first."); return; }
    bulk = true; for (const c of todo) await c.setActive(true); bulk = false; sortCards();
  } }, "Activate working");
  function updateCount() {
    const a = models.filter(m => m.enabled).length, ok = models.filter(m => m.status === "ok").length;
    count.textContent = `${models.length} models · ${ok} working · ${a} active` + (a ? "" : " (none active: the chat shows all)");
  }
  function applyFilter() {
    const q = filter.value.trim().toLowerCase();
    cards.forEach((c, i) => show(c, (!q || models[i].model.toLowerCase().includes(q)) && (!onlyActive.checked || models[i].enabled) && (!onlyWorking.checked || models[i].status === "ok")));
  }
  filter.addEventListener("input", applyFilter);
  onlyActive.addEventListener("change", applyFilter);
  onlyWorking.addEventListener("change", applyFilter);
  const testVisible = h("button", { onclick: async () => {
    const vis = cards.filter(c => !c.classList.contains("hidden"));
    if (vis.length > 30 && !confirm(`Test ${vis.length} models? Each test is a tiny paid request.`)) return;
    bulk = true; for (const c of vis) await c.runTest(); bulk = false; sortCards();
  } }, "Test visible");
  grid.append(...cards);
  panel.replaceChildren(
    h("div", { class: "row model-tools" }, filter, sortSel, h("label", { class: "inline small" }, onlyWorking, " Working only"),
      h("label", { class: "inline small" }, onlyActive, " Active only"), testVisible, activateWorking,
      h("button", { onclick: () => toggleModelCards(p, panel, true) }, "Refresh list"), count),
    data.error ? h("div", { class: "err-text small", text: "Couldn't load the model list: " + data.error }) : "",
    models.length ? grid : h("div", { class: "muted small", text: "No models. Check the API key, then Refresh list." }));
  updateCount(); sortCards();
}
function modelCard(p, m, onChange) {
  const status = h("div", { class: "mc-status small" });
  const testBtn = h("button", {}, "Test");
  const act = h("input", { type: "checkbox" });
  const card = h("div", { class: "model-card" },
    h("div", { class: "mc-name", dir: "ltr", title: m.model, text: m.model }),
    status,
    h("div", { class: "row" }, testBtn, h("label", { class: "inline small" }, act, " Active")));
  function paint() {
    card.classList.toggle("ok", m.status === "ok");
    card.classList.toggle("fail", m.status === "fail");
    card.classList.toggle("active", !!m.enabled);
    act.checked = !!m.enabled;
    status.className = "mc-status small " + (m.status === "ok" ? "ok-text" : m.status === "fail" ? "err-text" : "muted");
    status.textContent = m.status === "ok" ? `✓ Works · ${(m.latency_ms / 1000).toFixed(1)} s`
      : m.status === "fail" ? "✗ " + (m.error || "failed") : (m.listed === false ? "No longer listed" : "Not tested");
    status.title = m.error || "";
  }
  card.runTest = async () => {
    testBtn.disabled = true; card.classList.add("testing");
    status.className = "mc-status small muted"; status.textContent = "Testing…";
    try { const r = await api("POST", `/api/providers/${p.id}/model-test`, { model: m.model }); const { listed, ...rest } = r.model; Object.assign(m, rest); }
    catch (err) { m.status = "fail"; m.error = err.message; }
    if (m.status === "ok") S.okModels.add(m.model); else S.okModels.delete(m.model);
    testBtn.disabled = false; card.classList.remove("testing"); paint(); onChange();
  };
  testBtn.addEventListener("click", card.runTest);
  card.setActive = async (on) => {
    try { await api("PUT", `/api/providers/${p.id}/model-enabled`, { model: m.model, enabled: on }); m.enabled = on; }
    catch (err) { alert(err.message); }
    paint(); onChange();
  };
  act.addEventListener("change", () => card.setActive(act.checked));
  paint();
  return card;
}
function editProvider(p) {
  const f = $("#providerForm");
  f.id.value = p ? p.id : ""; f.name.value = p ? p.name : ""; f.kind.value = p ? p.kind : "anthropic";
  f.base_url.value = p ? p.base_url : ""; f.api_key.value = "";
  fillModelSelect(f.default_model, [], p ? p.default_model : "", "— press Load models —");
  if (p) providerModelList(p.id).then(ms => { if (f.id.value === String(p.id)) fillModelSelect(f.default_model, ms, f.default_model.value === OTHER ? "" : f.default_model.value); });
  f.api_key.placeholder = p && p.has_key ? "•••• saved (leave empty to keep)" : "";
  $("#providerFormTitle").textContent = p ? "Edit provider" : "Add provider";
  $("#providerMsg").textContent = "";
  updateBasePlaceholder();
  f.scrollIntoView({ behavior: "smooth" });
}
function updateBasePlaceholder() {
  const f = $("#providerForm");
  f.base_url.placeholder = { anthropic: "https://api.anthropic.com (default)", openai: "https://api.openai.com/v1 (default)", gemini: "https://generativelanguage.googleapis.com/v1beta/openai (default)", openai_compat: "https://openrouter.ai/api/v1" }[f.kind.value];
}
$("#providerForm").default_model.addEventListener("change", e => pickedModel(e.target));
$("#providerFetchModels").addEventListener("click", async () => {
  const f = $("#providerForm"), msg = $("#providerMsg");
  const cur = f.default_model.value === OTHER ? "" : f.default_model.value;
  msg.textContent = "Loading models…";
  try {
    const r = await api("POST", "/api/providers/preview-models", { id: +f.id.value || 0, kind: f.kind.value, base_url: f.base_url.value, api_key: f.api_key.value });
    if (!r.ok) { msg.textContent = "✗ " + r.error; return; }
    fillModelSelect(f.default_model, r.models, cur);
    msg.textContent = `✓ ${r.models.length} models`;
  } catch (err) { msg.textContent = "✗ " + err.message; }
});
$("#providerForm").kind.addEventListener("change", updateBasePlaceholder);
$("#providerReset").addEventListener("click", () => editProvider(null));
$("#providerForm").addEventListener("submit", async e => {
  e.preventDefault();
  const f = e.target;
  const body = { name: f.name.value, kind: f.kind.value, base_url: f.base_url.value, api_key: f.api_key.value, default_model: f.default_model.value === OTHER ? "" : f.default_model.value };
  try {
    await api(f.id.value ? "PUT" : "POST", "/api/providers" + (f.id.value ? "/" + f.id.value : ""), body);
    $("#providerMsg").textContent = "Saved."; editProvider(null); await loadAll(); renderProviders();
  } catch (err) { $("#providerMsg").textContent = err.message; }
});

// servers
function renderServers() {
  const list = $("#serverList");
  list.replaceChildren();
  if (!S.servers.length) list.append(h("p", { class: "muted", text: "No servers. Add personal/remote servers the agent can reach over SSH." }));
  for (const s of S.servers) {
    const res = h("div", { class: "result" });
    list.append(h("div", { class: "list-item" },
      h("div", { class: "meta" }, h("strong", { text: s.name }), " ", h("span", { class: "muted small", text: `${s.username}@${s.host}:${s.port} · ${s.auth_type} · ${s.host_key ? "host key pinned" : "host key not yet seen"}` })),
      h("label", { class: "inline full-access" + (s.full_access ? " on" : ""), title: "Run any command and write any file on this server without asking" },
        h("input", { type: "checkbox", checked: !!s.full_access, onchange: async ev => {
          const on = ev.target.checked;
          try {
            await api("PUT", "/api/servers/" + s.id, { name: s.name, host: s.host, port: s.port, username: s.username, auth_type: s.auth_type, full_access: on });
            await loadAll(); renderServers();
          } catch (err) { ev.target.checked = !on; alert(err.message); }
        } }), "Full shell access"),
      h("button", { onclick: async () => {
        res.textContent = "Connecting…"; res.className = "result";
        try { const r = await api("POST", `/api/servers/${s.id}/test`); res.className = "result " + (r.ok ? "ok-text" : "err-text"); res.textContent = r.ok ? "✓ " + r.output : "✗ " + (r.error || r.output); await loadAll(); }
        catch (err) { res.className = "result err-text"; res.textContent = "✗ " + err.message; }
      } }, "Test connection"),
      h("button", { onclick: () => editServer(s) }, "Edit"),
      h("button", { class: "danger", onclick: async () => { if (confirm("Delete server " + s.name + "?")) { await api("DELETE", "/api/servers/" + s.id); await loadAll(); renderServers(); } } }, "Delete"),
      res));
  }
}
function syncAuth() {
  const t = $("#serverForm").auth_type.value;
  $$("[data-auth]", $("#serverForm")).forEach(el => show(el, el.dataset.auth === t));
}
$("#serverForm").auth_type.addEventListener("change", syncAuth);
function editServer(s) {
  const f = $("#serverForm");
  f.id.value = s ? s.id : ""; f.name.value = s ? s.name : ""; f.host.value = s ? s.host : "";
  f.port.value = s ? s.port : 22; f.username.value = s ? s.username : "root"; f.auth_type.value = s ? s.auth_type : "password";
  f.password.value = ""; f.private_key.value = ""; f.passphrase.value = ""; f.reset_host_key.checked = false; f.full_access.checked = !!(s && s.full_access);
  f.password.placeholder = s ? "leave empty to keep" : ""; f.private_key.placeholder = s ? "leave empty to keep" : "";
  $("#serverFormTitle").textContent = s ? "Edit server" : "Add server";
  $("#serverMsg").textContent = "";
  syncAuth();
}
$("#serverReset").addEventListener("click", () => editServer(null));
$("#serverForm").addEventListener("submit", async e => {
  e.preventDefault();
  const f = e.target;
  const body = { name: f.name.value, host: f.host.value, port: +f.port.value, username: f.username.value, auth_type: f.auth_type.value,
    password: f.password.value, private_key: f.private_key.value, passphrase: f.passphrase.value, reset_host_key: f.reset_host_key.checked, full_access: f.full_access.checked };
  try {
    await api(f.id.value ? "PUT" : "POST", "/api/servers" + (f.id.value ? "/" + f.id.value : ""), body);
    $("#serverMsg").textContent = "Saved."; editServer(null); await loadAll(); renderServers();
  } catch (err) { $("#serverMsg").textContent = err.message; }
});

// pricing
function pricingRow(k = "", v = { input: 0, output: 0, context: 128000 }) {
  const tr = h("tr", {},
    h("td", {}, h("input", { value: k, dir: "ltr", "data-f": "k" })),
    h("td", {}, h("input", { type: "number", step: "0.01", value: v.input, "data-f": "input" })),
    h("td", {}, h("input", { type: "number", step: "0.01", value: v.output, "data-f": "output" })),
    h("td", {}, h("input", { type: "number", step: "1000", value: v.context, "data-f": "context" })),
    h("td", {}, h("button", { class: "icon", onclick: () => tr.remove() }, "✕")));
  return tr;
}
function renderPricing() {
  const body = $("#pricingBody");
  body.replaceChildren(...Object.keys(S.settings.pricing || {}).sort().map(k => pricingRow(k, S.settings.pricing[k])));
}
$("#pricingAdd").addEventListener("click", () => $("#pricingBody").append(pricingRow()));
$("#pricingSave").addEventListener("click", async () => {
  const pricing = {};
  for (const tr of $$("#pricingBody tr")) {
    const g = f => $(`[data-f=${f}]`, tr).value;
    if (g("k").trim()) pricing[g("k").trim()] = { input: +g("input"), output: +g("output"), context: +g("context") };
  }
  try { S.settings = await api("PUT", "/api/settings", { ...S.settings, pricing }); $("#pricingMsg").textContent = "Saved."; }
  catch (err) { $("#pricingMsg").textContent = err.message; }
});

// ---------- boot ----------
async function boot() {
  try { S.me = await api("GET", "/api/me"); } catch { return showLogin(); }
  show($("#login"), false); show($("#app"), true);
  $("#versionLine").textContent = `${S.me.name} ${S.me.version} · ${S.me.user}`;
  if (localStorage.getItem("trace") === "1" && innerWidth > 900) show($("#trace"), true);
  await loadAll();
  editProvider(null); editServer(null);
  if (S.chats.length) openChat(S.chats[0].id); else setView("empty");
}
(async () => {
  try {
    const info = await (await fetch("/api/info")).json();
    S.name = S.csrf = info.name;
    document.title = info.name;
    $$("[data-appname]").forEach(el => el.textContent = info.name);
    $("#projectForm").workdir.placeholder = `/var/lib/${info.name}/workspace/myproject`;
  } catch { /* offline */ }
  boot();
})();

// Composer grows with its text (up to 40% of the screen).
(() => {
  const ta = $("#input");
  const fit = () => { ta.style.height = "auto"; ta.style.height = Math.min(ta.scrollHeight, innerHeight * 0.4) + "px"; };
  ta.addEventListener("input", fit);
  new MutationObserver(fit).observe(ta, { attributes: true, attributeFilter: ["value"] });
  $("#composer").addEventListener("submit", () => setTimeout(fit, 0));
})();

// ---------- GitHub ----------
async function renderGitHub(check = true) {
  const el = $("#ghStatus");
  try {
    const r = await api("GET", "/api/github" + (check ? "?check=1" : ""));
    if (!r.connected) el.textContent = "Not connected.";
    else if (r.error) el.textContent = "Token saved, but GitHub says: " + r.error;
    else el.textContent = "Connected" + (r.login ? " as " + r.login : "") + ".";
  } catch (e) { el.textContent = e.message; }
}
$("#ghForm").addEventListener("submit", async e => {
  e.preventDefault();
  const f = e.target, msg = $("#ghMsg");
  if (!f.token.value.trim()) { msg.textContent = "Paste a token first."; return; }
  msg.textContent = "Checking…";
  try {
    const r = await api("PUT", "/api/github", { token: f.token.value });
    f.token.value = ""; msg.textContent = "Saved. Connected as " + r.login + "."; renderGitHub(false).then(() => $("#ghStatus").textContent = "Connected as " + r.login + ".");
  } catch (err) { msg.textContent = err.message; }
});
$("#btnGhRemove").addEventListener("click", async () => {
  if (!confirm("Remove the GitHub token? Projects stay, but the agent can no longer push.")) return;
  await api("PUT", "/api/github", { token: "" });
  $("#ghMsg").textContent = "Removed."; renderGitHub(false);
});

// ---------- memory ----------
async function renderMemories() {
  $("#memEnabled").checked = S.settings.memory_enabled !== false;
  $("#memAuto").checked = S.settings.memory_auto !== "off";
  $("#memAuto").disabled = !$("#memEnabled").checked;
  const list = $("#memList");
  let mems = [];
  try { mems = await api("GET", "/api/memories"); } catch (e) { list.textContent = e.message; return; }
  if (!mems.length) { list.replaceChildren(h("p", { class: "muted small", text: "Nothing saved yet." })); return; }
  list.replaceChildren(...mems.map(m => {
    const inp = h("input", { value: m.text, dir: "auto" });
    const save = h("button", { class: "ghost hidden", text: "Save", onclick: async () => {
      try { await api("PUT", "/api/memories/" + m.id, { text: inp.value }); save.classList.add("hidden"); } catch (e) { alert(e.message); }
    } });
    inp.addEventListener("input", () => save.classList.remove("hidden"));
    inp.addEventListener("keydown", e => { if (e.key === "Enter") { e.preventDefault(); save.click(); } });
    return h("div", { class: "mem" }, inp,
      h("span", { class: "muted", text: (m.chat_id ? "chat #" + m.chat_id + " · " : "") + new Date(m.updated * 1000).toLocaleDateString() }),
      save,
      h("button", { class: "danger", text: "Delete", onclick: async () => { await api("DELETE", "/api/memories/" + m.id); renderMemories(); } }));
  }));
}
$("#memEnabled").addEventListener("change", async e => {
  try { S.settings = await api("PUT", "/api/settings", { ...S.settings, memory_enabled: e.target.checked }); $("#memAuto").disabled = !e.target.checked; } catch (err) { alert(err.message); e.target.checked = !e.target.checked; }
});
$("#memAuto").addEventListener("change", async e => {
  try { S.settings = await api("PUT", "/api/settings", { ...S.settings, memory_auto: e.target.checked ? "" : "off" }); } catch (err) { alert(err.message); e.target.checked = !e.target.checked; }
});
$("#memAdd").addEventListener("submit", async e => {
  e.preventDefault();
  const t = e.target.text.value.trim();
  if (!t) return;
  try { await api("POST", "/api/memories", { text: t }); e.target.text.value = ""; renderMemories(); } catch (err) { alert(err.message); }
});
$("#btnMemClear").addEventListener("click", async () => {
  if (!confirm("Forget everything sark remembers about you?")) return;
  await api("DELETE", "/api/memories"); renderMemories();
});

// ---------- browser ----------
let browserPoll = null;
function browserText(b) {
  const st = b.status || {};
  if (st.state === "installing" || st.state === "removing") return "⏳ " + (st.message || "Working…");
  if (st.state === "error") return "✗ " + st.message;
  if (b.path) return (b.enabled ? "✓ Ready: " : "Installed (turned off): ") + (st.version || b.path);
  if (b.enabled) return b.unit_ready ? "Not installed yet." : "Not installed. " + "Open the menu once over SSH (sudo sark) so the panel can install it, or install it from the menu.";
  return "";
}
async function renderBrowser() {
  clearTimeout(browserPoll);
  let b;
  try { b = await api("GET", "/api/browser"); } catch (e) { $("#browserMsg").textContent = e.message; return; }
  $("#browserEnabled").checked = !!b.enabled;
  $("#browserMsg").textContent = browserText(b);
  show($("#btnBrowserRemove"), !!b.path && !b.enabled);
  const busy = b.status && (b.status.state === "installing" || b.status.state === "removing");
  if (busy && !$("#settings").classList.contains("hidden")) browserPoll = setTimeout(renderBrowser, 2500);
}
$("#browserEnabled").addEventListener("change", async e => {
  const on = e.target.checked;
  try {
    S.settings = await api("PUT", "/api/settings", { ...S.settings, browser_enabled: on });
    const b = await api("GET", "/api/browser");
    if (on && !b.path && !(b.status && b.status.state === "installing")) await api("POST", "/api/browser", { action: "install" });
  } catch (err) { $("#browserMsg").textContent = "✗ " + err.message; }
  renderBrowser();
});
$("#btnBrowserRemove").addEventListener("click", async () => {
  if (!confirm("Remove Chromium from this server?")) return;
  try { await api("POST", "/api/browser", { action: "remove" }); } catch (err) { $("#browserMsg").textContent = "✗ " + err.message; }
  renderBrowser();
});

// ---------- project files ----------
const FE = { pid: 0, path: "", mtime: 0, orig: "", expanded: new Set([""]) };
const CODE_EXT = /\.(go|js|ts|tsx|jsx|py|rs|java|c|h|cpp|rb|php|sh|css|html|vue|svelte|kt|swift|cs)$/i;
const CONF_EXT = /\.(json|ya?ml|toml|ini|conf|xml|lock)$/i;
const fileIcon = n => CODE_EXT.test(n) ? "📄" : /\.(md|txt|rst)$/i.test(n) ? "📝" : CONF_EXT.test(n) ? "⚙" : /\.(png|jpe?g|gif|svg|webp|ico)$/i.test(n) ? "🖼" : "📄";
function feDirty() { return !!FE.path && $("#feText").value !== FE.orig; }
async function filesOpen(pid) {
  if (FE.pid !== pid) {
    if (feDirty() && !confirm("Discard unsaved changes in " + FE.path + "?")) return;
    Object.assign(FE, { pid, path: "", mtime: 0, orig: "", expanded: new Set([""]) });
    feShow(null);
  }
  await treeRender();
}
async function treeRender() {
  const tree = $("#fTree");
  let rootData;
  try { rootData = await api("GET", `/api/projects/${FE.pid}/files?path=`); }
  catch (e) { tree.replaceChildren(h("p", { class: "muted small", style: "padding:10px", text: e.message })); $("#fRoot").textContent = ""; return; }
  $("#fRoot").textContent = rootData.root; $("#fRoot").title = rootData.root;
  feFoot(rootData.pending_edits);
  const build = async (rel, data, depth) => {
    const out = [];
    for (const e of data.entries) {
      const p = rel ? rel + "/" + e.name : e.name;
      const open = FE.expanded.has(p);
      const node = h("div", { class: "fnode" + (p === FE.path ? " active" : "") + (e.hidden ? " dim" : ""), style: `padding-left:${8 + depth * 14}px`, title: p },
        h("span", { class: "tw", text: e.dir ? (open ? "▾" : "▸") : "" }),
        h("span", { class: "ic", text: e.dir ? (open ? "📂" : "📁") : fileIcon(e.name) }),
        h("span", { class: "ellipsis", text: e.name }));
      node.addEventListener("click", () => {
        if (e.dir) { if (open) FE.expanded.delete(p); else FE.expanded.add(p); treeRender(); }
        else feOpen(p);
      });
      out.push(node);
      if (e.dir && open) {
        try { out.push(...await build(p, await api("GET", `/api/projects/${FE.pid}/files?path=${encodeURIComponent(p)}`), depth + 1)); } catch (_) {}
      }
    }
    return out;
  };
  const nodes = await build("", rootData, 0);
  tree.replaceChildren(...(nodes.length ? nodes : [h("p", { class: "muted small", style: "padding:10px", text: "Empty folder" })]));
}
function feFoot(n) {
  const f = $("#feFoot");
  f.classList.toggle("pending", n > 0);
  f.textContent = n > 0 ? `✎ ${n} saved edit${n > 1 ? "s" : ""} will be shown to the agent with your next message in this project.`
    : "Edits you save here are shown to the agent as a diff with your next message in this project.";
}
function feShow(file) {
  const t = $("#feText");
  if (!file) {
    t.value = ""; t.disabled = true; FE.path = ""; FE.orig = "";
    $("#fePath").textContent = "Open a file from the tree";
    $("#feSave").disabled = $("#feReload").disabled = true; feLines(); feMark(); return;
  }
  t.disabled = !!file.binary;
  t.value = file.binary ? "(binary file — not editable here)" : file.content;
  FE.orig = t.value; FE.mtime = file.mtime || 0; FE.path = file.path;
  $("#fePath").textContent = file.path;
  $("#feSave").disabled = !!file.binary; $("#feReload").disabled = false;
  $("#feMsg").textContent = "";
  t.scrollTop = 0; feLines(); feMark();
}
async function feOpen(path) {
  if (path !== FE.path && feDirty() && !confirm("Discard unsaved changes in " + FE.path + "?")) return;
  try { feShow(await api("GET", `/api/projects/${FE.pid}/file?path=${encodeURIComponent(path)}`)); }
  catch (e) { $("#feMsg").textContent = "✗ " + e.message; return; }
  $$("#fTree .fnode").forEach(n => n.classList.toggle("active", n.title === path));
}
function feLines() {
  const n = $("#feText").value.split("\n").length;
  const g = $("#feGutter");
  if (+g.dataset.n !== n) { g.textContent = Array.from({ length: n }, (_, i) => i + 1).join("\n"); g.dataset.n = n; }
  g.scrollTop = $("#feText").scrollTop;
}
function feMark() { show($("#feDirty"), feDirty()); }
async function feSave(force) {
  if (!FE.path) return;
  try {
    const r = await api("PUT", `/api/projects/${FE.pid}/file`, { path: FE.path, content: $("#feText").value, mtime: FE.mtime, force: !!force });
    FE.mtime = r.mtime; FE.orig = $("#feText").value; feMark(); feFoot(r.pending_edits);
    $("#feMsg").textContent = "Saved ✓";
  } catch (e) {
    if (/changed on disk|deleted on disk/.test(e.message) &&
        confirm(e.message + "\n\nOK = overwrite with my version, Cancel = keep the disk version (then use Reload).")) return feSave(true);
    $("#feMsg").textContent = "✗ " + e.message;
  }
}
$("#feText").addEventListener("input", () => { feLines(); feMark(); });
$("#feText").addEventListener("scroll", () => { $("#feGutter").scrollTop = $("#feText").scrollTop; });
$("#feText").addEventListener("keydown", e => {
  if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === "s") { e.preventDefault(); feSave(); return; }
  if (e.key === "Tab" && !e.shiftKey) { e.preventDefault(); document.execCommand("insertText", false, "\t"); }
});
document.addEventListener("keydown", e => {
  if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === "s" && !$("#filesPane").classList.contains("hidden") && S.sel && S.sel.type === "project") { e.preventDefault(); feSave(); }
});
$("#feSave").addEventListener("click", () => feSave());
$("#feReload").addEventListener("click", () => { if (!feDirty() || confirm("Discard your unsaved changes?")) { FE.orig = $("#feText").value; feOpen(FE.path); } });
$("#fRefresh").addEventListener("click", () => treeRender());
const feBaseDir = () => FE.path.includes("/") ? FE.path.slice(0, FE.path.lastIndexOf("/")) : "";
$("#fNewFile").addEventListener("click", async () => {
  const p = prompt("New file path (relative to the project)", feBaseDir() ? feBaseDir() + "/" : "");
  if (!p || p.endsWith("/")) return;
  try {
    await api("PUT", `/api/projects/${FE.pid}/file`, { path: p, content: "", mtime: 0 });
    p.split("/").slice(0, -1).reduce((a, x) => { const q = a ? a + "/" + x : x; FE.expanded.add(q); return q; }, "");
    await treeRender(); feOpen(p);
  } catch (e) { alert(e.message); }
});
$("#fNewDir").addEventListener("click", async () => {
  const p = prompt("New folder path", feBaseDir() ? feBaseDir() + "/" : "");
  if (!p) return;
  try { await api("PUT", `/api/projects/${FE.pid}/file`, { path: p, dir: true }); FE.expanded.add(p.replace(/\/$/, "")); treeRender(); } catch (e) { alert(e.message); }
});
window.addEventListener("beforeunload", e => { if (feDirty()) { e.preventDefault(); e.returnValue = ""; } });
$("#btnChatFiles").addEventListener("click", () => { if (S.chat && S.chat.project_id) { S.ptab = "files"; openProject(S.chat.project_id); } });

// ---------- steps in chat vs Behind the scenes ----------
function applyShowSteps() {
  const on = localStorage.getItem("sark.showSteps") === "1";
  $("#showSteps").checked = on;
  $("#messages").classList.toggle("hide-steps", !on);
}
$("#showSteps").addEventListener("change", e => { localStorage.setItem("sark.showSteps", e.target.checked ? "1" : "0"); applyShowSteps(); });
applyShowSteps();
const TOOL_LABELS = { shell: "Running a command", read_file: "Reading files", write_file: "Writing files", edit_file: "Editing files", list_dir: "Looking at files",
  web_fetch: "Reading a web page", web_search: "Searching the web", browser_act: "Testing in the browser", browser_open: "Opening a web page", memory_save: "Remembering", memory_delete: "Forgetting",
  github_sync: "Syncing with GitHub", github_publish: "Publishing to GitHub", grep: "Searching the code", glob: "Finding files",
  job_output: "Checking a background job", job_stop: "Stopping a background job", update_plan: "Updating the plan", browser_screenshot: "Taking a screenshot" };
function toolLabel(name) {
  if (!name) return "Working";
  if (name.startsWith("ssh_")) return "Working on the server";
  return TOOL_LABELS[name] || "Working";
}
// The "working" button in the chat header: what sark is doing right now and
// how many steps this run took. Click it to open Behind the scenes.
var workSteps = 0;
function workingLine(label) {
  const el = $("#workingBtn");
  if (label === false) { el.classList.add("hidden"); return; }
  if (el.classList.contains("hidden")) workSteps = 0;
  el.classList.remove("hidden");
  if (label) { $(".wl-text", el).textContent = label; workSteps++; }
  else if (!workSteps) $(".wl-text", el).textContent = "Thinking";
  $(".wl-count", el).textContent = workSteps ? "· " + workSteps + (workSteps === 1 ? " step" : " steps") : "";
}
$("#workingBtn").addEventListener("click", () => { if ($("#trace").classList.contains("hidden")) $("#chatView [data-toggle-trace]").click(); });

// ---------- backup models (Settings > General) ----------
function fallbackRow(ref) {
  const ps = h("select", { "aria-label": "Provider" }, ...S.providers.map(p => h("option", { value: p.id, text: p.name })));
  const ms = h("select", { class: "fb-model", dir: "ltr", "aria-label": "Model" });
  const row = h("div", { class: "fb-row" }, h("span", { class: "fb-n" }), ps, ms,
    h("span", { class: "fb-btns" },
      h("button", { type: "button", class: "icon", title: "Move up", text: "↑", onclick: () => { if (row.previousElementSibling) row.parentNode.insertBefore(row, row.previousElementSibling); numberFallbacks(); } }),
      h("button", { type: "button", class: "icon", title: "Move down", text: "↓", onclick: () => { if (row.nextElementSibling) row.parentNode.insertBefore(row.nextElementSibling, row); numberFallbacks(); } }),
      h("button", { type: "button", class: "icon", title: "Remove", text: "✕", onclick: () => { row.remove(); numberFallbacks(); } })));
  ps.value = String(ref.provider_id || (S.providers[0] && S.providers[0].id) || "");
  const load = async (cur) => { fillModelSelect(ms, [], cur, "Loading models…"); fillModelSelect(ms, await providerModelList(+ps.value), cur); };
  ps.addEventListener("change", () => load(""));
  ms.addEventListener("change", () => pickedModel(ms));
  load(ref.model || "");
  return row;
}
function numberFallbacks() {
  const rows = $$("#fallbackList .fb-row");
  rows.forEach((r, i) => { $(".fb-n", r).textContent = i + 1; });
  $("#btnAddFallback").disabled = rows.length >= 10 || !S.providers.length;
}
function renderFallbacks(list) {
  $("#fallbackList").replaceChildren(...list.slice(0, 10).map(fallbackRow));
  numberFallbacks();
}
function collectFallbacks() {
  return $$("#fallbackList .fb-row").map(r => {
    const [ps, ms] = r.querySelectorAll("select");
    return { provider_id: +ps.value, model: ms.value === OTHER ? "" : ms.value };
  }).filter(x => x.provider_id && x.model);
}
$("#btnAddFallback").addEventListener("click", () => { $("#fallbackList").append(fallbackRow({})); numberFallbacks(); });

// ---------- phones ----------
const TOUCH = matchMedia("(pointer: coarse)").matches && !matchMedia("(pointer: fine)").matches;
if (TOUCH) $("#input").placeholder = "Message…";
$("#btnChatMore").addEventListener("click", () => $("#chatView").classList.toggle("more-open"));

// ---------- Telegram ----------
async function renderTelegram() {
  let r;
  try { r = await api("GET", "/api/telegram"); } catch (e) { $("#tgStatus").textContent = e.message; return; }
  const st = $("#tgStatus");
  if (r.connected) st.textContent = "Connected to @" + r.username + (r.paired ? " · paired with your Telegram account." : " · waiting for pairing.");
  else if (r.error) st.textContent = "Token saved, but Telegram says: " + r.error;
  else st.textContent = "Not connected.";
  const pair = $("#tgPair");
  if (r.pair_code && !r.paired) {
    pair.replaceChildren(h("span", { text: "Send this code to " + (r.username ? "@" + r.username : "your bot") + ": " }), h("b", { class: "code", dir: "ltr", text: r.pair_code }),
      r.username ? h("a", { href: `https://t.me/${r.username}?start=${r.pair_code}`, target: "_blank", rel: "noopener", text: "Open in Telegram" }) : null);
    show(pair, true);
  } else show(pair, false);
  $("#tgNotify").checked = r.notify;
  if (document.activeElement !== $("#tgProxyForm").proxy) $("#tgProxyForm").proxy.value = r.proxy || "";
  show($("#btnTgUnpair"), r.paired);
  if (S.tgWait) clearTimeout(S.tgWait);
  if (r.connected && !r.paired && !$("#settings").classList.contains("hidden")) S.tgWait = setTimeout(renderTelegram, 3000);
}
$("#tgForm").addEventListener("submit", async e => {
  e.preventDefault();
  const f = e.target, msg = $("#tgMsg");
  if (!f.token.value.trim()) return;
  msg.textContent = "Checking…";
  try { await api("PUT", "/api/telegram", { token: f.token.value.trim() }); f.token.value = ""; msg.textContent = "Saved."; renderTelegram(); }
  catch (err) { msg.textContent = err.message; }
});
$("#btnTgRemove").addEventListener("click", async () => {
  if (!confirm("Disconnect the Telegram bot?")) return;
  await api("PUT", "/api/telegram", { token: "" }); $("#tgMsg").textContent = "Removed."; renderTelegram();
});
$("#tgNotify").addEventListener("change", async e => { await api("PUT", "/api/telegram", { notify: e.target.checked }); });
$("#btnTgUnpair").addEventListener("click", async () => {
  if (!confirm("Unpair the current Telegram account? You will get a new pairing code.")) return;
  await api("POST", "/api/telegram/unpair"); renderTelegram();
});
$("#tgProxyForm").addEventListener("submit", async e => {
  e.preventDefault();
  try { await api("PUT", "/api/telegram", { proxy: e.target.proxy.value.trim() }); $("#tgMsg").textContent = "Proxy saved."; setTimeout(renderTelegram, 1500); }
  catch (err) { $("#tgMsg").textContent = err.message; }
});

// ---------- persona bot ----------
async function renderPersona() {
  let r;
  try { r = await api("GET", "/api/persona"); } catch (e) { $("#pbStatus").textContent = e.message; return; }
  const st = r.status, c = r.config, f = $("#pbForm");
  $("#pbStatus").textContent = !st.has_token ? "No token yet." :
    !c.enabled ? "Token saved; the bot is off." :
    st.connected ? `Running as @${st.username} · today ${st.today_messages} messages, $${st.today_cost.toFixed(3)}` :
    (st.error ? "Not connected: " + st.error : "Connecting…");
  f.enabled.checked = c.enabled; f.web_search.checked = c.web_search; f.stickers.checked = c.stickers; f.effort.value = c.effort || "";
  for (const k of ["owner_name", "persona", "samples", "notice", "limit_text", "daily_messages", "daily_cost", "total_cost", "voice_model", "voice_off_text", "sticker_sets", "tts_model", "tts_voice"]) f[k].value = c[k] ?? "";
  f.voice_provider_id.replaceChildren(h("option", { value: "0", text: "— off (reply with the text below) —" }), ...S.providers.map(p => h("option", { value: p.id, text: `${p.name} (${p.kind})` })));
  f.voice_provider_id.value = String(c.voice_provider_id || 0);
  f.tts_provider_id.replaceChildren(h("option", { value: "0", text: "— off —" }), ...S.providers.map(p => h("option", { value: p.id, text: `${p.name} (${p.kind})` })));
  f.tts_provider_id.value = String(c.tts_provider_id || 0);
  $("#pbStickerInfo").replaceChildren(
    `It learns stickers you send it from your own chat (marked “This is me”): ${r.stickers} so far. `,
    r.stickers ? h("a", { href: "#", onclick: async e => { e.preventDefault(); if (!confirm("Forget the learned stickers?")) return; await api("POST", "/api/persona/stickers/clear", {}); renderPersona(); } }, "Forget them") : "");
  f.provider_id.replaceChildren(h("option", { value: "0", text: "— default provider —" }), ...S.providers.map(p => h("option", { value: p.id, text: p.name })));
  f.provider_id.value = String(c.provider_id || 0);
  await pbModels(c.model);
  pbCount();
  renderPersonaUsers();
}
async function pbModels(current) {
  const f = $("#pbForm");
  const pid = +f.provider_id.value || S.settings.default_provider_id || (S.providers[0] && S.providers[0].id) || 0;
  fillModelSelect(f.model, [], current, "Loading models…");
  fillModelSelect(f.model, await providerModelList(pid), current, "— provider's default model —");
}
function pbCount() { const n = $("#pbForm").samples.value.length; $("#pbSampleCount").textContent = n ? `(${n.toLocaleString()} characters${n > 40000 ? "; only the last 40,000 are used" : ""})` : ""; }
$("#pbForm").samples.addEventListener("input", pbCount);
$("#pbForm").provider_id.addEventListener("change", () => pbModels(""));
$("#pbForm").model.addEventListener("change", e => pickedModel(e.target));
$("#pbSampleFile").addEventListener("change", async e => {
  const ta = $("#pbForm").samples;
  for (const file of e.target.files) {
    let t = await file.text();
    if (/\.html?$/i.test(file.name)) { const d = new DOMParser().parseFromString(t, "text/html"); t = [...d.querySelectorAll(".message")].map(m => { const n = m.querySelector(".from_name"), x = m.querySelector(".text"); return x ? ((n ? n.textContent.trim() + ": " : "") + x.textContent.trim()) : ""; }).filter(Boolean).join("\n") || d.body.innerText; }
    else if (/\.json$/i.test(file.name)) { try { const j = JSON.parse(t); t = (j.messages || []).map(m => { const x = Array.isArray(m.text) ? m.text.map(p => typeof p === "string" ? p : p.text).join("") : m.text; return x ? (m.from || "") + ": " + x : ""; }).filter(Boolean).join("\n"); } catch {} }
    ta.value = (ta.value ? ta.value.trimEnd() + "\n\n" : "") + t.trim();
  }
  e.target.value = ""; pbCount();
});
$("#pbForm").addEventListener("submit", async e => {
  e.preventDefault();
  const f = e.target;
  const config = { enabled: f.enabled.checked, web_search: f.web_search.checked, provider_id: +f.provider_id.value,
    model: f.model.value === OTHER ? "" : f.model.value, owner_name: f.owner_name.value.trim(), persona: f.persona.value,
    samples: f.samples.value, notice: f.notice.value, limit_text: f.limit_text.value,
    daily_messages: +f.daily_messages.value, daily_cost: +f.daily_cost.value, total_cost: +f.total_cost.value,
    voice_provider_id: +f.voice_provider_id.value, voice_model: f.voice_model.value.trim(), voice_off_text: f.voice_off_text.value,
    stickers: f.stickers.checked, effort: f.effort.value, sticker_sets: f.sticker_sets.value.trim(),
    tts_provider_id: +f.tts_provider_id.value, tts_model: f.tts_model.value.trim(), tts_voice: f.tts_voice.value.trim() };
  try { await api("PUT", "/api/persona", { config }); $("#pbMsg").textContent = "Saved."; renderPersona(); }
  catch (err) { $("#pbMsg").textContent = err.message; }
});
$("#pbTokenForm").addEventListener("submit", async e => {
  e.preventDefault();
  try { await api("PUT", "/api/persona", { token: e.target.token.value.trim() }); e.target.token.value = ""; $("#pbMsg").textContent = "Token saved."; renderPersona(); }
  catch (err) { $("#pbMsg").textContent = err.message; }
});
$("#btnPbRemove").addEventListener("click", async () => {
  if (!confirm("Remove the persona bot token? Conversations stay saved.")) return;
  await api("PUT", "/api/persona", { token: "" }); renderPersona();
});
async function renderPersonaUsers() {
  const box = $("#pbUsers");
  let us = [];
  try { us = await api("GET", "/api/persona/users"); } catch (e) { box.textContent = e.message; return; }
  if (!us.length) { box.replaceChildren(h("p", { class: "muted small", text: "Nobody has talked to it yet." })); return; }
  const tin = us.reduce((a, u) => a + u.tokens_in, 0), tout = us.reduce((a, u) => a + u.tokens_out, 0), tc = us.reduce((a, u) => a + u.cost, 0);
  box.replaceChildren(
    h("p", { class: "muted small", text: `All time: ${fmtTok(tin + tout)} tokens (${fmtTok(tin)} in, ${fmtTok(tout)} out) · $${tc.toFixed(3)}` }),
    ...us.map(u => h("div", { class: "mem pb-user", onclick: () => openPersonaUser(u) },
    h("div", { style: "flex:1;min-width:0" },
      h("strong", { text: (u.name || "(no name)") + (u.is_owner ? " · me" : "") + (u.blocked ? " · blocked" : "") }),
      h("span", { class: "muted small", text: (u.username ? " @" + u.username : "") + ` · ${u.messages} messages · ${fmtTok(u.tokens_in + u.tokens_out)} tokens · $${u.cost.toFixed(3)} · ` + new Date(u.last_seen * 1000).toLocaleString() }),
      h("div", { class: "muted small", dir: "auto", text: u.last_text })))));
}
async function openPersonaUser(u) {
  const box = $("#pbUsers");
  let ms = [];
  try { ms = await api("GET", `/api/persona/users/${u.tg_id}/messages`); } catch (e) { box.textContent = e.message; return; }
  box.replaceChildren(
    h("div", { class: "row" },
      h("button", { onclick: renderPersonaUsers }, "← Back"),
      h("strong", { style: "flex:1", text: (u.name || "") + (u.username ? " @" + u.username : "") }),
      h("label", { class: "check", title: "Your own messages in this chat teach the bot how you write" },
        h("input", { type: "checkbox", checked: u.is_owner, onchange: async e => { await api("POST", `/api/persona/users/${u.tg_id}/owner`, { owner: e.target.checked }); u.is_owner = e.target.checked; } }),
        " This is me — learn my writing"),
      h("button", { onclick: async () => { await api("POST", `/api/persona/users/${u.tg_id}/block`, { blocked: !u.blocked }); u.blocked = !u.blocked; renderPersonaUsers(); } }, u.blocked ? "Unblock" : "Block"),
      h("button", { class: "danger", onclick: async () => { if (!confirm("Delete this person and all their messages?")) return; await api("DELETE", `/api/persona/users/${u.tg_id}`); renderPersonaUsers(); } }, "Delete")),
    h("p", { class: "muted small", text: `${u.messages} messages · ${fmtTok(u.tokens_in)} tokens in (${fmtTok(u.tokens_cached)} from cache), ${fmtTok(u.tokens_out)} out · $${u.cost.toFixed(4)}` }),
    h("div", { class: "pb-convo" }, ...ms.map(m => h("div", { class: "pb-msg " + m.role },
      h("div", { dir: "auto", text: m.content }),
      h("div", { class: "muted small", text: new Date(m.created * 1000).toLocaleString() + (m.tokens_in ? ` · ${fmtTok(m.tokens_in)} in` + (m.tokens_cached ? ` (${fmtTok(m.tokens_cached)} cached)` : "") + `, ${fmtTok(m.tokens_out)} out` : "") + (m.cost ? ` · $${m.cost.toFixed(4)}` : "") })))));
}
