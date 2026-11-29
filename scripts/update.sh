#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"

INSTALL_DIR="/opt/relay"
BIN_DEST="${INSTALL_DIR}/relay"
DATA_DIR="/var/lib/relay"
DB_FILE="${DATA_DIR}/relay.db"
BACKUP_DIR="${DATA_DIR}/backups"

usage() {
    cat <<'EOF'
Usage: sudo ./scripts/update.sh [path/to/new-relay-binary]

Safely stops Relay, backs up /var/lib/relay/relay.db, atomically replaces
/opt/relay/relay, restarts the service, and verifies systemctl status.
EOF
}

if [[ "${1:-}" == "-h" || "${1:-}" == "--help" ]]; then
    usage
    exit 0
fi

if [[ "${EUID}" -ne 0 ]]; then
    echo "Error: update.sh must be run as root (use sudo)." >&2
    exit 1
fi

# Validate the new binary BEFORE stopping the running service
if [[ -n "${1:-}" ]]; then
    BINARY_SRC="$1"
elif [[ -f "./relay" ]]; then
    BINARY_SRC="./relay"
elif [[ -f "${REPO_DIR}/relay" ]]; then
    BINARY_SRC="${REPO_DIR}/relay"
else
    echo "Error: new Relay binary not found (expected ./relay or ${REPO_DIR}/relay)." >&2
    echo "Build it first with: make build" >&2
    exit 1
fi

if [[ ! -f "${BINARY_SRC}" || ! -s "${BINARY_SRC}" ]]; then
    echo "Error: Binary '${BINARY_SRC}' does not exist or is empty." >&2
    exit 1
fi

if [[ ! -d "${INSTALL_DIR}" ]]; then
    echo "Error: ${INSTALL_DIR} does not exist. Run ./scripts/install.sh first." >&2
    exit 1
fi

echo "==> Stopping relay.service..."
systemctl stop relay

if [[ -f "${DB_FILE}" ]]; then
    install -d -m 0750 -o relay -g relay "${BACKUP_DIR}"
    TIMESTAMP="$(date -u +%Y%m%dT%H%M%SZ)"
    BACKUP_FILE="${BACKUP_DIR}/relay.db.${TIMESTAMP}.bak"

    if command -v sqlite3 >/dev/null 2>&1; then
        echo "==> Backing up ${DB_FILE} via sqlite3 .backup to ${BACKUP_FILE}..."
        sqlite3 "${DB_FILE}" ".backup '${BACKUP_FILE}'"
        chown relay:relay "${BACKUP_FILE}"
        chmod 0640 "${BACKUP_FILE}"
    else
        echo "==> sqlite3 not found; backing up stopped database with cp to ${BACKUP_FILE}..."
        cp -p "${DB_FILE}" "${BACKUP_FILE}"
        chown relay:relay "${BACKUP_FILE}"
        chmod 0640 "${BACKUP_FILE}"
        for ext in -wal -shm; do
            if [[ -f "${DB_FILE}${ext}" ]]; then
                cp -p "${DB_FILE}${ext}" "${BACKUP_FILE}${ext}"
                chown relay:relay "${BACKUP_FILE}${ext}"
                chmod 0640 "${BACKUP_FILE}${ext}"
            fi
        done
    fi
else
    echo "==> No existing database found at ${DB_FILE}; skipping DB backup."
fi

echo "==> Atomically replacing ${BIN_DEST}..."
install -m 0755 -o root -g root "${BINARY_SRC}" "${BIN_DEST}.new"
mv -f "${BIN_DEST}.new" "${BIN_DEST}"

echo "==> Starting relay.service..."
systemctl start relay

echo "==> Checking service status..."
systemctl status relay --no-pager

if ! systemctl is-active --quiet relay; then
    echo "Error: relay.service failed to become active. Check logs: journalctl -u relay -n 100" >&2
    exit 1
fi

echo "==> Relay updated successfully."
