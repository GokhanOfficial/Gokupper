# Security Policy

Gokupper runs as `root`, reads credentials out of running containers and ships
them off the machine. It is therefore designed so that a compromised or
misconfigured installation leaks as little as possible. This document explains
what the project guarantees, how to report a problem, and what stays in the
operator's hands.

## Supported versions

| Version | Supported |
| ------- | --------- |
| 1.1.x   | Yes       |
| 1.0.x   | No        |
| < 1.0   | No        |

Only the latest patch release of a supported minor version receives fixes.
Please reproduce issues on the newest release before reporting.

## Reporting a vulnerability

Do **not** open a public issue for security problems.

Use GitHub's private vulnerability reporting for this repository:
[Security Advisories](https://github.com/GokhanOfficial/Gokupper/security/advisories/new)
(the *Report a vulnerability* button under the **Security** tab).

Please include:

- affected version (`gokupper version`),
- the command that triggers the problem,
- a minimal reproduction, and logs with secrets already removed
  (`gokupper` redacts credentials itself, but check before pasting).

What to expect:

- acknowledgement within 7 days,
- an assessment and, where applicable, a fix in a patch release,
- credit in the advisory and `CHANGELOG.md` unless you ask otherwise.

Never send real production credentials, database dumps or archive contents. A
synthetic reproduction is always sufficient.

## Encryption at rest is mandatory

Backups contain `.env` files, TLS private keys, database credentials and raw
database dumps. Gokupper refuses to run against a plain remote:

- `gokupper doctor` and every `backup` run check the rclone backend type of
  `rclone.remote`. A non-`crypt` remote is a **fatal** preflight failure.
- The only escape hatch is `rclone.allow_unencrypted_remote: true`, which is
  intended for throwaway local testing. Leaving it on in production puts every
  secret you own on the remote in cleartext, including anything the remote
  provider can read.

Recommended setup: an `rclone crypt` remote layered over whatever storage you
use. The crypt password and salt live in the rclone config, **not** in
`config.json`, and never leave the host. Losing them means losing the backups —
store a copy in a password manager.

## Secret isolation on the host

| Artefact | Permissions | Contents |
| -------- | ----------- | -------- |
| `/opt/gokupper/config.json` | `0600` | policy only, no passwords |
| `/opt/gokupper/state/`, `logs/`, `tmp/` | `0700` | lock, log, staging |
| `/opt/gokupper/status.json` | `0644` | anonymous counters (readable by non-root monitoring) |
| rclone config | `0600` | remote credentials and crypt keys |

- `config.json` is parsed with unknown fields rejected, and its mode is forced
  back to `0600` on every load. Prefer `password_file` over inline `password`
  in `databases[]` overrides so credentials never sit in the config at all.
- Database passwords are read from the target container's own environment or
  config, passed to helper tools through environment variables, and registered
  with the logger as literals that must never be printed.
- Log lines are redacted before they reach `logs/gokupper.log` or stderr:
  URL-embedded credentials become `user:***@`, and `key=value` style secrets
  become `key=***`.
- Temporary files are created under `0700` directories and removed after each
  run; a restored archive's own ownership and modes are preserved from the
  original files, not from the restore process.

## `status.json` is designed to be safe to export

`status.json` is written for monitoring and is deliberately free of identifying
data: it contains timestamps, durations, byte counts, source counts, error codes
from a fixed enum, and version strings. It contains **no** hostnames, remote
names, file paths, container names, database names or credentials. That makes it
safe to scrape into a dashboard or attach to a bug report.

If you add custom tooling that needs more detail, keep it out of this file.

## Self-update verification model

`gokupper update` fetches release assets from GitHub and applies them only after
verifying integrity:

1. the release feed is the pinned `GokhanOfficial/Gokupper` repository (baked in
   at build time via `-X main.updateRepo`; `UPDATE_REPO` overrides it for forks),
2. the matching `SHA256SUMS` asset is downloaded from the same release,
3. the new binary's SHA-256 is compared against the entry for the platform it
   was downloaded as, and
4. the running binary is replaced only after the checksum matches — a mismatch
   aborts and leaves the installed binary untouched.

The update is transport-protected by TLS to `github.com` / `objects.
githubusercontent.com`; the checksum file is fetched over the same channel, so
this model defends against corrupted downloads and truncated transfers, not
against a compromised GitHub release. If you need protection against the latter,
pin a version, build from source, and run with the update timer disabled.

`gokupper update --yes` is what `gokupper-update.timer` runs nightly (opt-in,
off by default until `update.enabled: true` is applied with `apply-config`).
`gokupper-update.service` treats exit code 3 as success so operators who switch
`ExecStart` to `update --check` do not see false unit failures when an update
is available.

## Hardening checklist

- Keep `config.json` at `0600` and `databases[]` passwords in `password_file`.
- Keep the rclone config at `0600`; never commit it (`.gitignore` covers it).
- Leave `rclone.allow_unencrypted_remote` at `false`.
- Let the shipped systemd units run as `root` with `Nice=10` and idle IO;
  do not run backup helpers as an unprivileged user that cannot read volumes.
- Give monitoring a signal on exit code 3: an incomplete backup is reported as a
  failed unit on purpose.
- Verify restores. A backup that was never restored is a hypothesis, not a
  backup: run `gokupper verify` regularly and a full `gokupper restore --dry-run`
  after any change to the remote.

## Scope

In scope: the `gokupper` binary and the shipped units, scripts and workflow in
this repository.

Out of scope: the security of rclone's backends and crypt implementation, the
Docker daemon, the host OS, and anything an operator deliberately weakens via
`allow_unencrypted_remote` or a too-broad `host_dirs`.
