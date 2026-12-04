# Changelog

All notable changes to this project are documented here.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [1.1.0] - 2026-12-05

First public open-source release. Gokupper is a single static Linux binary (zero
third-party Go modules) that backs up a Docker host to an encrypted rclone
remote and can rebuild it from scratch.

### Added

- `gokupper update`: self-update from GitHub Releases with strict SemVer
  comparison, host-scoped `GITHUB_TOKEN`, HTTPS/allowlist redirect enforcement,
  mandatory `SHA256SUMS` verification, `<new> version` self-check,
  `gokupper.lock` coordination, and atomic binary swap with `.prev` rollback.
- `gokupper-update.service` / `gokupper-update.timer`: optional nightly
  self-update unit (04:30 with randomized delay), managed via `update.enabled`
  and `update.on_calendar` in `gokupper apply-config` (opt-in, off by default).
- `backup --ignore-journal`: operator escape hatch to clear a stale
  `state/run.json` recovery journal when needed.
- `sqlite.locked_fallback`: optional `"copy"` fallback when a SQLite database
  holds an exclusive lock and its `-wal` file is empty (default remains
  `"fail"`).
- `databases[].force`: back up a database instance skipped by default (such as a
  cache-only Redis without RDB/AOF persistence).
- `retention.partial_daily`, `retention.incomplete_keep_max`, and
  `retention.incomplete_max_age_days`: manage retention of `--source` partial
  sets and bound accumulated incomplete sets.
- `timeouts.sqlite_busy_seconds`: configurable SQLite busy timeout (default
  `300` seconds) plus `DATABASE_LOCKED` status classification.
- `rclone.extra_flags`: applied consistently across every rclone subcommand.
- Public documentation set: `README.md`, `SECURITY.md`, `LICENSE` (Apache-2.0),
  this changelog, sanitized `config.example.json`, and a CI privacy gate.

### Fixed

- Partial sets created via `backup --source` (stored under `partial/`) are now
  restorable (`restore --set`), verifiable (`verify --set`), listed (`list`),
  and pruned by `retention`.
- `RecoverInterrupted` no longer permanently deadlocks future backups if a
  stopped container was removed (`No such container`) before recovery ran.
- Running bind-mounted database data directories whose probe failed are now
  blocked and excluded from parent archives instead of being archived raw and
  inconsistently reported as `protected`.
- SQLite `PRAGMA integrity_check` / `quick_check` no longer fails backups or
  restores when a database uses a custom application collation (e.g., `unicase`);
  an unsupported collation is recorded as a warning while genuine corruption
  still fails.
- SQLite `.backup` destination paths no longer break when the temporary
  directory contains an apostrophe, and pre-backup space checks include `-wal`
  sidecar sizes.
- `rclone about` `-1` unknown sentinels are normalized to `null` while genuine
  over-quota negative free space (`total > 0 && free <= 0`) blocks preflight
  cleanly with `REMOTE_STORAGE_FULL` and removes the empty run journal so the
  next run does not report a false `PREVIOUS_RUN_INTERRUPTED`.
- Read-only commands (`restore --dry-run`, `list`, `doctor`, `verify --quick`,
  `retention --dry-run`) no longer create `state/`, `logs/`, or `tmp/`.
- `restore --install-deps` now detects `apt-get`, `dnf`, `yum`, `zypper`, and
  `pacman`, installs Docker Compose v2 instead of v1, and re-probes tools after
  installation.
- `restore --root` now rebases Docker Compose `--project-directory` and `-f`
  paths under the target root.
- `restore --path` is now honored even when `rclone.remote` is already
  configured.
- `restoreSQLite` and `restoreDB` now use the `extracting` crash guard so
  interrupted restores require explicit `--overwrite` on `--resume`.
- Discovered database passwords are now registered with `Logger.AddSecret` for
  redaction, and `Logger` reuses a single open file descriptor under its mutex.
- `install.sh` no longer enables the backup timer on an unconfigured example
  config; `uninstall.sh` stops active services and cleans up both timer units.

### Changed

- `gokupper version` defaults to `dev` for untagged builds; `Makefile` and
  `build.sh` inject both `main.version` and `main.updateRepo`.
- `gokupper.service` sets `TimeoutStopSec=5min`.
- CI runs `pull_request` checks, `go vet`, `go test -race`, arm64 cross-compile
  verification, a privacy leak gate, and packages the self-update systemd units.

## [1.0.1] - 2026-11-26

### Fixed

- Missing container images (`docker rmi -f`) no longer abort `docker image inspect`
  and full backups; affected image sources are reported as unsupported.

## [1.0.0] - 2026-11-26

### Added

- Initial release: discovery of containers, volumes, bind mounts, SQLite files
  and PostgreSQL / MySQL-MariaDB / MongoDB / Redis instances, plus host paths
  and system configuration.
- Consistent database dumps with per-instance credential discovery, container
  stop strategies where an application needs one, and gzip-compressed tar
  archives streamed to an rclone remote.
- Set/manifest/checksum repository format with `latest.json`, `verify`,
  `retention` (grandfather-father-son), `list` and `status`.
- Disaster recovery: `restore` with phase-ordered, resumable, checksum-verified
  extraction, Docker volume and image recreation, and database import.
- `doctor` preflight and `backup --dry-run` planning output.
- systemd `gokupper.service` / `gokupper.timer` and `apply-config` to sync
  `schedule.on_calendar` into a timer drop-in.

[Unreleased]: https://github.com/GokhanOfficial/Gokupper/compare/v1.1.0...HEAD
[1.1.0]: https://github.com/GokhanOfficial/Gokupper/compare/v1.0.1...v1.1.0
[1.0.1]: https://github.com/GokhanOfficial/Gokupper/compare/v1.0.0...v1.0.1
[1.0.0]: https://github.com/GokhanOfficial/Gokupper/releases/tag/v1.0.0
