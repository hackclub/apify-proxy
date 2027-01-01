"use strict";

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
const message = document.getElementById("message");
const say = (...parts) => message.replaceChildren(...parts);
const usd = (v) => (v == null ? "–" : (v.startsWith("-") ? "-$" + v.slice(1) : "$" + v));
const when = (v) => (v ? new Date(v).toLocaleString() : "–");
const cents = (n) => "$" + (n / 100).toFixed(2);

async function api(method, path, body) {
  const r = await fetch("api" + path, { method, headers: body ? { "Content-Type": "application/json" } : {}, body: body && JSON.stringify(body) });
  const v = await r.json().catch(() => ({}));
  if (!r.ok) throw new Error(v.error || "Request failed: " + r.status);
  return v;
}

// act runs a change, reports it, and draws the page again.
async function act(text, f) {
  try {
    const shown = await f();
    await draw();
    say(...(shown || [text]));
  } catch (e) {
    say(h("span", { class: "bad" }, e.message));
  }
}

const button = (label, text, f, sure) => h("button", { type: "button", onclick: () => (!sure || confirm(sure)) && act(text, f) }, label);

function table(columns, rows, empty) {
  if (!rows.length) return h("p", { class: "dim" }, empty);
  return h("div", { class: "scroll" }, h("table", null,
    h("thead", null, h("tr", null, columns.map(([name, , num]) => h("th", { class: num && "num", scope: "col" }, name)))),
    h("tbody", null, rows.map((r) => h("tr", null, columns.map(([, f, num]) => h("td", { class: num && "num" }, f(r))))))));
}

function form(fields, label, submit) {
  const el = h("form", { onsubmit: (e) => { e.preventDefault(); submit(Object.fromEntries(new FormData(el))); } },
    fields.map(([name, text, props, options]) => h("label", null, text,
      options ? h("select", { name, ...props }, options.map(([v, t]) => h("option", { value: v }, t))) : h("input", { name, ...props }))),
    h("button", { class: "main" }, label));
  return el;
}

const status = (a) => a.status === "active" ? h("span", { class: "good" }, "active") : h("span", { class: "bad" }, "suspended: " + a.suspended_reason.replace("_", " "));
const orNull = (v) => (v === "" ? null : v);
const settings = (v) => ({ name: v.name, hcb_org_id: v.hcb_org_id, spend_limit_usd: v.spend_limit_usd, run_max_usd: orNull(v.run_max_usd), cache_ttl_seconds: v.cache_ttl_seconds === "" ? null : Number(v.cache_ttl_seconds) });
const settingFields = (a, o) => [
  ["name", "Name", { required: true, value: a.name }],
  ["hcb_org_id", "HCB organization", { value: a.hcb_org_id, placeholder: "ID or slug" }],
  ["spend_limit_usd", "Monthly limit, USD", { required: true, value: a.spend_limit_usd, inputmode: "decimal", size: 8 }],
  ["run_max_usd", "Limit per run, USD", { value: a.run_max_usd, placeholder: "default " + o.default_run_max_usd, inputmode: "decimal", size: 10 }],
  ["cache_ttl_seconds", "Cache age, seconds", { value: a.cache_ttl_seconds, placeholder: "default", type: "number", min: 0, max: 31536000 }],
];

async function accountsPage() {
  const o = await api("GET", "/overview");
  const open = o.unattributed_runs + o.problem_runs + o.transfers_needing_attention;
  return [
    h("h2", null, "Accounts"),
    !o.billing_enabled && h("p", null, "Billing is off. Usage is recorded, but no money moves."),
    o.billing_enabled && !o.ledger_connected && h("p", { class: "bad" }, "No connection can read the parent's ledger, so lost transfers need a check by hand. ", h("a", { href: "#connections" }, "Connect one")),
    open > 0 && h("p", { class: "bad" }, h("a", { href: "#attention" }, open + (open === 1 ? " item needs" : " items need") + " your attention")),
    table([
      ["Name", (a) => h("a", { href: "#account/" + a.id }, a.name)],
      ["Status", status],
      ["HCB", (a) => (a.linked ? h("span", { class: "good" }, "linked") : a.hcb_org_id ? "not linked" : "no organization")],
      ["Owes", (a) => usd(a.balance_usd), true],
      ["This month", (a) => usd(a.month_spend_usd) + " of " + usd(a.spend_limit_usd), true],
      ["Runs", (a) => a.runs, true],
      ["Cache hits", (a) => a.cache_hits, true],
      ["Saved", (a) => usd(a.saved_usd), true],
    ], o.accounts, "No accounts yet. Add the first one below."),
    h("h3", null, "Add an account"),
    form(settingFields({ spend_limit_usd: o.default_spend_limit_usd }, o), "Add account", (v) => act("Account added.", () => api("POST", "/accounts", settings(v)).then(() => null))),
    h("h3", null, "Run a job now"),
    h("div", { class: "row" },
      button("Send due transfers", "", async () => { const r = await api("POST", "/sweep"); return [`Completed ${r.completed}, failed ${r.failed}, unknown ${r.unknown}, not linked ${r.unlinked}.`]; }, "Send every due transfer now?"),
      button("Reconcile runs and transfers", "Reconciled.", () => api("POST", "/reconcile").then(() => null))),
  ];
}

