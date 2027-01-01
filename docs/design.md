# proxie design

proxie is a standalone reverse proxy that caches responses of LLM APIs. It
sits between a caller application and an LLM provider. Identical requests are
answered from Redis instead of paying the provider again. The cache is on by
default and can be turned off with `PROXIE_CACHE_ENABLED=false`; proxie then
forwards every request and does not need Redis.

```
caller app ──▶ proxie ──▶ LLM provider (path prefix or custom upstream)
                 │
                 └──▶ Redis
```

## Scope

- A response cache: identical request, stored response. On by default; set
  `PROXIE_CACHE_ENABLED=false` to disable it. Provider-side prompt caching
  hints (for example Anthropic `cache_control`) are out of scope.
- Provider-agnostic forwarding: proxie does not rewrite bodies or add
  provider-specific headers. Callers may target a built-in host with
  `/v1/openai`, `/v1/anthropic` or `/v1/gemini`, or send every request to
  one custom upstream base URL set by env var.
- Standalone microservice. It is not a Gin middleware library.
- Redis is the cache store, and only when the cache is enabled. When audit
  is enabled, callers come from a dedicated Postgres database
  (`PROXIE_TENANT_STORE_URL`) that Ephor writes. Proxie only reads it.

## Request flow

1. The caller sends a request under `/v1/upstream/`, `/v1/openai/`,
   `/v1/anthropic/` or `/v1/gemini/` with a proxie key (`X-Proxie-Key`) and
   the provider key in the provider's normal header (`Authorization` or
   `x-api-key`).
2. proxie checks the proxie key and resolves the tenant and the upstream
   for that path. The proxie key header is removed before forwarding. The
   provider key is forwarded untouched.
3. When the cache is enabled, proxie builds the cache key and asks Redis.
   When it is disabled, the request is forwarded and nothing is read from
   or written to Redis.
4. Hit: the stored response is replayed.
5. Miss: the request is forwarded to the tenant's upstream, the response is
   passed back and a copy is stored.

## Proxying

- The caller supplies the endpoint path. proxie removes the path prefix and
  appends the rest to the resolved upstream base URL.

  Built-in provider prefixes are used only when the tenant has no custom
  upstream. A custom upstream is `PROXIE_UPSTREAM_URL_<TENANT>`, or
  `PROXIE_UPSTREAM_URL` when the tenant has no URL of its own. If either
  value is set, every prefix, including `/v1/openai`, goes to that URL.

  ```
  SDK base URL       http://proxie:8080/v1/openai
  SDK request        POST http://proxie:8080/v1/openai/v1/chat/completions
  forwarded to       POST https://api.openai.com/v1/chat/completions

  /v1/anthropic  →  https://api.anthropic.com
  /v1/gemini     →  https://generativelanguage.googleapis.com
  ```

  The original `/v1/upstream` prefix still works and needs a tenant or
  default upstream URL:

  ```
  SDK base URL       http://proxie:8080/v1/upstream
  SDK request        POST http://proxie:8080/v1/upstream/v1/messages
  tenant upstream    https://api.anthropic.com
  forwarded to       POST https://api.anthropic.com/v1/messages
  ```

  When a custom upstream is set, the prefix is still stripped, so Azure
  OpenAI or a local model can sit behind the same provider paths:

  ```
  SDK request        POST http://proxie:8080/v1/openai/v1/chat/completions
  tenant upstream    http://ollama:11434
  forwarded to       POST http://ollama:11434/v1/chat/completions
  ```

  The same tenant can call any endpoint of its provider (`/v1/messages`,
  `/v1/models`, ...) without config changes.
  Paths outside the prefixes get `404` (after the key check). The version
  comes first, so later routes of proxie's own API sit next to the proxy
  under `/v1` (and a `/v2` can follow).
- Upstream URLs are therefore base URLs (for example
  `https://api.anthropic.com`), not endpoints like `.../v1/messages`. A base
  URL may carry a path prefix (for example `https://gateway.example/anthropic`
  becomes `https://gateway.example/anthropic/v1/messages`). The caller's path
  is appended with a single `/` between them. The query is the upstream URL's query
  followed by the request's. The caller's percent-encoding is kept as sent
  (`a%2Fb` stays encoded).
- A path with a `.` or `..` segment (also with `;` parameters, like `..;`) or
  a backslash gets `400` and is not forwarded, so it cannot step out of the
  upstream base path.
- Headers are forwarded unchanged except: hop-by-hop headers (`Connection` and
  the headers it names, `Keep-Alive`, `Proxy-*`, `TE`, `Trailer`,
  `Transfer-Encoding`, `Upgrade`) are dropped in both directions, `Host` is
  the upstream host, and `Accept-Encoding` is `identity`. No
  `X-Forwarded-For` is added: the provider does not need the caller's IP.
