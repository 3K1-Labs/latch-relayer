# AGENTS.md

Guidance for coding agents working in this repository, including local Claude Code and cloud agents. This file is the single source of truth. `CLAUDE.md` points here.

Keep instructions tool-agnostic. Do not depend on machine-local paths.

## What this repo is

`latch-relayer` is two Go services for Latch smart accounts, deployed separately with their own env, database, and API key:

- **Deposit bridge (`cmd/serve`)** watches Stellar pool accounts for inbound payments and forwards them as Soroban SAC transfers to the depositor's C-address.
- **Gasless service (`cmd/gasless`)** submits wallet transactions: leased channel accounts as sources, a fee-bump funder, and the FeeForwarder executor. Users pay fees in XLM or USDC; Latch sponsors only allowlisted setup and rule-change calls.

`latch-api` is the intended caller. Clients never call these services directly.

Module path: `github.com/latch/relayer`. Go version: see `go.mod` (`go 1.26.4`; README requires Go 1.26+).

If `README.md` or comments disagree with the code, trust the code and the more specific docs listed below.

## Read these first

Do not duplicate these files. Follow them.

| File | What it covers |
| --- | --- |
| [README.md](README.md) | Setup, common `make` targets, API tables, doc index |
| [ARCHITECTURE.md](ARCHITECTURE.md) | Deposit-bridge design: intents, watcher, forwarding, retries, sweeps, channels |
| [GAPS.md](GAPS.md) | Remaining production gaps and what is already fixed |
| [SECURITY.md](SECURITY.md) | Vulnerability reporting and highest-concern failure modes |
| [.cursor/rules/go_standards.mdc](.cursor/rules/go_standards.mdc) | Go formatting, naming, errors, logging, packages, DB, Stellar SDK |
| [docs/gasless-keys.md](docs/gasless-keys.md) | Gasless keys, fee model, rotation |
| [docs/gasless-sponsor-api.md](docs/gasless-sponsor-api.md) | `POST /gasless/submit` and related routes |
| [docs/gasless-sponsorship.md](docs/gasless-sponsorship.md) | Sponsorship behaviour |
| [docs/deposit-channels.md](docs/deposit-channels.md) | Deposit throughput and channel accounts |
| [docs/deployment.md](docs/deployment.md) | Render / Neon deployment notes |
| [docs/adr/](docs/adr/) | Architecture decision records |

`.cursor/rules/go_standards.mdc` is the coding-standard source. Some comments in that file and in `.env.example` still describe Horizon SSE; current watcher behaviour is Horizon payment polling. Prefer [ARCHITECTURE.md](ARCHITECTURE.md) and `internal/service/watcher/` when they disagree.

## Repo layout

```
cmd/serve/                 Deposit bridge entry point. Wire dependencies, start server.
cmd/gasless/               Gasless service entry point. Separate process, keys, and database.
internal/config/           Load and validate env vars. Read-only after startup.
internal/db/               pgxpool setup.
internal/store/            Deposit-bridge database queries.
internal/handler/          Deposit-bridge HTTP handlers.
internal/httpx/            Shared HTTP auth, limits, request IDs, outbound clients.
internal/service/forwarder/ Build, sign, simulate, and submit outbound Soroban payments.
internal/service/watcher/  Horizon payment polling; dispatch to the forwarder.
internal/service/retry/    Background worker for pending_retry forwards.
internal/memo/             memo_id generation and validation.
internal/signer/           Signing interface and in-memory keypair implementation.
internal/feebump/          Fee-bump helpers.
internal/metrics/          Prometheus metrics.
internal/lifecycle/        Graceful shutdown.
internal/testdb/           Isolated Postgres schema for DB-backed tests.
internal/gasless/          Gasless API, sponsor, channels, keys, chain, balance, startup.
migrations/                Embedded SQL applied at process startup (`deposit/`, `gasless/`).
scripts/                   Standalone programs (e2e, keygen, sweep_test, channels, burst, …). Not imported by the binaries.
docs/                      Design notes, ADRs, deployment, load tests.
.github/workflows/         CI (`ci.yaml`) and PR title check (`pr-title.yaml`).
```

Package-layout rules live in `.cursor/rules/go_standards.mdc`. Handlers stay HTTP-only. SQL stays in `internal/store/` (or the gasless store packages). Services do not embed SQL strings.

## Commands

Use the Makefile. These targets exist on `main`:

```bash
make build             # go build ./...
make test              # go test ./...
make vet               # go vet ./...
make fmt               # gofmt -w .
make lint              # golangci-lint run ./...
make run               # go run ./cmd/serve          (reads .env)
make run-gasless       # go run ./cmd/gasless         (reads gasless.env)
make migrate           # go run ./cmd/serve           (migrations also run at startup)
make e2e               # go run ./scripts/e2e_test/main.go
make e2e-live          # go run ./scripts/e2e_live    (reads e2e.env, then .env)
make burst             # go run ./scripts/burst
make sweep             # go run ./scripts/sweep_test/main.go
make channels          # create gasless channel accounts
make deposit-channels  # create deposit-bridge channel accounts
make docker            # docker build -t latch-relayer .
make docker-gasless    # docker build -f Dockerfile.gasless -t latch-gasless .
```

