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

## Set up

You need Go 1.27, Postgres 16 or newer, and an Apify API token.

1. Copy `.env.example` to `.env` and fill it in. Load it with `set -a; . ./.env; set +a`.
2. `make migrate`. Repeat this before you start each new version.
3. `make run`, then open `/admin/`.
4. Add an account and create a key for it. You can also issue a key for an existing account with `go run ./cmd/keygen -account "Example Robotics" -name laptop`. Save the key when it appears. You can’t display it again.

### Run it in a container

`docker build .` makes an image with the commands `server` (the default), `migrate` and `keygen` in `/usr/local/bin`. It has no shell.

- **Settings** come from environment variables only. The server listens on `PORT`, 8080 by default.
- **Migrations.** Run `migrate` before each new version. If your platform has no step for that, set `MIGRATE_ON_START=true`. Several replicas may start at once.
- **Health.** `GET /health` answers 200, or 503 when the database is unreachable. Use it for readiness and startup checks. Do not use it for liveness, because a restart does not repair the database.
- **Stopping.** After SIGTERM the server accepts requests for 3 more seconds, gives open requests and background work 17 more, and exits after 25 at the latest. Allow it 30. A start or transfer that was cut off is looked up after the restart, not sent again.

### Turn billing on

Usage is recorded from the start, but money only moves when `BILLING_ENABLED=true`.

1. Create an OAuth application at HCB with the redirect URL `PUBLIC_URL/oauth/hcb/callback` and the scopes `restricted organizations:read transfers:write transactions:write ledgers:read`. Only `ledgers:read` allows reading transactions; `transactions:write` does not include it. Set `HCB_CLIENT_ID`, `HCB_CLIENT_SECRET` and `HCB_PARENT_ORG_ID`.
2. On each account's page, press **Link HCB**. A manager of that organization opens the link. HCB also requires that the parent organization is in transparency mode, or that this person manages it too. Or connect one service user who is in every organization, under **HCB**.
3. Under **HCB**, connect a ledger reader: a user who can see the parent organization. Without it the proxy cannot find out what happened to a transfer whose answer was lost, and asks you instead.

## What clients notice

- **Cache.** Successful starts return `X-Apify-Proxy-Cache` (`HIT`, `MISS` or `BYPASS`) and `X-Apify-Proxy-Run-Id`. Equal requests for the same Actor or task can share a run in progress. An async caller may get a running run. Once a run ends, only successful runs with useful dataset items can be reused.
- **Cache controls.** `Cache-Control: no-cache` forces a new run, `no-store` also keeps its result private, and `max-age=60` accepts results up to a minute old. Starts with ad-hoc `webhooks` are never shared.
- **Sharing crosses accounts.** Another account that sends the same input and options can read the same run, its default dataset and its default key-value store. Use `no-store` or set the cache age to 0 for private work. A key’s setting overrides the account’s. Shared access lasts a day or the cache age, whichever is longer. It ends before the proxy forwards an owner’s update, abort, restart, deletion or write to a default storage, even if that request later fails.
- **Limits.** Every run gets a `maxTotalChargeUsd`: what the client asked for, within the account's limit per run and what is left of its monthly limit. A start over the limit gets status 402. Apify enforces this value only for some pricing models, so the proxy also aborts runs that it sees over their limit. Runs that an Actor starts by itself count with what they have cost so far.
- **Isolation.** Other accounts' runs and storages look like they do not exist. Lists show only the caller's own. Private Actors and saved tasks of the shared account need a grant on the admin site. Actors run with limited permissions unless `ALLOW_FULL_PERMISSION_ACTORS=true`, because a full-permission run can read everything in the shared account.
- **Shared storage IDs.** The proxy checks IDs in requests, not inside run input. An Actor whose input names a storage ID of the shared account may be able to read it, so treat storage IDs as secrets.
- **Sync endpoints** answer 408 if the result has not started downloading by `SYNC_TIMEOUT`. A run that already started continues and is billed. A retry can find it if caching is enabled. Downloads can continue past the deadline.
- **Not supported.** Anything that affects the whole shared account: building or editing Actors, schedules, webhooks, account settings, and the `method` query parameter. [`internal/policy/testdata/routes.txt`](internal/policy/testdata/routes.txt) lists every operation.
- **Deleting a run** works once its cost is final, normally a day after it ends. The last delay in `SETTLE_DELAYS` sets that wait.

## How billing works

1. A start reserves its maximum cost against the monthly limit, before anything is sent.
2. After the run ends, its cost is read at 10 seconds, 1 hour and 24 hours. Each change adds a ledger entry. Entries are never edited.
3. Once a day, each account that owes at least `BILLING_MIN_CENTS` pays the whole cents to the parent organization. Fractions of a cent stay on the balance.
4. HCB has no idempotency keys. So every transfer is stored first and carries a unique token in its name. If the answer is lost, the transfer is *unknown* and is not sent again until a complete ledger of the parent shows that it did not happen. Anything odd in an answer or in the ledger leaves it *unknown*. If HCB ever described a different transfer than the one sent, a missing entry is no proof either: the transfer is held until the ledger shows the exact payment or you decide on the **Attention** page.
5. For retryable refusals the proxy makes up to five attempts with growing pauses, then suspends the account. Some problems, such as a permission refusal or an explicit rejection by HCB, require attention immediately.

The **Attention** page lists what needs a person: unclear transfers, runs that nobody started through the proxy, and runs whose cost is lost.

Storage and API traffic have no price per run at Apify, so the owner of the shared account pays for them.

## Develop

`make test` uses Bash, `flock`, Python 3 and local Postgres binaries. It stops Postgres after the suite and keeps its data directory for reuse. Alternatively, set `TEST_DATABASE_URL` to a Postgres URL for a test user that can create databases. Each test gets a separate database. `make lint` needs `golangci-lint` v2 and `nilaway`. See [AGENTS.md](AGENTS.md) for the rules that keep the money right.
