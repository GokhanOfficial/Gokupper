# Gokupper

Automated backup and disaster recovery for a single Linux host running Docker.
One static binary with no runtime dependencies and no third-party Go modules:
it discovers what is worth protecting, streams it to an encrypted rclone
remote, and can rebuild the host from that remote.

Gokupper is built around two rules that shape the whole design:

- **A backup you cannot restore is not a backup.** Every archive is checksummed
  on upload and re-verified on restore. A set is only marked complete, and only
  promoted to `latest.json`, once every required source succeeded.
- **Never lie about failure.** A run that lost a source exits non-zero and stays
  out of `latest.json`, so the previous good set keeps serving restores.

Contents: [Architecture](#architecture) ·
[What gets backed up](#what-gets-backed-up) ·
[Requirements](#requirements) ·
[Quick start](#quick-start) ·
[CLI reference](#cli-reference) ·
[Configuration](#configuration) ·
[Disaster recovery](#disaster-recovery) ·
[Security model](#security-model) ·
[Monitoring](#monitoring) ·
[Building from source](#building-from-source)

## Architecture

```
                 ┌──────────────────────────────────────────────────────────┐
 config.json     │  discover     dump/archive        verify      publish    │
 (policy only)   │  ────────     ────────────        ──────      ───────    │
      │          │  containers → pg_dump / tar ─┐               │          │
      ▼          │  volumes    → tar (stream)   ├─ sha256 ─ rclone ─► remote
 gokupper ──────►│  bind mounts→ tar (stream)   │    on the fly            │
   backup        │  sqlite     → .backup / copy ├─ manifest.json           │
                 │  host paths → tar (stream)   │  checksums.json          │
                 │  system cfg → tar            ┘  complete.json           │
                 └──────────────────────────────────────────────────────────┘
                                     │
                              exit 0 = complete set published to latest.json
                              exit 3 = run finished, set incomplete (not published)
                              exit 1 = fatal error, previous set untouched
```

Nothing is staged to local disk by default: tar streams into rclone, so a
multi-gigabyte volume never needs the same amount of free local space. Only
database dumps and a small amount of staging use `<home>/tmp`, which is created
`0700` and cleaned after each run.

### Repository layout on the remote

```
<rclone.path>/
├── latest.json                          hint only: the newest *valid* complete set
└── sets/
    └── 2025-12-05T031500.123456789Z-9f2c1e.../
        ├── .gokupper-set                marker written at the start of the run
        ├── complete.json                written last; makes the set restorable
        ├── manifest.json                what was backed up, per source
        ├── checksums.json               sha256 + size of every archive
        ├── recovery/                    docker inventory, config, system config
        ├── postgresql/  mongodb/  mysql/  redis/  sqlite/
        ├── volumes/  images/  projects/
```

`latest.json` is never trusted on its own: restore re-reads the manifest and
checksums of any set it resolves and falls back to scanning for the newest valid
set if the hint is stale, corrupt or points at an incomplete run.

## What gets backed up

Everything is discovered automatically and can be narrowed by config keys; you
do not have to list your containers.

| Source | How it is captured |
| ------ | ------------------ |
| Docker containers | image reference, env, ports, mounts, restart policy, labels |
| Docker volumes | streamed as tar, optionally stopped first for consistency; a `type=none,o=bind` volume from its host directory |
| Bind mounts | streamed as tar from their host paths |
| PostgreSQL | `pg_dump` logical dump per database, plus globals/roles |
| MySQL / MariaDB | `mysqldump` per database, plus users/grants |
| MongoDB | `mongodump` per database |
| Redis / Valkey | `BGSAVE` + RDB/AOF copy, or an explicit `SAVE` |
| SQLite | `.backup` of each detected file, or a locked-file fallback copy |
| Host directories | `per-child` (one archive per top-level project) or `whole` |
| System configuration | `/etc/docker`, systemd units, cron, reverse proxy, firewall, sshd |
| Images | every image in use that its registry does not offer to everybody (built here, private, deleted) |

Each source is classified before the run: `protected`, `excluded`,
`requires-config`, `unsupported` or `failed`. A **required** source that fails
makes the set incomplete; an optional one is recorded as a warning.

A container, volume or network that is removed while the backup looks at it does not
stop the run. The log and the manifest name it (`CONTAINER_VANISHED`, ...); one that was
only recreated is backed up in its new form.

## Requirements

- Linux amd64 or arm64.
- GNU tar with `--acls`/`--xattrs` (GNU tar ≥ 1.27). ACL/xattr support is only
  warned about, never assumed.
- `rclone` ≥ 1.60 on `PATH`.
- `docker` CLI when `discovery.docker` is enabled.
- `sqlite3` when `discovery.sqlite` is enabled; `pg_dump`, `mysqldump` or
  `mongodump` only for the database types you actually run — each is reached
  through `docker exec` when the server lives in a container.
- A systemd host (units are provided; the binary itself does not need systemd).

## Quick start

### From a release tarball

```bash
# pick the archive for your architecture, verify, install
sha256sum --check SHA256SUMS
mkdir -p /tmp/gokupper-dist
tar xzf gokupper-linux-amd64.tar.gz -C /tmp/gokupper-dist
sudo /tmp/gokupper-dist/install.sh /tmp/gokupper-dist/gokupper
```

The installer is idempotent: it never overwrites an existing
`/opt/gokupper/config.json` and never touches the remote. If `config.json` was
just created from the example it stops and asks you to configure the remote
first — deliberately, so a fresh install cannot start failing nightly runs.

Then:

```bash
sudo editor /opt/gokupper/config.json     # set rclone.remote (a crypt remote)
sudo /opt/gokupper/gokupper apply-config  # validate config, enable gokupper.timer
sudo /opt/gokupper/gokupper doctor        # tools, Docker, remote, disk, coverage
sudo /opt/gokupper/gokupper backup --dry-run
sudo /opt/gokupper/gokupper backup        # first real run
```

### From source

```bash
git clone https://github.com/GokhanOfficial/Gokupper.git
cd Gokupper
make build              # ./gokupper, static, version stamped from git
sudo ./install.sh ./gokupper
```

## CLI reference

```
gokupper <command> [options]
```

Global behaviour: every command loads `/opt/gokupper/config.json` (or
`$GOKUPPER_HOME/config.json`), redacts credentials from all output, and treats
`SIGINT`/`SIGTERM` as a request to stop cleanly rather than to abort a partially
written archive.

Exit codes for `backup`:

| Code | Meaning |
| ---- | ------- |
| 0 | Set completed and was published to `latest.json` |
| 3 | Run finished but the set is incomplete; `latest.json` is unchanged |
| 1 | Fatal error before or during the run; previous set untouched |

### `backup`

```
gokupper backup [--dry-run] [--source ID] [--ignore-journal]
```

Creates a full backup set, applies retention, and writes `status.json`.

- `--dry-run` prints the plan without writing anything: no status update, no
  lock, no log, no permission change on `config.json`.
- `--source ID` (repeatable) backs up only the listed sources. This creates a
  **partial** set under `partial/` that never updates `latest.json`, so it
  cannot displace a complete set as the restore target, while still being
  restorable with `restore --set <id>` and pruned by `retention.partial_daily`.
- `--ignore-journal` clears a stale `state/run.json` recovery journal if an
  interrupted run cannot be recovered automatically.

A run holds `<home>/state/gokupper.lock`; a second concurrent run fails fast
instead of interleaving on the remote. Sets left behind by a killed run are
detected on the next run and cleaned up without touching finished sets.

### `discover`

```
gokupper discover [--json] [--no-probe] [--suggest-excludes]
```

Prints what would be protected and why anything is skipped. `--no-probe` skips
database connections (config-only classification). `--json` is meant for
scripting.

`--suggest-excludes` prints optional patterns to review for generated files,
including caches, temporary directories, logs and socket files. With `--json`,
the suggestions appear in `exclude_suggestions`. To adopt a suggestion, add
the corresponding literal name or exact path to your existing `exclude` config.

### `restore`

```
gokupper restore [--latest] [--set ID] [--source ID] [--dry-run] [--resume]
                 [--remote R] [--path P] [--rclone-config FILE]
                 [--yes] [--install-deps] [--files-only] [--overwrite]
                 [--root DIR] [--allow-incomplete]
```

Disaster recovery from the newest valid complete set by default.

- `--set ID` restores a specific set (full or partial) instead of `latest`.
- `--allow-incomplete` lets `--set ID` name a set whose backup did not complete,
  because a source failed or the run was cut short after some archives. Such a
  set is never chosen automatically. Without the flag it is refused, and the error
  names the newest complete set. The flag only excuses the gap: the manifest,
  the checksums, the size and SHA-256 of every archive are still verified, and a
  set whose commit documents are damaged stays refused. A set without a manifest
  (a backup that was killed) cannot be restored.
- `--source ID` restores only one source (files only for that source).
- `--dry-run` shows the phase plan and what would be written without creating
  local `state/`, `logs/`, or `tmp/` directories.
- `--resume` continues an interrupted restore. Images and imported databases are not
  repeated, unless a database is gone. Finished accounts are never applied again, because
  that would undo later password changes; the report names the command for it. A database
  that exists but is empty is listed as `NOT RESTORED` with `not verified`. Files, volumes and SQLite databases that were
  already done are downloaded and compared once more: missing files are added, files
  that were changed since stay and are listed as `KEPT`, also with `--overwrite`.
  If an extraction, SQLite replacement, or database import was interrupted
  mid-flight, `--resume` refuses to proceed silently until you inspect and pass
  `--overwrite`.
- `--remote` / `--path` / `--rclone-config` point the restore at a different
  remote, repository path, or rclone config. If the configured remote is empty,
  Gokupper asks interactively (unless the shell is not a TTY).
- `--yes` skips the confirmation prompt; `--install-deps` installs missing tools
  (including Docker Compose v2) via the host package manager (`apt-get`, `dnf`,
  `yum`, `zypper`, or `pacman`). The package index is refreshed first
  (`apt-get update`, `pacman -Sy`) so a fresh host can install instead of
  failing on an empty local index; `--files-only` skips every Docker phase.
- `--overwrite` replaces existing files and database contents. Without it,
  existing files are kept, and the restore stops before the first import if a
  target database (PostgreSQL, MySQL/MariaDB, MongoDB, Redis/Valkey) already
  holds data. Accounts are only replayed into a server without data.
- `--root DIR` extracts files under `DIR` instead of `/`. It requires
  `--files-only`, because containers, volumes and databases belong to the Docker
  daemon and cannot be redirected to a directory. See
  [Rehearsing a restore](#rehearsing-a-restore).

Every restore, also with `--yes` or `--resume`, prints its plan first and ends with
what did not reach the host:

- `NOT RESTORED`: a source without an archive in this set (its backup failed, or it
  could not be backed up, for example a volume on NFS), one that failed or was not
  attempted in this run, a hard link to a file that was kept, an imported database that
  `--resume` cannot confirm, or a container that ran at backup time and that Compose did
  not bring back, with the reason.
- `KEPT`: existing files or SQLite databases that differ from the backup and were not
  replaced. Identical files are not listed. A SQLite database with a `-wal` or
  `-journal` file that holds transactions counts as different.

The same information goes to `<home>/state/last-restore.json` (mode `0600`, because
it names sources and paths), together with failures and manual actions.

Exit codes for `restore`:

| Code | Meaning |
| ---- | ------- |
| 0 | Everything that was asked for is restored. `KEPT` files of projects, bind mounts and system configuration are listed, but are not an error |
| 3 | Nothing failed, but requested data is not on this host: `NOT RESTORED` sources, or `KEPT` data in volumes and SQLite databases |
| 1 | Something failed or was refused; continue with `--resume` after fixing it |

Sources that the backup configuration excludes, or that `--source` and `--files-only`
leave out, are only counted and do not change the exit code.

**Volumes.** Docker copies the files an image has at the path of an empty volume into
that volume as soon as the container is created. Gokupper therefore creates and fills
named volumes, with the labels and options they had, before Compose creates the
containers. A volume that did not exist or was empty ends up with exactly the content
of the backup. A volume that already held files keeps them (`KEPT`) unless
`--overwrite` is given. A restore never deletes files from a volume; only
`--overwrite` replaces files, and with a SQLite database also its `-wal`, `-shm` and
`-journal` files. No SQLite database is written while a running container uses its
volume, or if it changed since the restore looked at it. Two volumes of the backup that
would end up in one volume or directory of this host stop the restore.

- An anonymous volume exists only once its container does. Its image files are replaced
  by the backed-up versions only if this restore, or the interrupted one it continues,
  made the volume and no container with it was ever started. Otherwise they are `KEPT`.
  Files that only the image has stay and are listed as `NOT IN THE BACKUP`. The same
  applies to a volume that is empty in the backup.
- Before anything starts, the mounts of every container are compared with the backup:
  volume, subpath, the source of bind mounts with data in the backup, and new mounts below
  them. If a container would not see the restored data, for example because the compose file
  now names another volume, the restore stops and names the container, the path and both
  volumes or directories. A new mount that covers no restored file is only a warning.
- If nothing takes the place of an anonymous volume, because Compose does not bring the
  container back or the image no longer declares the volume, its data is restored under
  the old name and listed as `MANUAL ACTION`.
- If the compose file on the host configures a volume differently than the backup, the
  volume is restored as it was backed up, a directory named only in that file is not
  touched, and a warning tells you where the data is. Correct the compose file before
  the next `docker compose up`: Compose then offers to delete and recreate the volume.
- A symlink inside a volume is never followed. If one is in the way of a directory from
  the backup, the restore stops and names it. `--overwrite` replaces a broken one.

### `list`, `status`, `verify`

```
gokupper list
gokupper status
gokupper verify [--latest] [--set ID] [--quick]
```

`list` shows every set with its state (`complete`, `INCOMPLETE`, `INVALID`) and
marks the current `latest`. `status` prints `status.json`. `verify` re-downloads
each shared SQLite archive once and checks both its SHA-256 and the SHA-256 of
every database inside. Other archives use the backend SHA-256 when available.
`--quick` compares sizes only. A successful full verify records `last_verify_at`.
For a recovery test, see
[Rehearsing a restore](#rehearsing-a-restore).

### `retention`

```
gokupper retention [--dry-run]
```

Applies the grandfather-father-son policy plus the partial and incomplete-set
limits documented under [`retention`](#retention). It always keeps the latest
complete set, protects the newest incomplete set while younger than 24 hours,
and never deletes objects it does not recognise as Gokupper sets. `--dry-run`
prints the plan. The outcome is recorded as `retention_ok` in `status.json`.

### `doctor`

```
gokupper doctor
```

Preflight plus a discovery pass: tar and ACL support, rclone and remote
reachability, remote encryption, remote capacity, Docker, sqlite3, free disk,
config validity, and every source that needs attention. Fatal checks fail; the
rest warn. Run it after every config change.

### `apply-config`

```
gokupper apply-config
```

Writes `schedule.on_calendar` from `config.json` into
`/etc/systemd/system/gokupper.timer.d/schedule.conf` and enables
`gokupper.timer`. Also manages `gokupper-update.timer` and its `schedule.conf`
drop-in according to `update.enabled` and `update.on_calendar`.

### `update`

```
gokupper update [--check] [--dry-run] [--version TAG] [--force] [--yes]
                [--repo OWNER/REPO] [--channel stable|prerelease]
                [--prefix DIR] [--wait DURATION]
```

Self-update from GitHub Releases (pure Go stdlib, zero third-party modules).

- Resolves the target release, downloads `gokupper-linux-<arch>` and the same
  release's `SHA256SUMS`, verifies the SHA-256 digest before `chmod` or
  execution, runs `<new> version` as a self-check, acquires `gokupper.lock` so
  updates never race an active backup or restore, keeps `gokupper.prev` for
  rollback, and atomically swaps the binary.
- `--check` reports current and latest version without downloading (exits `3`
  when an update is available, `0` when up to date).
- `--dry-run` downloads and verifies SHA-256 without taking locks, writing
  files, or executing downloaded code.
- `--version TAG` installs a specific release tag (explicit downgrades allowed);
  `--force` overrides dev-build, equal-version, or downgrade refusals.
- `--yes` skips confirmation (used by `gokupper-update.service`).
- `--repo`, `--channel`, `--prefix`, and `--wait` override the GitHub
  repository, release channel, install directory, and lock-wait timeout.
- Set `GITHUB_TOKEN` if updating from a private repository or to avoid
  unauthenticated GitHub API rate limits (the token is strictly scoped to the
  API host and never forwarded to CDN redirects).
- `GOKUPPER_UPDATE_API_BASE` exists only for the end-to-end test suite: it is
  accepted for loopback hosts (`127.0.0.1`, `::1`, `localhost`) and rejected
  with an explicit error for anything else, so a stray environment variable can
  never redirect an update — or the token — to an external host.

### `version`, `help`

```
gokupper version      # "gokupper 1.1.0"; "dev" for untagged builds
gokupper help
```

## Configuration

`/opt/gokupper/config.json`, mode `0600`, unknown keys rejected. Missing keys
keep their defaults; the shipped `config.example.json` is a starting point, not
a requirement. Run `gokupper doctor` after editing.

Top-level keys:

| Key | Type | Meaning |
| --- | ---- | ------- |
| `schema_version` | int | Config schema, currently `1` |
| `rclone` | object | Remote, path, encryption policy |
| `discovery` | object | Which discovery passes to run |
| `host_dirs` | array | Host directories to archive |
| `system_paths` | array | Absolute paths of system config to archive |
| `exclude` | object | Dirnames, absolute paths, per-project paths |
| `containers` | object | `include` / `exclude` name filters |
| `volumes` | object | `include` / `exclude` name filters |
| `sqlite` | object | Where to look for SQLite, lock behaviour |
| `databases` | array | Per-container database overrides |
| `strategies` | array | Consistency strategies (`stop`) |
| `gzip_level` | int | 1..9, default 1 (throughput over ratio) |
| `retention` | object | GFS policy and incomplete-set limits |
| `timeouts` | object | Archive, retry and lock timeouts |
| `verify_upload` | string | `"reread"` (default) or `"size"`, see [`verify_upload`](#verify_upload) |
| `max_concurrent` | int | Parallel archive jobs |
| `min_free_disk_mb` | int | Abort before running out of local space |
| `restore` | object | Restore-time package/health behaviour |
| `schedule` | object | `on_calendar`, applied by `apply-config` |
| `status_history` | int | Runs kept in `status.json` history |
| `update` | object | Self-update policy and schedule |

### `rclone`

| Key | Default | Meaning |
| --- | ------- | ------- |
| `remote` | `""` | rclone remote, e.g. `gokupper-crypt:`. Empty means unconfigured |
| `path` | `gokupper` | Repository directory inside the remote |
| `config_file` | `""` | rclone config path; empty uses rclone's default |
| `allow_unencrypted_remote` | `false` | Permit a non-crypt remote (testing only) |
| `extra_flags` | `[]` | Extra flags appended to every rclone invocation, e.g. `["--bwlimit","8M","--transfers","4"]` |

A non-`crypt` remote is a fatal preflight failure unless
`allow_unencrypted_remote` is true — backups contain `.env` files and keys.

### `discovery`

`docker`, `sqlite`, `probe_databases` (connect to classify instances),
`save_custom_images` (keep images that cannot be pulled again).

An image that a container uses is left out of the backup only when all of this is
certain; in any doubt it is saved:

- Docker has a record that it was **pulled**. An image that was built or loaded on
  this host has none and is always saved. A repository digest is no such record: with
  the containerd image store every local image has one.
- Its registry offers exactly this image, by digest and by the tag the containers use,
  **without a login**, right now. Images from private registries, deleted tags,
  registries on this host or in a private network, a rate limit and a missing network
  therefore all lead to a saved image.

The question costs a few small requests per pulled image, at most a minute in total,
and sends only the name the image was pulled by, never the name of a local image. No
credentials are used. `discover` and `doctor` ask as well. `backup --dry-run` lists every
image that would be saved with its size and the reason. If a tag already points to a
newer image, the image is not saved, but the manifest has an `IMAGE_TAG_MOVED` note with
the digest of the one in use. Set `save_custom_images` to `false` to save no images and
ask no registry.

### `host_dirs`

Array of `{ "path": "/abs/path", "mode": "per-child" | "whole" }`.
`per-child` gives each top-level child its own archive (better for many
projects, lets a single project be restored alone); `whole` archives the
directory as one unit.

An archive never crosses into another filesystem. A disk, network share or tmpfs
mounted below a source is therefore not part of that source's archive. A
container's bind mount on such a filesystem gets an archive of its own. For
anything else Gokupper asks for a decision: the mount is listed as
`requires_configuration` (`NESTED_MOUNT`) by `doctor`, `discover` and
`backup --dry-run`, and backups stay incomplete (exit 3) until you add the mount
point to `host_dirs` or to `exclude.paths`. Btrfs subvolumes that are not mounted
separately do not appear in the mount table and are not detected; list them in
`host_dirs`.

### `exclude`

- `dirnames`: matched at any depth, e.g. `node_modules`, `__pycache__`.
  Deliberately generic names such as `data` or `config` are rejected — they hide
  real data; use `paths` instead.
- `paths`: absolute paths to skip.
- `projects`: per project directory basename, a list of paths relative to it.

### `containers` / `volumes`

`{"include": [], "exclude": []}` name filters. When `include` is non-empty only
listed names are considered; `exclude` wins otherwise. Including a volume in
`volumes.include` forces it even if it looks like a cache volume.

### `sqlite`

| Key | Default | Meaning |
| --- | ------- | ------- |
| `roots` | `[]` | Directories scanned for `*.db` / `*.sqlite*` |
| `skip_dirs` | see example | Directory names never descended into |
| `locked_fallback` | `"fail"` | `""`/`"fail"` fails a locked database after `timeouts.sqlite_busy_seconds` (capped to 10s only on a WAL database, where a blocked reader proves a permanent exclusive lock); `"copy"` falls back to a byte copy only when `-wal` and `-journal` are absent or empty, recording a warning |

Use `"copy"` only for databases you cannot make quiescent; a `.backup` taken by
`sqlite3` is always the preferred path.

Gokupper automatically groups small SQLite snapshots into shared archives.
Each database still gets its own consistent copy, integrity check, source ID
and manifest checksum. If a copy fails, Gokupper reports that database
separately and leaves its raw files eligible for the parent archive. The
raw copy can be inconsistent.

A shared archive holds up to 256 databases and 64 MiB of database data.
Files larger than 8 MiB and singletons keep their own archives. Backup stages
one batch plus the current snapshot in the private temporary directory.
`restore --source ID` reads and checks the whole shared archive and stages
only the requested database. Archive counts and byte totals count each
object once. SQLite and source counters count individual databases.
A partial backup reports outcomes only for the selected sources.

**Restore compatibility.** Sets with shared archives use
`format_version: "sqlite-bundles-v2"`. Earlier readers expect a number and
refuse these manifests with an error mentioning `format_version`. Update
your recovery binary before restoring them. An old binary resolving
`--latest` can fall back to an older readable set. This version still reads
older sets and writes format 1 for sets without shared archives. No
configuration change is needed.

### `databases[]`

Per-container overrides, discovered values otherwise:

```json
{ "container": "app-db", "user": "app", "password_file": "/etc/gokupper/app-db.pass",
  "database": "app", "auth_database": "admin", "port": 5433,
  "socket": "/run/postgresql/.s.PGSQL.5433", "skip": false, "force": false }
```

| Key | Meaning |
| --- | ------- |
| `container` | Container name this override applies to |
| `user`, `password`, `password_file` | Credentials; prefer `password_file` so secrets stay out of `config.json` |
| `database`, `auth_database` | Database and auth database when they cannot be discovered |
| `port` | TCP port override for PostgreSQL, MySQL/MariaDB, MongoDB and Redis when discovery cannot read it off the container command line |
| `socket` | Unix socket override for PostgreSQL (`PGHOST`), MySQL/MariaDB (`-S`) and Redis; takes precedence over `port` (`""` means TCP on `port`) |
| `skip` | Never back this instance up (e.g. a cache-only Redis) |
| `force` | Back up a source that is skipped by default, e.g. a Redis with no persistence configured |

### `strategies[]`

```json
{ "container": "app", "action": "stop", "allow_stop": true }
```

Stops the container, archives its volumes and restarts it. A failed stop aborts
that source without archiving a live volume. A failed restart keeps the container
in the recovery journal (`state/run.json`) so the next run retries it (up to
`timeouts.retries + 1` attempts, after which a `MANUAL ACTION REQUIRED` warning is
logged); containers removed via `docker rm` are dropped cleanly with a warning.

### `retention`

| Key | Default | Meaning |
| --- | ------- | ------- |
| `daily` | `7` | Daily sets to keep beyond the weekly/monthly picks |
| `weekly` | `4` | Weekly sets to keep |
| `monthly` | `6` | Monthly sets to keep |
| `partial_daily` | `7` | Partial (single-source) daily sets to keep; `0` keeps none |
| `incomplete_keep_max` | `3` | Hard cap on how many incomplete sets are retained |
| `incomplete_max_age_days` | `7` | Incomplete sets older than this are deleted |

Incomplete sets are kept as evidence of failures, bounded by the `incomplete_*`
keys (the newest incomplete set younger than 24 hours is always protected). The
latest complete set and anything Gokupper does not recognise are never deleted.

### `timeouts`

| Key | Default | Meaning |
| --- | ------- | ------- |
| `archive_seconds` | `21600` | Per-archive limit |
| `retries` | `2` | rclone retry attempts |
| `backoff_seconds` | `5` | Base delay between retries |
| `sqlite_busy_seconds` | `300` | How long a locked SQLite database is retried before `sqlite.locked_fallback` decides |

Retry delays grow exponentially with up to 20% jitter. Rate-limit errors
pause new archive uploads for at least 30 seconds. A numeric `Retry-After`
can extend the delay up to five minutes. A configured base above five minutes
takes precedence. If an archive exhausts its retries with a rate-limit error,
it gets one extra attempt after the other independent archives finish.

### `verify_upload`

How a backup checks what it uploaded:

- `"reread"` (default) downloads every archive again and compares its sha256. This
  proves that the stored data can be read and decrypted, but it transfers
  everything twice and is usually the longest part of a run. Remotes with sha256
  support are asked for the hash instead.
- `"size"` uses batched listings to check that each archive exists with the
  right size. SQLite uploads are checked before their files are excluded from
  parent archives. Other uploads are checked before commit. Content is covered
  by the checksum that rclone itself compares after an upload. A crypt remote does that when the storage
  below it has a hash for the object: Google Drive does, plain WebDAV, FTP and large
  S3 uploads usually do not. Run `gokupper verify` regularly if you choose this.

### `restore`

`install_packages` (allow installing missing tools via `apt-get`, `dnf`, `yum`, `zypper`, or `pacman`),
`apply_system_config` (apply archived system configuration, off by default),
`health_timeout_seconds` (how long to wait for services after restore).

### `schedule`

`{"on_calendar": "*-*-* 03:00:00"}` — a systemd `OnCalendar` expression, written
into the timer drop-in by `apply-config`.

### `update`

| Key | Default | Meaning |
| --- | ------- | ------- |
| `enabled` | `false` | Allow the updater to run on this host |
| `repo` | `""` | `owner/name` to update from; empty falls back to the repository baked in at build time |
| `channel` | `"stable"` | `stable` or `prerelease` |
| `on_calendar` | `"*-*-* 04:30:00"` | Schedule for the update timer |
| `allow_prerelease` | `false` | Accept pre-release tags |

## Disaster recovery

The scenario: the host is gone, you have a fresh Linux install, the rclone
config and the crypt password, and nothing else.

1. **Install prerequisites and the binary.**

   ```bash
   apt-get install -y rclone tar
   tar xzf gokupper-linux-amd64.tar.gz && ./install.sh ./gokupper
   ```

2. **Restore `rclone.conf`** to its original path (or pass
   `--rclone-config FILE` on the command line). Without the crypt password and
   salt the backups are unreadable — this is the one secret you must hold
   outside the host.

3. **Point at the remote and inspect.** There is no config yet, so give the
   remote explicitly:

   ```bash
   gokupper restore --remote gokupper-crypt: --path gokupper --dry-run
   ```

   This prints the phases, the set it resolved and what would be written.

4. **Restore files first** if you want to inspect before Docker starts:

   ```bash
   gokupper restore --remote gokupper-crypt: --path gokupper --files-only --yes
   ```

   File archives are validated member-by-member (no `..`, no absolute paths, no
   device nodes) and every archive is checksum-verified before extraction.

5. **Full restore**, including Docker volumes, images and databases:

   ```bash
   gokupper restore --remote gokupper-crypt: --path gokupper --yes
   ```

   Phases run in a fixed order: files and system config, Docker images, volumes,
   containers, databases, then application start. When a source fails, the other sources of the
   same phase are still restored, but no later phase starts, so nothing is built on
   incomplete data. The end of the output names every source that is missing. Fix the
   cause and continue with `--resume`. Services are not declared healthy until their
   health check passes.

   If only an incomplete set has the data you need, name it:
   `gokupper restore --set ID --allow-incomplete`. Read the `NOT RESTORED` lines
   before you let users back in: applications start without that data.

6. **If the restore is interrupted**, re-run with `--resume` to continue where
   it stopped. If an archive extraction, SQLite replacement, or database import
   was interrupted mid-flight, Gokupper refuses to resume blindly: inspect the
   affected target, then re-run with `--resume --overwrite` or restore into a
   clean destination.

   If it stops because a database "is not empty" on a new host, an init script
   from your project most likely filled it on first start. Check that nothing
   else wrote to it, then re-run with `--overwrite` (without `--resume`).

7. **Verify afterwards** and keep verifying:

   ```bash
   gokupper verify --latest      # checksums of every archive in the newest set
   gokupper doctor
   ```

### Rehearsing a restore

On the live host, rehearse the files only:

```bash
gokupper restore --files-only --root /tmp/drill --yes
```

This downloads and verifies the file and SQLite archives and extracts them below
`/tmp/drill`. Docker is not touched. A successful rehearsal of a whole set is
recorded as `last_restore_test_at`.

`--root` without `--files-only` is refused, also with `--dry-run`: the containers,
volumes and databases would be the live ones. To rehearse those, run the full
restore (step 5) on a separate machine or VM with its own Docker daemon.

Practical notes:

- Restoring the archived system config on a fresh install is opt-in
  (`restore.apply_system_config`) because it overwrites sshd, firewall and
  reverse proxy files. Do the file restore first, inspect, then apply.
- `--overwrite` is needed to replace existing files or to import into a database
  that already holds data. The default keeps files and refuses such databases.
- Application startup failures are recognised as failures, not as success with a
  healthy-looking log line.
- A single-source restore (`--source ID`) is a partial set operation: it does not
  become `latest`, so it cannot become the thing your next disaster recovery
  starts from.

## Security model

Full detail in [SECURITY.md](SECURITY.md). The short version:

- **Encryption is required.** Only an rclone `crypt` remote is accepted;
  anything else is a fatal preflight failure unless explicitly allowed for
  testing.
- **Secrets are isolated.** `config.json` is policy only and forced to `0600`;
  database passwords are read from the container and passed through the
  environment, never logged, and prefer `password_file` over inline passwords.
  Log output redacts `user:pass@` credentials and `key=value` secrets.
- **`status.json` is anonymous.** Counters, timings and enum error codes only —
  no hostnames, paths, remote names or container names. Safe to scrape.
- **Updates are checksum-verified.** The new binary must match the release's
  `SHA256SUMS` before it replaces the installed one, and the previous binary is
  kept for rollback.
- **The unit runs as root**, because reading volume data and system config
  requires it. It runs at `Nice=10` with idle IO scheduling to stay out of the
  way of production services.

## Monitoring

`status.json` (mode `0644`, anonymous counters readable by non-root monitoring agents) is the integration point:

- `state`: `idle` or `running`.
- `general`: version, `last_result` (`success` / `incomplete` / `failed` /
  `running`), timestamps, `last_success_age_seconds`, duration, error code
  counts. `last_verify_at` is the last successful full `verify`;
  `last_restore_at` and `last_restore_result` (`success` / `incomplete` / `failed`,
  matching exit codes 0, 3 and 1) describe the last restore; `last_restore_test_at` is the last successful rehearsal.
- `general.retention_ok`: `false` when old sets could not be deleted, together
  with the error code `RETENTION_FAILED`. The backup itself stays valid and still
  exits 0, so alert on this field before the remote fills up.
- `discovery` / `storage` / `performance` blocks: source counts,
  `coverage_percent`, set and archive counts, remote and local capacity,
  compression ratio, throughput, peak RSS.

Under systemd, alert on the unit state rather than parsing the file: an
incomplete backup exits 3 on purpose and is therefore reported as a failed unit.

## Building from source

```bash
make build       # ./gokupper, static, version stamped from git describe
make vet         # go vet ./...
make test        # go test ./... -count=1
make test-race   # go test -race ./... -count=1
make test-docker # real database containers; only on an otherwise unused daemon
make dist        # dist/gokupper-linux-{amd64,arm64}, cross-compiled, static
make clean
```

Variables:

- `VERSION` — defaults to `git describe --tags --always --dirty`, else `dev`.
- `UPDATE_REPO` — `owner/name` baked in for the self-updater, default
  `GokhanOfficial/Gokupper`. Forks should override it.

The binary is pure Go stdlib: `CGO_ENABLED=0`, `-trimpath`, `-s -w`, so a single
static file per architecture. Dependencies are the host tools listed in
[Requirements](#requirements) — they are invoked, never vendored.

Tests exist at three levels: unit tests per package, end-to-end tests that run a
real backup/restore round trip against a local fake remote, and opt-in Docker
tests (`GOKUPPER_DOCKER_TESTS=1`) that back up, destroy and restore real
PostgreSQL, MariaDB, MongoDB and Redis servers, Docker volumes and a custom image.
The volume tests read the files of their volumes, so run `make test-docker` as root
or on a rootless daemon. CI runs all of them, and a release is only published when
they pass.

## License

Apache License 2.0 — see [LICENSE](LICENSE). Security reports: see
[SECURITY.md](SECURITY.md). Changelog: see [CHANGELOG.md](CHANGELOG.md).