- Redirects from the upstream are passed back, not followed. Each instance
  keeps up to 100 idle connections per upstream host.
- Request bodies up to `PROXIE_MAX_REQUEST_BYTES` are buffered (they feed the
  cache key). Larger bodies are streamed through unchanged and never cached.
- Errors: upstream timeout `504`, upstream unreachable `502`, both with a JSON
  `error` field. A caller that hangs up before the upstream answers gets
  nothing; the access log records `408`. If the upstream fails after the
  status was sent, the caller's connection is cut, so a truncated body never
  looks complete. Logs carry the tenant and path, never the upstream URL.
- `PROXIE_UPSTREAM_TIMEOUT` covers a non-streaming exchange, including reading
  the response body. A response with `Content-Type: text/event-stream` is a
  stream: `PROXIE_STREAM_FIRST_BYTE_TIMEOUT` bounds the wait for the first
  piece, from the start of the request, and `PROXIE_STREAM_IDLE_TIMEOUT`
  bounds the silence between pieces. A stream that keeps producing pieces is
  not cut by the non-streaming timeout. The status is unknown until the
  response headers arrive, so a non-stream may use the whole non-streaming
  timeout to produce them.

## Tenancy and auth

- Multi-tenant. Isolation is by key prefix inside the shared Redis.
- When audit is off, one env var per tenant: `PROXIE_API_KEY_<TENANT>=<key>`.
  The suffix is the tenant name, lowercased.
  - Suffix may only contain letters, digits, `-` and `_`.
  - A value may hold several comma-separated keys to allow key rotation.
  - Startup fails if no tenant exists or if two tenants share a key.
  - Keys are compared in constant time and are never logged.
- When audit is off, key lookup hashes every env key with SHA-256 into a
  map from hash to tenant at startup. A request hashes its `X-Proxie-Key`
  once and looks the hash up, so the cost does not grow with the number of
  keys and the raw key is never compared. A missing, unknown or repeated
  `X-Proxie-Key` gets `401`. Building the map also catches keys shared
  between tenants.
- When `PROXIE_AUDIT_ENABLED=true`, proxie ignores `PROXIE_API_KEY_<TENANT>`
  and reads callers from Postgres. `PROXIE_TENANT_STORE_URL` is required.
  Startup pings the database and fails if it is unreachable. An empty
  database is allowed; every caller then gets `401` until Ephor inserts
  rows. Each request hashes `X-Proxie-Key` and `SELECT`s that hash. A
  missing, unknown or revoked row gets `401`. A store timeout or outage
  gets `503` and does not fall back to a cached caller list. The lookup
  uses a 200ms budget. Proxie never `CREATE`s, `INSERT`s, `UPDATE`s or
  `DELETE`s in that database.
- Ephor owns the schema. Proxie expects a table or view it can `SELECT`
  with `organisation_id`, `caller_app_id`, `key_hash` (SHA-256 of the
  proxie key), optional `upstream_url`, and a `revoked` flag (or revoked
  rows omitted). Tests create this schema. Production migrations stay in
  Ephor. For local audit-mode testing, `docs/audit-seed.sql` fills the
  compose Postgres (`task seed-audit`). `PROXIE_AUDIT_ENABLED` stays
  `false` until it is set in `.env.proxie`.
- Every route on the proxy port needs a key, unknown paths included, so
  callers without a key learn nothing about the routes. `/healthz`,
  `/readyz`, `/metrics`, `/config` and `/tenants` live on the admin port.
  They need `X-Proxie-Admin-Token`, not a tenant key. Unknown paths there
  need the token too. The admin listener is read-only.
- `PROXIE_ADMIN_API_TOKEN` is that token. It is environment only, like
  tenant keys, and it sits above the tenants: one token authorizes every
  admin endpoint (config, the tenant list, metrics). It is not itself a
  tenant. Startup fails if it is missing or if it equals a tenant key. A
  request hashes it once and compares the hash, so the raw token is never
  compared and never logged.
- Environment keys are read from `PROXIE_API_KEY_<TENANT>` when audit is
  off. There is no flag and no global key: every caller authenticates as a
  tenant.
- Optional custom upstream per tenant: `PROXIE_UPSTREAM_URL_<TENANT>=<url>`,
  same suffix rules as the keys. Without it the tenant uses
  `PROXIE_UPSTREAM_URL` when that is set. Without either, provider prefixes
  use the built-in hosts and `/v1/upstream` has no destination.
  - Per tenant, not per key: a tenant is the unit of isolation and caching.
    A tenant that needs two custom upstreams is configured as two tenants.
  - Startup fails if `PROXIE_UPSTREAM_URL_<TENANT>` names a tenant that has
    no keys (typo guard). A missing upstream URL is allowed.
  - URLs must be absolute `http` or `https`. They are set by the operator, not
    by callers, so private addresses (for example a self-hosted model at
    `http://10.0.0.5`) are allowed.
