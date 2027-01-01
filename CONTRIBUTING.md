# Contributing

Thanks for helping with proxie. Application code lives in this repository.
[`docs/design.md`](docs/design.md) is the source of truth for behaviour
(cache keys, tenancy, streaming, timeouts, env vars). Read the relevant
section before changing it.

## Setup

You need Docker and [Task](https://taskfile.dev) (`brew install go-task`).
Every task runs in Docker via `compose.yaml`, so the host does not need Go.

```
task                 # list tasks
task check           # lint, then test
task test            # go test ./...
task lint            # golangci-lint
task fmt             # gofmt + goimports via golangci-lint
task run             # proxie + Redis + Postgres + Ollama in the background
task cli -- proxie doctor  # any command in the running proxie container
task seed-audit      # example callers in Postgres, to try audit mode
task request         # one test request through the running proxie
task down            # stop the compose containers
```

`task test -- -run TestProxyForwardsRequest ./internal/server` runs a
single test.

## Running it locally

The local stack uses two env files. Both are gitignored, kept out of the Docker
build, and have a committed example that explains them:

- `.env.proxie` (copy `.env.proxie.example`): proxie's own settings. No
  provider keys: proxie never holds them.
- `.env.test` (copy `.env.test.example`): the values for `task request`,
  including a provider key. Only the curl test container loads it, so that key
  never reaches the proxie container.

`task run` serves proxie on port 8080. The admin port is not published. The
first run downloads the Ollama image and the `smollm2:135m` model, which then
stay in a volume.

**Provider.** Ollama stands in for a hosted provider and is not published on
the host. `.env.proxie` sets `PROXIE_UPSTREAM_URL=http://ollama:11434`, so
every path prefix, including `/v1/openai`, goes to Ollama. Point it at a hosted
base URL (for example `https://api.anthropic.com`) to use that instead.
`task request` sends one request from `.env.test` through the running proxie.

**Cache.** Set `PROXIE_CACHE_ENABLED=false` in `.env.proxie` to run without
using Redis.

**Audit.** Off by default. To try it, run `task seed-audit`, set the audit
variables in `.env.proxie` and run `task run` again. The seeded proxie key is
`audit-dev-key`.

**Commands.** Run the CLI only inside the container, for example
`task cli -- proxie doctor`. The image is distroless, so `proxie` is its only
executable and there is no shell. No binary is built on the host.

## Making a change

1. Open an issue if the change is more than a small fix, so the approach
   can be agreed first.
2. Create a branch from `main`. Do not commit to `main` directly.
3. Keep the pull request small and focused. Match the existing layout:
   packages under `internal/`, one `_test.go` next to each source file,
   tests through exported APIs and `testify`.
4. Build HTTP test requests with
   `httptest.NewRequestWithContext(t.Context(), ...)`.
5. Log with the injected `*slog.Logger`. Never log prompts, bodies,
   headers, query strings, or keys.
6. Run `task fmt` and `task check`.
7. Open a pull request against `main`. Describe what changed and why.

CI runs lint, tests, and an image build on every pull request.

## Releases

Maintainers cut a release by publishing a GitHub release named `v1.2.3`
with a new semver tag (`1.2.3`, no `v`) on a commit that is on `main`.
The new tag starts the **release** workflow.

The workflow publishes `ghcr.io/schmenniooo/proxie:1.2.3` and `:latest`,
then creates the same tag on `main` in the deployments repository. It does
not create or change the GitHub release. The last step needs the Actions
secrets `GITLAB_TOKEN` and `GITLAB_PROJECT_ID`. If either is missing or
the GitLab API call fails, the release job fails. Re-run a failed release
from the Actions UI, or with `workflow_dispatch` on the same tag.
