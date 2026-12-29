# Changelog

All notable changes to this project are documented here.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [1.4.0] - 2026-12-29

Backups of hosts with many small SQLite databases take far fewer remote calls.
**A set with shared archives needs 1.4.0 or newer to restore.**

### Changed

- Small SQLite databases now share bounded archives automatically. Backup,
  verification and restore make remote calls per archive. Every database
  keeps its own snapshot, checksum, source ID and restore report.
- **Update recovery binaries** before restoring sets with shared archives.
  Older readers reject the named `format_version`. Existing sets and
  `config.json` remain valid.

### Fixed

- With `verify_upload: "size"`, SQLite uploads are now checked before the
  parent archive excludes their databases and sidecars.
- Partial backups no longer count unselected sources as failures in `status.json`.

## [1.3.0] - 2026-12-25

Restores that say what they did not restore. Existing sets stay valid and `config.json`
needs no changes. **Scripts that call `restore` must expect exit code 3**, see "Changed".

### Added

- `restore --set ID --allow-incomplete` restores what an incomplete set does have.
  One source that failed no longer makes the other archives of a set unreachable.
  The manifest, checksums and archives are still verified, and such a set is never
  chosen automatically.
- Every restore prints its plan and ends with the sources that were not restored and
  the existing files that were kept although they differ from the backup. The same
  report is written to `state/last-restore.json`.
- `checksums.json` records the SHA-256 of the manifest, so the manifest of an
  incomplete set can be verified. Older versions ignore the field.

### Changed

- **`restore` exits 3** when nothing failed but requested data is not on the host: the
  set has no archive of a source, for example a volume on NFS, or a volume or SQLite
  database kept different data because `--overwrite` was not given. It used to exit 0
  without a word. `last_restore_result` is `incomplete` in that case.
- `--resume` downloads finished files, volumes and SQLite databases again and compares
  them with the host. It adds what is missing and never replaces what was changed. An
  imported database that is empty now is reported as not verified.
- A SQLite database in a volume that a running container uses is not written, also not
  with `--overwrite`. Stop the container first.
- A container that ran at backup time and does not come back is reported, with exit code 3.
- A failed source now ends the restore after its phase, as documented. Volumes and
  SQLite databases used to be restored even after the files phase had failed.

### Fixed

- **Image defaults replaced backed-up files in Docker volumes.** Docker copies the
  files of an image into an empty volume when the container is created, and the
  restore then kept them as existing files, SQLite databases included, and reported
  success. If you restored volumes with an earlier version, compare their content
  with the backup.
- The data of an anonymous volume was restored to a volume that no container used.
- The data of a local volume with the options `type=none,o=bind` was written below
  its mount point, where the container could not see it.
- Volumes are created before `compose create` with the labels and options they had.
  External volumes used to be missing, which made Compose fail.
- `--resume` skipped sources whose files, volume or database had been lost since the
  interruption, and reported them as restored.
- Containers could start with other data than the restored one, because the compose file
  of the host names a different volume, subpath or directory, or a mount that covers it. The restore now
  compares the mounts before it starts anything.
- A SQLite database was called identical although a write-ahead log next to it held more
  transactions.
- A hard link in an archive was created with the content of an existing file that had
  been kept.
- A failed `tar` could be retried with `--resume` although it had already written files.
- A second restore replaced `config.json.restored` and `restored-systemd` of the first.
  Later ones now get a number.
- A symlink inside a volume could lead the restore to write outside of it.
- A leftover `-wal`, `-shm` or `-journal` file next to a missing SQLite database was
  deleted without `--overwrite`. The restore now stops and names it.
- An empty volume gets the owner and mode of its directory from the backup.

## [1.2.1] - 2026-12-25

More complete backups. Existing sets stay valid and `config.json` needs no changes.

### Changed

- **Backups can grow.** Images that cannot be pulled again without a login are saved,
  not only those without a repository digest. Run `gokupper backup --dry-run` after
  upgrading to see which images are added and how large they are.
- `discover`, `doctor` and `backup` ask the registries of pulled images whether the
  image is still available. `save_custom_images: false` turns this off.
- A bind volume in use whose host directory is missing is `requires_configuration`, so
  the backup is incomplete (exit 3). It used to be an empty archive in a complete set.

### Fixed

- **Locally built images were not backed up with the containerd image store**, the
  default of new Docker installations. They have a repository digest there and were
  taken for images that can be pulled.
- **Volumes with the options `type=none,o=bind` were backed up empty while no container
  was running**, also when Gokupper had stopped the container itself, and always with
  rootless Docker. Their files and SQLite databases are now read from the host
  directory. Check older sets for empty archives of such volumes.
- A container, volume or network that was removed between listing and inspecting
  stopped the whole backup.

## [1.2.0] - 2026-12-23

Safer restores, and much shorter runs on cloud remotes. Existing sets stay valid
and `config.json` needs no changes. **Run `gokupper doctor` after upgrading**, see
"Changed".

