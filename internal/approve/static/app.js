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
};
const server = inApp ? host : web;

// --- State ---

let state = null;  // the request, as the server describes it
let orgs = null;   // the person's organizations, once they have signed in
let notice = null; // what happened last
let claim = "";    // the claim secret, if the request began on this page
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
  const max = approve.elements.max_limit_usd;
  const update = () => {
    amount.textContent = usd(max.value);
    button.replaceChildren("Approve " + usd(max.value));
    const o = usable.find((x) => x.id === pick.value);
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
      h("p", null, amount, "at most, as the token is used"), balance),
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

function closed() {
  const org = state.organization ? state.organization.name : "Your organization";
  const text = {
    approved: ["Approved", org + " pays at most " + usd(state.max_limit_usd) + ". " + (inApp ? "Your agent can collect the token now." : "You can close this page. Your agent collects the token.")],
    claimed: ["Token ready", "The token was collected. " + org + " pays at most " + usd(state.max_limit_usd) + "."],
    denied: ["Denied", "No token was made."],
    expired: ["Expired", "This request took too long. Ask for a new one."],
  }[state.status] || [state.status, ""];
  show(h("h1", null, text[0]), h("p", null, text[1]));
}

function token(t) {
  const copy = h("button", { type: "button", onclick: () => navigator.clipboard.writeText(t.token).then(() => { copy.textContent = "Copied"; }, () => { copy.textContent = "Select it and copy"; }) }, "Copy");
  show(h("h1", null, "Your token"), banner("ok", "Copy this token now. It is not shown again."), h("code", { class: "secret", id: "token" }, t.token), copy,
    h("p", null, (t.organization || {}).name + " pays at most " + usd(t.max_limit_usd) + "."),
    h("p", { class: "dim" }, "Use it with the base URL " + t.base_url + " in an Apify client, or as a Bearer token at the MCP server " + t.mcp_url + "."));
}

// finish hands the token over after an approval: to this page if the request
// began here, or else to the agent, which collects it itself.
async function finish() {
  if (!state || state.status !== "approved") return;
  if (!inApp) {
    if (!claim) return;
    const t = await server.claim(state.request_id, claim);
    sessionStorage.removeItem(kept(state.request_id));
    claim = "";
    token(t);
    return;
  }
  let text = "I approved the Apify token request " + state.request_id + ". Collect the token with check_token_request.";
  if (claim) text += " The claim_token is " + claim + ".";
  claim = "";
  await ask("ui/message", { role: "user", content: { type: "text", text } }).catch(() => {});
}

function draw() {
  if (state.status === "pending") pending();
  else closed();
}

async function open(id) {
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
  if (inApp) await finish();
}, 3000);

const fail = (e) => { show(h("h1", null, "Apify token")); error.textContent = e.message.replace(/^Error: /, ""); };

if (inApp) {
  const theme = (c) => { if (c && (c.theme === "light" || c.theme === "dark")) document.documentElement.dataset.theme = c.theme; };
  heard["ui/notifications/host-context-changed"] = theme;
  heard["ui/notifications/tool-result"] = (r) => {
    const v = r.structuredContent || {};
    if (r.isError) fail(new Error(((r.content || [])[0] || {}).text || "The request failed."));
    else if (v.request_id) open(v.request_id).catch(fail);
    else fresh();
  };
  ask("ui/initialize", { protocolVersion: "2026-01-26", appInfo: { name: "apify-proxy", title: "Apify token", version: "1.0.0" }, appCapabilities: { availableDisplayModes: ["inline"] } }).then((r) => {
    theme(r.hostContext);
    post({ method: "ui/notifications/initialized" });
    const size = () => post({ method: "ui/notifications/size-changed", params: { width: document.documentElement.clientWidth, height: Math.ceil(document.body.getBoundingClientRect().height) } });
    new ResizeObserver(size).observe(document.body);
  }, fail);
} else {
  const came = new URLSearchParams(location.search).get("hcb");
  notice = { connected: ["ok", "HCB account linked! Now select the organization that pays."], denied: ["bad", "HCB did not connect your account. Try again when you are ready."],
    expired: ["bad", "That sign-in has expired or was opened in another browser. Try again."], failed: ["bad", "HCB could not be reached. Try again in a minute."] }[came] || null;
  if (came) history.replaceState(null, "", location.pathname);
  const id = decodeURIComponent(location.pathname.slice("/approve/".length));
  if (id) open(id).then(() => (claim ? finish() : null)).catch(fail);
  else fresh();
}
