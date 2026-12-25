# Gokupper — Agent Guide

Single static Linux (`amd64`/`arm64`) backup and disaster-recovery CLI for Docker hosts.
Pure Go stdlib (version and toolchain pinned in `go.mod`) with **zero third-party Go modules** (`CGO_ENABLED=0`, `-trimpath`, `-s -w`); host tools (`rclone`, GNU `tar`, `docker`, `sqlite3`, container DB CLIs via `docker exec`) are invoked, never vendored.

## Module Map
- `main.go` — CLI dispatch (`backup`, `discover`, `restore`, `list`, `status`, `verify`, `retention`, `doctor`, `apply-config`, `update`, `version`) and exit codes (`0` ok, `1` fatal, `2` usage, `3` incomplete backup, restore with sources missing from the set, or update available).
- `internal/backup` — preflight, concurrent streaming job runner (`r.mu` guards source state), interrupted-run `state/run.json` recovery, reporting.
- `internal/restore` — phased DR (files → images → volumes → containers → DBs → apps), `safetar.ValidateArchive`, `--root` (files only), multi-distro `--install-deps`.
- `internal/repo` — remote layout (`sets/`, `partial/`, `.gokupper-set`, two-phase commit, `latest.json` hint), verification, GFS + partial/incomplete retention.
- `internal/registry` — anonymous image lookup (stdlib HTTP) for `internal/discover`.
- `internal/discover` & `internal/dbs` — Docker/bind/SQLite (`O_NOFOLLOW`) discovery; PostgreSQL, MySQL/MariaDB, MongoDB, Redis/Valkey adapters.
- `internal/sqlite` — SQLite file header and `sqlite3` CLI message helpers shared by discovery, backup and restore.
- `internal/stream`, `internal/rclone`, `internal/dockerx` — tar/cmd streaming pipelines, rclone client (`extra_flags` propagated to all calls), Docker CLI wrapper.
- `internal/config`, `internal/status`, `internal/sysutil`, `internal/model`, `internal/update` — strict JSON config, anonymous `status.json`, flock/atomic writes/redacting logger, GitHub Releases self-updater.

## Host, Build & Release Rules
- **No local builds or tests on constrained live hosts (8 GB RAM):** never run `go build`, `go test`, `make build/vet/test/test-race/dist`, or `GOKUPPER_DOCKER_TESTS=1` on a live production server.
- **CI-only build & release:** `.github/workflows/build.yml` runs the privacy gate, `make vet test-race`, `arm64` cross-check, deterministic `.tar.gz` + `SHA256SUMS` packaging, the `docker-dr` job (`make test-docker`, real databases), and idempotent GitHub Releases on `vX.Y.Z` tags that need both jobs.
- **Live deployment:** static CLI + systemd timers under `/opt/gokupper` (not Docker Compose / GHCR). Upgrade hosts from GitHub Releases via `gokupper update --yes` or `install.sh`.