async function accountPage(id) {
  const p = "/accounts/" + encodeURIComponent(id);
  const [o, a, keys, ledger, runs, grants] = await Promise.all([api("GET", "/overview"), api("GET", p), ...["/keys", "/ledger", "/runs", "/grants"].map((x) => api("GET", p + x).then((v) => v.items))]);
  return [
    h("h2", null, a.name),
    h("p", null, status(a)),
    h("div", { class: "stats" },
      h("span", null, h("b", null, usd(a.balance_usd)), "owed"), h("span", null, h("b", null, usd(a.month_spend_usd)), "this month, with open runs"),
      h("span", null, h("b", null, usd(a.saved_usd)), "saved by " + a.cache_hits + " cache hits")),
    h("div", { class: "row" },
      a.status === "active" ? button("Suspend", "Suspended.", () => api("POST", p + "/suspend").then(() => null), "Stop this account from starting runs?") : button("Resume", "Resumed.", () => api("POST", p + "/resume").then(() => null)),
      a.hcb_org_id && button(a.linked ? "Link HCB again" : "Link HCB", "", async () => {
        const { url } = await api("POST", p + "/link");
        return ["Open this link within 30 minutes, or send it to a person in the organization: ", h("a", { href: url, rel: "noreferrer", target: "_blank" }, url)];
      })),
    h("h3", null, "Settings"),
    form(settingFields(a, o), "Save", (v) => act("Saved.", () => api("PUT", p, settings(v)).then(() => null))),
    h("h3", null, "API keys"),
    table([["Name", (k) => k.name], ["Key", (k) => k.hint], ["Created", (k) => when(k.created_at)], ["Last used", (k) => when(k.last_used_at)],
      ["", (k) => (k.revoked_at ? "revoked" : button("Revoke", "Revoked.", () => api("DELETE", "/keys/" + k.id).then(() => null), "Revoke " + k.name + "? Clients that use it stop working."))]], keys, "No keys yet."),
    form([["name", "Key name", { required: true }]], "Create key", (v) => act("", async () => {
      const k = await api("POST", p + "/keys", { name: v.name });
      return ["Copy this key now. It is not shown again: ", h("span", { class: "secret" }, k.key)];
    })),
    h("h3", null, "Private Actors and tasks"),
    table([["Kind", (g) => g.kind], ["ID", (g) => g.resource_id], ["", (g) => button("Remove", "Removed.", () => api("DELETE", p + "/grants/" + g.kind + "/" + encodeURIComponent(g.resource_id)).then(() => null))]], grants, "This account can use public Actors only."),
    form([["kind", "Kind", null, [["actor", "Actor"], ["task", "Task"]]], ["resource", "ID or username~name", { required: true }]], "Allow", (v) => act("Allowed.", () => api("POST", p + "/grants", v).then(() => null))),
    h("h3", null, "Ledger"),
    table([["When", (l) => when(l.created_at)], ["Kind", (l) => l.kind.replace("_", " ")], ["Amount", (l) => usd(l.amount_usd), true], ["Detail", (l) => l.note || l.run_id || l.transfer_id]], ledger, "No entries yet."),
    form([["kind", "Kind", null, [["credit", "Credit"], ["charge", "Charge"]]], ["amount_usd", "USD", { required: true, inputmode: "decimal", size: 8 }], ["note", "Reason", { required: true }]], "Add entry", (v) => act("Added.", () => api("POST", p + "/ledger", v).then(() => null))),
    h("h3", null, "Latest runs"),
    runTable(runs),
  ];
}

const runTable = (runs) => table([["Run", (r) => r.id || "–"], ["Actor", (r) => r.actor_id], ["Status", (r) => r.status || r.state.replace("_", " ")], ["Started", (r) => when(r.started_at)],
  ["Limit", (r) => usd(r.reserved_usd), true], ["Cost", (r) => usd(r.cost_usd), true], ["Final", (r) => (r.settled ? "yes" : "no")]], runs, "No runs yet.");

