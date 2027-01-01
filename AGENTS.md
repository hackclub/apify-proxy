# Working on this repository

`make test` and `make lint` must pass. Write the failing test first. Tests use real Postgres and the fakes in `internal/fakeapify` (also an MCP server) and `internal/fakehcb`; they never call the real services.

## Map

| Package | Job |
|---|---|
| `proxy` | The `/v2` API: authentication, routing, sync endpoints, responses |
| `policy` | Allowlist of upstream operations |
| `tenant` | Who owns which run and storage |
| `runs` | Starting runs, reservations, settlement, reconciliation with Apify |
| `cache` | Cache keys and lookups |
| `billing` | HCB connections and transfers |
| `tokens` | Keys with limits, and agents' requests for them |
| `mcp` | The MCP server: token requests, the MCP App, Apify's tools |
| `approve` | The page where a person approves a request, also used as the MCP App |
| `network` | Which network a client is in, and whose header says so |
| `grace` | Work that outlives its caller, and its end at shutdown |
| `admin`, `app` | Operator site, wiring and background jobs |

## Rules

- **Record before you send.** A start or transfer is committed to the database before the request goes out.
- **A lost answer is not a failure.** Treat DNS and dial failures and 4xx responses other than 408 as refusals. HCB redirects also stop the transfer and require attention. A timeout, 5xx or unreadable success leaves a run `uncertain` or a transfer `unknown`. Never send it again without evidence.
- **Absence needs a complete list.** Check counts, IDs and pages before you conclude that something is missing. A total that shrinks between pages makes the list incomplete.
- **A mismatch outlives failed lookups.** `hcb_transfers.mismatch` holds a transfer until a verified match or an operator clears it. Absence never does. An incomplete answer is never credited, but what it does say still counts as a mismatch.
- **Detached work goes through `grace`**, so that stopping stays within its limit. Record outcomes with `grace.Record`.
- **Changing a run ends its sharing.** Call `runs.Service.Invalidate` or `InvalidateStorage` before forwarding a change. Reopening and resurrecting a run already do this in their transactions.
- **Only a start uses the run token.** `apify.Client.StartRun` sends it, and only `runs.Service.Launch` calls that. Every other request uses `APIFY_TOKEN`, also to reboot, change or resurrect a run. Never try a refused start again with the other token.
- **Ownership comes from the database.** When it cannot answer, deny. New upstream operations are denied until `policy` lists them.
- **Versions of Actors stay private.** Their routes are denied, and `proxy.publicVersion` lists the only fields of a version that any answer may have. An answer with a version goes through `writeEdited`, never `forward`.
- **Unknown permissions are full permissions.** Unless `AllowFullPermissionActors` is set, only `apify.LimitedPermissions` lets a run change into an Actor. Read the level with `FreshActor`, after the body and before the run changes, and never fall back to a remembered one.
- **A name proves nothing.** Apify returns the existing storage to everybody who creates its name. Record a named storage only under a `tenant.Claim`, after a lookup found the name absent, and only if the storage is not older than that lookup. In doubt answer 409.
- **Money is `int64` micro-USD.** No floats. A missing cost is unknown, not zero.
- **A key's limit is checked like the account's**, in the same transaction and under the same lock. Starts, restarts, child runs and the meter all go through `runs.keyLeft`. Continuing a run (`runs.Service.Reopen`, `Resurrect`) needs room in the key's, the monthly and the run's limit, and is refused before anything is sent or its sharing ends. Decide with the limits that `runs.lockBudget` read under the lock, never with those from the sign-in.
- **A run reserves what it can spend unseen.** `runs.reserved_micros` is at least `runs.Service.MinReserve` for the run's memory. `limit_micros` is the charge limit that Apify has, never above what the client asked for. Hold budgets with the first, and stop runs or share a limit with the second (`runs.chargeLimit`, which also reads old rows). `Begin`, `Reopen` and `Resurrect` also count open runs under the same lock (`runs.roomForRun`).
- **Child runs count as soon as they can be seen.** `runs.findChildren` looks for them with the run checks, once per `PollEvery` for all processes (`child_scan`), while runs are open or have just ended. Keep its upstream requests bounded. What an incomplete list shows still counts, but this look never proves absence: only `Reconcile` moves `reconcile_cursor` and gives up an uncertain start. Child runs share the limit of the run above them that has one (`runs.runLeft`). Adopt under `runs.lockAdoption`, then lock the paying account, and only then any runs.
- **A key's limit caps the bill.** `cost_micros` is always the actual cost. What the runs of a key cost above `max_spend_micros` goes into `excess` ledger entries. Only `setCost` writes them, in the transaction that changes the cost.
- **Each one-off token has its own account for data** and `pool_id` points to the organization's token account, which has the limits, the suspension and the bill. Use `account_id` for ownership and `store.Identity.PayerID` for money. Sums and locks of a budget cover the whole pool.
- **Spend nothing on a caller with nothing left.** `runs.Service.CheckRoom` comes before a start's input is read, and refuses shared results too. It takes no lock, so `Begin` still decides. New storages and writes to storages ask it too (`proxy.mayStore`), before their body is read and before sharing ends. Reads and deletions never do.
- **A cache key has a fixed cost.** Inputs above `cache.MaxInput` decoded run uncached, and `Handler.keying` bounds how many keys are computed at once. Never parse an input into generic values. When two inputs could mean different things, they get different keys. Change the version in `cache.Key` when equal inputs would get another key or different ones shared one.
- **Nobody raises a shared limit by the way.** The monthly limit changes only when an operator enters a new one.
- **Agents never approve.** Whatever an agent can learn, such as a request ID, a claim secret or the answer of any MCP tool, must not approve a request or show a person's organizations. That takes a `billing.Session`. Do not return its cookie or its code from a tool.
- **A link for everybody's payments stays in its browser.** A `service` or `ledger` link replaces what all accounts use, so `billing.FinishLink` needs the cookie of the browser that asked for it (`oauth_states.browser_hash`). Check it in the statement that uses the state up: a refused callback changes nothing. `transfer` links are sent to other people and have no cookie.
- **Strangers are counted by network.** Only `network.Finder` reads a client's address. Never read `RemoteAddr` or a forwarding header anywhere else. A header counts only from a peer in `TRUSTED_PROXIES`, and never reaches Apify.
- **A stranger never locks the operator out.** Wrong admin passwords slow down one network, or one known browser, never everybody. During a wait the right password gets the same answer as a wrong one.
- **Payers are chosen, not typed.** To choose one takes the live HCB session of a person who may spend its money now. `billing.Payer` asks HCB each time, and `billing.Connect` makes sure that a connection that can transfer remains. Background billing needs no session.
- **An organization pays for its own time only.** Costs can be corrected at any time, so an account with runs or transfers never changes its organization. Call `billing.Leave` or `billing.Join` under the account's lock before you change `hcb_org_id`, and `runs.Service.Attribute` after it. Each run keeps its organization in `runs.payer_org_id`, and `setCost` bills no other one. NULL means that nobody knows, so nothing is billed or credited until an operator answers. Never guess it: a missing transfer proves nothing. A transfer checks the organization again under the same lock.
- **Apify's MCP server gets no token.** Only the tools in `mcp.discoveryTools` go there. Anything that costs money or reads data goes through the `/v2` handler with the caller's key. Results follow the schemas in `internal/mcp/upstream`.
- **An app's message can fail.** MCP Apps check `hostCapabilities`, send content as an array of blocks, and keep the way to the token open until somebody has collected it.
- **Anybody can store a page.** Every `/v2` response goes out through `proxy.strictWriter`, which sets its headers when the response is sent. Setting them earlier is not enough: upstream headers and informational responses replace them.
- **Ledger entries are append-only.** Correct with a new entry.
- **Budget checks hold the account's row lock.** Refreshing HCB tokens holds the connection's row lock, because each refresh token works once.
- **Never store or log plaintext** run input, API keys or OAuth tokens. Hash inputs and API keys. Encrypt OAuth tokens before storing them. Add new secrets to `config.Config.Secrets`.
- **Never log a path.** It can hold storage IDs, names and record keys. Log `logx.Route`, which is the pattern that matched. `logx.Err` removes them from the URLs in errors.
- **Migrations only go forward.** Add `migrations/NNNN_name.up.sql`; never edit one that was released.
- Use invented names and `example.com` in tests and docs.
