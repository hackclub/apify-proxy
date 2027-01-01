"use strict";

// This page runs in two places: at /approve/ in a browser, and inside an MCP
// client as an MCP App. Only the way to the server differs (see web and host).

// Every value goes into the page as text, never as markup.
function h(tag, props, ...children) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(props || {})) {
    if (k.startsWith("on")) el.addEventListener(k.slice(2), v);
    else if (v !== false && v != null) el.setAttribute(k, v === true ? "" : v);
  }
  el.append(...children.flat().filter((c) => c != null && c !== false).map((c) => (c instanceof Node ? c : String(c))));
  return el;
}

const main = document.getElementById("main");
const inApp = document.documentElement.dataset.host === "mcp";
const usd = (v) => "$" + (Number.isFinite(Number(v)) && v !== "" ? Number(v).toLocaleString("en-US", { minimumFractionDigits: 2, maximumFractionDigits: 2 }) : "–");
const error = h("p", { id: "error", role: "alert" });

// --- The way to the server ---

async function http(method, path, body) {
  const r = await fetch("/approve/" + path, { method, headers: body ? { "Content-Type": "application/json" } : {}, body: body && JSON.stringify(body) });
  const v = await r.json().catch(() => ({}));
  if (!r.ok) throw new Error(v.error || "Request failed: " + r.status);
  return v;
}

const web = {
  load: (id) => http("GET", encodeURIComponent(id) + "/state"),
  organizations: (id) => http("GET", encodeURIComponent(id) + "/organizations"),
  decide: (id, body) => http("POST", encodeURIComponent(id) + "/decide", body),
  create: (body) => http("POST", "", body),
  claim: (id, claim_token) => http("POST", encodeURIComponent(id) + "/claim", { claim_token }),
};

// Messages between an MCP App and its host are JSON-RPC over postMessage.
const waiting = new Map();
const heard = {};
let lastID = 0;
const post = (m) => window.parent.postMessage({ jsonrpc: "2.0", ...m }, "*"); // the host's origin is unknown
function ask(method, params) {
  return new Promise((resolve, reject) => { waiting.set(++lastID, { resolve, reject }); post({ id: lastID, method, params }); });
}
if (inApp) addEventListener("message", (e) => {
  const m = e.data;
  if (e.source !== window.parent || !m || m.jsonrpc !== "2.0") return;
  if (m.method) {
    if (heard[m.method]) heard[m.method](m.params || {});
    if (m.id !== undefined) post(m.method === "ui/resource-teardown" || m.method === "ping" ? { id: m.id, result: {} } : { id: m.id, error: { code: -32601, message: "Unknown method" } });
    return;
  }
  const w = waiting.get(m.id);
  waiting.delete(m.id);
  if (w && m.error) w.reject(new Error(m.error.message || "The app's host refused this."));
  else if (w) w.resolve(m.result || {});
});

let code = ""; // what the person typed; it goes to the server and nowhere else
async function tool(name, args) {
  const r = await ask("tools/call", { name, arguments: args });
  if (r.isError) throw new Error(((r.content || [])[0] || {}).text || "Something went wrong.");
  return r.structuredContent || {};
}
const host = {
  load: (request_id) => tool("app_get_request", { request_id }),
  organizations: (request_id) => tool("app_list_organizations", { request_id, code }).then((v) => v.organizations),
  decide: (request_id, body) => tool("app_decide_request", { request_id, code, ...body }),
  create: (body) => tool("request_token", body),
  claim: (request_id, claim_token) => tool("check_token_request", { request_id, claim_token }),
};
const server = inApp ? host : web;

// --- State ---

let state = null;  // the request, as the server describes it
let orgs = null;   // the person's organizations, once they have signed in
let notice = null; // what happened last
let claim = "";    // the claim secret, if the request began on this page
let agents = "";   // the claim secret, if an agent began the request
let handoff = "";  // how giving the token over goes: "", sending, slow, sent, failed
let can = {};      // what the app's host supports
const kept = (id) => "claim " + id; // survives the trip to HCB