const transferColumns = [["Created", (t) => when(t.created_at)], ["Account", (t) => h("a", { href: "#account/" + t.account_id }, t.account)], ["Amount", (t) => cents(t.amount_cents), true],
  ["State", (t) => h("span", { class: t.state === "completed" ? "good" : t.attention && "bad" }, t.state)], ["Tries", (t) => t.attempts, true], ["Detail", (t) => t.attention || t.last_error || t.hcb_transfer_id]];

async function attentionPage() {
  const [o, runs, lost, transfers] = await Promise.all([api("GET", "/overview"), ...["/unattributed", "/problem-runs", "/transfers?attention=1"].map((x) => api("GET", x).then((v) => v.items))]);
  return [
    h("h2", null, "Transfers"),
    table([...transferColumns, ["Token", (t) => t.token], ["", (t) => {
      const go = (label, text, path, body, sure) => button(label, text, () => api("POST", "/transfers/" + t.id + path, body).then(() => null), sure);
      return h("div", { class: "row" }, t.state === "unknown"
        ? [go("It happened", "Marked as paid.", "/resolve", { happened: true }, "Is the transfer in the parent's ledger at HCB?"), go("It did not happen", "It will be sent again.", "/resolve", { happened: false }, "Are you sure? It will be sent again.")]
        : [go("Retry", "It will be sent again.", "/retry"), go("Cancel", "Cancelled. The debt stays.", "/cancel")]);
    }]], transfers, "No transfers need attention."),
    h("h2", null, "Runs that nobody started through the proxy"),
    table([["Run", (r) => r.id], ["Actor", (r) => r.actor_id], ["Started by run", (r) => r.parent_run_id || "–"], ["Started", (r) => when(r.started_at)], ["Cost", (r) => usd(r.cost_usd), true], ["", (r) => {
      const pick = h("select", { "aria-label": "Account" }, o.accounts.map((a) => h("option", { value: a.id }, a.name)));
      return h("div", { class: "row" }, o.accounts.length > 0 && pick,
        o.accounts.length > 0 && button("Bill to account", "Assigned.", () => api("POST", "/unattributed/" + encodeURIComponent(r.id) + "/assign", { account_id: pick.value }).then(() => null)),
        button("Dismiss", "Dismissed.", () => api("POST", "/unattributed/" + encodeURIComponent(r.id) + "/dismiss").then(() => null)));
    }]], runs, "None."),
    h("h2", null, "Runs with an unknown cost"),
    table([["Run", (r) => r.id], ["Account", (r) => r.account], ["Limit", (r) => usd(r.reserved_usd), true], ["Problem", (r) => r.problem], ["", (r) => form([["cost_usd", "Cost, USD", { required: true, inputmode: "decimal", size: 8 }]], "Set cost",
      (v) => act("Cost recorded.", () => api("POST", "/problem-runs/" + encodeURIComponent(r.id) + "/resolve", v).then(() => null)))]], lost, "None."),
  ];
}

async function connectionsPage() {
  const { items } = await api("GET", "/connections");
  const link = (label, purpose) => button(label, "", async () => {
    const { url } = await api("POST", "/connections/link", { purpose });
    return ["Open this link within 30 minutes: ", h("a", { href: url, rel: "noreferrer", target: "_blank" }, url)];
  });
  return [
    h("h2", null, "HCB connections"),
    table([["For", (c) => ({ transfer: "payments of one account", ledger: "reading the parent's ledger", service: "all accounts and the ledger" }[c.purpose])], ["Organizations", (c) => c.organizations],
      ["Status", (c) => h("span", { class: c.status === "active" ? "good" : "bad" }, c.status)], ["Updated", (c) => when(c.updated_at)],
      ["", (c) => button("Remove", "Removed.", () => api("DELETE", "/connections/" + c.id).then(() => null), "Remove this connection?")]], items, "No connections yet."),
    h("p", null, "Link each account from its own page, or connect one user who is in every organization."),
    h("div", { class: "row" }, link("Connect a ledger reader", "ledger"), link("Connect a service user", "service")),
  ];
}

async function draw() {
  const [page, id] = location.hash.slice(1).split("/");
  const parts = page === "account" ? await accountPage(id) : page === "attention" ? await attentionPage() : page === "connections" ? await connectionsPage()
    : page === "transfers" ? [h("h2", null, "Transfers"), table(transferColumns, (await api("GET", "/transfers")).items, "No transfers yet.")] : await accountsPage();
  main.replaceChildren(...parts.filter(Boolean));
}

const show = () => { say(); draw().catch((e) => say(h("span", { class: "bad" }, e.message))); };
addEventListener("hashchange", show);
show();
