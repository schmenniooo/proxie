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
task run             # proxie + Redis + Ollama in the background
task request         # one test request through the running proxie
task down            # stop the compose containers
```

Copy `.env.proxie.example` to `.env.proxie` and `.env.test.example` to
`.env.test` before `task run` / `task request`. Both files are gitignored.
Provider keys belong only in `.env.test`. Details are in the
[README](README.md#running).

`task test -- -run TestProxyForwardsRequest ./internal/server` runs a
single test.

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
