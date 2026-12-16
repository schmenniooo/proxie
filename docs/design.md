# proxie design

proxie is a standalone reverse proxy that caches responses of LLM APIs. It
sits between a caller application and an LLM provider. Identical requests are
answered from Redis instead of paying the provider again.

```
caller app ──▶ proxie ──▶ LLM provider (any, set per tenant by env var)
                 │
                 └──▶ Redis
```

## Scope

- A response cache: identical request, stored response. Provider-side prompt
  caching hints (for example Anthropic `cache_control`) are out of scope.
- Provider-agnostic. Each tenant forwards to one upstream base URL set by env
  var, with a deployment-wide default. There is no provider-specific code.
- Standalone microservice. It is not a Gin middleware library.
- Redis is the only store.

## Request flow

1. The caller sends a request under `/v1/upstream/` with a proxie key
   (`X-Proxie-Key`) and the
   provider key in the provider's normal header (`Authorization` or
   `x-api-key`).
2. proxie checks the proxie key and resolves the tenant and its upstream URL.
   The proxie key header is removed before forwarding. The provider key is
   forwarded untouched.
3. proxie builds the cache key and asks Redis.
4. Hit: the stored response is replayed.
5. Miss: the request is forwarded to the tenant's upstream, the response is
   passed back and a copy is stored.

## Proxying

- The caller supplies the endpoint path, the operator only the host. Callers
  point their SDK base URL at `http://<proxie>/v1/upstream`; the SDK appends
  its endpoint as usual. proxie removes the `/v1/upstream` prefix and appends
  the rest to the tenant's upstream base URL:

  ```
  SDK base URL       http://proxie:8080/v1/upstream
  SDK request        POST http://proxie:8080/v1/upstream/v1/messages
  tenant upstream    https://api.anthropic.com
  forwarded to       POST https://api.anthropic.com/v1/messages
  ```

  The same tenant can call any endpoint of its provider (`/v1/messages`,
  `/v1/models`, ...) without config changes. Paths outside the prefix get
  `404` (after the key check). The version comes first, so later routes of
  proxie's own API sit next to the proxy under `/v1` (and a `/v2` can follow).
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
- One env var per tenant: `PROXIE_API_KEY_<TENANT>=<key>`. The suffix is the
  tenant name, lowercased.
  - Suffix may only contain letters, digits, `-` and `_`.
  - A value may hold several comma-separated keys to allow key rotation.
  - Startup fails if no tenant exists or if two tenants share a key.
  - Keys are compared in constant time and are never logged.
- Key lookup: at startup every key is hashed with SHA-256 into a map from
  hash to tenant. A request hashes its `X-Proxie-Key` once and looks the hash
  up, so the cost does not grow with the number of keys and the raw key is
  never compared. A missing, unknown or repeated `X-Proxie-Key` gets `401`.
  Building the map also catches keys shared between tenants.
- Every route on the proxy port needs a key, unknown paths included, so
  callers without a key learn nothing about the routes. `/healthz` lives on
  the admin port and stays open.
- Keys are only ever read from the environment. There is no flag and no
  global key: every caller authenticates as a tenant.
- One upstream URL per tenant: `PROXIE_UPSTREAM_URL_<TENANT>=<url>`, same
  suffix rules as the keys. Without it the tenant uses `PROXIE_UPSTREAM_URL`.
  - Per tenant, not per key: a tenant is the unit of isolation and caching.
    A tenant that needs two upstreams is configured as two tenants.
  - Startup fails if a tenant ends up without an upstream URL, or if
    `PROXIE_UPSTREAM_URL_<TENANT>` names a tenant that has no keys (typo
    guard).
  - URLs must be absolute `http` or `https`. They are set by the operator, not
    by callers, so private addresses (for example a self-hosted model at
    `http://10.0.0.5`) are allowed.
- The tenant list is read once at startup. Adding a tenant or changing its
  upstream URL needs a restart.
- Known trade-off: tenants share the capacity of one instance, so a busy
  tenant can slow the others (noisy neighbor). Per-tenant rate limiting is not
  part of v1.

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

