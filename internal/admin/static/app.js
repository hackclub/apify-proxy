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
const cents = (n) => "$" + (n / 100).toLocaleString("en-US", { minimumFractionDigits: 2 });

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
    h("tbody", null, rows.map((r) => h("tr", null, columns.map(([, f, num]) => h("td", { class: num && "num" }, [f(r)].flat())))))));
}

function form(fields, label, submit) {
  const el = h("form", { onsubmit: (e) => { e.preventDefault(); submit(Object.fromEntries(new FormData(el))); } },
    fields.map(([name, text, props, options]) => h("label", null, text,
      options ? h("select", { name, ...props }, options.map(([v, t, off]) => h("option", { value: v, disabled: off, selected: props && v === props.value }, t))) : h("input", { name, ...props }))),
    h("button", { class: "main" }, label));
  return el;
}

const status = (a) => a.status === "active" ? h("span", { class: "good" }, "active") : h("span", { class: "bad" }, "suspended: " + words(a.suspended_reason));
const words = (v) => v.replaceAll("_", " ");
const orNull = (v) => (v === "" ? null : v);
const settings = (v) => ({ name: v.name, hcb_org_id: v.hcb_org_id ?? null, spend_limit_usd: v.spend_limit_usd, run_max_usd: orNull(v.run_max_usd), cache_ttl_seconds: v.cache_ttl_seconds === "" ? null : Number(v.cache_ttl_seconds) });
const settingFields = (a, o, hcb) => [
  ["name", "Name", { required: true, value: a.name }],
  a.holds_tokens ? ["hcb_org_id", "HCB organization", { disabled: true, value: a.hcb_org_id }, [[a.hcb_org_id, a.hcb_org_name || a.hcb_org_id]]] : orgField(hcb, a.hcb_org_id, null, a.hcb_org_name),
  ["spend_limit_usd", "Monthly limit, USD", { required: true, value: a.spend_limit_usd, inputmode: "decimal", size: 8 }],
  ["run_max_usd", "Limit per run, USD", { value: a.run_max_usd, placeholder: "default " + o.default_run_max_usd, inputmode: "decimal", size: 10 }],
  ["cache_ttl_seconds", "Cache age, seconds", { value: a.cache_ttl_seconds, placeholder: "default", type: "number", min: 0, max: 31536000 }],
];

// --- HCB organizations ---

// The choice of an organization works as on other Hack Club sites: connect HCB
// once, select an organization, and then pick it from a list in every form.

let picking = false; // whether the list of the person's organizations is open
const place = "place", drafts = "drafts"; // kept during the trip to HCB

// A new payer comes from hcb.choices: what the signed-in person may pay from
// now. The payer that an account has stays in its list without a sign-in.
const orgChoices = (hcb, current, name) => {
  const others = hcb.choices.filter((g) => g.id !== current && g.slug !== current);
  const first = others.length ? "select an organization…" : !hcb.signed_in ? "sign in with HCB to choose" : hcb.error ? "HCB did not answer" : "no organization that you can pay from";
  return [["", first], ...(current ? [[current, name || current]] : []), ...others.map((g) => [g.id, g.name])];
};
const orgField = (hcb, current, props, name) => ["hcb_org_id", "HCB organization", { value: current, ...props }, orgChoices(hcb, current, name)];

// connectHCB sends the browser to HCB. What was typed comes back with it.
async function connectHCB() {
  try {
    const { url } = await api("POST", "/hcb/sign-in");
    sessionStorage.setItem(place, location.hash);
    sessionStorage.setItem(drafts, JSON.stringify(readForms()));
    location.href = url;
  } catch (e) { say(h("span", { class: "bad" }, e.message)); }
}

const readForms = () => Object.fromEntries([...main.querySelectorAll("form[id]")].map((f) => [f.id, Object.fromEntries(new FormData(f))]));
function fillForms(all) {
  for (const [id, v] of Object.entries(all)) {
    const f = document.getElementById(id);
    for (const [k, x] of Object.entries(v)) if (f && f.elements[k] && !f.elements[k].disabled) f.elements[k].value = x;
    if (f) f.dispatchEvent(new Event("input")); // what depends on the values
  }
}

