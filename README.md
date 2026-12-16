# proxie
A prompt caching proxy for LLM APIs, written in Go + Gin

Project management: [Linear project "Proxie"](https://linear.app/smithlabs/project/proxie-a95d16693e25/overview)

## Running

proxie is configured through environment variables, each of which can be
overridden by a flag; see the
[configuration table](docs/design.md#configuration) or `proxie --help`.
`PROXIE_REDIS_URL` and at least one `PROXIE_API_KEY_<TENANT>` are required,
plus an upstream URL for every tenant (`PROXIE_UPSTREAM_URL` as the default).

Local development only needs Docker and [Task](https://taskfile.dev). It uses
two env files, each with a committed example that explains it:

- `.env.proxie` (copy `.env.proxie.example`): proxie's own settings, loaded
  into the proxie container. No provider keys: proxie never holds them.
- `.env.test` (copy `.env.test.example`): the values for `task request`,
  including a provider key. Only the curl test container loads it, so that key
  never reaches the proxie container.

Both are gitignored and kept out of the Docker build. `task run` starts proxie,
Redis, and Ollama with Docker Compose on port 8080 in the background
(`task down` stops them). The first run downloads the Ollama image and the
`smollm2:135m` model (kept in a volume after that).

Ollama stands in for a hosted provider. It is not published on the host.
Point an SDK at `http://localhost:8080/v1/upstream`; everything after that
prefix is forwarded to the tenant's upstream, which by default is
`http://ollama:11434` inside the compose network. An OpenAI-compatible client
then calls `/v1/chat/completions` and proxie forwards that to Ollama, the same
shape as pointing the client at Anthropic or OpenAI in production. Set
`PROXIE_UPSTREAM_URL` in `.env.proxie` to a hosted base URL (for example
`https://api.anthropic.com`) when the request should go there instead.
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

`doctor` checks the config, Redis (reachable, latency, `maxmemory-policy` is
`allkeys-lru`), every upstream URL (DNS, TLS handshake, the base URL answers)
and, when `PROXIE_LOG_FILE` is set, that the log file is writable. Each check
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
`PROXIE_ADMIN_ADDR` (default `:9090`), not on the proxy port. The listener
is read-only. Send `X-Proxie-Admin-Token` with `PROXIE_ADMIN_API_TOKEN`.
That token is not a tenant key: it can read every tenant. Do not publish
the port. `task run` does not map it. Probe `/healthz` and `/readyz`, and
scrape `/metrics`, from a private network.

`/healthz` does not check Redis, so a Redis outage does not restart proxie.
`/readyz` stays `200` when Redis is down (`"redis": "down"`): proxie fails
open, and that outage should not take every replica out of the load
balancer. `GET /config` is the same masked JSON as `proxie config --json`.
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
