#!/usr/bin/env bash
# Idempotent installer. Never overwrites an existing config.json or touches remote backups.
set -euo pipefail
[ "$(id -u)" = 0 ] || { echo "run as root"; exit 1; }
SRC="$(cd "$(dirname "$0")" && pwd)"
DEST=/opt/gokupper
BIN="${1:-}"
if [ -z "$BIN" ]; then
  case "$(uname -m)" in x86_64) a=amd64;; aarch64) a=arm64;; *) echo "unsupported arch"; exit 1;; esac
  for c in "$SRC/gokupper" "$SRC/dist/gokupper-linux-$a"; do [ -x "$c" ] && BIN="$c" && break; done
fi
[ -n "$BIN" ] && [ -x "$BIN" ] || { echo "no binary found; run ./build.sh first or pass the path"; exit 1; }
install -d -m 0755 "$DEST"; install -d -m 0700 "$DEST/state" "$DEST/logs" "$DEST/tmp"
install -m 0755 "$BIN" "$DEST/gokupper.new" && mv -f "$DEST/gokupper.new" "$DEST/gokupper"

config_created=0
if [ ! -e "$DEST/config.json" ]; then
  install -m 0600 "$SRC/config.example.json" "$DEST/config.json"
  config_created=1
  echo "created $DEST/config.json from the example - EDIT rclone.remote before the first run"
else
  chmod 0600 "$DEST/config.json"; echo "kept existing config.json"
fi

install -m 0644 "$SRC/gokupper.service" /etc/systemd/system/gokupper.service
# do not clobber a customised timer; the schedule lives in config.json (apply-config)
[ -e /etc/systemd/system/gokupper.timer ] || install -m 0644 "$SRC/gokupper.timer" /etc/systemd/system/gokupper.timer
if [ -e "$SRC/gokupper-update.service" ]; then
  install -m 0644 "$SRC/gokupper-update.service" /etc/systemd/system/gokupper-update.service
fi
if [ -e "$SRC/gokupper-update.timer" ]; then
  [ -e /etc/systemd/system/gokupper-update.timer ] || install -m 0644 "$SRC/gokupper-update.timer" /etc/systemd/system/gokupper-update.timer
fi
systemctl daemon-reload
for t in tar rclone sqlite3 docker; do command -v "$t" >/dev/null || echo "warning: $t not found"; done

# A freshly copied example config has no working remote yet. Enabling the backup
# timer now would only produce failing nightly runs, so stop and hand over.
needs_config=$config_created
if [ "$needs_config" = 0 ] && grep -Eq '"remote"[[:space:]]*:[[:space:]]*""' "$DEST/config.json"; then
  needs_config=1
fi
if [ "$needs_config" = 1 ]; then
  cat <<EOF

The backup timer is NOT enabled yet: $DEST/config.json has no rclone remote.
  1. edit $DEST/config.json and set rclone.remote (an encrypted rclone crypt remote)
  2. $DEST/gokupper apply-config      # validates the config and enables gokupper.timer
  3. $DEST/gokupper doctor            # check tools, Docker, remote and backupability
  4. $DEST/gokupper backup --dry-run  # then a real run
EOF
  exit 0
fi

"$DEST/gokupper" apply-config
echo "installed. Next: $DEST/gokupper doctor && $DEST/gokupper backup --dry-run"