async function hcbPanel(hcb) {
  const connect = (label) => h("button", { type: "button", class: "green", onclick: connectHCB }, label);
  if (!hcb.configured) return h("section", { class: "hcb-connect-card" }, h("strong", null, "🔗 Connect to HCB"),
    h("p", { class: "dim" }, "HCB sign-in is not set up. Set HCB_CLIENT_ID and HCB_CLIENT_SECRET, with the redirect URL PUBLIC_URL/oauth/hcb/callback, and restart."));
  const broken = hcb.organizations.filter((g) => g.status !== "active");
  const parts = [];
  if (broken.length) parts.push(h("p", { class: "banner bad-banner" }, "Your HCB connection for " + broken.map((g) => g.name).join(", ") + " cannot pay any more. Payments wait until you relink. ", !hcb.signed_in && connect("Relink HCB Account")));
  if (hcb.error) parts.push(h("p", { class: "banner bad-banner" }, "Your organizations could not be read from HCB: " + hcb.error + "."));
  if (hcb.signed_in && picking) {
    let list;
    try { list = (await api("GET", "/hcb/organizations")).items; } catch (e) { return h("section", null, ...parts, h("p", { class: "bad" }, e.message), connect("Connect HCB Account")); }
    const close = h("button", { type: "button", onclick: () => { picking = false; redraw(); } }, "Cancel");
    const connected = (id) => hcb.organizations.some((g) => g.id === id && g.status === "active");
    if (!list.length) parts.push(h("section", { class: "picker" }, h("strong", null, "No organizations available"), h("p", { class: "dim" }, "You don't belong to any HCB organizations. Create or join an organization on HCB first."), close));
    else {
      const form = h("form", { class: "picker", onsubmit: async (e) => {
        e.preventDefault();
        const id = new FormData(form).get("org");
        try {
          const g = await api("POST", "/hcb/organizations", { hcb_org_id: id });
          picking = false;
          await redraw((all) => { for (const v of Object.values(all)) if (v.hcb_org_id === "") v.hcb_org_id = id; });
          say(g.name + " can pay now.");
        } catch (x) { say(h("span", { class: "bad" }, x.message)); }
      } },
      h("h3", null, "Select Organization"), h("p", { class: "dim" }, "Choose which HCB organization to use for paying Apify usage."),
      h("div", { class: "org-list" }, list.map((g) => h("label", { class: "org-picker-row" }, h("input", { type: "radio", name: "org", value: g.id, required: true, disabled: Boolean(g.problem) }),
        h("span", { class: "org-name" }, g.name), h("span", { class: "dim" }, g.problem || (connected(g.id) ? "✓ added" : g.balance_cents == null ? "" : cents(g.balance_cents)))))),
      h("div", { class: "row" }, close, h("button", { class: "green" }, "Add Organization")));
      parts.push(form);
    }
  } else if (!hcb.organizations.length && !hcb.signed_in) parts.push(h("section", { class: "hcb-connect-card" }, h("strong", null, "🔗 Connect to HCB"),
    h("p", { class: "dim" }, "Link your HCB account to pay for Apify usage directly from your organization's funds."), connect("Connect HCB Account")));
  else if (!hcb.signed_in) parts.push(h("p", { class: "row" }, h("span", null, "Connected organizations keep paying. Sign in to choose who pays for something new."), connect("Sign in with HCB")));
  else parts.push(h("p", { class: "row" }, h("span", { class: "good" }, "✓ HCB Connected"),
    h("button", { type: "button", onclick: () => { picking = true; redraw(); } }, "Add Organization"),
    button("Sign out of HCB", "Signed out. Connected organizations still pay.", () => api("DELETE", "/hcb/session").then(() => null))));
  return h("div", { id: "hcb" }, ...parts);
}

// redraw draws the page again and keeps what was typed.
async function redraw(change) {
  const typed = readForms();
  if (change) change(typed);
  await draw();
  fillForms(typed);
}

// --- Limited tokens ---

const lifetimes = [["", "never"], ["1", "after 1 hour"], ["24", "after 1 day"], ["168", "after 1 week"], ["720", "after 30 days"]];
const limitFields = (max) => [
  ["max_limit_usd", "Spending limit, USD", { ...max, inputmode: "decimal", size: 8 }],
  ["per_run_limit_usd", "Limit per run, USD", { placeholder: "default", inputmode: "decimal", size: 8 }],
  ["expires_in_hours", "Expires", null, lifetimes],
];
const limitValues = (v) => ({ max_limit_usd: orNull(v.max_limit_usd), per_run_limit_usd: orNull(v.per_run_limit_usd), expires_in_hours: orNull(v.expires_in_hours) });
const newKey = (k) => ["Copy this key now. It is not shown again: ", h("span", { class: "secret" }, k.key)];
const spending = (k) => [usd(k.spent_usd) + (k.max_spend_usd == null ? "" : " of " + usd(k.max_spend_usd)), Number(k.unbilled_usd) > 0 && h("div", { class: "dim" }, usd(k.unbilled_usd) + " over the limit, not billed")].filter(Boolean);
const keyColumns = [["Spent", spending, true], ["Held by runs", (k) => usd(k.held_usd), true], ["Left", (k) => (k.max_spend_usd == null ? "no limit" : usd(k.left_usd)), true],
  ["Status", (k) => h("span", { class: k.status === "active" ? "good" : "bad" }, words(k.status))], ["Expires", (k) => (k.expires_at ? when(k.expires_at) : "never")], ["Last used", (k) => when(k.last_used_at)],
  ["", (k) => (k.revoked_at ? "" : button("Revoke", "Revoked.", () => api("DELETE", "/keys/" + k.id).then(() => null), "Revoke " + k.name + "? Clients that use it stop working."))]];

