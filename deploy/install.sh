#!/usr/bin/env bash
set -euo pipefail

# ChatGPT2API pure-binary installer supporting systemd, OpenRC, and macOS launchd (plist).

APP_NAME="chatgpt2api"
PREFIX="${PREFIX:-/usr/local}"
ETC_DIR="${ETC_DIR:-/etc/chatgpt2api}"
DATA_DIR="${DATA_DIR:-/var/lib/chatgpt2api}"
LOG_DIR="${LOG_DIR:-/var/log/chatgpt2api}"
HOST="${CHATGPT2API_HOST:-0.0.0.0}"
PORT="${CHATGPT2API_PORT:-3000}"
AUTH_KEY="${CHATGPT2API_AUTH_KEY:-}"
DATABASE_URL="${DATABASE_URL:-}"
SERVICE_MANAGER="${SERVICE_MANAGER:-auto}" # auto | systemd | openrc | plist | none
BINARY_PATH="${BINARY_PATH:-./bin/chatgpt2api}"

usage() {
  cat <<EOF
ChatGPT2API Binary Installer

Usage:
  bash deploy/install.sh [options]

Options:
  --binary <path>          Path to compiled chatgpt2api binary (default: ./bin/chatgpt2api)
  --service <mode>         Service manager: auto | systemd | openrc | plist | none
  --host <addr>            Listen host (default: 0.0.0.0)
  --port <port>            Listen port (default: 3000)
  --auth-key <key>         Admin auth key (auto-generated if omitted)
  --database-url <url>     Optional DATABASE_URL (sqlite:// | postgresql:// | mysql://)
  --etc-dir <dir>          Config directory for .env (default: /etc/chatgpt2api)
  --data-dir <dir>         Persistent data directory (default: /var/lib/chatgpt2api)
  -h, --help               Show this help message
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --binary) BINARY_PATH="$2"; shift 2 ;;
    --service) SERVICE_MANAGER="$2"; shift 2 ;;
    --host) HOST="$2"; shift 2 ;;
    --port) PORT="$2"; shift 2 ;;
    --auth-key) AUTH_KEY="$2"; shift 2 ;;
    --database-url) DATABASE_URL="$2"; shift 2 ;;
    --etc-dir) ETC_DIR="$2"; shift 2 ;;
    --data-dir) DATA_DIR="$2"; shift 2 ;;
    -h|--help) usage; exit 0 ;;
    *) echo "Unknown option: $1" >&2; usage; exit 1 ;;
  esac
done

if [[ ! -x "${BINARY_PATH}" ]]; then
  echo "Binary not found or not executable: ${BINARY_PATH}" >&2
  echo "Run 'make build' first." >&2
  exit 1
fi

if [[ -z "${AUTH_KEY}" ]]; then
  AUTH_KEY="$(LC_ALL=C tr -dc 'A-Za-z0-9' </dev/urandom | head -c 32 || true)"
fi

detect_service_manager() {
  if [[ "${SERVICE_MANAGER}" != "auto" ]]; then
    echo "${SERVICE_MANAGER}"
    return
  fi
  if [[ "$(uname -s)" == "Darwin" ]]; then
    echo "plist"
  elif command -v systemctl >/dev/null 2>&1 && [[ -d /run/systemd/system ]]; then
    echo "systemd"
  elif command -v rc-service >/dev/null 2>&1; then
    echo "openrc"
  else
    echo "none"
  fi
}

SVC="$(detect_service_manager)"

install -d -m 0755 "${PREFIX}/bin" "${ETC_DIR}" "${DATA_DIR}" "${LOG_DIR}"
install -m 0755 "${BINARY_PATH}" "${PREFIX}/bin/${APP_NAME}"

ENV_FILE="${ETC_DIR}/.env"
if [[ ! -f "${ENV_FILE}" ]]; then
  {
    echo "CHATGPT2API_HOST=${HOST}"
    echo "CHATGPT2API_PORT=${PORT}"
    echo "CHATGPT2API_AUTH_KEY=${AUTH_KEY}"
    echo "DATA_DIR=${DATA_DIR}"
    echo "CHATGPT2API_LOG_LEVEL=info"
    if [[ -n "${DATABASE_URL}" ]]; then
      echo "DATABASE_URL=${DATABASE_URL}"
    fi
  } > "${ENV_FILE}"
  chmod 0600 "${ENV_FILE}"
  echo "Created ${ENV_FILE}"
