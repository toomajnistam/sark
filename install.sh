#!/usr/bin/env bash
# Installer. Usage:
#   bash <(curl -Ls https://raw.githubusercontent.com/toomajnistam/sark/main/install.sh)
# Optional env: SARK_VERSION=v1.2.3 (pin a release; VERSION also works), PORT=8686, ADMIN_USER=admin
set -euo pipefail

# ---- the only names to change when renaming the project ----
APP_NAME="sark"
REPO="toomajnistam/sark"
# --------------------------------------------------------------

PIN_VERSION="${SARK_VERSION:-${VERSION:-}}"  # read before /etc/os-release can overwrite VERSION
DEFAULT_PORT="${PORT:-8686}"
BIN="/usr/local/bin/${APP_NAME}"
CONF_DIR="/etc/${APP_NAME}"
DATA_DIR="/var/lib/${APP_NAME}"
SVC_USER="${APP_NAME}"

if [ -t 1 ]; then
  B=$'\033[1m'; D=$'\033[2m'; R=$'\033[31m'; G=$'\033[32m'; Y=$'\033[33m'; C=$'\033[36m'; N=$'\033[0m'
else
  B=""; D=""; R=""; G=""; Y=""; C=""; N=""
fi

step() { printf "\n${C}${B}[%3s%%]${N} ${B}%s${N}\n" "$1" "$2"; }
ok()   { printf "       ${G}✔${N} %s\n" "$*"; }
warn() { printf "       ${Y}!${N} %s\n" "$*"; }
die()  { printf "\n${R}✘ %s${N}\n" "$*" >&2; exit 1; }
tty_read() { # tty_read VAR "prompt" "default" [silent]
  local __var="$1" __prompt="$2" __def="${3:-}" __silent="${4:-}" __ans=""
  if [ -n "$__def" ]; then __prompt="${__prompt} ${D}[${__def}]${N}"; fi
  if [ -n "$__silent" ]; then
    read -r -s -p "       ${__prompt}: " __ans </dev/tty || true; echo >/dev/tty
  else
    read -r -p "       ${__prompt}: " __ans </dev/tty || true
  fi
  [ -z "$__ans" ] && __ans="$__def"
  printf -v "$__var" '%s' "$__ans"
}

printf "${B}%s installer${N} ${D}(github.com/%s)${N}\n" "$APP_NAME" "$REPO"

# ---------------------------------------------------------------------------
step 5 "Checking system"
[ "$(id -u)" -eq 0 ] || die "Run as root (e.g. sudo bash <(curl -Ls ...))."
command -v systemctl >/dev/null 2>&1 || die "systemd is required."
if [ -r /etc/os-release ]; then
  OS_PRETTY="$(. /etc/os-release && echo "${PRETTY_NAME:-unknown}")"
  OS_IDS="$(. /etc/os-release && echo "${ID:-}${ID_LIKE:-}")"
  ok "OS: ${OS_PRETTY}"
  case "${OS_IDS}" in *debian*|*ubuntu*) ;; *) warn "Untested OS; continuing anyway." ;; esac
fi

# ---------------------------------------------------------------------------
step 15 "Detecting architecture"
case "$(uname -m)" in
  x86_64|amd64) ARCH=amd64 ;;
  aarch64|arm64) ARCH=arm64 ;;
  *) die "Unsupported architecture: $(uname -m) (supported: amd64, arm64)" ;;
esac
ok "Architecture: ${ARCH}"

# ---------------------------------------------------------------------------
step 25 "Installing dependencies"
if command -v apt-get >/dev/null 2>&1; then
  export DEBIAN_FRONTEND=noninteractive
  apt-get update -qq >/dev/null 2>&1 || warn "apt-get update failed; continuing"
  apt-get install -y -qq curl ca-certificates bubblewrap iproute2 git >/dev/null 2>&1 \
    && ok "curl, ca-certificates, bubblewrap (sandbox), iproute2, git" \
    || warn "Could not install some packages; the shell sandbox may be unavailable"
else
  command -v curl >/dev/null 2>&1 || die "curl is required"
  warn "Not an apt system: install 'bubblewrap' manually for sandboxed shell commands"
fi

# ---------------------------------------------------------------------------
step 40 "Downloading ${APP_NAME} (prebuilt binary)"
if [ -n "${PIN_VERSION}" ]; then
  BASE="https://github.com/${REPO}/releases/download/${PIN_VERSION}"
else
  BASE="https://github.com/${REPO}/releases/latest/download"