function tokenForm(hcb) {
  const f = form([orgField(hcb, "", { required: true }), ...limitFields({ required: true, value: "10" }), ["name", "Name", { placeholder: "One-off token", maxlength: 80 }]], "Create token", (v) => act("", async () => {
    const k = await api("POST", "/tokens", { hcb_org_id: v.hcb_org_id, name: v.name, monthly_limit_usd: v.monthly_limit_usd || undefined, ...limitValues(v) });
    return [...newKey(k), k.account_limit_raised_to_usd && " The monthly limit of this organization's tokens is now " + usd(k.account_limit_raised_to_usd) + "."].filter(Boolean);
  }));
  f.id = "new-token";
  // All tokens of an organization share one monthly limit. The form says what
  // is left of it, and only a new number from the operator changes it.
  const monthly = h("input", { name: "monthly_limit_usd", inputmode: "decimal", size: 8 });
  const raise = h("label", { hidden: true }, "New monthly limit for all its tokens, USD", monthly);
  const shared = h("p", { class: "shared", "aria-live": "polite" });
  const update = () => {
    const g = hcb.choices.find((x) => x.id === f.elements.hcb_org_id.value), b = g && g.budget;
    const max = Number(f.elements.max_limit_usd.value) || 0, per = Number(f.elements.per_run_limit_usd.value) || Infinity;
    const cap = b && Number(b.monthly_limit_usd), left = b && Number(b.monthly_available_usd);
    raise.hidden = !b || (max <= cap && max <= left);
    monthly.required = !raise.hidden && (max > cap || left <= 0);
    if (raise.hidden) monthly.value = "";
    if (!b) return shared.replaceChildren();
    const day = new Date(b.monthly_resets_at).toLocaleDateString(undefined, { month: "long", day: "numeric", timeZone: "UTC" });
    shared.replaceChildren(`All tokens of ${g.name} share a monthly limit of ${usd(b.monthly_limit_usd)}. ${usd(b.monthly_available_usd)} is available until ${day} (UTC). One run can cost at most ${usd(String(Math.min(Number(b.run_limit_usd), per, max || Infinity, left)))}. `,
      b.suspended ? h("strong", null, "Its tokens are suspended. Resume the account first.")
        : max > cap ? h("strong", null, "This token's limit is higher than the monthly limit. Choose a lower one, or enter a new monthly limit.")
          : left <= 0 ? h("strong", null, "Nothing is left this month, so the token could not start anything. Enter a higher monthly limit to make it now.")
            : left < max ? h("strong", null, `Only ${usd(b.monthly_available_usd)} of this token can be spent this month, unless you enter a higher monthly limit.`) : "");
  };
  f.addEventListener("input", update);
  f.querySelector("button.main").before(raise);
  f.append(shared);
  f.querySelector("label:nth-of-type(2)").after(h("div", { class: "row", role: "group", "aria-label": "Common limits" }, [5, 10, 25].map((n) => h("button", { type: "button", onclick: () => { f.elements.max_limit_usd.value = n; update(); } }, "$" + n))));
  update();
  return f;
}