else
  echo "Kept existing ${ENV_FILE}"
fi

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
INSTALLED_BIN="${PREFIX}/bin/${APP_NAME}"

render_service_template() {
  local src="$1"
  local dst="$2"
  local mode="$3"
  sed \
    -e "s|/usr/local/bin/chatgpt2api|${INSTALLED_BIN}|g" \
    -e "s|/etc/chatgpt2api/.env|${ENV_FILE}|g" \
    -e "s|/var/lib/chatgpt2api|${DATA_DIR}|g" \
    -e "s|/var/log/chatgpt2api|${LOG_DIR}|g" \
    "${src}" > "${dst}"
  chmod "${mode}" "${dst}"
}

group_exists() {
  getent group "$1" >/dev/null 2>&1 || grep -q "^$1:" /etc/group 2>/dev/null
}

ensure_service_account() {
  if ! group_exists "${APP_NAME}"; then
    if command -v groupadd >/dev/null 2>&1; then
      groupadd --system "${APP_NAME}" 2>/dev/null || groupadd "${APP_NAME}"
    elif command -v addgroup >/dev/null 2>&1; then
      addgroup -S "${APP_NAME}"
    else
      echo "Cannot create group ${APP_NAME}: groupadd/addgroup not found" >&2
      return 1
    fi
  fi
  if ! group_exists "${APP_NAME}"; then
    echo "Failed to create group ${APP_NAME}" >&2
    return 1
  fi

  if ! id -u "${APP_NAME}" >/dev/null 2>&1; then
    local nologin
    if [[ -x /usr/sbin/nologin ]]; then
      nologin="/usr/sbin/nologin"
    elif [[ -x /sbin/nologin ]]; then
      nologin="/sbin/nologin"
    else
      nologin="/bin/false"
    fi
    if command -v useradd >/dev/null 2>&1; then
      useradd --system --gid "${APP_NAME}" --home-dir "${DATA_DIR}" --shell "${nologin}" --no-create-home "${APP_NAME}"
    elif command -v adduser >/dev/null 2>&1; then
      adduser -S -D -H -h "${DATA_DIR}" -s "${nologin}" -G "${APP_NAME}" "${APP_NAME}"
    else
      echo "Cannot create user ${APP_NAME}: useradd/adduser not found" >&2
      return 1
    fi
  fi
  if ! id -u "${APP_NAME}" >/dev/null 2>&1; then
    echo "Failed to create service user ${APP_NAME}" >&2
    return 1
  fi

  chown -R "${APP_NAME}:${APP_NAME}" "${DATA_DIR}" "${LOG_DIR}" "${ENV_FILE}"
  chmod 0600 "${ENV_FILE}"
  echo "Service account ready: ${APP_NAME}"
}

case "${SVC}" in
  systemd)
    ensure_service_account
    render_service_template "${SCRIPT_DIR}/systemd/${APP_NAME}.service" "/etc/systemd/system/${APP_NAME}.service" 0644
    systemctl daemon-reload
    systemctl enable --now "${APP_NAME}"
    echo "Installed and started systemd service: ${APP_NAME}"
    ;;
  openrc)
    ensure_service_account
    render_service_template "${SCRIPT_DIR}/openrc/${APP_NAME}" "/etc/init.d/${APP_NAME}" 0755
    rc-update add "${APP_NAME}" default
    rc-service "${APP_NAME}" restart
    echo "Installed and started OpenRC service: ${APP_NAME}"
    ;;
  plist)
    PLIST="/Library/LaunchDaemons/com.chatgpt2api.server.plist"
    render_service_template "${SCRIPT_DIR}/launchd/com.chatgpt2api.server.plist" "${PLIST}" 0644
    launchctl unload -w "${PLIST}" 2>/dev/null || true
    launchctl load -w "${PLIST}"
    echo "Installed and loaded launchd plist: ${PLIST}"
    ;;
  none)
    echo "Installed binary to ${PREFIX}/bin/${APP_NAME}"
    echo "Start manually: ${PREFIX}/bin/${APP_NAME} --env-file ${ENV_FILE}"
    ;;
  *)
    echo "Unsupported service manager: ${SVC}" >&2
    exit 1
    ;;
esac

echo "ChatGPT2API is installed. Config: ${ENV_FILE}"
