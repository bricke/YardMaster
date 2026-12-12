# Architecture

YardMaster is a Go service with an embedded Svelte UI and an embedded Switchyard
WASM guest. YardMaster authenticates callers, owns deployment state and
credentials, makes provider HTTP calls, and records usage. The Switchyard SDK
runs the routing algorithms and translates model requests and responses.

## Request paths

```
Tool -> /v1 -> gateway authentication -> leased deployment
              -> Switchyard Route -> buffered judge callback, when required
                                  -> ordered answer candidates
              -> provider HTTP -> SDK response translation -> tool
              -> request and provider-attempt accounting
```

- `internal/httpapi` serves the UI and admin API and enforces roles. The gateway
  accepts a YardMaster API token or an identity from a configured trusted proxy.
- `internal/gateway` checks the endpoint and request size, derives caller-scoped
  session affinity, and converts errors to the client's API format.
- `internal/routing` decodes Chat Completions, Responses, and Messages through
  the SDK. The request's model names a YardMaster route. The route's model groups
  refer to YardMaster target aliases. The provider receives the target's real
  model ID and only the credential selected for that client.
- The WASM guest returns ordered candidates and prepared requests. A classifier
  can ask the host to consult a judge during routing. The host buffers those
  calls and runs the Jev adapter in-process when configured. The Playground
  runs the same routing decision and judge path.
- Buffered answers use the SDK response encoder. Streamed answers translate
  provider SSE with a translator per attempt. The gateway may retry or choose a
  fallback before writing to the client. Once it starts writing, the stream
  stays on that attempt.
- Token counting and compaction pick a compatible target from the route.
  Responses continuation fields receive a 400. Send full input on each request.
  The SDK preserves explicit cache settings through supported translations.
  The wizard's Auto route uses the default StageRouter configuration with
  handoff notes disabled. Its requests do not trigger the SDK's guidance-note
  cache placement.

## Deployments and credentials

The wizard draft is stored in the SQLite setting `deployment.model` and can
be saved independently of the applied deployment. Preview validates the submitted deployment
and builds temporary SDK routers. Apply builds a new set, resolves every named
credential, writes `config/deployment.json` under the data directory, and publishes
the set and credential snapshot together. The deployment history is stored under
`config/history`. Startup reads the applied JSON and exposes readiness through
`/health`. A missing deployment or required credential leaves routing unconfigured.
`/health` reports `not_configured`, and valid authenticated routing requests
receive HTTP 503 with code `not_configured`.

A request leases its router set and key snapshot. Apply retires the previous set
and its leases drain before its routers close. The request also drains admitted
SDK callbacks before releasing its lease. Requests that start after apply pick
up the new generation.

A wizard edit to a client's base URL, API format, or auth mode clears its
credential selection. For key auth, select an existing name or save a key and
select its name. An environment-provided key can be selected by name. The
destination edit changes the deployment only. Explicitly replacing a stored
key rotates it for every active client referencing that name. The secret store
gives environment values precedence and can encrypt UI-managed keys at rest.

## Usage and live metrics

A logical request has one row in `usage_requests`. Each provider dispatch,
including retries, has a sequence number in `usage_attempts`. A writer processes
requests asynchronously and stores their request and attempt rows in one
transaction. Provider outcomes and served attribution are distinct. Unknown
token quantities are null. Target prices produce known cost subtotals by
currency, and usage and cost completeness are tracked separately. Retention
rolls older details into monthly aggregates before deleting them. Judge dispatches
have purpose `judge`. The ledger sums their input and output as routing tokens
and includes their known costs in the parent request. Playground decisions use
the same judge path and record usage under `(playground)`. The upgrade clears
the old usage history while preserving accounts, settings, and prices.

The dashboard reads the ledger for historical usage and an in-process sampler
for recent activity. The Router page shows the applied generation's timestamp,
backend, and SDK build version.

## Identity and authentication

In builtin mode, browsers sign in with a password and receive an HTTP-only
session cookie. Users create `ym_` API tokens for model clients and send them
as a bearer token or `X-Api-Key`. The database stores hashes of sessions and API
tokens. The UI session cookie does not authorize the model gateway.

Trusted-proxy mode accepts user and role headers from a configured proxy. The
proxy authenticates to YardMaster with the shared secret or a trusted source
address. Admin endpoints require an admin role in either mode. The gateway
scopes any routing session ID to the authenticated caller.

## Code layout

`cmd/yardmaster` is the composition root. It loads settings, opens SQLite and
the credential store, starts the routing registry and ledger, and passes those
services into the HTTP server. It also owns listener lifecycle and shutdown.

| Package under `internal/` | Responsibility |
|---|---|
| `httpapi` | Embedded UI, browser sessions and role checks, admin and user APIs, and listener handlers |
| `gateway` | Authenticated `/v1` requests, client error formats, session affinity, and request accounting |
| `routing` | Router generations and leases, SDK translation, provider dispatch, retries, streaming, and deployment history |
| `deploy` | Deployment schema, field validation, and preview diffs |
| `jev` | TypeSafe capability-judge adapter |
| `usage` | Request and attempt ledger, pricing, retention, and queries |
| `metrics` | In-process request, provider, and routing counters |
| `auth` | Accounts, sessions, API tokens, proxy identity, and sign-in throttling |
| `secrets` | Managed keys, environment precedence, and encryption at rest |
| `store` | SQLite connection, transactional migrations, and named settings |
| `audit` | Security and admin event recording and retention |
| `settings` | Environment settings and data paths |
| `tlsca` | TLS certificates and the built-in certificate authority |
| `httpx` | HTTP request-body deadlines |
| `fsutil` | Atomic file replacement |

## Process and storage

| Location | Purpose |
|---|---|
| HTTP 8080 and HTTPS 8443 | UI, API, health, and gateway. Once HTTPS is active, plain HTTP serves setup and health |
| `yardmaster.db` | Accounts, hashed session and token records, wizard draft, usage, pricing, and audit |
| `config/deployment.json` and `config/history/` | Applied deployment and recent history |
| `secrets/` and `tls/` | Managed credentials and TLS certificates |

Paths are relative to `YARDMASTER_DATA`, which defaults to `/data`.
Environment settings are parsed in `internal/settings/settings.go`. For a fresh
development instance, start with an empty data directory.

## Build and test

`make switchyard` resolves Switchyard's main SHA, builds its WASM guest, and
places it in `third_party/switchyard/bindings/go/internal/wasm`. The root
`go.mod` uses a local `replace` directive for the Switchyard Go bindings. Set
`SHA` to reproduce a specific build. `make build` embeds the web app in the Go binary.
`yardmaster selftest` runs a passthrough route through the embedded guest.
CI resolves one Switchyard SHA per run and passes it to the Go and image jobs.
Run `go test -race ./...` from the repository root. Run
`npm ci && npm run build` from `web/` for the frontend check.