async function accountsPage() {
  const [o, hcb, tokens] = await Promise.all([api("GET", "/overview"), api("GET", "/hcb"), api("GET", "/tokens").then((v) => v.items)]);
  const open = o.unattributed_runs + o.problem_runs + o.transfers_needing_attention + o.accounts_with_unclear_runs;
  const add = form(settingFields({ hcb_org_id: "", spend_limit_usd: o.default_spend_limit_usd }, o, hcb), "Add account", (v) => act("Account added.", () => api("POST", "/accounts", settings(v)).then(() => null)));
  add.id = "new-account";
  return [
    await hcbPanel(hcb),
    h("h2", null, "Create a one-off token"),
    h("p", { class: "dim" }, "A token that can spend up to a limit, and then stops. Agents can ask for one at " + location.origin + "/mcp."),
    tokenForm(hcb),
    tokens.length > 0 && h("h3", null, "Limited tokens"),
    tokens.length > 0 && table([["Name", (k) => k.name], ["Account", (k) => h("a", { href: "#account/" + k.account_id }, k.account)], ["Key", (k) => k.hint], ...keyColumns], tokens, ""),
    h("h2", null, "Accounts"),
    !o.billing_enabled && h("p", null, "Billing is off, because BILLING_ENABLED is false. Usage is recorded, but no money moves."),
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
    add,
    h("h3", null, "Run a job now"),
    h("div", { class: "row" },
      button("Send due transfers", "", async () => { const r = await api("POST", "/sweep"); return [`Completed ${r.completed}, failed ${r.failed}, unknown ${r.unknown}, not linked ${r.unlinked}.`]; }, "Send every due transfer now?"),
      button("Reconcile runs and transfers", "Reconciled.", () => api("POST", "/reconcile").then(() => null))),
  ];
}

async function accountPage(id) {
  const p = "/accounts/" + encodeURIComponent(id);
  const [o, hcb, a, keys, ledger, runs, grants] = await Promise.all([api("GET", "/overview"), api("GET", "/hcb"), api("GET", p), ...["/keys", "/ledger", "/runs", "/grants"].map((x) => api("GET", p + x).then((v) => v.items))]);
  const edit = form(settingFields(a, o, hcb), "Save", (v) => act("Saved.", () => api("PUT", p, settings(v)).then(() => null)));
  edit.id = "account";
  const limited = form([["name", "Key name", { required: true }], ...limitFields({ placeholder: "none" })], "Create key", (v) => act("", async () => newKey(await api("POST", p + "/keys", { name: v.name, ...limitValues(v) }))));
  limited.id = "new-key";
  return [
    h("h2", null, a.name),
    a.holds_tokens && h("p", null, "This account holds the one-off tokens of an HCB organization. Its monthly limit counts for all of them together."),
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
    await hcbPanel(hcb),
    edit,
    h("h3", null, "API keys"),
    table([["Name", (k) => k.name], ["Key", (k) => k.hint], ["Created", (k) => when(k.created_at)], ...keyColumns], keys, "No keys yet."),
    limited,
    h("h3", null, "Private Actors and tasks"),
    table([["Kind", (g) => g.kind], ["ID", (g) => g.resource_id], ["", (g) => button("Remove", "Removed.", () => api("DELETE", p + "/grants/" + g.kind + "/" + encodeURIComponent(g.resource_id)).then(() => null))]], grants, "This account can use public Actors only."),
    form([["kind", "Kind", null, [["actor", "Actor"], ["task", "Task"]]], ["resource", "ID or username~name", { required: true }]], "Allow", (v) => act("Allowed.", () => api("POST", p + "/grants", v).then(() => null))),
    h("h3", null, "Ledger"),
    table([["When", (l) => when(l.created_at)], ["Kind", (l) => l.kind === "excess" ? "over the limit, not billed" : words(l.kind)], ["Amount", (l) => usd(l.amount_usd), true], ["Detail", (l) => l.note || l.run_id || l.transfer_id]], ledger, "No entries yet."),
    form([["kind", "Kind", null, [["credit", "Credit"], ["charge", "Charge"]]], ["amount_usd", "USD", { required: true, inputmode: "decimal", size: 8 }], ["note", "Reason", { required: true }]], "Add entry", (v) => act("Added.", () => api("POST", p + "/ledger", v).then(() => null))),
    h("h3", null, "Latest runs"),
    runTable(runs),
  ];
}

const runTable = (runs) => table([["Run", (r) => r.id || "–"], ["Key", (r) => r.key_name || "–"], ["Actor", (r) => r.actor_id], ["Status", (r) => r.status || words(r.state)], ["Started", (r) => when(r.started_at)],
  ["Reserved", (r) => usd(r.reserved_usd), true], ["Cost", (r) => usd(r.cost_usd), true], ["Final", (r) => (r.settled ? "yes" : "no")]], runs, "No runs yet.");

const transferColumns = [["Created", (t) => when(t.created_at)], ["Account", (t) => h("a", { href: "#account/" + t.account_id }, t.account)], ["Amount", (t) => cents(t.amount_cents), true],
  ["State", (t) => h("span", { class: t.state === "completed" ? "good" : t.attention && "bad" }, t.state)], ["Tries", (t) => t.attempts, true], ["Detail", (t) => t.attention || t.last_error || t.hcb_transfer_id]];