### Security

- Releases are built with Go 1.26.12. Go 1.22 no longer receives fixes, and 45
  known vulnerabilities of its standard library were reachable from Gokupper.
- `restore --root DIR` is refused without `--files-only`. It used to redirect
  files only, so a rehearsal restored volumes and databases on the live host.
- A restore no longer imports into a PostgreSQL, MySQL/MariaDB, MongoDB or
  Redis/Valkey target that already holds data unless `--overwrite` is given. All
  targets are checked before the first import. The raw data volume of a stopped
  database is protected in the same way.

### Added

- `status.json`: `retention_ok`, `last_verify_at`, `last_restore_result` and the
  error code `RETENTION_FAILED` (status schema 2).
- `verify_upload`: `"size"` replaces the download of every uploaded archive with
  one listing. The default `"reread"` keeps the full check. Versions before 1.2.0
  reject a `config.json` that contains this key.
- CI backs up, destroys and restores real database containers; releases depend
  on it. `make test-docker` runs the same tests.

### Changed

- Far fewer rclone processes, each of which takes seconds on a cloud remote. With
  30 sets, `list` runs 5 instead of 188 and `verify --quick` 4 instead of 52; a
  backup of 14 archives runs 50 instead of 150. Verifying an archive takes one
  process instead of three.
- Compressed data reaches rclone in 64 KiB blocks instead of about 240 bytes at a
  time, which saves about a third of the CPU time of that stage.
- **Backups can become incomplete (exit 3) after upgrading.** A filesystem mounted
  below a source is not part of its archive. This was only a note in the manifest
  of a complete set; now it is `requires_configuration` until the mount point is
  in `host_dirs` or `exclude.paths`. Run `gokupper doctor` after upgrading.
- `verify` records `last_verify_at` instead of `last_restore_test_at`, which now
  means a successful `restore --files-only --root DIR` of a whole set. Existing
  values are moved.

### Fixed

- A container's bind mount on a filesystem mounted below a project was considered
  covered by that project and was in no archive. It now gets its own.
- MongoDB servers with a dumped `admin` database could not be restored:
  `mongorestore` rejects `--restoreDbUsersAndRoles` in that form.
- A database restore could reach the temporary server that official images run
  during their first start.
- `verify`, `restore` and a concurrent `backup` no longer overwrite each other's
  fields in `status.json`.
- One set that cannot be deleted no longer keeps other expired sets alive.
- An interrupted `restore` stops at once. It used to wait out the retries of every
  remaining source.
- Downloads of a `restore` back off after rate limiting like uploads do.
- A `restore` checks the free space for unpacked database dumps, not only for the
  compressed archives, and no longer asks for twice the size of file archives.
- Restoring Redis/Valkey no longer loads the whole snapshot into memory.
- A connection that breaks while an upload is verified no longer repeats the dump
  and the upload.
- Error codes in `status.json` no longer depend on words such as `auth` or `rclone`
  in the names of projects and paths.
- A disk that fills up during a database dump is reported as
  `INSUFFICIENT_DISK_SPACE`, and the dump is not repeated.
- A password read from `databases[].password_file` no longer influences the
  `config_sha256` of the manifest.

## [1.1.2] - 2026-12-12

Resilience release for remote rate limiting. No configuration changes are required.

### Fixed
- When `rclone rcat` fails mid-stream (for example HTTP 429), the producer's
  `broken pipe` no longer hides the real cause; the rclone error is reported,
  classified as `STORAGE_UNAVAILABLE` and drives the backoff.

### Changed
- Rate-limit errors (HTTP 429, `rateLimitExceeded`, 503, ...) now back off
  exponentially from 30s up to 5 minutes with up to 20% jitter, and honor a
  numeric `Retry-After`.
- Parallel uploads share a cooldown gate so one 429 pauses new uploads.
- An archive that exhausts its retries on a rate-limit error gets one extra
  attempt after the other independent archives finish.

### Added
- `gokupper discover --suggest-excludes` prints optional exclusions for
  disposable data (caches, temp dirs, logs, sockets).

## [1.1.1] - 2026-12-05

Security and correctness patch release. No configuration changes are required.

### Security

- `safetar` (`ValidateArchive`) now refuses setuid bits, setgid bits on
  non-directories, `SCHILY.xattr.security.*` PAX xattrs (file capabilities /
  MAC labels), and FIFOs before extraction; `stream.TarArgs` and `tarExtract`
  also pass `--xattrs-exclude=security.*` so new backups never record
  `security.*` xattrs while preserving benign POSIX ACLs and shared `g+s`
  directories. (Note: existing pre-1.1.1 archives containing setuid/setgid
  executables, `security.*` xattrs, or FIFOs will now be refused on restore.)
- `restoreSQLite` validates `Source.Path` and `Meta["volume_relpath"]` against
  path traversal and masks restored file modes to `0o0777`, so a crafted
  manifest or `meta.json` cannot write outside the target or set special bits.