- Environment tenants are read once at startup. Changing an environment
  tenant or its upstream URL still needs a restart. When audit is on, a
  new, rotated or revoked store caller takes effect on the next request.
- Known trade-off: tenants share the capacity of one instance, so a busy
  tenant can slow the others (noisy neighbor). Per-tenant rate limiting is not
  part of v1.

### Identity for audit events

A proxie key is the caller identity: it is checked as a hash and cannot be
chosen or overridden by the caller. There is no extra identity header.

The caller is resolved from the API key. proxie hashes `X-Proxie-Key` and
looks up the owner. There is no customer-id setting and no identity header.
A new caller is a new key (environment, or a row Ephor inserts), not a
change to the process environment.

| Event field | Audit off | Audit on |
| --- | --- | --- |
| `tenant_id` | the env tenant name | `organisation_id` |
| `agent_id` | the same env tenant name | `caller_app_id` |

`internal/auth` and the tenant directory resolve both from the key. The
request path does not: `/v1/upstream`, `/v1/openai`, `/v1/anthropic` and
`/v1/gemini` map to the same identity. A missing, unknown or revoked key
yields no identity, so an audit event cannot be attributed to another
agent.

When audit is off, several keys on one env tenant (rotation) still resolve
to the same tenant and agent. When audit is on, each store row is one
caller app.

When `PROXIE_AUDIT_ENABLED` is true, startup requires
`PROXIE_AUDIT_BACKEND_URL`, `PROXIE_AUDIT_BACKEND_API_TOKEN` and
`PROXIE_TENANT_STORE_URL` and a host key, and reports every missing or
invalid value together. The backend API token is environment only and is never
logged.

### Audit events

With audit on, every authenticated request produces exactly one `http_request`
event, also when it fails, the caller leaves or the connection is cut mid-way.
The middleware runs after the key check and emits in a `defer`.

- A request without a valid key (`401`), or one whose key could not be checked
  (`503`), has no tenant and produces no event. The access log still has it.
  An unknown path with a valid key is recorded as `404`.
- `status`, `bytes` and `cache` are what the caller got. A caller who left
  before the response, also during the upload, is recorded as `408`.
- `error_class` is empty, `timeout`, `canceled` (the caller left),
  `invalid_request` or `upstream_unreachable` (also a response that broke
  mid-way). An error status sent by the provider is not an error class.
