#!/usr/bin/env bash
# ─────────────────────────────────────────────────────────────────────────────
# TalePanel installer shared library.
# Sourced by install.sh.
# ─────────────────────────────────────────────────────────────────────────────

# Colors (no-op if stdout is not a tty).
if [ -t 1 ]; then
  CYAN='\033[0;36m'
  GREEN='\033[0;32m'
  YELLOW='\033[1;33m'
  RED='\033[0;31m'
  BOLD='\033[1m'
  NC='\033[0m'
else
  CYAN=''; GREEN=''; YELLOW=''; RED=''; BOLD=''; NC=''
fi
# Only used by scripts that source this file.
export BOLD

log()     { printf "%b[TalePanel]%b %s\n" "$CYAN"  "$NC" "$1"; }
success() { printf "%b[OK]%b %s\n"        "$GREEN" "$NC" "$1"; }
warn()    { printf "%b[WARN]%b %s\n"      "$YELLOW" "$NC" "$1"; }
fail()    { printf "%b[FAIL]%b %s\n"      "$RED"   "$NC" "$1"; exit 1; }

# require_root aborts unless the script is run as root (UID 0).
require_root() {
  if [ "$(id -u)" -ne 0 ]; then
    fail "this installer must be run as root (try: sudo bash $0)"
  fi
}

# detect_os populates the globals OS_ID and OS_VERSION from /etc/os-release.
# Aborts on unsupported OS (not ubuntu, debian, rocky, rhel, almalinux).
detect_os() {
  if [ ! -r /etc/os-release ]; then
    fail "cannot read /etc/os-release — unsupported OS"
  fi
  # shellcheck disable=SC1091
  . /etc/os-release
  OS_ID="${ID:-unknown}"
  OS_VERSION="${VERSION_ID:-unknown}"

  case "$OS_ID" in
    ubuntu|debian|rocky|rhel|almalinux)
      log "detected OS: $OS_ID $OS_VERSION"
      ;;
    *)
      fail "unsupported OS: $OS_ID.  Supported: Ubuntu 22.04+, Debian 12+, Rocky/RHEL 9+"
      ;;
  esac
}

# install_docker ensures `docker` and the `docker compose` plugin are present.
install_docker() {
  if command -v docker >/dev/null 2>&1 && docker compose version >/dev/null 2>&1; then
    success "Docker + Compose plugin already installed"
    return
  fi

  log "installing Docker Engine + Compose plugin..."
  curl -fsSL https://get.docker.com | sh >/dev/null
  systemctl enable --now docker >/dev/null 2>&1 || true

  if ! docker compose version >/dev/null 2>&1; then
    fail "Docker installed but 'docker compose' is not available.  Install docker-compose-plugin manually."
  fi
  success "Docker installed"
}

# gen_secret prints a 64-character hex secret (32 random bytes).
gen_secret() {
  openssl rand -hex 32
}

# gen_setup_code prints a one-time code like ABCD-EFGH-JKLM.  The alphabet
# leaves out the look-alikes 0/O and 1/I and has 32 symbols, so mapping a
# random byte with % 32 has no bias.
gen_setup_code() {
  local alphabet="ABCDEFGHJKLMNPQRSTUVWXYZ23456789" code="" byte bytes
  bytes="$(openssl rand 12 | od -An -tu1)" || fail "could not read random bytes"
  for byte in $bytes; do
    code+="${alphabet:$((byte % 32)):1}"
  done
  [ ${#code} -eq 12 ] || fail "could not generate a setup code"
  printf '%s-%s-%s\n' "${code:0:4}" "${code:4:4}" "${code:8:4}"
}

# require_cmds aborts if any of the given commands is missing.
# Usage: require_cmds curl openssl jq
require_cmds() {
  local missing=""
  for c in "$@"; do
    if ! command -v "$c" >/dev/null 2>&1; then
      missing="$missing $c"
    fi
  done
  if [ -n "$missing" ]; then
    fail "missing required commands:$missing"
  fi
}

# install_pkgs installs packages using the distro's package manager.
install_pkgs() {
  case "$OS_ID" in
    ubuntu|debian)
      apt-get update -qq
      DEBIAN_FRONTEND=noninteractive apt-get install -qq -y "$@"
      ;;
    rocky|rhel|almalinux)
      dnf install -y -q "$@"
      ;;
  esac
}

# set_env_var writes KEY=VALUE into an env file, replacing any existing KEY
# line. The value is handled as data only (no sed), so characters like | & \
# cannot alter the edit. Values with line breaks are refused: they would add
# extra variables. "$" is doubled because Compose interpolates env files.
# Usage: set_env_var FILE KEY VALUE
set_env_var() {
  local file="$1" key="$2" value="$3" tmp
  case "$value" in
    *$'\n'*|*$'\r'*) fail "refusing to write $key: value contains a line break" ;;
  esac
  value="${value//\$/\$\$}"
  tmp="$(mktemp "$file.XXXXXX")"
  grep -v "^${key}=" "$file" > "$tmp" || true
  printf '%s=%s\n' "$key" "$value" >> "$tmp"
  chmod 600 "$tmp"
  mv "$tmp" "$file"
}

# detect_lan_ip prints this machine's IPv4 address on its default route, or
# nothing if there is none.  No packet is sent.
detect_lan_ip() {
  local ip=""
  if command -v ip >/dev/null 2>&1; then
    ip="$(ip -4 route get 1.1.1.1 2>/dev/null | sed -n 's/.* src \([0-9.]*\).*/\1/p' | head -n1)" || true
  fi
  if [ -z "$ip" ]; then
    ip="$(hostname -I 2>/dev/null | tr ' ' '\n' | grep -E '^[0-9.]+$' | head -n1)" || true
  fi
  printf '%s' "$ip"
}

# Validators for values that end up in config files, JSON or Caddyfiles.
is_hostname() { [[ "$1" =~ ^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$ ]]; }
is_ipv4()     { [[ "$1" =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}$ ]]; }
is_ipv6()     { [[ "$1" =~ ^[0-9A-Fa-f:]{2,39}$ ]] && [[ "$1" == *:* ]]; }
is_host()     { is_hostname "$1" || is_ipv6 "$1"; }
is_port()     { [[ "$1" =~ ^[0-9]{1,5}$ ]] && [ "$1" -ge 1 ] && [ "$1" -le 65535 ]; }
is_uuid()     { [[ "$1" =~ ^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$ ]]; }
is_hex()      { [[ "$1" =~ ^[0-9a-f]{16,128}$ ]]; }
# http(s)://host[:port][/path] with no whitespace, quotes or shell metacharacters.
is_http_url() { [[ "$1" =~ ^https?://(\[[0-9A-Fa-f:]+\]|[A-Za-z0-9.-]+)(:[0-9]{1,5})?(/[A-Za-z0-9._~/-]*)?$ ]]; }