async function attentionPage() {
  const [o, runs, lost, held, transfers] = await Promise.all([api("GET", "/overview"), ...["/unattributed", "/problem-runs", "/held-runs", "/transfers?attention=1"].map((x) => api("GET", x).then((v) => v.items))]);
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
    table([["Run", (r) => r.id], ["Account", (r) => r.account], ["Reserved", (r) => usd(r.reserved_usd), true], ["Problem", (r) => r.problem], ["", (r) => form([["cost_usd", "Cost, USD", { required: true, inputmode: "decimal", size: 8 }]], "Set cost",
      (v) => act("Cost recorded.", () => api("POST", "/problem-runs/" + encodeURIComponent(r.id) + "/resolve", v).then(() => null)))]], lost, "None."),
    held.length > 0 && h("h2", null, "Old runs that another organization may have to pay for"),
    held.length > 0 && h("p", null, "Before an upgrade, an account could change its HCB organization without a trace. New costs of these runs are not billed. An account with an open bill for them does not pay until you decide."),
    held.length > 0 && table([["Account", (x) => h("a", { href: "#account/" + x.account_id }, x.account)], ["Organization now", (x) => x.hcb_org_id || "none"], ["Runs", (x) => x.runs, true], ["Billed to the account", (x) => usd(x.booked_usd), true], ["Held back", (x) => usd(x.held_usd), true], ["", (x) => {
      const answer = (label, same, sure) => button(label, "Done.", () => api("POST", "/accounts/" + x.account_id + "/old-runs", { same_organization: same }).then(() => null), sure);
      if (!x.unclear) return x.payer_org_id ? "They belong to " + x.payer_org_id + ". Settle this by hand." : "They belong to an earlier organization. Settle this by hand.";
      return h("div", { class: "row" }, answer(x.hcb_org_id ? "The organization never changed" : "It never had an organization", true, x.hcb_org_id ? "Are you sure? " + x.hcb_org_id + " then pays for all of these runs." : "Are you sure? The organization that you link next then pays for all of these runs."),
        x.hcb_org_id && answer("They belong to an earlier one", false, "Are you sure? They then come off the bill of this account."));
    }]], held, ""),
  ];
}

async function connectionsPage() {
  const [{ items }, hcb] = await Promise.all([api("GET", "/connections"), api("GET", "/hcb")]);
  const link = (label, purpose) => button(label, "", async () => {
    const { url } = await api("POST", "/connections/link", { purpose });
    return ["Open this link in this browser within 30 minutes: ", h("a", { href: url, rel: "noreferrer", target: "_blank" }, url)];
  });
  return [
    h("h2", null, "HCB organizations"),
    await hcbPanel(hcb),
    table([["Organization", (g) => g.name], ["Slug", (g) => g.slug], ["Status", (g) => h("span", { class: g.status === "active" ? "good" : "bad" }, g.status === "active" ? "✓ paying" : "relink needed")]], hcb.organizations, "No organizations yet."),
    h("h2", null, "HCB connections"),
    table([["For", (c) => ({ transfer: "payments", ledger: "reading the parent's ledger", service: "all accounts and the ledger" }[c.purpose])], ["Organizations", (c) => c.organizations],
      ["Status", (c) => h("span", { class: c.status === "active" ? "good" : "bad" }, c.status)], ["Updated", (c) => when(c.updated_at)],
      ["", (c) => button("Remove", "Removed.", () => api("DELETE", "/connections/" + c.id).then(() => null), "Remove this connection?")]], items, "No connections yet."),
    h("p", null, "A ledger reader can see the parent organization and finds lost transfers. A service user is in every organization and replaces all other connections."),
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
addEventListener("hashchange", () => { picking = false; show(); });

// Back from HCB: open the list, and put back what was typed.
async function returned(outcome) {
  const hash = sessionStorage.getItem(place) || "", typed = JSON.parse(sessionStorage.getItem(drafts) || "{}");
  sessionStorage.removeItem(place);
  sessionStorage.removeItem(drafts);
  history.replaceState(null, "", location.pathname + hash);
  picking = outcome === "connected";
  await draw();
  fillForms(typed);
  say({ connected: "HCB account linked! Now select an organization.", denied: h("span", { class: "bad" }, "HCB did not connect your account."),
    expired: h("span", { class: "bad" }, "That sign-in has expired or was opened in another browser. Try again.") }[outcome] || h("span", { class: "bad" }, "HCB could not be reached. Try again in a minute."));
}

const outcome = new URLSearchParams(location.search).get("hcb");
if (outcome) returned(outcome).catch((e) => say(h("span", { class: "bad" }, e.message)));
else show();
