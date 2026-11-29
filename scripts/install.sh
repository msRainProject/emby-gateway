#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"

INSTALL_DIR="/opt/relay"
BIN_DEST="${INSTALL_DIR}/relay"
CONFIG_DIR="/etc/relay"
CONFIG_FILE="${CONFIG_DIR}/relay.yaml"
KEY_FILE="${CONFIG_DIR}/master.key"
DATA_DIR="/var/lib/relay"
SERVICE_DEST="/etc/systemd/system/relay.service"
SERVICE_SRC="${REPO_DIR}/deploy/relay.service"
EXAMPLE_CFG="${REPO_DIR}/configs/relay.example.yaml"

usage() {
    cat <<'EOF'
Usage: sudo ./scripts/install.sh [path/to/relay-binary]

Installs the Relay binary, system user, configuration directory, external master key,
data directory, and hardened Debian systemd unit.
EOF
}

if [[ "${1:-}" == "-h" || "${1:-}" == "--help" ]]; then
    usage
    exit 0
fi

if [[ "${EUID}" -ne 0 ]]; then
    echo "Error: install.sh must be run as root (use sudo)." >&2
    exit 1
fi

# Locate compiled binary
if [[ -n "${1:-}" ]]; then
    BINARY_SRC="$1"
elif [[ -f "./relay" ]]; then
    BINARY_SRC="./relay"
elif [[ -f "${REPO_DIR}/relay" ]]; then
    BINARY_SRC="${REPO_DIR}/relay"
else
    echo "Error: Relay binary not found (expected ./relay or ${REPO_DIR}/relay)." >&2
    echo "Build it first with: make build" >&2
    exit 1
fi

if [[ ! -f "${BINARY_SRC}" || ! -s "${BINARY_SRC}" ]]; then
    echo "Error: Binary '${BINARY_SRC}' does not exist or is empty." >&2
    exit 1
fi

if [[ ! -f "${SERVICE_SRC}" ]]; then
    echo "Error: systemd unit template not found at '${SERVICE_SRC}'." >&2
    exit 1
fi

generate_hex_key() {
    if command -v openssl >/dev/null 2>&1; then
        openssl rand -hex 32
    elif command -v od >/dev/null 2>&1; then
        od -An -tx1 -N32 /dev/urandom | tr -d ' \n'
        printf '\n'
    else
        echo "Error: neither 'openssl' nor 'od' is available to generate ${KEY_FILE}." >&2
        return 1
    fi
}

echo "==> Ensuring system user and group 'relay' exist..."
if ! getent group relay >/dev/null 2>&1; then
    groupadd --system relay
fi
if ! id -u relay >/dev/null 2>&1; then
    useradd --system \
        --gid relay \
        --no-create-home \
        --home-dir "${DATA_DIR}" \
        --shell /usr/sbin/nologin \
        relay
fi

echo "==> Creating directories..."
install -d -m 0755 -o root -g root "${INSTALL_DIR}"
install -d -m 0750 -o root -g relay "${CONFIG_DIR}"
install -d -m 0750 -o relay -g relay "${DATA_DIR}"

echo "==> Installing Relay binary to ${BIN_DEST}..."
install -m 0755 -o root -g root "${BINARY_SRC}" "${BIN_DEST}.new"
mv -f "${BIN_DEST}.new" "${BIN_DEST}"

if [[ ! -f "${CONFIG_FILE}" ]]; then
    echo "==> Installing default configuration to ${CONFIG_FILE}..."
    TMP_CFG="$(mktemp)"
    trap 'rm -f "${TMP_CFG}"' EXIT
    if [[ -f "${EXAMPLE_CFG}" ]]; then
        sed \
            -e 's|db_path: "\./data/relay\.db"|db_path: "/var/lib/relay/relay.db"|' \
            -e 's|master_key_file: "\./data/master\.key"|master_key_file: "/etc/relay/master.key"|' \
            "${EXAMPLE_CFG}" > "${TMP_CFG}"
    else
        cat > "${TMP_CFG}" <<'EOF'
server:
  listen_addr: "127.0.0.1:8096"
  public_url: "https://relay.example.com"
  server_name: "Relay Gateway"
  read_header_timeout: "15s"
  idle_timeout: "120s"
  shutdown_timeout: "20s"

storage:
  db_path: "/var/lib/relay/relay.db"

security:
  master_key_file: "/etc/relay/master.key"
  trusted_proxies:
    - "127.0.0.1/32"
    - "::1/128"
  mask_log_ips: true
  login_rate_limit_per_min: 15
  session_idle_timeout: "3m"
  web_token_ttl: "72h"
  emby_token_ttl: "720h"

logging:
  level: "info"
  format: "text"

metrics:
  flush_interval: "15s"

cache:
  default_ttl: "60s"
  max_entries: 4096
EOF
    fi
    install -m 0640 -o root -g relay "${TMP_CFG}" "${CONFIG_FILE}"
    rm -f "${TMP_CFG}"
    trap - EXIT
else
    echo "==> Preserving existing configuration at ${CONFIG_FILE}."
fi

if [[ ! -f "${KEY_FILE}" ]]; then
    echo "==> Generating 32-byte AES-256 master key at ${KEY_FILE}..."
    KEY_HEX="$(generate_hex_key | tr -d '\r\n')"
    if [[ ! "${KEY_HEX}" =~ ^[0-9a-fA-F]{64}$ ]]; then
        echo "Error: generated master key did not produce 64 hex characters." >&2
        exit 1
    fi
    (
        umask 077
        printf '%s\n' "${KEY_HEX}" > "${KEY_FILE}"
    )
    chown relay:relay "${KEY_FILE}"
    chmod 0600 "${KEY_FILE}"
else
    echo "==> Preserving existing master key at ${KEY_FILE} (never overwritten)."
fi

echo "==> Installing systemd service unit to ${SERVICE_DEST}..."
install -m 0644 -o root -g root "${SERVICE_SRC}" "${SERVICE_DEST}"
systemctl daemon-reload

cat <<EOF

Relay installation complete.

Next steps:
  1. Review and edit ${CONFIG_FILE}:
     - Set server.public_url to your HTTPS domain (e.g., https://relay.example.com).
     - Verify security.trusted_proxies matches your reverse proxy (Caddy/Nginx).
  2. Back up ${KEY_FILE} securely and separately from ${DATA_DIR}/relay.db.
     Without the master key, encrypted upstream credentials cannot be decrypted.
  3. Create the initial administrator account (no hardcoded default password):
       sudo -u relay ${BIN_DEST} setup-admin -config ${CONFIG_FILE}
     (Alternatively, start Relay and use the one-time setup token logged on first
     startup at https://relay.example.com/admin/setup.)
  4. Enable and start the Relay service:
       sudo systemctl enable --now relay
       sudo systemctl status relay --no-pager
  5. Configure HTTPS reverse proxy using deploy/Caddyfile or deploy/nginx.conf.
EOF
