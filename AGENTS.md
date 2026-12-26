# AGENTS.md

Guidance for coding agents working in this repository.

`update-all` is a macOS and Linux CLI that updates package managers and
developer tools. Updaters are described by YAML plugin manifests: built-in
manifests are embedded in the binary, and external manifests can be loaded from
an explicit plugin directory. The CLI checks availability up front, runs
sequential and parallel updaters with an inline dashboard on interactive
terminals, and keeps OS updates and self-update in Go.

## Repository layout

- `cmd/update-all` — `main`; version injection through goreleasekit `buildinfo`.
- `internal/cli` — Cobra command tree, signal handling, selection, and run
  orchestration.
- `internal/updater` — YAML manifest loading and validation, plugin directory
  discovery, embedded manifests under `internal/updater/builtin/*.yaml`, shell
  execution helpers, and version reporting.
- `internal/preflight` — up-front availability checks and probe-warning
  reporting.
- `internal/runner` — generic command execution, PTY handling, sudo/askpass
  integration, failure reports, and log files.
- `internal/askpass` — sudo askpass helper and peer verification.
- `internal/dashboard`, `internal/ui` — interactive and plain output.
- `internal/selfupdate` — GitHub Releases check and verified self-update.
- `internal/config`, `internal/agent` — flag/environment option resolution and
  scheduler cleanup.
- `internal/terminal` — cancellable controlling-terminal reads and forced-exit
  terminal restoration.
- `internal/smoke` — PTY end-to-end tests behind the `smoke` build tag.
- `install.sh` — goreleasekit installer; keep it in sync with the release
  contract (`<binary>_<version>_<os>_<arch>.tar.gz` plus `checksums.txt`).

## Updater manifests

There is one YAML manifest per updater. Built-in manifests live under
`internal/updater/builtin/*.yaml` and are embedded in the binary. External
manifests are loaded only when `--plugin-dir DIR` or `UPDATE_ALL_PLUGIN_DIR` is
set; no external directory is scanned by default. There is no config file.

The filename stem is the lowercase slug. It is the internal updater key and the
case-insensitive selector used by `--only` and `--skip`, so existing selectors
such as `--only BREW` continue to work. Filenames must be lowercase; mixed-case
or uppercase filenames are rejected rather than normalized, consistently on
case-sensitive and case-insensitive filesystems.

Built-in slugs: `brew`, `apt`, `snap`, `flatpak`, `mas`, `npm`, `pnpm`, `yarn`,
`pipx`, `rust`, `cargo`, `asdf`, `mise`, `tailscale`, `hermes`, `claude`, `omz`.

Required manifest fields:

- `version` — schema version, exactly `1`.
- `name` — display name.
- `description` — human-readable description.
- `check` — Bash script; must not modify the system.
- `update` — Bash script block, or an ordered list of update steps.

Optional `execution` mapping fields:

- `mode` — `sequential` (default) or `parallel`.
- `order` — positive integer controlling ordering only; unspecified updaters
  sort last, ties break by slug.
- `requires_os` — boolean, default `false`; requires `--os` to run.
- `shell` — `bash` (default) or `login`; `login` runs update steps via
  `bash -lc`. Availability checks always use non-login Bash so user profiles
  cannot affect or observe probing.
- `continue_on_error` — boolean, default `true`.
- `error_lines` — integer number of failing-command output lines to report,
  default `20`.
- `env` — string map of extra environment variables.

Each entry in an `update` list supports:

- `run` — required Bash step.
- `platforms` — optional list of GOOS strings restricting the step.
- `prompt` — optional `auto`, `sudo`, or `askpass`; omitted uses the default
  behavior.

A Bash block for `update` is shorthand for a single default step.

Availability and error semantics:

- A `check` exit status of `0` means installed: run the update.
- Exit status `1` means unavailable: skip the updater.
- Any other exit status or a timeout is a probe failure, reported as a warning
  during preflight.
- Checks are bounded to five seconds and must not modify the system.

External manifest rules:

- External manifests run in their manifest directory under the invoking user's
  account.
- They are rejected if any step requests `prompt: sudo` or `prompt: askpass`.
  Those privileged helpers are available only to embedded manifests.
- External update steps run in non-login Bash by default; they may request a
  login shell with `shell: login`. Availability checks always run non-login.

Validation rejects missing required fields, unsupported `version`, invalid
optional values, duplicate slugs in the active manifest set, and external
privilege requests. Report loader errors clearly rather than silently skipping
a broken manifest.

## Execution model

- `--only` and `--skip` are applied before any checks run.
- Preflight checks all selected manifests up front.
- Sequential updates run first, then parallel updates bounded by `--jobs`.
- The separate `--os` OS update pass runs last when enabled.
- A sequential failure does not block later updaters; there is no dependency
  graph. `order` controls ordering only.
- Go owns generic runner mechanics plus the special OS update pass, version
  reporting, and `update-all update` self-update.

## Built-in behavior notes

- Homebrew (`brew`) and APT (`apt`) are sequential; APT and Snap (`snap`) require
  `--os`.
- Homebrew sets `HOMEBREW_NO_ASK=1` via `env` and uses `prompt: askpass` on
  macOS upgrade steps.
- Hermes (`hermes`) never uses `sudo`.
- Platform filters such as `darwin` gate macOS-only commands including brew
  cask upgrades and `mas`.
- Yarn (`yarn`) updates only Yarn v1.
- NVM-based Node tooling loads NVM before running commands.
- Oh My Zsh (`omz`) uses its upgrade script with a `git pull` fallback.

To add or change a built-in updater, edit its embedded YAML manifest under
`internal/updater/builtin/`. Execution policy comes from manifest settings, not
from a Go table keyed by slug.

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

If macOS runner availability blocks a release, manually dispatch the CI workflow
for the tagged commit with `skip_macos=true`, let the Linux job pass, then rerun
the failed release workflow so its CI gate accepts that newer successful run.

When Go files change, also run the repository lint gate if available:

```bash
gg-lint scan --git-changes --fail-on=info
```

Exit `0` means clean. Exit `2` is a setup problem; report it instead of retrying
blindly. Fix findings in code rather than disabling rules.

## Conventions

Use Conventional Commits, lowercase type and description, no trailing period:

```text
<type>(<scope>): <short description>
```

Common types: `feat`, `fix`, `docs`, `refactor`, `test`, `ci`, `chore`, `build`.
Use a scope when it identifies the area, for example `cli`, `runner`,
`dashboard`, `selfupdate`, `updater`, or `release`.

- Keep packages focused; add a package comment explaining responsibility.
- Preserve cancellation: pass `context.Context` through checks and commands,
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
