# proxie

A prompt caching proxy for LLM APIs, written in Go + Gin.

proxie sits between a caller and an LLM provider. Identical requests are
answered from Redis instead of paying the provider again. The cache is on
by default and can be turned off with `PROXIE_CACHE_ENABLED=false`, in
which case proxie runs without Redis. Callers can target a built-in
provider host by path, or a tenant can keep one custom upstream URL. The
caller still sends the provider key.

```
caller app ──▶ proxie ──▶ LLM provider (path prefix or custom upstream)
                 │
                 └──▶ Redis
```

Design decisions live in [`docs/design.md`](docs/design.md). How to work on
the code is in [`CONTRIBUTING.md`](CONTRIBUTING.md). License: [MIT](LICENSE).

## Capabilities

- **Response cache.** On by default. Identical `POST` requests with a 2xx
  response are stored in Redis and replayed. Errors are never cached.
  Default TTL is 1 hour. Callers opt out per request with
  `X-Proxie-Cache: bypass`. Every response carries `X-Proxie-Cache: HIT`,
  `MISS`, or `BYPASS`. Set `PROXIE_CACHE_ENABLED=false` to disable the
  cache; every proxied response is then `BYPASS` and Redis is not used.
- **Path-based provider routing.** Point an SDK at
  `http://<proxie>/v1/openai`, `/v1/anthropic` or `/v1/gemini`. proxie
  strips that prefix and forwards the rest to the matching host
  (`https://api.openai.com`, `https://api.anthropic.com`,
  `https://generativelanguage.googleapis.com`). `/v1/upstream` still works
  with a configured upstream. A tenant or default custom upstream
  (`PROXIE_UPSTREAM_URL_<TENANT>` or `PROXIE_UPSTREAM_URL`) takes
  precedence, for Azure OpenAI, a local model, or any other `http`/`https`
  base URL. The same tenant can call any endpoint of its provider.
- **Multi-tenant auth.** Callers send `X-Proxie-Key`. With audit off,
  environment keys stay in `PROXIE_API_KEY_<TENANT>`. With
  `PROXIE_AUDIT_ENABLED=true`, proxie ignores those env keys and looks the
  key hash up in Postgres (`PROXIE_TENANT_STORE_URL`, a URL that includes
  the username and password). Ephor writes that database; proxie only
  reads it. Keys are compared as hashes and never logged. proxie never
  holds provider keys: `Authorization` and `x-api-key` are forwarded
  untouched. Audit is off by default.
- **Caller identity.** One proxie key is one agent. With audit off,
  `tenant_id` and `agent_id` are the env tenant name. With audit on, they
  are the organisation id and caller app id from the store row. The caller
  cannot set those values, and the request path does not change them.
- **Streaming.** `Content-Type: text/event-stream` responses are passed
  through as they arrive. A stream is stored only after a clean 2xx end.
  Streaming requests are not coalesced.
- **Coalescing.** Concurrent identical non-streaming misses in one process
  share a single upstream call.
- **Fail open after startup.** If Redis becomes down or slow while proxie
  is running, the request is forwarded uncached. `/readyz` stays `200`
  during a Redis outage so replicas stay in the load balancer. If Redis
  is unreachable at startup and the cache is enabled, proxie exits.
- **CLI.** One binary: `serve`, `doctor`, `config`, `version`.
- **Admin listener.** Health, readiness, Prometheus metrics, masked
  config, the tenant list, and tenant create/rotate/revoke on a separate
  port. Token protected, not meant to be public.
- **Safe logs.** Structured logs never include prompts, bodies, headers,
  query strings, or keys.

## Quick start

Callers keep their usual provider request. They change the base URL and
add the proxie key:

```
SDK base URL     http://localhost:8080/v1/openai
SDK request      POST http://localhost:8080/v1/openai/v1/chat/completions
proxie key       X-Proxie-Key: <tenant key>
provider key     Authorization or x-api-key, as the provider expects
```

```
curl -sS -D - http://localhost:8080/v1/openai/v1/chat/completions \
  -H "X-Proxie-Key: $PROXIE_KEY" \
  -H "Authorization: Bearer $PROVIDER_KEY" \
  -H "content-type: application/json" \
  -d '{"model":"gpt-4o-mini","messages":[{"role":"user","content":"Say hi."}]}'
```

The first identical `POST` is a `MISS` and reaches the provider. The next
one is a `HIT` and is served from Redis. Send `X-Proxie-Cache: bypass` to
skip the cache for one request. With `PROXIE_CACHE_ENABLED=false`, every
response is a `BYPASS`. `/v1/upstream` remains available when a custom
upstream URL is configured.

Images are published to `ghcr.io/schmenniooo/proxie` on a version tag.
Pin the version (`1.2.3`), never `latest`. Local development uses Docker
Compose, below.

## Running

