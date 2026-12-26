# Changelog

All notable changes to this project will be documented in this file.

## [3.1.1] - 2026-12-26

### Added
- Version bump to 3.1.1

## [3.1.0] - 2026-12-26

### Added
- Version bump to 3.1.0

## [3.0.10] - 2026-12-17

### Added
- Version bump to 3.0.10

## [3.0.9] - 2026-12-17

### Added
- Version bump to 3.0.9

## [3.0.8] - 2026-12-15

### Added
- Version bump to 3.0.8

## [3.0.7] - 2026-12-14

### Added
- Version bump to 3.0.7

## [3.0.7-dev.1] - 2026-12-14

### Added
- Version bump to 3.0.7-dev.1

## [3.0.6] - 2026-12-13

### Added
- Version bump to 3.0.6

## [3.0.5] - 2026-12-12

### Added
- Version bump to 3.0.5

## [3.0.4] - 2026-12-12

### Added
- Version bump to 3.0.4

## [Unreleased]

### Added
- Report slow pre-flight tool probes with a transient status line and a one-line availability summary on interactive terminals; timed-out and failed probes print warnings on stderr.

### Changed
- Use goreleasekit v0.1.0. The automatic update check only runs for release
  builds (`buildinfo.IsRelease`), so development, local and GoReleaser snapshot
  builds no longer contact GitHub or announce a bogus update.
- Mark GoReleaser snapshots with `-X .../buildinfo.snapshot={{ .IsSnapshot }}`
  and call the release workflow at `@v0.1.0`.

### Fixed
- Recognize sudo password prompts across Linux distributions and other Unix variants, including sudo's `[sudo] password for <user>:` and sudo-rs prompts, and normalize the sudo prompt for interactive runs so `--os` no longer hangs waiting for a password.
- Homebrew's sudo prompt shows the brew command when the root sudo argv cannot be read, reuses the credential verified earlier in the same run so `--os` does not prompt twice, and still offers the recovery hint when sudo's own messages are localized. Long `TMPDIR` values fall back to a short socket path, stale askpass session directories are swept, and repeated failed prompts are capped.
- The `askpassstub` build refuses to relax verification in release binaries.
- Availability checks now return a reason (not installed, timed out, or failed) instead of a boolean, so timeouts and probe failures are reported instead of silently skipping tools.
- Homebrew cask upgrades no longer hang on a hidden `Password:` prompt. On macOS, `brew upgrade` and `brew upgrade --cask --greedy` run in a session without a controlling terminal and use update-all as Homebrew's `SUDO_ASKPASS` helper: the password is requested only when sudo asks, typed without echo, and delivered only to this binary when run by the setuid-root sudo of the active brew session. When readable, the prompt shows the command sudo is about to run. Passwords are redacted from the dashboard and reports. Without a terminal, the run fails with Homebrew's error and a hint to run the failing `brew` command directly.
- Homebrew 6 enables ask mode by default and blocks on `Do you want to proceed with the upgrade? [y/n]`; the `BREW` updater now runs brew with `HOMEBREW_NO_ASK=1`. The prompt auto-answer also inspects completed output lines, so a prompt printed with a trailing newline can no longer stall a run.

## [3.0.3] - 2026-12-12

### Added
- Version bump to 3.0.3

## [3.0.2] - 2026-12-12

### Added
- Colorized results in the final report: successes green, failures red, cancelled jobs yellow. `--color auto|always|never` (env `UPDATE_ALL_COLOR`) controls it; `auto` honors `NO_COLOR`, `TERM=dumb`, and `CI`.
- Dashboard job rows right-align the pid and a compact silence marker (`⏸ 34s`), shown only while the job has gone quiet, so metadata no longer reads as command output.

### Changed
- Long dashboard commands are elided at word and path boundaries instead of being cut mid-token, and metadata yields to the command on narrow terminals.

### Fixed
- Repeated brew upgrade counts are deduplicated in the report summary instead of being listed once per command.

## [3.0.1] - 2026-12-11

### Added
- Inline progress dashboard with per-job status, elapsed time, PID, silence notices, and up to five recent output lines per running job.
- `--plain` flag and `UPDATE_ALL_PLAIN` environment variable for line-oriented output.
- End-to-end PTY smoke-test harness covering dashboard rendering, fallbacks, failures, cancellation, sudo prompts, and version timeouts.

### Changed
- Adopt goreleasekit v0.0.1 for the release workflow, installer, build metadata, and self-updates.
- Publish `checksums.txt` and use it for install and update verification. The installer now supports `--version` and `--dir`; the old checksum filename and installer environment variables are no longer used.
- Release builds are gated on a successful CI run for the tagged commit and snapshot smoke tests before publication.

### Fixed
- Keep Hermes updates and dependency repairs running as the installation owner to avoid root-owned files in the user-owned installation.
- Cancel running updates with Ctrl+C, stopping process groups and exiting with status 130.
- Cap version probes at five seconds so the final report cannot hang.

## [3.0.0] - 2026-10-14

### Added
- Go CLI with Cobra commands and Viper environment configuration.
- GitHub Releases for macOS and Linux binaries with SHA-256 verification.
- GoReleaser workflow for amd64 and arm64 builds.

### Changed
- Use Go as the implementation and GitHub Releases for installation and self-updates.
- Remove background and scheduled update features: `--background`, `--install-agent`, the `logs` command, daily idempotency, notifications, and sudo keepalive. `--uninstall-agent` remains to clean up schedulers installed by earlier versions.

## [2.0.10] - 2026-10-01

### Added
- Version bump to 2.0.10

### Fixed
- Fix Python traceback during sudo verification on macOS: when a fresh PTY cannot become the controlling terminal (`TIOCSCTTY` EPERM), the bootstrap now reports it to the parent, which retries on a different PTY instead of streaming the error.


## [2.0.9] - 2026-09-27

### Added
- Version bump to 2.0.9


## [2.0.8] - 2026-09-24

### Added
- Version bump to 2.0.8


## [2.0.7] - 2026-09-20

### Added
- Version bump to 2.0.7


### Fixed
- Fix sudo password retries reported on Ubuntu 26.04.1 LTS: request a fresh password after "Authentication failed, try again." instead of reusing the rejected credential.

## [2.0.6] - 2026-09-14

### Added
- Version bump to 2.0.6


## [2.0.2] - 2026-07-21

### Added
- Version bump to 2.0.2


## [2.0.1] - 2026-07-21

### Added
- Version bump to 2.0.1


## [2.0.0] - 2026-07-19

### Added
- Version bump to 2.0.0