// run does something slow and shows what went wrong.
async function run(button, f) {
  error.textContent = "";
  if (button) button.disabled = true;
  try { await f(); } catch (e) { error.textContent = e.message.replace(/^Error: /, ""); } finally { if (button) button.disabled = false; }
}

// submits makes f the action of a form. Hosts of MCP Apps may forbid forms, and
// then no submit event comes.
function submits(form, f) {
  const go = (e) => { e.preventDefault(); f(); };
  if (!inApp) return form.addEventListener("submit", go);
  const valid = (e) => { if (form.reportValidity()) go(e); else e.preventDefault(); };
  form.addEventListener("click", (e) => { const b = e.target.closest("button"); if (b && b.type === "submit") valid(e); });
  form.addEventListener("keydown", (e) => { if (e.key === "Enter" && e.target.matches("input")) valid(e); });
}

const body = (form) => {
  const v = Object.fromEntries(new FormData(form));
  const out = { name: v.name, max_limit_usd: Number(v.max_limit_usd) };
  if (v.reason) out.reason = v.reason;
  if (v.per_run_limit_usd) out.per_run_limit_usd = Number(v.per_run_limit_usd);
  if (v.expires_in_hours) out.expires_in_hours = Number(v.expires_in_hours);
  return out;
};

const lifetimes = [["", "never"], ["1", "1 hour"], ["24", "1 day"], ["168", "1 week"], ["720", "30 days"]];

// What the person typed survives the trip to HCB and a new drawing.
function remember(form) {
  const v = body(form);
  const draft = { name: v.name, max_limit_usd: v.max_limit_usd, per_run_limit_usd: v.per_run_limit_usd ?? null, expires_in_hours: v.expires_in_hours ?? null };
  Object.assign(state, draft);
  if (!inApp) sessionStorage.setItem("draft " + state.request_id, JSON.stringify(draft));
}

function limits(r, changed) {
  const max = h("input", { name: "max_limit_usd", type: "number", min: "0.01", max: "10000", step: "0.01", required: true, value: r.max_limit_usd, size: 8, oninput: changed });
  const hours = String(r.expires_in_hours || "");
  const all = lifetimes.some(([v]) => v === hours) ? lifetimes : [...lifetimes, [hours, hours + " hours"]];
  return h("div", { class: "fields" },
    h("label", null, "Spending limit, USD", max),
    h("div", { class: "presets", role: "group", "aria-label": "Common limits" }, [5, 10, 25].map((n) => h("button", { type: "button", onclick: () => { max.value = n; changed(); } }, "$" + n))),
    h("label", null, "Limit per run, USD", h("input", { name: "per_run_limit_usd", type: "number", min: "0.01", step: "0.01", value: r.per_run_limit_usd, placeholder: r.default_run_limit_usd ? "default " + r.default_run_limit_usd : "default", size: 10, oninput: changed })),
    h("label", null, "Expires", h("select", { name: "expires_in_hours" }, all.map(([v, t]) => h("option", { value: v, selected: v === hours }, v ? "after " + t : t)))),
    h("label", { class: "wide" }, "Name", h("input", { name: "name", maxlength: 80, value: r.name })));
}

// --- Views ---

const banner = (kind, ...text) => h("p", { class: "banner " + kind, role: "status" }, ...text);
const show = (...parts) => main.replaceChildren(...parts.flat().filter(Boolean), error);

function fresh() {
  const form = h("form", null);
  submits(form, () => run(form.querySelector(".go"), async () => {
    const r = await server.create(body(form));
    claim = r.claim_token;
    if (!inApp) {
      sessionStorage.setItem(kept(r.request_id), claim);
      history.replaceState(null, "", "/approve/" + encodeURIComponent(r.request_id));
    }
    await open(r.request_id);
  }));
  form.append(limits({ max_limit_usd: "10", name: "" }, () => {}),
  h("div", { class: "fields" }, h("label", { class: "wide" }, "What is it for? (optional)", h("input", { name: "reason", maxlength: 500 }))),
  h("button", { class: "go" }, "Continue"));
  show(h("h1", null, "New Apify token"), h("p", { class: "dim" }, "Make a token that can spend up to a limit. You choose the HCB organization that pays in the next step."), form);
}

