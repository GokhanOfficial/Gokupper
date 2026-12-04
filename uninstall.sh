#!/usr/bin/env bash
# Removes the timers, services and binary. Remote backups are NEVER deleted.
# config.json/state/logs are kept unless --purge-local is given.
set -euo pipefail
[ "$(id -u)" = 0 ] || { echo "run as root"; exit 1; }
# Stop both services before the binary is removed, so no run is left in flight
# against a missing executable.
systemctl stop gokupper.service 2>/dev/null || true
systemctl stop gokupper-update.service 2>/dev/null || true
systemctl disable --now gokupper.timer 2>/dev/null || true
systemctl disable --now gokupper-update.timer 2>/dev/null || true
rm -f /etc/systemd/system/gokupper.service /etc/systemd/system/gokupper.timer
rm -f /etc/systemd/system/gokupper-update.service /etc/systemd/system/gokupper-update.timer
rm -rf /etc/systemd/system/gokupper.timer.d /etc/systemd/system/gokupper-update.timer.d
systemctl daemon-reload
rm -f /opt/gokupper/gokupper
if [ "${1:-}" = "--purge-local" ]; then rm -rf /opt/gokupper; echo "removed /opt/gokupper"; else echo "kept /opt/gokupper (config.json, status.json, logs)"; fi
echo "remote backups were not touched"