## Architectural & Safety Invariants
- **Zero Go dependencies:** keep `go.mod` stdlib-only. Its `toolchain` line decides which Go builds the releases; keep it on a supported, patched version (`govulncheck` must report nothing).
- **Mandatory encryption:** non-`crypt` rclone remotes are a fatal preflight error unless `allow_unencrypted_remote: true` (testing only).
- **Streaming & two-phase commit:** stream tar directly to rclone (only DB/SQLite dumps use `<home>/tmp` `0700`). Commit order: `.gokupper-set` → verified archives → `manifest.json` + `checksums.json` → `complete.json` → `latest.json`. `backup --source` writes under `partial/` and must never update `latest.json`.
- **Remote process budget:** every rclone call is a process that takes seconds on a cloud remote. Per archive a backup runs one `rcat` and one `cat`; everything else (listings, commit documents) must stay a constant number of calls per command: use `Repo.LoadSets`, `SetsIn` and `Sizes` instead of loops over `List`/`GetBytes`.
- **Upload verification:** `verify_upload` defaults to `reread` (SHA-256 of the stored object). `size` must still prove every archive with one listing before the commit documents are written. A failed read is retried on its own; it never triggers a second upload by itself.
- **Status codes:** `classify` works on error types (`rclone.CmdError`, `dockerx.ExecError`, `repo.ErrVerification`), never on message text, which quotes user paths and names. Wrap with `%w`.
- **Exit code 3 contract:** `gokupper.service` omits `3` from `SuccessExitStatus` so incomplete backups alert; `gokupper-update.service` allows `0 3` for `update --check`.
- **Config & read-only hygiene:** `config.Load` enforces `0600`, rejects unknown keys, and `Save` writes atomically. Read-only commands (`list`, `status`, `doctor`, `verify --quick`, `--dry-run`, `update --check`) must use `config.LoadReadOnly` and never chmod `config.json` or create `state/`/`logs/`/`tmp/`.
- **Concurrency & locking:** `backup` and `update` coordinate on `state/gokupper.lock`; `max_concurrent` is clamped to `16`.
- **Restore containment:** `safetar.ValidateArchive` rejects traversal, absolute paths, devices, FIFOs, setuid, non-dir setgid, and `SCHILY.xattr.security.*` (keep `--xattrs-exclude=security.*` on both tar capture and extract). `restoreSQLite` validates paths and masks modes to `0o0777`. Interrupted extraction/DB/SQLite restore blocks `--resume` until `--overwrite`.
- **Live targets:** `--root != /` requires `--files-only`. Without `--overwrite`, `checkDatabaseTargets` must pass (`Adapter.Occupied`, errors count as occupied) before the first DB import; new adapters implement `Occupied`.
- **Volumes and image defaults:** Docker fills an empty volume with image files at `docker create`. Named volumes (and the SQLite files in them) are therefore created with their recorded labels/options and filled before `compose create`; anonymous ones right after it. Their image files may be replaced only while `untouched` holds: made by this restore, no container with the volume ever started, fingerprint (`seeded`) unchanged. **A restore never deletes from a volume** without `--overwrite` (which only covers SQLite sidecars, and not while a running container uses the volume). Paths inside a volume go through `os.Root` or `symlinkAbove`.
- **Mounts:** `verifyMounts` compares what the containers see with the backup before anything starts. A new way to place data must keep that check meaningful. One backed-up volume has one target: `anonymousNow` and `checkVolumeDirs` refuse to merge two.
- **Resume:** the journal proves nothing about files. Finished sources of files run again (`again`) and only add what is missing, never replacing (`overwrite`); finished dumps are checked by `checkImportedDatabases`, and finished accounts are never applied again.
- **No silent gaps:** `Engine.finish` prints and records (`state/last-restore.json`) every requested source that is not restored and every differing file that was kept. Kept data in volumes and SQLite sources makes the result `incomplete` (exit 3). A failed source ends the restore after its phase. New reasons to skip data must go through `kept`, `unlinked`, `failures`, `missing`, `unverified` or `absent`.
- **Incomplete sets:** only `restore --set ID --allow-incomplete` uses `Repo.LoadIncomplete`. `LoadManifest`, `LoadSets`, latest resolution and retention must keep rejecting a set without `complete.json`.
- **Nested mounts:** `internal/discover/mounts.go` turns every filesystem below a source that no other source archives into a `requires_configuration` source; never downgrade it to a note.
- **`status.json` writes:** go through `status.Tracker` (`state/status.lock`, fresh re-read); `Save` must not write fields owned by `verify`/`restore`.
- **Self-updater security:** enforce HTTPS + allowlisted redirects, host-scoped `GITHUB_TOKEN`, mandatory `SHA256SUMS`, `<new> version` self-check, and `.prev` rollback. `GOKUPPER_UPDATE_API_BASE` must remain restricted to loopback hosts (`127.0.0.1`, `::1`, `localhost`).
- **SQLite locking:** the 10s busy cap applies only to WAL databases (rollback-journal DBs keep `timeouts.sqlite_busy_seconds`); `locked_fallback: "copy"` is permitted only when `-wal` and `-journal` are absent or empty.
- **Images:** never treat `RepoDigests` as proof that an image can be pulled; the containerd store sets it for local images too. `discover.mustSave` leaves an image out only with a recorded pull and an anonymous confirmation from its registry (`internal/registry`). Every error means "save it"; never ask a registry for a name the image was not pulled by.
- **Vanishing Docker objects:** list and inspect through `dockerx.inspectAll`. A second listing, not the error text, decides whether an object is gone or Docker is broken.
- **Bind volumes:** the files of a `type=none,o=bind` volume are in `device`; its mountpoint is empty while no container runs. Discovery uses `volumeFiles`, never `Mountpoint` directly.
- **DB adapter gotchas:** pass DB credentials via env/`password_file` and register literals with `Logger.AddSecret` (never CLI flags/logs). Preserve PostgreSQL `RestoreGlobals` skipping superuser password alters, MySQL `--raw` grants dumps, MongoDB `%20` password encoding, and Redis stale AOF cleanup before RDB restore.

## Privacy, Secrets & Testing
- **Public repo & CI privacy gate:** never commit `config.json`, `rclone.conf`, `.env`, tokens, secrets, real dumps, personal home-directory paths, private hostnames, or personal email domains (checked by `.github/workflows/build.yml`); never paste secrets/tokens into code or chat.
- **Anonymous telemetry:** `status.json` (`0644`) holds only counters, timings, versions, and enum error codes — never hostnames, paths, remote names, container names, or DB names.
- **Behavioral tests only:** write real behavioral tests (unit tests, E2E round trips in `e2e_test.go` / `e2e_update_test.go` using `:local:` fake rclone or loopback `httptest`, and opt-in `GOKUPPER_DOCKER_TESTS=1` on a clean Docker daemon). Execute test suites in GitHub Actions CI, never on a constrained live host.