function connectCard() {
  const text = [h("strong", null, "🔗 Connect to HCB"), h("p", { class: "dim" }, "Link your HCB account to pay for Apify usage directly from your organization's funds.")];
  if (!inApp) return h("section", { class: "hcb-connect-card" }, ...text, h("a", { class: "button", href: "/approve/" + encodeURIComponent(state.request_id) + "/sign-in" }, "Connect HCB Account"));
  const go = (e) => { e.preventDefault(); run(null, () => ask("ui/open-link", { url: state.sign_in_url }).catch(() => { throw new Error("Your app did not open the page. Copy the link below into your browser."); })); };
  const typed = h("form", { class: "fields" });
  submits(typed, () => run(typed.querySelector("button"), async () => {
    code = new FormData(typed).get("code");
    orgs = await server.organizations(state.request_id);
    notice = ["ok", "HCB account linked! Now select the organization that pays."];
    draw();
  }));
  typed.append(h("label", null, "Code from your browser", h("input", { name: "code", required: true, size: 11, maxlength: 12, autocomplete: "off", spellcheck: "false", placeholder: "XXXX-XXXX" })), h("button", { class: "go" }, "Continue"));
  return h("section", { class: "hcb-connect-card" }, ...text,
    h("ol", { class: "steps" },
      h("li", null, h("a", { class: "button", href: state.sign_in_url, target: "_blank", rel: "noopener noreferrer", onclick: go }, "Connect HCB Account"),
        h("p", { class: "dim" }, "Opens your browser. If nothing happens, copy this link: ", h("span", { class: "secret" }, state.sign_in_url))),
      h("li", null, "Approve there, or come back with the code that the page shows.", typed)));
}

// room explains the monthly limit that an organization's tokens share, and
// what it leaves of a new one.
function room(o, max, perRun) {
  const b = o.budget;
  if (!b) return { parts: [] };
  const left = Number(b.monthly_available_usd), cap = Number(b.monthly_limit_usd);
  const day = new Date(b.monthly_resets_at).toLocaleDateString(undefined, { month: "long", day: "numeric", timeZone: "UTC" });
  const run = Math.min(max || Infinity, perRun || Number(b.run_limit_usd), left);
  const row = (name, value) => h("div", null, h("dt", null, name), h("dd", null, value));
  let problem = "", warning = "";
  if (b.suspended) problem = "The tokens of " + o.name + " are suspended. The operator of this server must resume them first.";
  else if (max > cap) problem = "This is more than all tokens of " + o.name + " may spend in a month. Choose a lower limit, or ask the operator of this server to raise the monthly limit.";
  else if (left <= 0) problem = "The tokens of " + o.name + " have used up their monthly limit, so a new one could not start anything. Wait until " + day + ", or ask the operator of this server to raise the limit.";
  else if (perRun > Number(b.run_limit_usd)) problem = "One run can cost at most " + usd(b.run_limit_usd) + " here. Choose a lower limit per run.";
  else if (left < max) warning = "⚠ Only " + usd(left) + " of this can be spent before " + day + ", because all tokens of " + o.name + " share one monthly limit.";
  return { problem, parts: [
    h("dl", { class: "budget" }, row("Monthly limit, shared by all its tokens", usd(cap)), row("Available now", usd(left)), row("Resets", day + " (UTC)"), row("Most that one run can cost", usd(run))),
    (problem || warning) && h("p", { class: problem ? "problem" : null }, problem || warning)] };
}

