# Working on this repository

`make test` and `make lint` must pass. Write the failing test first. Tests use real Postgres and the fakes in `internal/fakeapify` and `internal/fakehcb`; they never call the real services.

## Map

| Package | Job |
|---|---|
| `proxy` | The `/v2` API: authentication, routing, sync endpoints, responses |
| `policy` | Allowlist of upstream operations |
| `tenant` | Who owns which run and storage |
| `runs` | Starting runs, reservations, settlement, reconciliation with Apify |
| `cache` | Cache keys and lookups |
| `billing` | HCB connections and transfers |
| `grace` | Work that outlives its caller, and its end at shutdown |
| `admin`, `app` | Operator site, wiring and background jobs |

## Rules

- **Record before you send.** A start or transfer is committed to the database before the request goes out.
- **A lost answer is not a failure.** Treat DNS and dial failures and 4xx responses other than 408 as refusals. HCB redirects also stop the transfer and require attention. A timeout, 5xx or unreadable success leaves a run `uncertain` or a transfer `unknown`. Never send it again without evidence.
- **Absence needs a complete list.** Check counts, IDs and pages before you conclude that something is missing. A total that shrinks between pages makes the list incomplete.
- **A mismatch outlives failed lookups.** `hcb_transfers.mismatch` holds a transfer until a verified match or an operator clears it. Absence never does. An incomplete answer is never credited, but what it does say still counts as a mismatch.
- **Detached work goes through `grace`**, so that stopping stays within its limit. Record outcomes with `grace.Record`.
- **Changing a run ends its sharing.** Call `runs.Service.Invalidate` or `InvalidateStorage` before forwarding a change. Reopening and resurrecting a run already do this in their transactions.
- **Ownership comes from the database.** When it cannot answer, deny. New upstream operations are denied until `policy` lists them.
- **Money is `int64` micro-USD.** No floats. A missing cost is unknown, not zero.
- **Ledger entries are append-only.** Correct with a new entry.
- **Budget checks hold the account's row lock.** Refreshing HCB tokens holds the connection's row lock, because each refresh token works once.
- **Never store or log plaintext** run input, API keys or OAuth tokens. Hash inputs and API keys. Encrypt OAuth tokens before storing them. Add new secrets to `config.Config.Secrets`.
- **Migrations only go forward.** Add `migrations/NNNN_name.up.sql`; never edit one that was released.
- Use invented names and `example.com` in tests and docs.