- `GOKUPPER_UPDATE_API_BASE`, the updater's test hook, is now restricted to
  loopback hosts (`127.0.0.1`, `::1`, `localhost`) and rejects everything else
  with an explicit error, so a rogue environment variable can never redirect
  `gokupper update` — or leak `GITHUB_TOKEN` — to an external host.
- `Config.Save` writes atomically (temp file, `fsync`, rename), so an
  interrupted `apply-config` can no longer truncate `config.json`.
- `SECURITY.md` now documents that `0600` is enforced by `Load` (write/active
  commands) while strictly read-only commands use `LoadReadOnly` and never
  chmod the file.

### Fixed

- `prepInventory` marshals a snapshot of the discovered sources taken under
  `r.mu`, removing a data race with worker goroutines that update
  `Source.State`/`Reason`/`Notes` during stage 0 under `max_concurrent > 1`.
- SQLite backups read the 100-byte header to distinguish WAL from
  rollback-journal databases: a blocked `-readonly` reader only caps
  `.timeout` to 10s on a WAL database (where it proves a permanent exclusive
  lock), while a rollback-journal database keeps the full
  `timeouts.sqlite_busy_seconds`, so transient `BEGIN EXCLUSIVE` locks succeed
  again instead of being misclassified as `DATABASE_LOCKED`.
- An unknown `backup --source` id now records `BACKUP_FAILED` and finishes the
  run, instead of leaving `status.json` stuck at `state: "running"`.
- `storage.last_set_bytes` reports the set that just finished instead of
  lagging one run behind, and `systemctl show` is bounded by a 5s timeout so a
  wedged D-Bus can never hang a backup.
- `backup --ignore-journal` now logs the container IDs that may still be
  stopped at `MANUAL ACTION REQUIRED` visibility before it discards the
  journal.
- MySQL 8 users/grants dumps pass `--raw` to `mysql`, preventing batch mode
  from escaping binary salt bytes inside `caching_sha2_password` hashes and
  making `users.sql` cleanly replayable on restore.
- PostgreSQL `RestoreGlobals` skips `ALTER ROLE`/`ALTER USER ... PASSWORD` for
  the container's superuser so replaying `globals.sql` no longer overwrites the
  target cluster's superuser password and locks out subsequent `psql` commands.
- MongoDB URIs percent-encode spaces as `%20` (instead of `+`) in userinfo,
  fixing authentication for passwords containing spaces.
- MySQL, PostgreSQL and Redis honor non-default container ports and sockets
  (sniffed from container args/env) plus the new `databases[].port` /
  `databases[].socket` overrides; Redis also falls back to `valkey-cli`.
- Redis restore clears stale `appendonlydir` and `appendonly.aof*` before RDB
  import so old AOF state cannot shadow the restored `dump.rdb`, and treats
  renamed `CONFIG` commands as supported rather than `cache_only`.
- `restore` preflight fetches remote archive sizes in one recursive
  `rclone lsjson -R` call instead of one remote RPC per archive, cutting large
  multi-archive `--dry-run` and preflight checks from tens of minutes to
  seconds, and fixes the plan header's archive count.
- `restore --resume --overwrite` now matches the documented contract for an
  interrupted extraction, SQLite replacement or database import.
- `restore --install-deps` refreshes the package index (`apt-get update`,
  `pacman -Sy`) before installing, so a fresh host can install missing tools.

### Changed

- `performance.max_concurrent` is now clamped to a maximum of `16` during config
  validation.
- README documents `databases[].port` and `databases[].socket`, the loopback
  restriction on `GOKUPPER_UPDATE_API_BASE`, and the `--install-deps` index
  refresh.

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

[Unreleased]: https://github.com/GokhanOfficial/Gokupper/compare/v1.4.0...HEAD
[1.4.0]: https://github.com/GokhanOfficial/Gokupper/compare/v1.3.0...v1.4.0
[1.3.0]: https://github.com/GokhanOfficial/Gokupper/compare/v1.2.1...v1.3.0
[1.2.1]: https://github.com/GokhanOfficial/Gokupper/compare/v1.2.0...v1.2.1
[1.2.0]: https://github.com/GokhanOfficial/Gokupper/compare/v1.1.2...v1.2.0
[1.1.2]: https://github.com/GokhanOfficial/Gokupper/compare/v1.1.1...v1.1.2
[1.1.1]: https://github.com/GokhanOfficial/Gokupper/compare/v1.1.0...v1.1.1
[1.1.0]: https://github.com/GokhanOfficial/Gokupper/compare/v1.0.1...v1.1.0
[1.0.1]: https://github.com/GokhanOfficial/Gokupper/compare/v1.0.0...v1.0.1
[1.0.0]: https://github.com/GokhanOfficial/Gokupper/releases/tag/v1.0.0