function payment(approve, deny) {
  const usable = orgs.filter((o) => !o.problem);
  if (!usable.length) return h("div", { class: "empty" }, h("strong", null, "No organizations available"),
    h("p", { class: "dim" }, orgs.length ? "You need to be a manager of an organization to spend its money." : "You don't belong to any HCB organizations. Create or join an organization on HCB first."),
    orgs.length > 0 && h("ul", { class: "steps" }, orgs.map((o) => h("li", null, o.name + ": " + o.problem))), h("p", null, deny));
  const amount = h("span", { class: "readout" });
  const button = h("button", { class: "go" });
  const balance = h("p", { class: "balance", "aria-live": "polite" });
  const pick = h("select", { name: "hcb_org_id", required: true, "aria-label": "HCB organization", onchange: () => update() },
    usable.length > 1 && h("option", { value: "" }, "select an organization…"),
    usable.map((o) => h("option", { value: o.id }, o.name)),
    orgs.filter((o) => o.problem).map((o) => h("option", { value: o.id, disabled: true }, o.name + " – " + o.problem)));
  const shared = h("div", { class: "shared", "aria-live": "polite" });
  const max = approve.elements.max_limit_usd, perRun = approve.elements.per_run_limit_usd;
  const update = () => {
    amount.textContent = usd(max.value);
    button.replaceChildren("Approve " + usd(max.value));
    const o = usable.find((x) => x.id === pick.value);
    const now = o ? room(o, Number(max.value), Number(perRun.value)) : { parts: [] };
    shared.replaceChildren(...now.parts.filter(Boolean));
    button.disabled = Boolean(now.problem);
    if (!o) balance.textContent = "";
    else if (o.balance_cents == null) balance.textContent = "Couldn't check " + o.name + "'s balance right now. Make sure it's funded before you proceed.";
    else if (o.balance_cents < Number(max.value) * 100) balance.textContent = "⚠ " + o.name + " has " + usd(o.balance_cents / 100) + ", which does not cover the whole limit. Top up before the token spends it.";
    else balance.textContent = "✓ " + o.name + " has " + usd(o.balance_cents / 100) + ". Covered.";
  };
  approve.changed = update;
  const box = h("section", { class: "money", "aria-label": "Payment" },
    h("header", null, h("span", null, "$ Charge"), h("span", null, "pay via HCB")),
    h("div", { class: "money-body" },
      h("div", { class: "payer" }, "Your HCB account", pick, "will be billed"),
      h("p", null, amount, "at most, as the token is used"), balance, shared),
    h("footer", null, deny, button));
  update();
  return box;
}

function pending() {
  const mine = Boolean(claim);
  const deny = h("button", { type: "button", onclick: () => run(deny, async () => { await server.decide(state.request_id, { approve: false }); await open(state.request_id); }) }, mine ? "Cancel" : "Deny");
  const form = h("form", null);
  submits(form, () => orgs && run(form.querySelector(".money .go"), async () => {
    const d = body(form);
    delete d.reason;
    await server.decide(state.request_id, { approve: true, hcb_org_id: new FormData(form).get("hcb_org_id"), ...d });
    await open(state.request_id);
    await finish();
  }));
  form.addEventListener("input", () => remember(form));
  form.append(limits(state, () => { remember(form); if (form.changed) form.changed(); }));
  const parts = [h("h1", null, mine ? "New Apify token" : "An agent asks for an Apify token"),
    !mine && h("p", { class: "dim" }, "It can run Apify Actors with the token and spend up to the limit below, from the HCB organization that you choose. Only approve a request that you expect."),
    state.reason && h("blockquote", null, state.reason), notice && banner(...notice), form];
  if (state.configured === false) parts.push(banner("bad", "HCB sign-in is not set up on this server. Ask its operator."));
  else if (orgs) {
    form.append(h("h2", null, "Select Organization"), h("p", { class: "dim" }, "Choose which HCB organization to use for paying Apify usage."), payment(form, deny));
    if (state.code && !mine) parts.push(h("details", null, h("summary", null, "Does your agent show an app that asks for a code?"),
      h("p", null, "Type this code there, or just approve here: ", h("span", { class: "code" }, state.code)),
      h("p", { class: "dim" }, "Whoever has the code can approve this request with your organizations. Never send it to the agent as a message.")));
  } else parts.push(connectCard(), h("div", { class: "end" }, deny));
  parts.push(h("p", { class: "dim" }, "This request ends at " + new Date(state.expires_at).toLocaleTimeString() + "."));
  show(parts);
}