- Redis down or slow: fail open. The request is forwarded to the upstream
  uncached. Redis calls use a short timeout (200ms by default) and are not
  retried. An unreachable Redis at startup is logged as a warning; proxie
  starts anyway and connects once Redis is back.
- If proxie itself is down, the fallback to the upstream has to live in the
  caller or the infrastructure (client retry, load balancer). A service that is
  down cannot forward anything.

## Concurrency

- Request coalescing (singleflight) for non-streaming requests: concurrent
  identical requests on a cold cache trigger one upstream call, the others wait
  and share the result.
- The upstream call is independent of any single caller's connection, so the
  first caller leaving does not fail the waiting callers. The result is cached.
- If the shared call fails, all waiting callers get that error. There is no
  automatic retry.
- Streaming requests are not coalesced.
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

The config struct is also the flag set of the CLI (Kong struct tags): every
variable below except the per-tenant ones has a flag of the same name in
kebab case (`PROXIE_CACHE_TTL` is `--cache-ttl`, `PROXIE_LOG_FILE` is
`--log-file`). A flag wins over its variable, which wins over the default.
Tenant keys and per-tenant upstream URLs are env only: their names carry the
tenant, and keys on a command line would show up in the process list.

| Variable | Meaning | Default |
| --- | --- | --- |
| `PROXIE_API_KEY_<TENANT>` | Proxie key(s) of a tenant | at least one required |
| `PROXIE_UPSTREAM_URL_<TENANT>` | Base URL the tenant's requests are forwarded to (`http`/`https`), for example `https://api.anthropic.com`, not an endpoint like `.../v1/messages`. The caller's path after `/v1/upstream` is appended (see [Proxying](#proxying)) | `PROXIE_UPSTREAM_URL` |
| `PROXIE_UPSTREAM_URL` | Default upstream base URL for tenants without their own (same form) | required unless every tenant has one |
| `PROXIE_REDIS_URL` | Redis URL (`rediss://` for TLS) | required |
| `PROXIE_REDIS_PASSWORD` | Redis password | empty |
| `PROXIE_CACHE_TTL` | Entry lifetime | `1h` |
| `PROXIE_IGNORE_FIELDS` | Body fields excluded from the hash | empty |
| `PROXIE_KEY_HEADERS` | Header allow-list for the hash. Unset uses the default, set but empty means no headers | `content-type,anthropic-version,anthropic-beta` |
| `PROXIE_MAX_REQUEST_BYTES` | Max request body | `10485760` |
| `PROXIE_MAX_ENTRY_BYTES` | Max stored response | `10485760` |
| `PROXIE_ADDR` | Proxy listen address | `:8080` |
| `PROXIE_ADMIN_ADDR` | Admin listen address (`/healthz`, `/metrics`) | `:9090` |
| `PROXIE_UPSTREAM_TIMEOUT` | Upstream, non-streaming, total | `120s` |
| `PROXIE_STREAM_FIRST_BYTE_TIMEOUT` | Upstream, streaming, time to first piece | `30s` |
| `PROXIE_STREAM_IDLE_TIMEOUT` | Upstream, streaming, max silence between pieces | `30s` |
| `PROXIE_REDIS_TIMEOUT` | Redis operation | `200ms` |
| `PROXIE_SHUTDOWN_TIMEOUT` | Time in-flight requests get to finish on SIGINT/SIGTERM | `25s` |
| `PROXIE_LOG_LEVEL` | `debug`, `info`, `warn` or `error` | `info` |
| `PROXIE_LOG_FORMAT` | `json` or `text` | `json` |
| `PROXIE_LOG_FILE` | Optional log file, written in addition to stdout | empty |
| `PROXIE_LOG_FILE_MAX_MB` | Rotate the log file at this size | `100` |
| `PROXIE_LOG_FILE_MAX_BACKUPS` | Rotated log files to keep (`0` keeps all) | `5` |
| `PROXIE_LOG_FILE_MAX_AGE_DAYS` | Delete rotated log files older than this (`0` keeps them) | `14` |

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
| `proxie doctor` | Checks config, Redis (PING, latency, `maxmemory-policy`), each upstream (DNS, TLS, HTTP) and the log file. The upstream request carries no provider key (proxie holds none), so 401/403 is the expected answer and is reported as "reachable, auth required"; it proves reachability, not that a key works. `pass`, `warn` or `fail` per check, table or `--json`, exit code 1 when a check fails |
| `proxie config` | The resolved config with secrets masked (`Config.LogValue`), text or `--json` |
| `proxie version` | Version and commit, set via ldflags at build time |

No command prints prompts, bodies or keys.

## Shutdown

On SIGINT or SIGTERM proxie stops accepting connections and gives in-flight
requests up to `PROXIE_SHUTDOWN_TIMEOUT` to finish, then closes the rest. The
default of 25s fits inside the 30s grace period of Kubernetes and ECS. A
second signal stops the process at once.

## Observability

- Structured logging with `log/slog`, JSON by default. Prompts, bodies,
  headers, query strings and keys are never logged. The access log records
  method, path, status, latency and size.
- Logs always go to stdout (containers, `awslogs`, `kubectl logs`). With
  `PROXIE_LOG_FILE` set they also go to a file that proxie rotates by size
  itself, for VMs where an agent (for example the CloudWatch agent) tails it.
  Rotation renames the file, which tailing agents handle reliably.
- Prometheus metrics on the admin port, scrapable by Grafana or CloudWatch.
  Metrics carry a `tenant` label (hits, misses, bypasses, errors, latency).
  Many tenants would inflate label cardinality.
- `/healthz` is unauthenticated and lives on the admin port.

## Package layout

```
cmd/proxie/        main.go, signal handling, hands off to internal/cli
internal/cli/      Kong root command and the serve, doctor, config, version commands
internal/doctor/   doctor checks and their table/JSON output
internal/server/   engine setup (server.go), routes (routes.go), handlers (handlers.go),
                   middleware (middleware.go), serve and shutdown (run.go)
internal/config/   config struct (env vars and flags), validation, tenants
internal/logging/  slog setup, stdout plus optional rotated file
internal/keygen/   canonicalization and cache key building
internal/cache/    Cache interface and Redis implementation, hit/miss flow, coalescing
internal/proxy/    reverse proxy to the tenant's upstream
internal/auth/     proxie key check and tenant lookup (tenants are loaded in config)
```

Handlers are the starting point of business logic. `server.go` only builds the
engine and `routes.go` only maps endpoints to handlers. Each source file has
exactly one `_test.go` next to it.

## Delivery

- Multi-stage Dockerfile. Docker Compose (`compose.yaml`) runs tests, lint and a
  local proxie with Redis and Ollama, so development needs only Docker and Task.
  Ollama is the local stand-in for a hosted provider: it is not published on
  the host, and callers reach it only through proxie (`/v1/upstream/...`), the
  same path they would use for Anthropic or OpenAI. The pulled model is
  `smollm2:135m`. A hosted provider is still just a different upstream URL.
- Local settings live in two gitignored env files, each with a committed
  example: `.env.proxie` (proxie's own settings, loaded into the proxie
  container) and `.env.test` (values for `task request`, including a provider
  key, loaded only by the curl test container). Keeping them apart means the
  local proxie never holds a provider key, matching production, where callers
  send their own. Both are excluded from the Docker build context.
- GitHub Actions: tests on pull requests. On a version tag created from `main`
  the image is built and pushed to the GitHub container registry (ghcr.io).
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
- [ ] 7. Coalescing for non-streaming requests
- [ ] 8. Metrics and health endpoints on the admin port
- [x] 9. Streaming: tee, store after clean end, replay, hang-up handling
- [x] 10. Dockerfile and CI/CD (may move earlier, right after milestone 1)

## Open items

- Per-tenant rate limiting (noisy neighbor).
- Redis lock to coalesce across replicas.
- Opt-in to finish abandoned streams.
- Changing tenants or their upstream URLs without a restart (management API,
  audit log of changes).
