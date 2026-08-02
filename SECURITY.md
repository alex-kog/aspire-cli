# Security Policy

## Reporting a vulnerability

Please report security issues privately using GitHub's
[private vulnerability reporting](https://docs.github.com/en/code-security/security-advisories/guidance-on-reporting-and-writing-information-about-vulnerabilities/privately-reporting-a-security-vulnerability)
on this repository, rather than opening a public issue.

This is an unofficial, community-maintained client. **Vulnerabilities in the
Aspire API itself are not in scope here** — report those directly to Aspire
through your account manager or their published security contact.

## Threat model

This tool holds credentials that read a live bank account. The design
assumptions are:

- **The tool is read-only.** Only `GET` endpoints are implemented. There is no
  transfer creation, bulk transfer, or card mutation, so a compromised prompt,
  a mistyped command, or a confused LLM cannot move money.
- **The model is untrusted with credentials.** When run as an MCP server, an
  LLM chooses which tools to call, but credentials never pass through the model:
  they are read from the environment or a local file, never accepted as tool
  arguments. Do not modify the tools to take a client secret as a parameter.
- **API responses are untrusted input.** `next_page_url` is server-supplied and
  is validated against the configured host before the bearer token is attached
  to a request for it.
- **The working directory is untrusted.** `./.aspire.env` is read from the CWD,
  so dotenv files may only set `ASPIRE_CLIENT_ID`, `ASPIRE_CLIENT_SECRET` and
  `ASPIRE_ENV`. Any other key is ignored, which prevents a planted file from
  setting `HTTPS_PROXY` or `SSL_CERT_FILE` and intercepting the login call.

## Handling your credentials

- Store them in `~/.config/aspire/config.env` at mode `0600`, or inject them via
  your MCP host's `env` block. The tool warns if a credentials file is readable
  by group or other.
- Never pass a secret as a command-line flag — arguments are visible to every
  user on the machine via `ps`.
- Cached tokens live in your user cache directory at mode `0600`. Delete them
  with `aspire token --refresh`.
- Aspire keys are scoped at creation time. Create a key with **read scopes only**
  (`Accounts:Read`, `Transactions:Read`) for use with this tool. Even though the
  client implements no write calls, a read-only key means a stolen credential
  cannot be replayed against write endpoints by other software.
- Aspire firewalls the API to whitelisted IPs, which is a meaningful second
  factor. Keep that whitelist tight.

## Privacy note for MCP users

When this runs as an MCP server, the account, balance and transaction data
returned by the tools is sent to whichever model provider your MCP host is
configured to use, and may be retained in conversation history. That includes
counterparty names and amounts. Consider this before pointing it at a
production account.

## Reporting output

Error messages can include Aspire request IDs and account identifiers. Redact
those before pasting terminal output into a public issue.