// The app can speak for the person only if its host passes messages on.
const canTell = () => Boolean(inApp && can.message && (can.message.text || !Object.keys(can.message).length));
const approval = () => "I approved the Apify token request " + state.request_id + ". Collect the token with check_token_request.";

function copier(text) {
  const b = h("button", { type: "button", onclick: async () => {
    try { await navigator.clipboard.writeText(text); b.textContent = "Copied"; } catch { b.textContent = "Select it and copy"; }
  } }, "Copy");
  return b;
}

// waitingToken is the page between the approval and the token. The way to
// the token stays open until somebody has collected it.
function waitingToken() {
  const show = h("button", { type: "button", class: canTell() ? null : "go", onclick: () => run(show, collect) }, "Show the token here");
  const tell = h("button", { type: "button", class: "go", disabled: handoff === "sending", onclick: () => run(null, tellAgent) }, handoff === "" || handoff === "sending" ? "Tell the agent" : "Tell the agent again");
  const news = { sending: ["", "Telling your agent…"], slow: ["", "Your app has not passed the message on yet. It may ask you first."], sent: ["ok", "Your agent knows. It collects the token next."],
    failed: ["bad", "Your app did not pass the message on to the agent."] }[handoff];
  const byHand = agents && handoff !== "sent" && handoff !== "sending";
  return [news && banner(...news),
    byHand && h("p", null, "Your agent collects the token when it checks the request again. If it has stopped, write to it: ", h("span", { class: "secret" }, approval()), copier(approval())),
    h("div", { class: "end" }, canTell() && tell, (claim || agents) && show),
    agents && h("p", { class: "dim" }, "The token can be collected once. If you show it here, the agent cannot collect it, and you must give it to the agent yourself."),
    claim && inApp && h("p", { class: "dim" }, "The token can be collected once: by the agent, or by you here.")];
}

function closed() {
  const org = state.organization ? state.organization.name : "Your organization";
  const here = inApp || claim;
  const text = {
    approved: ["Approved", org + " pays at most " + usd(state.max_limit_usd) + "." + (here ? "" : " You can close this page. Your agent collects the token.")],
    claimed: ["Token ready", "The token was collected. " + org + " pays at most " + usd(state.max_limit_usd) + "."],
    denied: ["Denied", "No token was made."],
    expired: ["Expired", "This request took too long. Ask for a new one."],
  }[state.status] || [state.status, ""];
  show(h("h1", null, text[0]), h("p", null, text[1]), ...(state.status === "approved" && here ? waitingToken() : []));
}

function token(t) {
  state = null; // nothing may draw over the token
  show(h("h1", null, "Your token"), banner("ok", "Copy this token now. It is not shown again."), h("code", { class: "secret", id: "token" }, t.token), copier(t.token),
    h("p", null, (t.organization || {}).name + " pays at most " + usd(t.max_limit_usd) + "."),
    h("p", { class: "dim" }, "Use it with the base URL " + t.base_url + " in an Apify client, or as a Bearer token at the MCP server " + t.mcp_url + "." + (inApp ? " An agent can also pass it as the token argument of this server's Apify tools." : "")));
}

// collect gets the token for the person.
async function collect() {
  const id = state.request_id;
  const t = await server.claim(id, claim || agents);
  if (!t.token) {
    state = t;
    return draw();
  }
  if (!inApp) sessionStorage.removeItem(kept(id));
  claim = agents = "";
  token(t);
}

