#!/usr/bin/env bash
set -euo pipefail

PURGE=0

usage() {
    cat <<'EOF'
Usage: sudo ./scripts/uninstall.sh [--purge]

Stops and disables relay.service, removes the systemd unit file and /opt/relay/relay.
By default, /etc/relay (config + master.key) and /var/lib/relay (SQLite DB + backups)
are preserved.

Options:
  --purge    Also permanently delete /etc/relay, /var/lib/relay, and the 'relay' user/group.
  -h, --help Show this help message.
EOF
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --purge)
            PURGE=1
            shift
            ;;
        -h|--help)
            usage
            exit 0
            ;;
        *)
            echo "Error: unknown argument '$1'" >&2
            usage >&2
            exit 1
            ;;
    esac
done

if [[ "${EUID}" -ne 0 ]]; then
    echo "Error: uninstall.sh must be run as root (use sudo)." >&2
    exit 1
fi

echo "==> Stopping and disabling relay.service..."
systemctl stop relay 2>/dev/null || true
systemctl disable relay 2>/dev/null || true

if [[ -f /etc/systemd/system/relay.service ]]; then
    echo "==> Removing /etc/systemd/system/relay.service..."
    rm -f /etc/systemd/system/relay.service
    systemctl daemon-reload
    systemctl reset-failed relay 2>/dev/null || true
fi

echo "==> Removing /opt/relay/relay..."
rm -f /opt/relay/relay /opt/relay/relay.new
rmdir /opt/relay 2>/dev/null || true

if [[ "${PURGE}" -eq 1 ]]; then
    echo "==> Purging /etc/relay and /var/lib/relay..."
    rm -rf /etc/relay /var/lib/relay /opt/relay

    if id -u relay >/dev/null 2>&1; then
        echo "==> Removing system user 'relay'..."
        userdel relay 2>/dev/null || true
    fi
    if getent group relay >/dev/null 2>&1; then
        echo "==> Removing system group 'relay'..."
        groupdel relay 2>/dev/null || true
    fi

    echo "==> Relay completely uninstalled and purged."
else
    cat <<'EOF'

Relay binary and systemd service removed.

Preserved paths (not deleted):
  - /etc/relay       (configuration and master.key)
  - /var/lib/relay   (SQLite database and backups)
  - system user/group 'relay'

To remove all configuration, keys, and database files as well, re-run with:
  sudo ./scripts/uninstall.sh --purge
EOF
fi