fi
ASSET="${APP_NAME}-linux-${ARCH}"
TMP="$(mktemp -d)"; trap 'rm -rf "$TMP"' EXIT
curl -fL --retry 3 --progress-bar -o "${TMP}/${ASSET}" "${BASE}/${ASSET}" || die "Download failed: ${BASE}/${ASSET}"
if curl -fsSL --retry 3 -o "${TMP}/SHA256SUMS" "${BASE}/SHA256SUMS"; then
  (cd "$TMP" && grep " ${ASSET}\$" SHA256SUMS | sha256sum -c --quiet -) || die "Checksum verification failed"
  ok "Checksum verified"
else
  warn "No SHA256SUMS found; skipping checksum verification"
fi
install -m 0755 "${TMP}/${ASSET}" "$BIN"
ok "Installed $("$BIN" version) to ${BIN}"

# ---------------------------------------------------------------------------
step 55 "Creating restricted system user '${SVC_USER}'"
if id "$SVC_USER" >/dev/null 2>&1; then
  ok "User exists"
else
  useradd --system --user-group --home-dir "$DATA_DIR" --no-create-home --shell /usr/sbin/nologin "$SVC_USER"
  ok "User created (no login shell, no sudo)"
fi

# ---------------------------------------------------------------------------
step 65 "Preparing directories"
install -d -m 0750 -o "$SVC_USER" -g "$SVC_USER" "$DATA_DIR" "$DATA_DIR/workspace"
install -d -m 0750 -o root -g "$SVC_USER" "$CONF_DIR"
ok "Data: ${DATA_DIR}  (agent workspace: ${DATA_DIR}/workspace)"
ok "Config: ${CONF_DIR}"

# ---------------------------------------------------------------------------
step 75 "Admin account and port"
RECONF=1
if [ -f "${CONF_DIR}/config.json" ]; then
  ok "Existing configuration found"
  tty_read KEEP "Keep the existing admin login and port? (Y/n)" "Y"
  case "$KEEP" in [nN]*) RECONF=1 ;; *) RECONF=0 ;; esac
fi
if [ "$RECONF" -eq 1 ]; then
  tty_read ADMIN "Admin username" "${ADMIN_USER:-admin}"
  while :; do
    tty_read PASS1 "Admin password (min 8 chars)" "" silent
    [ "${#PASS1}" -ge 8 ] || { warn "Too short"; continue; }
    tty_read PASS2 "Repeat password" "" silent
    [ "$PASS1" = "$PASS2" ] && break
    warn "Passwords do not match"
  done
  while :; do
    tty_read PORT_IN "Panel port" "$DEFAULT_PORT"
    [[ "$PORT_IN" =~ ^[0-9]+$ ]] && [ "$PORT_IN" -ge 1 ] && [ "$PORT_IN" -le 65535 ] || { warn "Invalid port"; continue; }
    if command -v ss >/dev/null 2>&1 && ss -Hltn "sport = :${PORT_IN}" 2>/dev/null | grep -q . \
       && ! systemctl is-active --quiet "${APP_NAME}.service"; then
      warn "Port ${PORT_IN} is already in use; choose another"; continue
    fi
    break
  done
  printf '%s' "$PASS1" | "$BIN" setup --admin-user "$ADMIN" --port "$PORT_IN" --password-stdin >/dev/null \
    || die "setup failed"
  unset PASS1 PASS2
  ok "Admin '${ADMIN}', port ${PORT_IN}"
else
  "$BIN" setup >/dev/null </dev/null || die "setup failed"
  ok "Configuration kept"
fi

# ---------------------------------------------------------------------------
step 85 "Installing systemd service"
systemctl daemon-reload
systemctl enable "${APP_NAME}.service" >/dev/null 2>&1
ok "${APP_NAME}.service enabled"

# ---------------------------------------------------------------------------
step 95 "Starting service"
systemctl restart "${APP_NAME}.service"
for _ in $(seq 1 20); do
  systemctl is-active --quiet "${APP_NAME}.service" && break
  sleep 0.5
done
if systemctl is-active --quiet "${APP_NAME}.service"; then
  ok "Service is running"
else
  warn "Service did not start; check: journalctl -u ${APP_NAME} -n 50"
fi
if command -v ufw >/dev/null 2>&1 && ufw status 2>/dev/null | grep -q "Status: active"; then
  P="$(grep -o '"port": *[0-9]*' "${CONF_DIR}/config.json" | grep -o '[0-9]*$')"
  warn "ufw is active. To allow the panel: ufw allow ${P}/tcp"
fi

# ---------------------------------------------------------------------------
step 100 "Done"
printf "       Open the menu any time with: ${B}%s${N}\n" "$APP_NAME"
sleep 1
exec "$BIN" menu </dev/tty
