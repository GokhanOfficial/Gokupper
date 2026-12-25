# Gokupper

Backup and disaster-recovery CLI for Docker hosts: one static Linux binary, written with the Go standard library only.

## Rules

- No third-party Go modules.
- The repository is public. No real configuration, dumps, secrets, host names, home paths or e-mail domains in code, tests,
  docs or commits. `status.json` holds only counters, timings, versions and enum codes.
- Builds and tests run in GitHub Actions, never on a live host.
- A restore never deletes or replaces existing data without `--overwrite`.
- Every source that was skipped, missing or not verified is reported and makes the result incomplete (exit code 3). Never
  report success over a gap. In doubt, save more.
- Before you change backup, restore, discovery or the updater, read `docs/safety-invariants.md`.
