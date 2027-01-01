# Apify proxy

Several organizations share one [Apify](https://apify.com) account through this proxy. Each one gets its own API keys, sees only its own runs and data, and pays for its own usage from its [HCB](https://hcb.hackclub.com) organization. Equal requests share one result, so the second one is free.

Clients change two things: the base URL and the token.

```sh
curl "https://proxy.example.com/v2/acts/apify~hello-world/run-sync-get-dataset-items" \
  -H "Authorization: Bearer $PROXY_KEY" -H "Content-Type: application/json" -d '{"message":"hi"}'
```

```js
new ApifyClient({ baseUrl: "https://proxy.example.com", token: process.env.PROXY_KEY });
```

Agents connect to the MCP server at `https://proxy.example.com/mcp`. It has Apify's tools, and an agent without a key can [ask a person for a limited one](#agents-and-mcp).

## Set up

You need Go 1.27, Postgres 16 or newer, and an Apify API token.

1. Copy `.env.example` to `.env` and fill it in. Load it with `set -a; . ./.env; set +a`.
2. `make migrate`. Repeat this before you start each new version.
3. `make run`, then open `/admin/`.
4. Press **Connect HCB Account**, select an organization, and add it. Then create a [one-off token](#limited-tokens), or an account with keys. Save a key when it appears. You can’t display it again.

On a machine without HCB, set `BILLING_ENABLED=false`. Accounts then need no organization. You can also issue a key for an existing account with `go run ./cmd/keygen -account "Example Robotics" -name laptop`.

### Run it in a container

`docker build .` makes an image with the commands `server` (the default), `migrate` and `keygen` in `/usr/local/bin`. It has no shell.

- **Settings** come from environment variables only. The server listens on `PORT`, 8080 by default.
- **Migrations.** Run `migrate` before each new version. If your platform has no step for that, set `MIGRATE_ON_START=true`. Several replicas may start at once.
- **Health.** `GET /health` answers 200, or 503 when the database is unreachable. Use it for readiness and startup checks. Do not use it for liveness, because a restart does not repair the database.
- **Stopping.** After SIGTERM the server accepts requests for 3 more seconds, gives open requests and background work 17 more, and exits after 25 at the latest. Allow it 30. A start or transfer that was cut off is looked up after the restart, not sent again.

### Start runs with a token of their own

Apify gives each run a token, and [the token that starts the run](https://docs.apify.com/actors/running/restricted-access) decides what that one can access. Set `APIFY_RUN_TOKEN` to start runs with a scoped token in **Restricted access** mode, so that an Actor cannot reach the rest of the shared account. The proxy uses it only to start runs of Actors and tasks. Everything else, such as reading runs, results and costs, keeps using `APIFY_TOKEN`. Without the setting, `APIFY_TOKEN` starts the runs too.

Create the token in Apify Console under **Settings > API & Integrations**, in the same account as `APIFY_TOKEN`. Otherwise the proxy cannot find the runs that it started.

1. Turn on **Limit token permissions**.
2. Under **Account-level permissions**, give it **Run** for **Actors**. The Console adds **Read**.
3. If you grant saved tasks to accounts, also give it **Read** for those tasks. Apify has [no permission to run a task](https://docs.apify.com/account/api-tokens/limited-permissions#allow-a-token-to-run-a-task): it takes **Read** on the task and **Run** on its Actor.
4. Under **Running Actors**, select **Restricted access**. With **Full access**, which is the default, runs are not restricted.
5. **Allow this token to run full-permission Actors** can stay on. The proxy starts every Actor with limited permissions unless `ALLOW_FULL_PERMISSION_ACTORS=true`.
6. Leave **Allow this token to access default run storages** off. The proxy reads results with `APIFY_TOKEN`. Every run gets the same permissions as this token, so each one that you add is for the Actors of all accounts.

Apify also recommends [two account settings](https://docs.apify.com/actors/running/restricted-access#restrict-access-to-your-run-data) that keep others from reading the data of runs.

**What stops working:**

- **Actors that create storages**, such as named datasets and key-value stores. The run starts and then fails with `insufficient permissions` in its log. Apify cannot tell before the start, and the run is billed. Clients can still create storages through the proxy.
- **Server Actors.** Apify refuses the start with status 400 and `actor-restricted-access-permission-mode-not-supported`.
- **Actors that read more than their own default storages**, such as a storage that their input names or the results of other Actors that they run.

The proxy passes Apify's refusal on and does not try again with `APIFY_TOKEN`.

**Runs that exist already.** This is what Apify's documentation said in January 2027 about the token for the three requests that make a run go on. The proxy sends all of them with `APIFY_TOKEN`:

| Request | Token that Apify asks for |
|---|---|
| [`reboot`](https://docs.apify.com/api/v2/actor-run-reboot-post) | No particular one. It must be valid and have sufficient permissions. |
| [`resurrect`](https://docs.apify.com/api/v2/post-resurrect-run) | The same. |
| [`metamorph`](https://docs.apify.com/api/client/js/reference/class/RunClient#metamorph) | Only the run's own token, which Apify gives to the Actor as `APIFY_TOKEN`. Apify rejects any other. So neither token of the proxy fits, and Apify should refuse a metamorph that a client requests. An Actor can still change its own run. |

Apify does not say whether a run keeps its restrictions when somebody reboots or resurrects it with another token. Do not rely on it: such a run may get the access that a start with `APIFY_TOKEN` gives.

### Put it behind a reverse proxy

Two limits count by network: [open token requests](#asking-for-a-token) and wrong passwords at `/admin/`. A network is one IPv4 address or a /48 of IPv6, because one customer can have a whole /48. Behind a reverse proxy, load balancer or ingress, every request comes from that proxy. So tell the server where the client's address is:

```sh
CLIENT_IP_HEADER=X-Forwarded-For
TRUSTED_PROXIES=127.0.0.1,10.0.0.0/8
```

- **`CLIENT_IP_HEADER`** is the header in which your proxy sends the address, such as `X-Forwarded-For`, `X-Real-IP` or `CF-Connecting-IP`. The proxy must replace it or add to its end. If it passes on what the client sent, clients can choose their address. `Forwarded` is not supported.
- **`TRUSTED_PROXIES`** lists the addresses and ranges from which your proxies connect. The header of any other peer is ignored. If there are several addresses in the header, the last one that is not a trusted proxy counts. List only proxies, because a client in one of these ranges could choose its address too.

Set both or none. By default no header counts, and the address of the peer does. **Without these settings, all clients of a proxy are one network**: they share the limits, and a stranger's wrong passwords slow down everybody. The server logs a warning when it sees this. Versions before schema 0017 trusted `X-Forwarded-For` from every private address without a setting.

**Wrong passwords.** After 10 wrong passwords, a network waits 1 second before the next try, then 2, 4 and so on, up to a minute. Until then it gets status 429 with `Retry-After`, even for the right password. An hour without a wrong one ends this. Other networks are not affected. A browser that has signed in keeps a cookie for 90 days that gives it a count of its own, so nobody in the same network can make it wait. The cookie does not replace the password. A browser or script without the cookie can have to wait for somebody else in its network. Then sign in from another network. Each server process counts for itself.

### Serve the admin site from another hostname

The API returns files that Actors and callers stored, and some of them are web pages. Every `/v2` response has `Content-Security-Policy: sandbox`, so a browser runs no scripts in them and keeps them away from the pages of this service. For a second barrier, serve `/admin/` and `/approve/` from a hostname that has no `/v2`. The server has no setting for this. Your reverse proxy or ingress does it, in front of the same server:

| Hostname | `/admin/`, `/approve/`, `/oauth/` | Everything else, such as `/v2/` and `/mcp` |
|---|---|---|
| `api.example.com` | Redirect to `admin.example.com`, with path and query | To the server |
| `admin.example.com` | To the server | 404 |

For example, with nginx (leave out the TLS settings that you have already):

```nginx
server {
  listen 443 ssl;
  server_name api.example.com;
  client_max_body_size 0;
  location ~ ^/(admin|approve|oauth)/ { return 302 https://admin.example.com$request_uri; }
  location / {
    proxy_pass http://127.0.0.1:8080;
    proxy_http_version 1.1;
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-For $remote_addr;
    proxy_buffering off;
    proxy_request_buffering off;
    proxy_read_timeout 1h;
  }
}
server {
  listen 443 ssl;
  server_name admin.example.com;
  location ~ ^/(admin|approve|oauth)/ {
    proxy_pass http://127.0.0.1:8080;
    proxy_http_version 1.1;
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-For $remote_addr;
  }
  location / { return 404; }
}
```

- **Keep `PUBLIC_URL=https://api.example.com`**, and the redirect URL at HCB as it is. Clients get `PUBLIC_URL` as their base URL. Links to `/approve/` and the answers of HCB also go there first, and the redirect takes them to the admin hostname.
- **Redirect, do not proxy, these paths on the API hostname.** The cookies of sign-ins and of links for a ledger reader or a service user belong to one hostname. What starts on `admin.example.com` must also end there.
- **Pass the `Host` header on.** The server compares it with the `Origin` of a request to refuse requests from other sites.
- **Do not let clients reach the server directly**, or they can go around these rules.
- **Trust this proxy** with `CLIENT_IP_HEADER=X-Forwarded-For` and `TRUSTED_PROXIES=127.0.0.1`, as [above](#put-it-behind-a-reverse-proxy).
- The start page of the admin site derives the address of the MCP server from its own hostname. Give agents `https://api.example.com/mcp` instead.

### Connect HCB

Billing is on by default: accounts that owe money pay by themselves. The server does not start without the HCB settings unless `BILLING_ENABLED=false`. Then usage is recorded, but no money moves.

1. Create an OAuth application at HCB with the redirect URL `PUBLIC_URL/oauth/hcb/callback` and the scopes `restricted organizations:read transfers:write transactions:write ledgers:read`. Only `ledgers:read` allows reading transactions; `transactions:write` does not include it. Set `HCB_CLIENT_ID`, `HCB_CLIENT_SECRET` and `HCB_PARENT_ORG_ID`.
2. Choose who pays. You sign in with HCB, and every form lists the organizations that you can pay from. The picker also shows the others, with the reason. HCB is asked when the list is shown and again when you submit it. HCB allows transfers by managers only, and the parent organization must be in transparency mode unless this person manages it too. Nobody can type an organization.
   - After you sign out of HCB, connected organizations keep paying for the accounts and tokens that they have. To choose one for something new, sign in again.
   - For an organization that you are not in, press **Link HCB** on the page of an account that has it and send the link to a manager. Or let the manager make a token at `/approve/`, which connects their organization too.
   - Or connect one service user who is a manager of every organization, under **HCB**.
   - An account keeps its organization from its first start or transfer on, because Apify can correct the cost of a run long after it was paid, and that belongs to the organization that had the run. Before that, you can change the organization as long as the balance is zero. To move to another organization later, add another account with new keys. An account without an organization can get its first one at any time, which then pays what the account already owes.
   - Earlier versions let an account change its organization without a trace. If somebody edited an account after a run and nothing proves who pays for it, the run appears under **Attention** after the upgrade. Its new costs are not billed, it can't be restarted, and an account with an open bill for such runs does not pay until you answer there whether the organization ever changed. An account without an organization needs that answer before it gets one.
   - Known limits of this upgrade, only for accounts that changed their organization before upgrading from schema 0009:
     - If a manual credit covered a run before the change, and the account later paid for unrelated work under the new organization, the upgrade may assign the old run to the new organization. It works from the order of payments, which does not show what a payment was for. A later cost correction of that run then goes to the new organization, and the run does not appear under **Attention**.
     - If the proxy discovered a run that another run had started (an adopted child run) only after the change, the upgrade may assign it to the new organization, even while its parent is held under **Attention**.
     - Before you answer under **Attention** that held runs belong to an earlier organization, check in the account's ledger whether earlier manual credits already cleared that usage. The answer credits the booked usage of those runs, up to the current balance. If it was already cleared, the credit reduces what the account owes for newer work instead.
3. Under **HCB**, connect a ledger reader: a user who can see the parent organization. Without it the proxy cannot find out what happened to a transfer whose answer was lost, and asks you instead.

Only the browser in which you ask for the link of a ledger reader or a service user can finish it, within 30 minutes and once. Anywhere else the link changes nothing. To use another HCB user than your own, open the admin site in a private window and do both there. The links of **Link HCB** on an account's page work in any browser, because you send them to somebody.

## Limited tokens

A token is an API key with limits of its own, on top of those of its account:

- **Spending limit.** The most that all its runs may cost together, ever. Each start reserves its maximum cost against it, so parallel starts can’t exceed it. A start that does not fit gets status 402. Runs that it has open are held to what is left, and so are the runs that those start, [as soon as the proxy sees them](#what-clients-notice). Apify stops a run at its maximum for some pricing models only. The proxy stops the others when it sees them over it, so they can end slightly above. HCB never pays for that part: the run keeps its actual cost, and the ledger takes what is above the spending limit off the bill. The owner of the shared Apify account pays it.
- **Limit per run**, and **expiry**. Runs that began before the expiry go on.

On the start page, sign in with HCB, choose the organization and the limit, and press **Create token**. Keys of an account can have the same limits, also through `keygen -max-usd 10 -run-max-usd 2 -expires-in-hours 24`.

The one-off tokens of an organization share one bill and one monthly limit (`DEFAULT_SPEND_LIMIT_USD`), in the account *Example Robotics (tokens)*. They do not share data: each token sees only its own runs and storages, and what the [cache](#what-clients-notice) gives it for an equal request. Keys that you add to an ordinary account are different. They all see the data of that account.

Before you create or approve a token, the form shows the shared monthly limit, what is left of it after the spending and the open runs of all tokens, when it starts again, and the most that one run can cost. A token can have a higher spending limit than what is left now, because it can last longer than the month. It cannot be higher than the whole monthly limit, and a token that could not start anything is refused. Creating a token never changes the monthly limit, unless you enter a new one in the form. People who approve requests cannot change it.

## Agents and MCP

`/mcp` is an MCP server over Streamable HTTP. It needs no sign-in to connect:

```json
{ "mcpServers": { "apify": { "type": "http", "url": "https://proxy.example.com/mcp", "headers": { "Authorization": "Bearer apx_..." } } } }
```

Leave out `headers` if the agent has no token yet. Clients that run in a web page also need their origin in `MCP_ALLOWED_ORIGINS`.

### Asking for a token

1. The agent calls `request_token` with `max_limit_usd`, and optionally `reason`, `name`, `per_run_limit_usd` and `expires_in_hours`. It gets a link, a `request_id` and a secret `claim_token`. Clients with MCP Apps show the request as an app.
2. A person opens the link or the app, connects their HCB account, selects the organization that pays, changes the limits if they want, and approves or denies. A request ends after 30 minutes.
3. The agent calls `check_token_request`. After an approval, one call returns the token. It waits for a day.
4. The agent passes the token as the `token` argument of the other tools, sends it as a Bearer token, or uses it with an Apify client. `get_token_status` shows what is left of the token, what is left of the shared monthly limit and when that starts again, and the most that the next run can cost.

`open_token_request_form` opens the app for a person who wants to choose everything. The same form is at `/approve/`. After the approval the app sends the agent a message, if the client supports that. The person can send it again or show the token in the app instead, until somebody has collected it.

One [network](#put-it-behind-a-reverse-proxy) can have 20 open requests (`MAX_OPEN_TOKEN_REQUESTS_PER_NETWORK`, 0 for no limit), and all together 1000. A request stops counting when it is approved, denied or over. The network is stored only while a request is open, and removed within minutes after.

Any manager of an HCB organization can approve a token for their own organization, up to its monthly limit. To allow only tokens that an operator makes, set `TOKEN_REQUESTS_ENABLED=false`.

**An agent cannot approve its own request.** It knows the ID and the claim secret, and neither approves anything nor shows a person's organizations. That needs a sign-in with HCB in the person's own browser, which then holds a secret cookie for this one request. An MCP App runs in the agent's client, where that cookie does not reach. So the browser page shows a code, and the person types it into the app. No tool returns the code, and five wrong ones end it. At the approval, HCB is asked again whether the person may spend the organization's money. Somebody who gives the code to an agent lets it approve that one request.

### Apify's tools

The server has the tools of [Apify's own MCP server](https://mcp.apify.com) for finding and running Actors. All of them need a token.

| Tools | Where they go |
|---|---|
| `search-actors`, `fetch-actor-details`, `search-apify-docs`, `fetch-apify-docs` | To `APIFY_MCP_URL`, without any token |
| `call-actor`, `get-actor-run`, `get-actor-run-list`, `get-actor-run-log`, `abort-actor-run`, `get-dataset`, `get-dataset-items`, `get-dataset-list`, `get-key-value-store`, `get-key-value-store-keys`, `get-key-value-store-record`, `get-key-value-store-list` | To the proxy's own `/v2` API, with the caller's token |

Apify's server would run Actors directly at Apify and could read every run and storage of the shared account. So it never gets the shared token, and everything that costs money or reads data takes the same way as any other request here: limits, cache, ownership and billing to the token's organization. Its other tools, its `tools` and `actors` parameters, and reading resources by URL are not available. `call-actor` runs any Actor.

Structured results have the same shape as those of Apify's server, and each tool publishes its schema. The schemas are copies from [Apify's repository](internal/mcp/upstream), and the tests check results against them.

## What clients notice

- **Cache.** Successful starts return `X-Apify-Proxy-Cache` (`HIT`, `MISS` or `BYPASS`) and `X-Apify-Proxy-Run-Id`. Equal requests for the same Actor or task can share a run in progress. An async caller may get a running run. Once a run ends, only successful runs with useful dataset items can be reused. An input above 256 KiB, decoded, always gets a run of its own (`BYPASS`). JSON inputs are equal whatever their spacing, order of names and escapes. Inputs with repeated names, broken Unicode or another charset than UTF-8 only match the same bytes.
- **Cache controls.** `Cache-Control: no-cache` forces a new run, `no-store` also keeps its result private, and `max-age=60` accepts results up to a minute old.
- **Sharing crosses accounts.** Another account that sends the same input and options can read the same run, its default dataset and its default key-value store. Use `no-store` or set the cache age to 0 for private work. A key’s setting overrides the account’s. Shared access lasts a day or the cache age, whichever is longer. It ends before the proxy forwards an owner’s update, abort, restart, deletion or write to a default storage, even if that request later fails.
- **Limits.** These are the limits of an account. [Tokens](#limited-tokens) can have their own. Every run gets a `maxTotalChargeUsd`: what the client asked for, within the account's limit per run and what is left of its monthly limit. A start over the limit gets status 402, also when an equal result could be shared. A run holds its maximum cost until its actual cost is read after it ends, so a retry can get it while the first run goes on. Apify enforces this value only for some pricing models, so the proxy also aborts runs that it sees over their limit. It looks every 30 seconds, so every run [reserves at least](#how-billing-works) what it can spend in between, even if the client asked for a lower limit. Apify still gets the lower one. Runs that an Actor starts by itself, and the runs that those start, count with what they have cost so far, against all of these limits. They share the limit of the run that the client started. While runs are open, the proxy looks for such runs every 30 seconds, and it stops them when nothing is left. So one can spend something before the proxy sees it. Restarting, resurrecting or changing a run needs something left in all of these limits, or it gets status 402 and the run stays as it is. Creating a storage or writing to one needs something left in the limits of the key and the month, or it gets status 402. What open runs hold is not left. Reading and deleting always work.
- **Open runs.** One key can have 25 open runs (`MAX_OPEN_RUNS_PER_KEY`), and all keys and tokens that one account pays for 100 together (`MAX_OPEN_RUNS_PER_ACCOUNT`). Runs that an Actor starts by itself count too. One more start or restart gets status 429 until a run ends. 0 turns a limit off. Then only the reservations bound the number of open runs, and a run with little memory reserves little.
- **Isolation.** Other accounts' runs and storages look like they do not exist. Lists show only the caller's own. Someone who can only read a key-value store, such as through the cache, gets its keys without `recordPublicUrl`. Private Actors and saved tasks of the shared account need a grant on the admin site. Actors run with limited permissions unless `ALLOW_FULL_PERMISSION_ACTORS=true`, because a full-permission run can read everything in the shared account. Without that setting, a run can change into another Actor (metamorph) only if Apify reports at that moment that the Actor has limited permissions. Any other level, or none, gets status 403.
- **Actor details.** `GET /v2/actors/{actorId}` and its `builds/default` leave out the settings of Actor versions, for public Actors too. A version has only `versionNumber`, `sourceType` and `buildTag`: no environment variables, source files or source URLs. The `actorDefinition` of a build has no `environmentVariables`.
- **Shared storage IDs.** The proxy checks IDs in requests, not inside run input. An Actor whose input names a storage ID of the shared account may be able to read it, so treat storage IDs as secrets.
- **Storage names.** All accounts share one set of names. Creating a storage with a name gets status 409 unless the name is new or the caller's own. An unclear case, such as a failed check at Apify, gets 409 too. If the answer to a create request is lost, the storage may exist without an owner, and its name stays unavailable.
- **Start options.** Starting an Actor or a task accepts only the query parameters that [Apify documents](https://docs.apify.com/api/v2) for that endpoint, except `webhooks`. Anything else gets status 400, and nothing starts. Instead of using webhooks, poll the run with `GET /v2/actor-runs/{runId}`, or add `waitForFinish` (up to 60 seconds) to that request or to an async start.
- **Sync endpoints** answer 408 if the result has not started downloading by `SYNC_TIMEOUT`. A run that already started continues and is billed. A retry can find it if caching is enabled and the limits have something left. Downloads can continue past the deadline.
- **In a browser.** Every `/v2` response has `Content-Security-Policy: sandbox` and `X-Content-Type-Options: nosniff`, also in place of what Apify sends. A stored web page opens, but its scripts and forms do not work. Downloads and requests from scripts are not affected.
- **Not supported.** Anything that affects the whole shared account: building or editing Actors, schedules, webhooks, account settings, and the `method` query parameter. [`internal/policy/testdata/routes.txt`](internal/policy/testdata/routes.txt) lists every operation.
- **Deleting a run** works once its cost is final, normally a day after it ends. The last delay in `SETTLE_DELAYS` sets that wait.

## How billing works

1. A start reserves its maximum cost against the monthly limit and the limit of its token, before anything is sent. It reserves at least `RUN_RESERVE_USD_PER_GB_HOUR` × the run's memory × the time between two checks (30 seconds and `WORKER_INTERVAL`). By default that is $0.001945 for 1 GB and $0.007778 for 4 GB. If the client does not choose the memory, the setting of the task or the Actor counts, or else 4 GB. When the month, the token or the limit per run has less room than that, nothing starts. What a run did not use is free again once its cost is known.
2. After the run ends, its cost is read at 10 seconds, 1 hour and 24 hours. Each change adds a ledger entry. Entries are never edited. What the runs of a limited token or key cost above its spending limit is an entry too, *over the limit, not billed*, which takes it off the balance.
3. Once a day, each account that owes at least `BILLING_MIN_CENTS` pays the whole cents to the parent organization. Fractions of a cent stay on the balance.
4. HCB has no idempotency keys. So every transfer is stored first and carries a unique token in its name. If the answer is lost, the transfer is *unknown* and is not sent again until a complete ledger of the parent shows that it did not happen. Anything odd in an answer or in the ledger leaves it *unknown*. If HCB ever described a different transfer than the one sent, a missing entry is no proof either: the transfer is held until the ledger shows the exact payment or you decide on the **Attention** page.
5. For retryable refusals the proxy makes up to five attempts with growing pauses, then suspends the account. Some problems, such as a permission refusal or an explicit rejection by HCB, require attention immediately.

The **Attention** page lists what needs a person: unclear transfers, old runs that another organization may have to pay for, runs that nobody started through the proxy, and runs whose cost is lost.

Storage and API traffic have no price per run at Apify, so the owner of the shared account pays for them.

## Develop

`make test` uses Bash, `flock`, Python 3 and local Postgres binaries. It stops Postgres after the suite and keeps its data directory for reuse. Alternatively, set `TEST_DATABASE_URL` to a Postgres URL for a test user that can create databases. Each test gets a separate database. One test opens a page in a headless browser. It is skipped unless `TEST_BROWSER` is the path of Chrome or Chromium. `make lint` needs `golangci-lint` v2 and `nilaway`. See [AGENTS.md](AGENTS.md) for the rules that keep the money right.
