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

- **Response cache.** Identical `POST` requests are answered from Redis, for
  1 hour by default. Only 2xx responses are stored. `X-Proxie-Cache` on the
  response says `HIT`, `MISS` or `BYPASS`.
- **Provider routing.** `/v1/openai`, `/v1/anthropic` and `/v1/gemini` go to
  the matching provider. A custom upstream URL, such as Azure OpenAI or a local
  model, takes precedence.
- **Multi-tenant auth.** Callers send `X-Proxie-Key`. Provider keys are
  forwarded untouched and never stored.
- **Streaming.** Event streams are passed through as they arrive and cached
  after a clean end.
- **Coalescing.** Concurrent identical non-streaming requests share one
  upstream call.
- **Fail open.** If Redis fails while proxie runs, requests go to the provider
  uncached.
- **Audit.** Off by default. Records each authenticated request with metadata
  and token counts, never content, and sends it to a backend in signed batches.
- **Admin listener.** Health, readiness, metrics, masked config and the tenant
  list, on a separate port with its own token.
- **Safe logs.** No prompts, bodies, headers, query strings or keys.
- **CLI.** One binary: `serve`, `doctor`, `config`, `version`.

## Quick start

Docker image: `ghcr.io/schmenniooo/proxie:<version>`
([releases](https://github.com/schmenniooo/proxie/releases)). It serves the
proxy on port 8080. The main settings:

| Variable | Meaning |
| --- | --- |
| `PROXIE_API_KEY_<TENANT>` | Proxie key of a tenant, at least one |
| `PROXIE_ADMIN_API_TOKEN` | Token for the [admin endpoints](#admin) |
| `PROXIE_REDIS_URL` | Redis for the cache, not needed with `PROXIE_CACHE_ENABLED=false` |
| `PROXIE_UPSTREAM_URL` | Optional custom upstream instead of the built-in providers |

All settings are in the [configuration table](docs/design.md#configuration).

Example request:

```
curl -i http://localhost:8080/v1/openai/v1/chat/completions \
  -H "X-Proxie-Key: <proxie key>" \
  -H "Authorization: Bearer <provider key>" \
  -H "content-type: application/json" \
  -d '{"model":"gpt-4o-mini","messages":[{"role":"user","content":"Say hi."}]}'
```

The first request is a `MISS`, the same one again is a `HIT`.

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
cache is disabled. With audit on it also checks the tenant store and sends
the audit backend a test request. Each check ends in `pass`, `warn` or
`fail`. proxie holds no provider keys, so the upstream request is
unauthenticated: 401 or 403 is the expected answer and is shown as
"reachable, auth required". It proves the upstream is reachable, not that a
key works.

The image's entrypoint is the CLI and its default command is `serve`. It is
distroless (no shell), so run the commands directly:

```
docker exec proxie proxie doctor
docker exec proxie proxie config
```

No command prints prompts, bodies or keys.

## Admin

The admin endpoints run on their own port (`PROXIE_ADMIN_ADDR`, default
`:9090`). Every request needs the `PROXIE_ADMIN_API_TOKEN` in the
`X-Proxie-Admin-Token` header. Keep the port private.

| Endpoint | Returns |
| --- | --- |
| `GET /healthz` | Whether the process is running |
| `GET /readyz` | State of Redis and the audit backend, always `200` |
| `GET /metrics` | Prometheus metrics |
| `GET /config` | The resolved config, secrets masked |
| `GET /tenants` | Tenants with key count and upstream URL, never the keys |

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

See [`CONTRIBUTING.md`](CONTRIBUTING.md) for the local setup and how to open
a pull request.