// tellAgent asks the app's host to pass a message on to the agent. Hosts may
// refuse, or ask the person first. The browser code never goes into it.
async function tellAgent() {
  const id = state.request_id;
  const news = (v) => { handoff = v; if (state && state.request_id === id && state.status === "approved") draw(); };
  news("sending");
  const slow = setTimeout(() => news("slow"), 10000);
  try {
    const r = await ask("ui/message", { role: "user", content: [{ type: "text", text: approval() + (claim ? " The claim_token is " + claim + "." : "") }] });
    news(r.isError ? "failed" : "sent");
  } catch { news("failed"); } finally { clearTimeout(slow); }
}

// finish hands the token over after an approval: to this page if the request
// began here, or else to the agent, which collects it itself. It acts once.
// After that, the person decides.
async function finish() {
  if (!state || state.status !== "approved" || handoff) return;
  if (canTell()) return tellAgent();
  if (inApp || !claim) return;
  handoff = "sending";
  try { await collect(); } finally { handoff = ""; }
}

function draw() {
  if (state.status === "pending") pending();
  else closed();
}

async function open(id) {
  if (!state || state.request_id !== id) handoff = "";
  state = await server.load(id);
  if (!inApp) {
    claim = claim || sessionStorage.getItem(kept(id)) || "";
    if (state.status === "pending") Object.assign(state, JSON.parse(sessionStorage.getItem("draft " + id) || "{}"));
    else sessionStorage.removeItem("draft " + id);
    orgs = null;
    if (state.status === "pending" && state.signed_in) {
      try { orgs = await server.organizations(id); } catch (e) { notice = ["bad", e.message + "."]; }
    }
  }
  draw();
}

// Someone may decide elsewhere: in the browser while the app waits, or the
// other way round.
setInterval(async () => {
  if (!state || document.hidden || (state.status !== "pending" && state.status !== "approved")) return;
  const was = state;
  const now = await server.load(state.request_id).catch(() => null);
  if (!now || state !== was || now.status === was.status) return;
  state = now;
  draw();
  await finish().catch((e) => { error.textContent = e.message; });
}, 3000);

const fail = (e, link) => {
  show(h("h1", null, "Apify token"), link && h("p", null, "You can go on in your browser: ", h("span", { class: "secret" }, link)));
  error.textContent = e.message.replace(/^Error: /, "");
};

if (inApp) {
  const theme = (c) => { if (c && (c.theme === "light" || c.theme === "dark")) document.documentElement.dataset.theme = c.theme; };
  heard["ui/notifications/host-context-changed"] = theme;
  heard["ui/notifications/tool-result"] = (r) => {
    const v = r.structuredContent || {};
    if (r.isError) fail(new Error(((r.content || [])[0] || {}).text || "The request failed."));
    else if (v.request_id) {
      claim = "";
      agents = v.claim_token || "";
      open(v.request_id).catch((e) => fail(e, v.approval_url));
    } else fresh();
  };
  ask("ui/initialize", { protocolVersion: "2026-01-26", appInfo: { name: "apify-proxy", title: "Apify token", version: "1.0.0" }, appCapabilities: { availableDisplayModes: ["inline"] } }).then((r) => {
    can = r.hostCapabilities || {};
    theme(r.hostContext);
    post({ method: "ui/notifications/initialized" });
    const size = () => post({ method: "ui/notifications/size-changed", params: { width: document.documentElement.clientWidth, height: Math.ceil(document.body.getBoundingClientRect().height) } });
    new ResizeObserver(size).observe(document.body);
  }, (e) => fail(e));
} else {
  const came = new URLSearchParams(location.search).get("hcb");
  notice = { connected: ["ok", "HCB account linked! Now select the organization that pays."], denied: ["bad", "HCB did not connect your account. Try again when you are ready."],
    expired: ["bad", "That sign-in has expired or was opened in another browser. Try again."], failed: ["bad", "HCB could not be reached. Try again in a minute."] }[came] || null;
  if (came) history.replaceState(null, "", location.pathname);
  const id = decodeURIComponent(location.pathname.slice("/approve/".length));
  if (id) open(id).then(finish).catch((e) => { error.textContent = e.message; if (!state) fail(e); });
  else fresh();
}