- `tokens` holds `input`, `output`, `total`, `incomplete`, `reported` and
  `repeated`, see [Token counts](#token-counts). Spent tokens are the sum over
  all events, of both types, whose `repeated` is false.
- When every caller leaves a shared call before it finishes, the provider still
  answers and bills it. That spend is recorded in an extra event of type
  `upstream_call`, attributed to the caller who started the call. The requests
  themselves keep one `http_request` event each, with unknown counts.
- Audit fails open: an error in it is logged and never changes a response.

### Sending audit events

`internal/audit` queues events in a ring buffer and sends them to the audit
backend in signed batches. `Emit` never blocks a request.

- The Ed25519 host key comes from `PROXIE_AUDIT_HOST_KEY_FILE` (mode 0600),
  `PROXIE_AUDIT_HOST_KEY`, or the systemd credential `audit-host-key`, in
  that order. A systemd credential may be group readable, because systemd
  grants a service user access that way. The key is never logged.
- The public key is registered at startup. A failed registration is retried
  with backoff until the backend accepts the key, or accepts a batch or
  heartbeat signed with it. It is registered again when the backend answers
  `401` or `403`, or rejects both an event and a heartbeat.
- Sequence numbers count per tenant and agent and start at 1 in every epoch, a
  random id made at each start. Batches carry the range of each agent, and
  heartbeats the last number of each agent.
- Signatures are Ed25519 over `audit:<type>`, a zero byte and these fields, one
  per line. Batch: the hashes of `events`, `gaps` and `ranges`, then `epoch`,
  `ts_host`, `key_id`. Heartbeat: `binary_hash`, the hash of `last_seqs`, then
  `epoch`, `ts_host`, `key_id`. A hash is the hex SHA-256 of the list as
  canonical JSON: sorted keys, no whitespace, strings escaped as in RFC 8785.
  An empty list is `[]`. Test vectors are in
  `internal/audit/testdata/vectors-v0`.
- A full buffer drops events, counts them and records a gap (tenant, agent
  and sequence range). Gaps go out in requests of their own, up to 64 of one
  tenant each, and are kept until the backend accepts them, so a rejected gap
  affects neither events nor other tenants. Touching ranges are merged. Rejected
  gaps of an agent are merged into one, and an agent has at most 64 pending
  gaps; beyond that the oldest are merged. `dropped` is then smaller than the
  range, because delivered events lie in between.
- A failed send is retried with backoff (100ms up to 5s). If the backend
  rejects the content of a batch (`400`, `413` or `422`) once the key
  is known, proxie halves the batch until the event at fault is alone and
  records only that event as a gap. Later events and other tenants are not
  affected. `409` means the backend already has an event: it is found the same
  way and counts as sent. Redirects are not followed. They and `401`, `403` and
  `404` are retried, because an operator can correct them.
- Method, path and model are cut to 32, 2048 and 256 bytes.
- A signed heartbeat goes out every `PROXIE_AUDIT_HEARTBEAT_INTERVAL`, and one
  more for every `GET /readyz`.

## Cache key

`proxie_v1_<tenant>_<sha256>`

The hash covers:

- The tenant's upstream URL, so a changed upstream never serves entries
  stored from the previous one.
- HTTP method, path and query string.
- The canonicalized body: JSON with sorted object keys, no insignificant
  whitespace, numbers kept exactly as sent, array order preserved. Non-JSON
  bodies are hashed as raw bytes.
- An allow-list of headers that can change the response (for example
  `anthropic-version`, `anthropic-beta`, `content-type`), configurable.
- Optionally, body fields can be excluded through an ignore list (for example
  `user`, `metadata`). The list is empty by default: when in doubt, a field
  stays in the hash, which is the safe choice.

Not part of the key: auth headers, `user-agent`, tracing and request ID
headers. The `v1` allows invalidating all entries by bumping the version.

`stream: true` is part of the body, so streaming and non-streaming requests
never share an entry.

## Cache semantics

- The cache is on unless `PROXIE_CACHE_ENABLED=false`. With it off, every
  response carries `X-Proxie-Cache: BYPASS`, Redis is not contacted, and
  `PROXIE_REDIS_URL` is not required.
- Only `POST` requests with a 2xx response are cached. Errors are never cached.
- Everything cacheable is cached, including non-deterministic requests
  (temperature above 0). Callers opt out per request with
  `X-Proxie-Cache: bypass`.
- Every response carries `X-Proxie-Cache: HIT|MISS|BYPASS`.
- Default TTL is 1 hour. Redis expires entries on its own. Eviction is left to
  Redis (`maxmemory-policy allkeys-lru`). proxie does not change the Redis
  configuration itself (managed Redis often forbids `CONFIG SET`), so the
  operator sets `maxmemory` and the policy. There is no purge endpoint in v1.
- The upstream is asked for uncompressed responses (`Accept-Encoding:
  identity`) so stored bytes are readable by every caller.

## Failure behavior

- Redis down or slow after startup: fail open. The request is forwarded to
  the upstream uncached. Redis calls use a short timeout (200ms by default)
  and are not retried.
- Redis unreachable at startup, with the cache enabled: proxie exits. Caching
  is the default purpose, so a missing Redis is a failed start, not a warning.
  With the cache disabled, Redis is not contacted at startup.
- If proxie itself is down, the fallback to the upstream has to live in the
  caller or the infrastructure (client retry, load balancer). A service that is
  down cannot forward anything.

## Concurrency

- Request coalescing for non-streaming requests: concurrent
  identical requests on a cold cache trigger one upstream call, the others wait
  and share the result.
- The upstream call is independent of any single caller's connection, so the
  first caller leaving does not fail the waiting callers. The flight reads the
  response itself, so the result is cached even when no caller is left to
  read it. An event stream that no caller is left to take is closed.
- If the shared call fails, all waiting callers get that error. There is no
  automatic retry.
- Streaming requests are not coalesced. A request whose JSON body has a
  top-level `stream` value of true is forwarded on its own. A response of
  `Content-Type: text/event-stream` is not shared either: one caller keeps
  that live response, and any other waiter makes its own upstream call.
- Known limitation: coalescing is per process. With N replicas, identical
  simultaneous requests can reach the upstream up to N times. A Redis lock
  could fix this later.

## Streaming

- A stream is detected by the response `Content-Type: text/event-stream`.
- On a miss the pieces are passed to the caller immediately while a copy is
  kept. The copy is stored only after a clean end with a 2xx status.
- On a hit the stored pieces are replayed at once, without the original timing.
- Caller hangs up mid-stream: the upstream request is cancelled and nothing is
  cached. An opt-in env toggle to finish the stream anyway may come later.
- Upstream breaks mid-stream: nothing is cached, the error is passed on.
- Entries above the size limit are not stored. The stream continues unaffected.

## Token counts

`internal/usage` wraps the body of the response that goes back to the caller,
whether it comes from the provider or from the cache. A cache hit therefore
repeats the counts of the original response, although the provider was not
called. Bytes pass through unchanged and unbuffered. Only numbers are kept: at
most the usage object itself (64 KiB) is held while it is parsed.

- JSON: the top-level `usage` object. A `usage` key inside the content, such
  as a tool call argument, is ignored.
- Streams: `usage` of a `data:` line, at the top level or inside `message`
  (Anthropic `message_start`) or `response` (OpenAI Responses API). A later
  figure replaces an earlier one.
- Input tokens include Anthropic's `cache_creation_input_tokens` and
  `cache_read_input_tokens`. OpenAI already counts cached tokens in
  `prompt_tokens`, so they are not added to it.
- `Reported` is false when the response carried no counts, for example an
  OpenAI chat stream without `stream_options.include_usage`, or Gemini,
  which is not parsed yet. The counts are then 0 but unknown.
- `Incomplete` is true when the body was not read to a clean end: the caller
  left, the upstream broke, or no response arrived. It is also true when an
  Anthropic stream ends without its final counts, for example after an error
  event. A shared response is counted from proxie's own copy, so its counts are
  complete also when the caller leaves while receiving it.
- `Repeated` is true when the request did not spend the tokens itself: a cache
  hit, a shared response that another waiting caller already received, or a
  method other than POST, which reads a stored result such as a finished
  batch. Leave these out when adding up spent tokens.
- When every caller leaves a shared call before it finishes, no request
  receives its counts. With audit on they are recorded in an
  [event of their own](#audit-events).
- Known limitation: spend is missing for background or batch jobs, whose counts
  only appear in later GETs, for streams that are cut off, and for a shared call
  that proxie abandons by shutting down.

The handler leaves the result on the Gin context (`server.UsageFrom`).

## Timeouts and limits

| Setting | Default |
| --- | --- |
| Upstream, non-streaming, total | 120s |
| Upstream, streaming, time to first piece | 30s |
| Upstream, streaming, max silence between pieces | 30s |
| Redis operation | 200ms |
| Max request body | 10 MB (larger bodies are forwarded uncached) |

All values are configurable by env var.

## Configuration

Environment variables, wrapped in one config struct. Names below are the
proposal and may be adjusted while building.

Audit settings have their own [table](#audit-settings).

The config struct is also the flag set of the CLI (Kong struct tags): every
variable below except the per-tenant ones has a flag of the same name in
kebab case (`PROXIE_CACHE_TTL` is `--cache-ttl`, `PROXIE_LOG_FILE` is
`--log-file`). A flag wins over its variable, which wins over the default.
Tenant keys, per-tenant upstream URLs, `PROXIE_ADMIN_API_TOKEN`,
`PROXIE_AUDIT_BACKEND_API_TOKEN`, `PROXIE_AUDIT_HOST_KEY` and
`PROXIE_AUDIT_REGISTER_TOKEN` are env only: a secret on a command line would
show up in the process list.

| Variable | Meaning | Default |
| --- | --- | --- |
| `PROXIE_API_KEY_<TENANT>` | Proxie key(s) of a tenant. Ignored when audit is enabled | at least one required when audit is off |
| `PROXIE_UPSTREAM_URL_<TENANT>` | Custom upstream base URL (`http`/`https`) that overrides the built-in provider hosts for that tenant. The caller's path after the proxy prefix is appended (see [Proxying](#proxying)) | `PROXIE_UPSTREAM_URL` |
| `PROXIE_UPSTREAM_URL` | Default custom upstream for tenants without their own (same form). Optional: without it, `/v1/openai`, `/v1/anthropic` and `/v1/gemini` use the built-in hosts | empty |
| `PROXIE_CACHE_ENABLED` | Store complete responses in Redis. When `false`, proxie runs without Redis and every proxied response is `BYPASS` | `true` |
| `PROXIE_REDIS_URL` | Redis URL (`rediss://` for TLS). Ignored when the cache is disabled | required when the cache is enabled |
| `PROXIE_REDIS_PASSWORD` | Redis password. Ignored when the cache is disabled | empty |
| `PROXIE_CACHE_TTL` | Entry lifetime. Ignored when the cache is disabled | `1h` |
| `PROXIE_IGNORE_FIELDS` | Body fields excluded from the hash | empty |
| `PROXIE_KEY_HEADERS` | Header allow-list for the hash. Unset uses the default, set but empty means no headers | `content-type,anthropic-version,anthropic-beta` |
| `PROXIE_MAX_REQUEST_BYTES` | Max request body | `10485760` |
| `PROXIE_MAX_ENTRY_BYTES` | Max stored response. Ignored when the cache is disabled | `10485760` |
| `PROXIE_ADDR` | Proxy listen address | `:8080` |
| `PROXIE_ADMIN_API_TOKEN` | Admin listener token, sent as `X-Proxie-Admin-Token`. Not a tenant key: it authorizes every admin endpoint. Env only | required |
| `PROXIE_ADMIN_ADDR` | Admin listen address. Do not expose it publicly | `:9090` |
| `PROXIE_UPSTREAM_TIMEOUT` | Upstream, non-streaming, total | `120s` |
| `PROXIE_STREAM_FIRST_BYTE_TIMEOUT` | Upstream, streaming, time to first piece | `30s` |
| `PROXIE_STREAM_IDLE_TIMEOUT` | Upstream, streaming, max silence between pieces | `30s` |
| `PROXIE_REDIS_TIMEOUT` | Redis operation. Ignored when the cache is disabled | `200ms` |
| `PROXIE_SHUTDOWN_TIMEOUT` | Total time for in-flight requests, and pending audit events when audit is on, to finish on SIGINT/SIGTERM | `25s` |
| `PROXIE_LOG_LEVEL` | `debug`, `info`, `warn` or `error` | `info` |
| `PROXIE_LOG_FORMAT` | `json` or `text` | `json` |
| `PROXIE_LOG_FILE` | Optional log file, written in addition to stdout | empty |
| `PROXIE_LOG_FILE_MAX_MB` | Rotate the log file at this size | `100` |
| `PROXIE_LOG_FILE_MAX_BACKUPS` | Rotated log files to keep (`0` keeps all) | `5` |
| `PROXIE_LOG_FILE_MAX_AGE_DAYS` | Delete rotated log files older than this (`0` keeps them) | `14` |

### Audit settings

Everything audit mode needs. All of it is unused while `PROXIE_AUDIT_ENABLED`
is `false`. With audit on, set the backend URL, the backend API token, the tenant
store URL and one host key source; the rest has defaults. The backend URL is
where events are sent. The tenant store is where callers are looked up on
every request, so the two are separate.

| Variable | Meaning | Default |
| --- | --- | --- |
| `PROXIE_AUDIT_ENABLED` | Require the audit backend URL, its API token and tenant store URL. Callers then come from Postgres. Local `task run` leaves this off | `false` |
| `PROXIE_TENANT_STORE_URL` | Postgres URL of the read-only caller directory, including username and password (`postgres://user:password@host:5432/db`). URL-encode special characters in the password. Unused when audit is off | required when audit is enabled |
| `PROXIE_AUDIT_BACKEND_URL` | Audit backend base URL (`http`/`https`) | required when audit is enabled |
| `PROXIE_AUDIT_BACKEND_API_TOKEN` | Credential for the audit backend. Env only | required when audit is enabled |
| `PROXIE_AUDIT_HOST_KEY_FILE` | File with the Ed25519 host private key, mode 0600 | one host key source is required when audit is enabled |
| `PROXIE_AUDIT_HOST_KEY` | The host private key itself (hex, base64 or PEM). Env only. For platforms without secret files, such as Railway | empty |
| `PROXIE_AUDIT_REGISTER_TOKEN` | Optional one-time token for registering the host key. Env only | empty |
| `PROXIE_AUDIT_BUFFER_SIZE` | Ring buffer capacity in events | `1024` |
| `PROXIE_AUDIT_BATCH_SIZE` | Max events in one signed batch. Never more than the buffer size | `32` |
| `PROXIE_AUDIT_HEARTBEAT_INTERVAL` | Time between signed heartbeats | `15s` |

Startup fails and lists every missing or invalid variable at once. Only a
value that cannot be parsed at all (for example `PROXIE_CACHE_TTL=soon`) is
reported on its own first, by the flag parser. Errors never repeat URLs or
keys, which may hold secrets.

## CLI

One binary, built with [Kong](https://github.com/alecthomas/kong). Commands
share the code paths of the server, so they cannot drift from it.

| Command | Purpose |
| --- | --- |
| `proxie serve` | The proxy. The default when no command is given, so `proxie --addr :9000` works too |
| `proxie doctor` | Checks config, Redis when the cache is enabled (PING, latency, `maxmemory-policy`), each upstream (DNS, TLS, HTTP) and the log file. The Redis checks are skipped when `PROXIE_CACHE_ENABLED=false`. With audit on it also checks the tenant store and sends the audit backend a signed heartbeat, which proves the URL, the API token and the host key. It never registers the host key, so a new key fails until `serve` has run once. That heartbeat has an epoch of its own that no events follow. The upstream request carries no provider key (proxie holds none), so 401/403 is the expected answer and is reported as "reachable, auth required"; it proves reachability, not that a key works. `pass`, `warn` or `fail` per check, table or `--json`, exit code 1 when a check fails |
| `proxie config` | The resolved config with secrets masked (`Config.LogValue`), text or `--json` |
| `proxie version` | Version and commit, set via ldflags at build time |

No command prints prompts, bodies or keys.

## Shutdown

On SIGINT or SIGTERM proxie stops accepting connections on the proxy and
admin listeners and gives in-flight requests up to `PROXIE_SHUTDOWN_TIMEOUT`
to finish, then closes the rest. The default of 25s fits inside the 30s
grace period of Kubernetes and ECS. With audit on, the last fifth of that
time is reserved for sending pending audit events, plus whatever the requests
did not use, so requests get 20s of the default. A second signal stops the
process at once. One listener dying stops the other as well.

## Observability

- Structured logging with `log/slog`, JSON by default. JSON lines carry the
  text as `message` and the level in lower case, as Railway expects. Prompts, bodies,
  headers, query strings and keys are never logged. The access log records
  method, path, status, latency and size.
- Logs always go to stdout (containers, `awslogs`, `kubectl logs`). With
  `PROXIE_LOG_FILE` set they also go to a file that proxie rotates by size
  itself, for VMs where an agent (for example the CloudWatch agent) tails it.
  Rotation renames the file, which tailing agents handle reliably.
- The admin listener (`PROXIE_ADMIN_ADDR`, default `:9090`) is a second
  port, never the proxy port. The listener is read-only.
  Every request, including an unknown path, needs `X-Proxie-Admin-Token`
  (`PROXIE_ADMIN_API_TOKEN`). A tenant key does not work there, and the
  admin token does not work on the proxy port. The header is removed
  before the handler runs and is never logged or returned. Do not publish
  the port: bind it to localhost or a private interface and scrape it from
  inside the network. The local compose file does not map the port. Its
  engine uses the same access log and recovery middleware as the proxy.
  Nothing it returns or logs contains keys, key hashes, passwords, prompts,
  bodies or query strings. The same paths on the proxy port are ordinary
  routes and still require a tenant key.

| Endpoint | Response |
| --- | --- |
| `GET /healthz` | Liveness. `200` `{"status":"ok"}` while the process serves requests. No dependency checks, so a Redis outage does not fail the probe and restart proxie. |
| `GET /readyz` | Readiness. Always `200`, for example `{"status":"ok","redis":"up","audit":"disabled"}`. `status` is `degraded` when `redis` is `down` or `audit` is `degraded`, else `ok`. `redis` is `up`, `down`, or `disabled` when the cache is off; only with the cache on is Redis pinged, within `PROXIE_REDIS_TIMEOUT`. `audit` is `disabled` when audit is off. Otherwise proxie sends the audit backend a signed heartbeat, which may take up to 500ms: `up` means the backend is reachable and accepts the API token and the host key, `degraded` that it did not accept the heartbeat in time, or that events or gaps still cannot be delivered, also a gap the backend rejects for good. While the emitter is busy with another request for more than 250ms, the last known state is reported, or `degraded` if the backend never accepted a heartbeat. proxie fails open, so an outage of Redis or of the audit backend must not take every replica out of the load balancer. A failed check is logged as a warning without the error text, which can repeat the Redis or backend URL. |
| `GET /metrics` | Prometheus text, scrapable by Grafana or CloudWatch. Counters `proxie_cache_hits_total`, `proxie_cache_misses_total`, `proxie_cache_bypasses_total` and `proxie_errors_total`, plus histogram `proxie_request_duration_seconds`, each with a `tenant` label. When the cache is disabled, every proxied request counts as a bypass. `proxie_errors_total` counts requests proxie failed itself (it could not read, forward or write the response), not an upstream HTTP status that was forwarded. With audit on also the series in [Audit metrics](#audit-metrics). Go runtime and process metrics are on the same scrape. Many tenants inflate the `tenant` label. |
| `GET /config` | The resolved config as JSON, secrets masked. The same document as `proxie config --json` (`Config.WriteMaskedJSON`, built from `Config.LogValue`). |
| `GET /tenants` | One object per caller, sorted by name: `name`, `keys` (the count) and `upstream_url` (password and query removed via `config.RedactURL`). Audit off lists env tenants. Audit on lists current store callers (`name` is `caller_app_id`). Never the keys or their hashes. |

Admin write endpoints (tenant create/rotate/revoke, cache purge, config
reload, log level) are out of scope. Tenant writes belong to Ephor.

### Audit metrics

Present only when audit is on, and read from the emitter at scrape time.

| Series | Type | Meaning |
| --- | --- | --- |
| `proxie_audit_queue_length{tenant}` | gauge | Events waiting to be sent |
| `proxie_audit_events_sent_total{tenant}` | counter | Events the backend accepted |
| `proxie_audit_events_dropped_total{tenant}` | counter | Events lost because the queue was full or the backend rejected them |
| `proxie_audit_errors_total` | counter | Failed attempts to reach the backend, including retries |
| `proxie_audit_last_heartbeat_timestamp_seconds` | gauge | Unix time of the last accepted heartbeat, `0` if there was none |

`tenant` is the `tenant_id`; its series appear with its first event. Errors and
heartbeats have no `tenant` label: one request can carry events of several
tenants, and a heartbeat is about the whole process. An alert on
`time() - proxie_audit_last_heartbeat_timestamp_seconds` also fires when the
backend was never reached.

## Package layout

```
cmd/proxie/        main.go, signal handling, hands off to internal/cli
internal/cli/      Kong root command and the serve, doctor, config, version commands
internal/doctor/   doctor checks and their table/JSON output
internal/server/   engine setup (server.go), routes (routes.go), handlers (handlers.go),
                   admin handlers (admin.go), middleware (middleware.go), metrics (metrics.go),
                   serve and shutdown (run.go)
internal/config/   config struct (env vars and flags), validation, tenants
internal/logging/  slog setup, stdout plus optional rotated file
internal/keygen/   canonicalization and cache key building
internal/cache/    Cache interface and Redis implementation, hit/miss flow, coalescing
internal/proxy/    reverse proxy to the tenant's upstream
internal/usage/    token and byte counts of a response, without its content
internal/auth/     proxie key check, admin token check, tenant lookup and
                   identity mapping (`tenant_id`, `agent_id`)
internal/audit/    audit events, ring buffer, signed batches and heartbeats
internal/tenants/  read-only Postgres caller store and the env or store directory
```

Handlers are the starting point of business logic. `server.go` only builds the
engine and `routes.go` only maps endpoints to handlers. Each source file has
exactly one `_test.go` next to it.

## Delivery

- Multi-stage Dockerfile. Docker Compose (`compose.yaml`) runs tests, lint and a
  local proxie with Redis, Postgres and Ollama, so development needs only Docker and Task.
  Audit stays off by default. `docs/audit-seed.sql` fills the local Postgres
  for audit-mode testing (`task seed-audit`).
  Ollama is
  the local stand-in for a hosted provider: it is not published on
  the host, and callers reach it only through proxie (`/v1/upstream/...`), the
  same path they would use for Anthropic or OpenAI. The pulled model is
  `smollm2:135m`. A hosted provider is still just a different upstream URL.
- Local settings live in two gitignored env files, each with a committed
  example: `.env.proxie` (proxie's own settings, loaded into the proxie
  container) and `.env.test` (values for `task request`, including a provider
  key, loaded only by the curl test container). Keeping them apart means the
  local proxie never holds a provider key, matching production, where callers
  send their own. Both are excluded from the Docker build context.
- GitHub Actions: tests on pull requests. Pushing a version tag created from
  `main` starts the release workflow: the image is built and pushed to the
  GitHub container registry (ghcr.io), and the same tag is created on `main`
  in the deployments repository. The GitHub release is written by hand.
- Work happens on branches and pull requests.

## Milestones

Each milestone is one small PR with its own tests. A checked box means the
milestone is done in the pull request that is linked or currently open.

- [x] 0. Scaffold: Go module, Gin hello world server, design doc (PR #1)
- [x] 1. Config, structured logging, graceful shutdown
- [x] 2. `Cache` interface and Redis implementation (timeouts, fail open)
- [x] 3. Keygen: canonicalization, key building, header allow-list, ignore list
- [x] 4. Auth: key check and tenant lookup (loading of `PROXIE_API_KEY_<TENANT>`
  and `PROXIE_UPSTREAM_URL_<TENANT>` is done in config)
- [x] 5. Proxy core: reverse proxy, non-streaming, timeouts, body limit
- [x] 6. Cache layer: hit/miss, TTL, `X-Proxie-Cache`, bypass, 2xx only
- [x] 7. Coalescing for non-streaming requests
- [x] 8. Admin listener: `/healthz`, `/readyz`, `/metrics`, `/config`, `/tenants`
- [x] 9. Streaming: tee, store after clean end, replay, hang-up handling
- [x] 10. Dockerfile and CI/CD (may move earlier, right after milestone 1)

## Open items

- Per-tenant rate limiting (noisy neighbor).
- Redis lock to coalesce across replicas.
- Opt-in to finish abandoned streams.
- Admin write endpoints (cache purge, runtime config reload, log level)
  and an audit log of those calls.
