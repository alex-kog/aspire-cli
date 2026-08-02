# aspire

A read-only CLI **and** MCP server for the [Aspire](https://aspireapp.com) banking API,
in a single Go binary with no third-party dependencies.

- `aspire <command>` — query accounts, balances and transactions from the terminal
- `aspire mcp` — expose the same data to an MCP host such as Claude Code or Claude Desktop

> **Unofficial.** This is an independent, community-maintained client. It is not
> affiliated with, endorsed by, or supported by Aspire. "Aspire" is used only to
> identify the API it talks to. Use it at your own risk against your own account,
> and read [SECURITY.md](SECURITY.md) before pointing it at production.

## Why read-only

The binary implements only `GET` endpoints. There is deliberately no
`POST /transfer/create`, no bulk transfer, and no card freeze/cancel, so neither a
mistyped command nor an LLM driving the MCP server can move money or change state.

## Install

```bash
go install github.com/alex-kog/aspire-cli@latest
```

That installs a binary named `aspire-cli`. To build from a clone instead, naming
the binary `aspire`:

```bash
git clone https://github.com/alex-kog/aspire-cli
cd aspire-cli
go build -o "$(go env GOPATH)/bin/aspire" ./...
```

Requires Go 1.26.2 or newer — earlier 1.26 patch releases carry known standard
library vulnerabilities.

## Credentials

Create `~/.config/aspire/config.env` (mode 0600):

```
ASPIRE_CLIENT_ID=your_client_id
ASPIRE_CLIENT_SECRET=your_client_secret
ASPIRE_ENV=prod
```

Resolution order — the first source to define a key wins:

1. Real environment variables (`ASPIRE_CLIENT_ID`, `ASPIRE_CLIENT_SECRET`, `ASPIRE_ENV`)
2. `$ASPIRE_ENV_FILE`
3. `./.aspire.env`
4. `~/.config/aspire/config.env`
5. `~/.aspire.env`

`--env prod|sandbox` overrides the environment per invocation. Prod and sandbox are
separate tenants with **separate credentials and separate IP whitelists** — a prod key
returns `401 invalid_client` against sandbox.

Tokens are cached under `~/Library/Caches/aspire-cli/` (mode 0600) and reused until
shortly before `expires_in` lapses, so repeated commands trigger one login, not one per call.

## CLI usage

```bash
aspire accounts                     # balances for every account
aspire accounts --details           # plus funding rails (SWIFT/local, bank, IBAN)
aspire balance <account-id>         # one account
aspire transactions --since 30d     # relative dates: 30d, 6m, 2y
aspire transactions --since 2025-01-01 --type debit --channel card
aspire counterparty acme --since 2y             # totals by year/currency
aspire counterparty "acme consulting" --detail  # plus every matching row
aspire token                        # token status and cache location
aspire cards | aspire users | aspire reporting-fields
aspire transfer-status <id> | aspire bulk-status <id> | aspire fxquote <id>
```

Add `--json` to any command for raw JSON.

`counterparty` matches on a case-insensitive substring of the counterparty name. If
nothing matches it suggests near-misses by edit distance, so `umberella` still
finds `Umbrella Corporation`.

## MCP server

Claude Code:

```bash
claude mcp add --scope user aspire -- /full/path/to/aspire mcp --env prod
```

Claude Desktop — add to
`~/Library/Application Support/Claude/claude_desktop_config.json` (macOS) or
`%APPDATA%\Claude\claude_desktop_config.json` (Windows), then fully quit and
reopen the app:

```json
{
  "mcpServers": {
    "aspire": {
      "command": "/full/path/to/aspire",
      "args": ["mcp", "--env", "prod"]
    }
  }
}
```

Use an absolute path: MCP hosts spawn the server without your shell, so `PATH`
and shell exports are not available to it.

If you would rather not keep a credentials file, supply the credentials through
the host's `env` block instead — real environment variables take precedence over
every config file:

```json
"aspire": {
  "command": "/full/path/to/aspire",
  "args": ["mcp", "--env", "prod"],
  "env": {
    "ASPIRE_CLIENT_ID": "...",
    "ASPIRE_CLIENT_SECRET": "..."
  }
}
```

Credentials are deliberately **never** accepted as tool arguments. That would
route the secret through the model's context, where it would reach the inference
provider and persist in conversation transcripts.

Eleven tools are exposed: `aspire_accounts`, `aspire_balance`, `aspire_transactions`,
`aspire_counterparty_summary`, `aspire_cards`, `aspire_card`, `aspire_users`,
`aspire_reporting_fields`, `aspire_transfer_status`, `aspire_bulk_transfer_status`,
`aspire_fx_quote`.

Then just ask: *"what's my USD balance?"*, *"how much did we pay Acme in 2025?"*,
*"show me card spend last month"*.

**Privacy:** tool results — including counterparty names and amounts — are sent to
whichever model provider your MCP host uses, and may be retained in conversation
history.

## Notes on the API

- **Amounts are in the currency's minor unit** (cents). Negative means debit. The
  formatter knows which currencies have no minor unit (JPY, IDR, KRW, …).
- **`GET /transactions` requires `start_date`** or it returns `422 invalid_data`.
  Pagination is followed automatically via `next_page_url`, throttled to stay under
  Aspire's ~100 rpm read limit.
- **`/accounts` already includes balances**, so `aspire balance` with no argument makes
  one call rather than N+1.
- **Scopes are per-key.** `cards` and `users` return `403` unless those scopes were
  selected when the key was created.
- **`expires_in` varies** (900s and 1800s have both been observed) — the client reads it
  rather than assuming.

## Security

- **No secrets in the repo.** Credentials live in `~/.config/aspire/config.env`
  (0600) or the environment; `.gitignore` blocks `*.env`, `*.pem`, `*.key` and
  cached tokens so they cannot be staged by accident.
- **Dotenv files may only define `ASPIRE_CLIENT_ID`, `ASPIRE_CLIENT_SECRET` and
  `ASPIRE_ENV`.** `./.aspire.env` is read from the working directory, so without
  this allowlist a file checked into an untrusted repository could set
  `HTTPS_PROXY` and `SSL_CERT_FILE` and man-in-the-middle the login request.
  Everything else in such a file is ignored.
- **The bearer token is only ever sent to the configured API host over HTTPS.**
  Pagination follows a server-supplied `next_page_url`, which is validated
  against the base URL's origin first; redirects off that host are refused.
- **Cached tokens are written atomically at 0600**, tightening permissions even
  if an older, looser cache file is already present.
- The tool warns on stderr if a credentials file is group- or world-readable.
- `aspire token --show` prints the bearer token; it is opt-in and never logged
  otherwise.

Run `go test ./...` — the security tests assert each of these properties and
fail if the protection is removed.

## Tests

```bash
go test ./...
```

Covers money formatting across minor-unit conventions, rune-safe truncation, relative
date parsing, counterparty aggregation, and fuzzy name suggestion, plus security
regression tests for the properties listed above.

All test fixtures are fictional. No real account data belongs in this repository.

## Contributing

Issues and pull requests are welcome. Two rules that will not be relaxed:

1. **No write endpoints.** The read-only guarantee is the reason this is safe to
   hand to an LLM. A PR adding transfer creation will be declined.
2. **No credentials as tool arguments or CLI flags.** See [SECURITY.md](SECURITY.md).

Please run `gofmt -l .`, `go vet ./...` and `go test ./...` before opening a PR,
and never include real account identifiers, balances or counterparty names in
tests, fixtures or issue reports.

## License

[MIT](LICENSE) © 2026 Alex Kogan