proxie is configured through environment variables, each of which can be
overridden by a flag; see the
[configuration table](docs/design.md#configuration) or `proxie --help`.
At least one `PROXIE_API_KEY_<TENANT>` is required. A custom upstream URL
is optional: without one, the provider path prefixes use the built-in
hosts.
`PROXIE_CACHE_ENABLED` defaults to `true`, and `PROXIE_REDIS_URL` is then
required. Set the cache to `false` to run without Redis.

Local development only needs Docker and [Task](https://taskfile.dev). It uses
two env files, each with a committed example that explains it:

- `.env.proxie` (copy `.env.proxie.example`): proxie's own settings, loaded
  into the proxie container. No provider keys: proxie never holds them.
- `.env.test` (copy `.env.test.example`): the values for `task request`,
  including a provider key. Only the curl test container loads it, so that key
  never reaches the proxie container.

Both are gitignored and kept out of the Docker build. `task run` starts proxie,
Redis, Postgres, and Ollama with Docker Compose on port 8080 in the background
(`task down` stops them). Audit stays off unless `.env.proxie` sets
`PROXIE_AUDIT_ENABLED=true`. To try audit mode, run `task seed-audit` to load
`docs/audit-seed.sql`, then set the audit variables in `.env.proxie` and
restart. The seed key is `audit-dev-key`. The first run downloads the Ollama
image and the `smollm2:135m` model (kept in a volume after that). Set
`PROXIE_CACHE_ENABLED=false` in `.env.proxie` to run without using Redis.

Ollama stands in for a hosted provider. It is not published on the host.
`.env.proxie` sets `PROXIE_UPSTREAM_URL=http://ollama:11434`, so every
proxy prefix, including `/v1/openai`, goes to Ollama. Point an SDK at
`http://localhost:8080/v1/upstream` or `/v1/openai`; everything after that
prefix is forwarded to the custom upstream. An OpenAI-compatible client
then calls `/v1/chat/completions`. Unset `PROXIE_UPSTREAM_URL` to send
`/v1/openai`, `/v1/anthropic` and `/v1/gemini` to the built-in hosts, or
point it at a hosted base URL (for example `https://api.anthropic.com`).
`task request` sends one such call from `.env.test`. `task test` and
`task lint` run in containers too, and they do not start Ollama.

## Commands

proxie is one binary with a few commands. They read the same config as the
server, so `doctor` and `config` show exactly what `serve` would use.

```
proxie                     # same as proxie serve
proxie serve --addr :9000  # the proxy; flags override PROXIE_* env vars
proxie doctor [--json]     # health checks, exit code 1 if one fails
proxie config [--json]     # resolved config, secrets masked
proxie version
```

`doctor` checks the config, Redis when the cache is enabled (reachable,
latency, `maxmemory-policy` is `allkeys-lru`), every upstream URL (DNS,
TLS handshake, the base URL answers) and, when `PROXIE_LOG_FILE` is set,
that the log file is writable. The Redis checks are skipped when the
cache is disabled. Each check
ends in `pass`, `warn` or `fail`. proxie holds no provider keys, so the
upstream request is unauthenticated: 401 or 403 is the expected answer and is
shown as "reachable, auth required". It proves the upstream is reachable, not
that a key works.

For local development, run commands through Task only. Start the stack with
`task run` first; `task cli -- <command>` then runs any command inside that
running proxie container, with its env and next to its Redis, for example
`task cli -- proxie doctor` or `task cli -- proxie --help`. The image is
distroless, so `proxie` (on `PATH`) is the only executable (no shell).
`task request` sends one test request through the running proxie, built only
from the `TEST_*` values in `.env.test` (proxie key, provider key, endpoint,
body). `serve` already runs via `task run`. No proxie binary is built on the
host.

The image's entrypoint is the CLI and its default command is `serve`. It is
distroless (no shell), so run the commands directly:

```
docker exec proxie proxie doctor
docker exec proxie proxie config
```

No command prints prompts, bodies or keys.

## Admin

Health, readiness, metrics, config and tenants are served on
`PROXIE_ADMIN_ADDR` (default `:9090`), not on the proxy port. Send
`X-Proxie-Admin-Token` with `PROXIE_ADMIN_API_TOKEN`. That token is not a
tenant key: it authorizes every admin endpoint. Do not publish the port.
`task run` does not map it. Probe `/healthz` and `/readyz`, and scrape
`/metrics`, from a private network.

`GET /tenants` is read-only. With audit off it lists environment tenants.
With audit on it lists the current Postgres callers. Create, rotate and
revoke belong to Ephor.

`/healthz` does not check Redis, so a Redis outage does not restart proxie.
When the cache is disabled, `/readyz` reports `"redis": "disabled"` and
does not ping. When the cache is enabled, `/readyz` stays `200` when Redis
is down (`"redis": "down"`): proxie fails open, and that outage should not
take every replica out of the load balancer. `GET /config` is the same
masked JSON as `proxie config --json`.
`GET /tenants` lists each tenant's name, key count and redacted upstream
URL, never the keys.

## Logging

Logs are structured (`log/slog`, JSON by default) and always go to stdout.
Prompts, bodies, headers, query strings and keys are never logged.

- **Containers (Docker, ECS, Kubernetes):** read stdout, for example with the
  `awslogs` log driver or `kubectl logs`. No extra setup.
- **VM or bare metal:** set `PROXIE_LOG_FILE=/var/log/proxie/proxie.log` (the
  directory must exist and be writable). proxie rotates the file by size
  (`PROXIE_LOG_FILE_MAX_MB`, `PROXIE_LOG_FILE_MAX_BACKUPS`,
  `PROXIE_LOG_FILE_MAX_AGE_DAYS`), so no `logrotate` is needed. Point the
  CloudWatch agent's `file_path` at the file; CloudWatch Logs Insights reads
  the JSON fields automatically.
- **Docker with a log file:** mount a volume and point `PROXIE_LOG_FILE` into
  it, for example `-v ./logs:/var/log/proxie`. The image runs as a non-root
  user, so the mounted directory must be writable for it.

## Contributing

See [`CONTRIBUTING.md`](CONTRIBUTING.md). In short: Docker and Task, a
branch and a pull request, `task check` before you open it, and
[`docs/design.md`](docs/design.md) as the source of truth for behaviour.
