# Changelog

All notable changes to this project will be documented in this file.

## [Unreleased]

### Fixed
- Keep Hermes updates and dependency repairs running as the installation owner to avoid root-owned files in the user-owned installation.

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
