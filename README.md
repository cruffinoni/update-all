# update-all

`update-all` is a macOS and Linux CLI that updates the package managers and developer tools installed on your machine. Updaters are defined by YAML plugin manifests: built-in manifests are embedded in the binary, and external manifests can be loaded from an explicit plugin directory. It skips tools that are not installed, runs independent updates in parallel, and keeps system updates in a sequential pass. Some updaters require sudo depending on the packages being updated.

## Install

Install the latest GitHub Release binary:

```bash
curl -fsSL https://raw.githubusercontent.com/cruffinoni/update-all/master/install.sh | sh
```

The installer supports macOS and Linux on amd64 and arm64. It uses the shared [goreleasekit](https://github.com/cruffinoni/goreleasekit) installer contract: archives contain the `update-all` executable at the root and are verified against `checksums.txt`. Pass `--version VERSION` to install a specific release or `--dir DIR` to change the destination. Binaries and checksums are published on [GitHub Releases](https://github.com/cruffinoni/update-all/releases).

Build from a checkout:

```bash
go build -o update-all ./cmd/update-all
```

## Update

Run the built-in updater to fetch and verify the matching GitHub Release binary:

```bash
update-all update
```

The updater uses the shared goreleasekit release contract and installs only a newer stable release over the running binary. In an interactive run, `update-all` asks before installing a newer release. Declining a version suppresses that prompt until a newer release is available. Use `update-all update` to update immediately. Development builds report `dev` and cannot self-update; install a released binary with the installer instead.

## Usage

```bash
update-all
update-all --os
update-all --only BREW,NPM
update-all --skip CLAUDE
update-all --plugin-dir ./plugins
update-all --jobs 4
update-all --plain
update-all update
```

| Option | Description |
| --- | --- |
| `--os` | Include macOS or Linux system updates; sudo may be required depending on the packages updated. |
| `--only SLUGS` | Run only the comma-separated updater slugs; matching is case-insensitive. |
| `--skip SLUGS` | Skip the comma-separated updater slugs; matching is case-insensitive. |
| `--plugin-dir DIR` | Load external YAML plugin manifests from `DIR`. No external directory is scanned by default. |
| `--jobs N` | Set the maximum number of parallel workers. |
| `--plain` | Disable the inline progress dashboard and use line output. |
| `--color MODE` | Colorize results: `auto` (default, interactive terminals only), `always`, or `never`. `auto` honors `NO_COLOR`, `TERM=dumb`, and `CI`. |
| `--log-file PATH` | Write every tool's complete output to a plain-text log (mode 0600), in addition to the terminal output. |
| `--uninstall-agent` | Remove a scheduler installed by an earlier version. |
| `--version`, `-v` | Show the CLI version. |
| `update` | Update `update-all` from GitHub Releases. |

The final report colors each result green, red for failures, and yellow for cancelled jobs; the check and cross glyphs carry the same information without color. Set `--color=never` or `NO_COLOR=1` to disable it.

Use `--log-file PATH` (or `UPDATE_ALL_LOG_FILE`) to keep the full output of every tool, including lines the dashboard and failure report do not show. The log is truncated on each run, written with mode `0600`, and passwords captured for sudo are redacted. A failed job reports the output of the command that failed, with the command line in the header, instead of the combined tail of the whole job.

On an interactive terminal, `update-all` shows an inline progress dashboard with per-job status, elapsed time, and up to five recent output lines per running job. Use `--plain` or `UPDATE_ALL_PLAIN=1` to force line output; non-interactive output automatically stays line-oriented. Press Ctrl+C to cancel running updates; a second Ctrl+C exits immediately.

Before the dashboard starts, `update-all` checks all selected updater manifests, after applying `--only` and `--skip`. A check that exits `1` means the tool is unavailable and is skipped; any other non-zero exit or timeout is a probe failure warning. Checks are limited to five seconds and must not modify the system. If checking takes longer than a moment, an interactive run shows a transient status line on stderr and then a one-line availability summary; probe failures are reported there as warnings. `--plain`, `TERM=dumb`, and non-interactive runs skip the status line but keep the warnings.

Use `update-all --help` for help and `update-all completion` to generate shell completion scripts. Options can also be set with environment variables using the `UPDATE_ALL_` prefix, for example `UPDATE_ALL_JOBS=4`, `UPDATE_ALL_LOG_FILE=/tmp/update-all.log`, or `UPDATE_ALL_PLUGIN_DIR=./plugins`. Explicit command-line flags take precedence. There is no config file.

## Updater manifests and plugins

Each updater is one YAML manifest. Built-in manifests are embedded in the binary under `internal/updater/builtin/*.yaml`; external manifests are loaded only when `--plugin-dir DIR` or `UPDATE_ALL_PLUGIN_DIR` is set. The filename stem is the lowercase slug used as the updater key and as the case-insensitive `--only`/`--skip` selector, so `--only BREW` matches `brew.yaml`. Filenames must be lowercase; uppercase or mixed-case filenames are rejected, not normalized, so behavior is identical on case-sensitive and case-insensitive filesystems.

A manifest requires `version: 1`, `name`, `description`, a Bash `check` script, and either an `update` Bash block or an ordered list of update steps. Optional settings live under `execution`: `mode` (`sequential` by default, or `parallel`), `order`, `requires_os`, `shell` (`bash` by default, or `login` for update steps via `bash -lc`), `continue_on_error` (default `true`), `error_lines` (default `20`), and `env`. Availability checks always run in non-login Bash so user profiles cannot affect probing. List steps require `run` and may set `platforms` (GOOS strings) and `prompt` (`auto`, `sudo`, or `askpass`).

External manifests run in their own manifest directory under the invoking user's account. They cannot request privileged `prompt: sudo` or `prompt: askpass` steps; those helpers are available only to embedded manifests. External update steps use non-login Bash by default, but may request `shell: login`; availability checks always run non-login Bash.

A minimal external manifest, for example `plugins/example.yaml`:

```yaml
version: 1
name: Example Tool
description: Update the Example CLI
check: |
  command -v example >/dev/null 2>&1
execution:
  mode: parallel
update:
  - run: example self-update
    platforms: [linux, darwin]
```

Run it with `update-all --plugin-dir ./plugins --only example`. Executing updates runs sequential updaters first, then parallel updaters bounded by `--jobs`, and finally the separate built-in `--os` pass when enabled. Sequential failures do not block later updaters, and `order` controls ordering only; there is no dependency graph. The `--os` pass, version reporting, and `update-all update` self-update are built into Go.

### Built-in updaters

| Slug | Name | Notes |
| --- | --- | --- |
| `brew` | BREW | Formulae and casks; sequential; sets `HOMEBREW_NO_ASK=1`; uses askpass for macOS upgrades. |
| `apt` | APT | System packages; sequential; requires `--os`. |
| `snap` | SNAP | Snap packages; requires `--os`. |
| `flatpak` | FLATPAK | Flatpak packages. |
| `mas` | MAS | Mac App Store; macOS only. |
| `npm` | NPM | Global npm packages; loads NVM tooling when present. |
| `pnpm` | PNPM | Global pnpm packages; loads NVM tooling when present. |
| `yarn` | YARN | Global Yarn v1 packages only; loads NVM tooling when present. |
| `pipx` | PIPX | pipx packages. |
| `rust` | RUST | Rust toolchain via rustup. |
| `cargo` | CARGO | Cargo-installed binaries. |
| `asdf` | ASDF | asdf plugins. |
| `mise` | MISE | mise toolchain. |
| `tailscale` | TAILSCALE | Tailscale client. |
| `hermes` | HERMES | Hermes Agent CLI; never uses sudo. |
| `claude` | CLAUDE | Claude CLI. |
| `omz` | OMZ | Runs Oh My Zsh's upgrade script, falling back to `git pull --rebase --autostash`. |

Homebrew 6 asks `Do you want to proceed with the upgrade? [y/n]` before upgrading. Because `update-all` runs unattended, the `brew` manifest sets `HOMEBREW_NO_ASK=1`; confirmation prompts printed by an updater are answered automatically as a fallback, whether the tool terminates the prompt line or not.

On macOS, a cask upgrade can require sudo on its own: Homebrew removes the old cask files with `sudo`, for example when upgrading Miniconda. The brew upgrade commands therefore run in a dedicated session without a controlling terminal, and update-all provides itself as Homebrew's `SUDO_ASKPASS` helper whenever it can prompt on a terminal, even if `SUDO_ASKPASS` is already set. A headless run falls back to the configured askpass program. Nothing is asked up front; when sudo requests a password, update-all pauses the dashboard, prompts without echo for each request sudo makes, and the upgrade continues. The request is only answered when the connecting process is this very binary and belongs to the setuid-root `sudo` of the running brew session, so a task script cannot receive the password by replacing the helper. The prompt shows the sudo command when it can be read, and otherwise the brew command being run, so you can see what the password authorizes. Passwords are redacted from the dashboard and reports. A credential verified earlier in the same run, for example by `--os`, is reused once for Homebrew so the run does not ask twice; if sudo rejects it, the prompt appears again. If no terminal is available, the run fails with Homebrew's own error and a hint to run the failing `brew` command directly in a terminal; never run `brew` itself with `sudo`.

Set `UPDATE_ALL_KEEP_ASKPASS=1` to keep a configured `SUDO_ASKPASS` program instead of update-all's built-in prompt when a terminal is available. `UPDATE_ALL_ASKPASS_DEBUG=1` explains refused helper requests on stderr.

Hermes updates and dependency repairs run as the installation owner. The updater does not use `sudo` for Hermes commands, avoiding root-owned files that can prevent the unprivileged gateway from starting. Elevated privileges are reserved for system-level updater operations.

With `--os`, macOS runs `sudo softwareupdate -l` and `sudo softwareupdate -ia --verbose`. Linux runs `sudo apt full-upgrade -y` and `sudo apt autoremove -y`. The OS pass remains built into Go and runs after the manifest updaters.

## Development

The CLI uses Cobra and Viper. The application is under `cmd/update-all` and responsibility-specific packages are under `internal/`. Built-in updaters live as embedded YAML in `internal/updater/builtin/`; to add or change one, edit its manifest. Execution policy comes from manifest fields rather than a Go table keyed by slug.

```bash
go test ./...
go build ./cmd/update-all

# End-to-end PTY smoke tests (Linux and macOS)
go test -tags smoke -count=1 ./internal/smoke
```

The smoke suite needs a PTY. The tmux and screen cases skip when those tools are absent; set `SMOKE_REQUIRE_MULTIPLEXERS=1` to make their absence a failure.

Releases are built by [goreleasekit](https://github.com/cruffinoni/goreleasekit) from `v*` tags. Validate the configuration and build a local snapshot with:

```bash
goreleaser check
goreleaser release --snapshot --clean
```

The snapshot is written to the ignored `dist/` directory and contains Linux and macOS archives plus `checksums.txt`.
