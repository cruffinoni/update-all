# AGENTS.md

Guidance for coding agents working in this repository.

`update-all` is a Go CLI that updates package managers and developer tools on
macOS and Linux. It runs independent updaters in parallel, keeps Homebrew and
OS updates sequential, and shows an inline dashboard on interactive terminals.

## Layout

- `cmd/update-all` — `main`, version injection through goreleasekit `buildinfo`.
- `internal/cli` — Cobra command tree, signal handling, updater selection.
- `internal/updater` — updater catalog and tool availability/version probes.
- `internal/runner` — command execution, PTY handling, sudo broker, reports.
- `internal/dashboard`, `internal/ui` — interactive and plain output.
- `internal/selfupdate` — GitHub Releases check and verified self-update.
- `internal/config`, `internal/agent` — environment options and scheduler cleanup.
- `internal/terminal` — cancellable controlling-terminal reads and forced-exit
  terminal restoration.
- `internal/smoke` — PTY end-to-end tests behind the `smoke` build tag.
- `install.sh` — goreleasekit installer; keep it in sync with the release
  contract (`<binary>_<version>_<os>_<arch>.tar.gz` plus `checksums.txt`).

## Commands

```bash
go build ./...
go build -o update-all ./cmd/update-all
go test ./...
go test -race ./...
go test -tags smoke -count=1 ./internal/smoke

gofmt -l cmd internal
go vet ./...
```

The smoke suite needs a PTY. It runs on Linux and macOS; the tmux and screen
cases skip when those tools are absent. Set `SMOKE_REQUIRE_MULTIPLEXERS=1` to
make their absence a failure (CI does this on Linux).

When Go files change, also run the repository lint gate if available:

```bash
gg-lint scan --git-changes --fail-on=info
```

Exit 0 means clean. Exit 2 is a setup problem; report it instead of retrying
blindly. Fix findings in code rather than disabling rules.

## Conventions

Use Conventional Commits, lowercase type and description, no trailing period:

```text
<type>(<scope>): <short description>
```

Common types: `feat`, `fix`, `docs`, `refactor`, `test`, `ci`, `chore`, `build`.
Use a scope when it identifies the area, for example `cli`, `runner`, `dashboard`,
`selfupdate`, `updater`, or `release`.

- Keep packages focused; add a package comment explaining responsibility.
- Preserve cancellation: pass `context.Context` through probes and commands,
  and restore terminal state on every exit path.
- Do not add a config file; options are flags and `UPDATE_ALL_*` environment
  variables.
- Do not reintroduce background/scheduled update features or `--background`,
  `--install-agent`, or `logs`; `--uninstall-agent` remains for cleanup.
- Do not use `sudo` for Hermes updates.

## Releases

Releases are built by the reusable
[goreleasekit](https://github.com/cruffinoni/goreleasekit) workflow from `v*`
tags on `master`. The workflow gates publication on CI success for the tagged
commit, validates the GoReleaser config, and smoke-tests snapshot binaries on
Linux and macOS. Do not tag or publish as part of routine changes; that is a
maintainer decision.