Makefile comments document extra flags, for example `make e2e-live RUN=happy,nomemo TIMEOUT=5m`, `make burst N=50 C=CB...`, and `make channels N=10`.

Local setup from [README.md](README.md):

```bash
cp .env.example .env
# Fill in DATABASE_URL, POOL_ADDRESS_1, POOL_PRIVATE_KEY_1, RECOVERY_ADDRESS
make run

cp gasless.env.example gasless.env
# Fill in the executor, funder and CHANNEL_SEED (see docs/gasless-keys.md)
make channels
make run-gasless
```

`docker-compose.yaml` runs both services plus Postgres 17. Host Postgres is published on `5433` so it can sit beside latch-api's compose stack.

DB-backed tests (`internal/testdb`) skip unless `TEST_DATABASE_URL` is set. CI sets it and runs a real Postgres 17 service.

GitHub Actions on pull requests to `main` (non-draft):

- `.github/workflows/ci.yaml`: `go build ./...`, `go test ./...`, `go vet ./...`
- `.github/workflows/pr-title.yaml`: conventional PR titles (`fix`, `feat`, `docs`, `chore`, `refactor`, `style`, `ci`, `revert`, `test`)

Markdown-only PRs skip the CI workflow (`paths-ignore` includes `**.md` and `docs/**`). The PR title check still runs.

Before considering Go work done, run `make fmt`, `make vet`, and `make test`. Run `make lint` when `golangci-lint` is available. Say plainly what you did not verify (live network, funded accounts, e2e).

## Guardrails

This service holds signing keys and moves user deposits. Treat key handling, forwarding, sweeps, sponsorship caps, and auth as security-sensitive. See [SECURITY.md](SECURITY.md).

- **Never commit secrets or `.env` files.** `.gitignore` covers `.env` and `*.env` (`gasless.env`, `e2e.env`, `.e2e-session.env`). Copy from `.env.example`, `gasless.env.example`, and `e2e.env.example`; never commit the filled-in files. Do not paste private keys, seeds, or API keys into commits, issues, PRs, logs, or chat.
- **Never push directly to `main`.** Branch, open a pull request against `main`, and leave merge to a human reviewer.
- **Never merge without review.** Do not merge your own PR, enable auto-merge, or push to `main`.
- Keep the deposit bridge and gasless service separate. `cmd/gasless` refuses to start if `POOL_*` or `RECOVERY_ADDRESS` is present. Do not load pool keys into the gasless process.
- Use `github.com/stellar/go-stellar-sdk`. Take the network passphrase from config. Simulate Soroban transactions before submit. Fee amounts are stroops.
- Use `log/slog` with structured fields. Never log key material.
- Parameterised SQL only (`pgx/v5`). No string-concatenated queries.
- Do not weaken auth, idempotency, sponsorship caps, or sweep/recovery behaviour to make a test or demo pass.
- Report vulnerabilities privately as described in [SECURITY.md](SECURITY.md). Do not open a public issue for a suspected vulnerability.
- Work on testnet unless a human explicitly asks for mainnet.
- Stay inside the requested scope. Do not "fix" unrelated files, rewrite docs you were not asked to change, or invent commands that are not in the Makefile, README, or workflows.

Commit messages and PR titles follow conventional commits (see `.pre-commit-config.yaml` and `.github/pr-title-checker-config.json`). Fill in `.github/pull_request_template.md`.

## Agent Handoff Convention

Local Claude Code and cloud agents share this repo. GitHub issues and pull requests are the handoff log.

Labels already on this repository:

| Label | Meaning |
| --- | --- |
| `owner:claude-code` | Active work owned by Frankie in local Claude Code |
| `owner:jarvis-cloud` | Active work owned by J.A.R.V.I.S cloud agents |
| `needs:spec` | Needs a technical spec or root-cause before coding |
| `ready:handoff` | Scoped and ready for Claude Code or a cloud agent |

Rules:

- Before starting, read open issues and PRs. If a branch, issue, or PR is labeled `owner:claude-code` or `owner:jarvis-cloud` for the other side, do not push to that branch, rebase it, or reopen the same work on a competing branch.
- Do not clobber active branches owned by the other side.
- If the task is underspecified, label or comment `needs:spec` and stop. Do not invent a design for a funds-moving path.
- When handing work over, use `ready:handoff` and leave a GitHub issue (or PR comment) with this structure:

```
## Goal
What should be true when the work is done.

## Files & entrypoints
Paths and commands the next agent should start from.

## Guardrails & non-goals
What must not change, and what is out of scope.

## Verification command
The exact command(s) that prove the change, e.g. `make test`.

## Branch or PR link
The branch name and/or pull request URL.
```

- After you open or update a PR, comment the verification you actually ran and anything you could not run.
