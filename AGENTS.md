# AGENTS.md

This file provides guidance to AI coding agents (Claude Code, Cursor, GitHub Copilot, etc.) when working with the Nacos Go SDK repository. For human contributors, see [CONTRIBUTING.md](./CONTRIBUTING.md).

## AI Contribution Guidelines

- **Do NOT post AI-generated comments** on issues or PRs. Discussions are for humans only.
- **Discuss before implementing**: Ensure the implementation direction is agreed upon with maintainers in the issue comments before starting work.
- **Design-first for non-trivial changes**: Behavior, public API, lifecycle or wire-format changes must be discussed and agreed first. The v3 work is tracked in the [v3 roadmap (#879)](https://github.com/nacos-group/nacos-sdk-go/issues/879); each PR has a linked sub-issue.
- **Parity is the baseline**: For shared SDK semantics the Java client is the behavioral reference. When porting logic between the naming and config modules (or from Java), check both sides — the same defect class usually exists in both implementations.
- **SDK scenario impact comes first**: Before adding, changing, deleting, or deprecating any public client method, option, model, listener behavior, lifecycle behavior, or error mapping, analyze the affected integration scenarios under [`test/integration`](./test/integration) and update coverage in the same change set. If the end-to-end success path is impractical in CI, cover parameter validation, boundary behavior, and controlled errors, and document the uncovered path.
- **Disclose AI usage**: When a significant part of a commit is AI-generated, add a trailer to your commit message:
  ```
  Assisted-by: Claude Code
  ```
- **Do not claim issues on a human's behalf.** `/assign` is a human action; an AI agent must not post it.

## Repository Overview

The Go Client SDK for [Nacos](https://github.com/alibaba/nacos): service discovery, dynamic configuration and fuzzy watch over gRPC, compatible with Nacos 2.x and 3.x servers.

| Branch | Role |
| ------ | ---- |
| `master` | v2 line (`github.com/nacos-group/nacos-sdk-go/v2`), security fixes only |
| `v3.x-dev` | v3 development; all v3 PRs target this branch |

Layout:

| Path | Role |
| ---- | ---- |
| `clients/naming_client` | Naming client: registration, subscribe, FuzzyWatch |
| `clients/config_client` | Config client: publish/query, listen, FuzzyWatchConfig |
| `common/` | Shared infrastructure: remote gRPC layer, PayloadCodec, auth, filters, encryption |
| `common/remote/rpc` | gRPC transport, proto dispatch (`proto_dispatch*.go`), legacy and proto-typed messages |
| `model/`, `vo/` | Models and request parameter types |
| `test/integration` | Dual-version integration tests (`//go:build integration`) |
| `example/` | Runnable examples |

Wire types are generated from [nacos-sdk-proto](https://github.com/nacos-group/nacos-sdk-proto); legacy structs remain as an internal representation. Never hand-edit generated `.pb.go` files — regenerate from the proto definitions.

**Go**: 1.22+ (CI: 1.22 / 1.23 / 1.24) | **Servers under test**: Nacos 2.5.2 and 3.2.x

## Build & Test Commands

```bash
go build ./...
go vet ./clients/... ./common/...
go test -race -count=1 ./...
```

Formatting and imports are CI gates:

```bash
gofmt -l -s .        # must be empty
goimports -l .       # must be empty (CI pins golang.org/x/tools@v0.42.0)
```

Integration tests need a running Nacos server:

```bash
# Nacos 3.x
NACOS_INTEGRATION_TEST=1 NACOS_SERVER_PORT=8848 \
  go test -race -count=1 -tags=integration ./... -run TestIntegration -timeout 360s

# Nacos 2.x
NACOS_INTEGRATION_TEST=1 NACOS_SERVER_PORT=8858 \
  go test -race -count=1 -tags=integration ./... -run TestIntegration -timeout 360s
```

Always pass `-count=1` when comparing runs across server versions — Go test caching otherwise reports `(cached)` and produces false green results.

Restart-based coverage needs the container name: `TestIntegrationReconnect`, `TestIntegrationConfigListenSurvivesRestart`, and the redo-replay assertion inside `TestIntegrationNamingBatchLifecycle` **skip (and still report success)** unless `NACOS_CONTAINER_NAME` names the server's container, because they restart it. For a Docker-managed server:

```bash
NACOS_INTEGRATION_TEST=1 NACOS_SERVER_PORT=8848 NACOS_CONTAINER_NAME=nacos3 \
  go test -race -count=1 -tags=integration ./... -run TestIntegration -timeout 360s
```

## Code Style

- Follow standard Go style; `gofmt -s` and `goimports` are enforced.
- Keep concurrency-safe state under explicit locks with a documented ordering; callbacks to user code must never run on a reconciler/executor goroutine.
- Prefer deterministic tests: channel/condition-based synchronization and invariant assertions. Do not add statistical or timing-threshold assertions — they are machine-dependent and flake in CI.

## PR Convention

All v3 PRs target `v3.x-dev` (never `master`).

**Title format**: Conventional Commits, for example
`feat(config): add config FuzzyWatch with desired-state reconciliation`.

Use `git commit --signoff` — the repository requires a DCO sign-off. Reference the relevant issue (usually the PR's sub-issue under #879) in the PR body.

## Security Vulnerabilities

Do NOT report security vulnerabilities via GitHub Issues. Use [ASRC (Alibaba Security Response Center)](https://security.alibaba.com) instead.
