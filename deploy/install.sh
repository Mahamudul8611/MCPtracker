#!/bin/sh
# MCPTRACKER installer for Linux / Raspberry Pi (systemd).
#   sudo sh deploy/install.sh                      # asks; the safe choices are the defaults
#   sudo sh deploy/install.sh --network            # other devices on your network can connect
#   sudo sh deploy/install.sh --groups docker,libvirt
#
# It uses the program from dist/ or this folder if there is one. Otherwise it
# downloads the release that belongs to this source and checks its SHA-256.
#
# Without --network only this computer can connect. An update keeps your .env.
#
# G12: membership of docker or libvirt is root-equivalent on this machine.
# MCPTRACKER needs it only to control containers or VMs, so it is opt-in:
# pass --groups, set MCPTRACKER_GROUPS, or answer the prompt.
set -eu

GROUPS_WANTED="${MCPTRACKER_GROUPS:-}"
ASKED=0
NETWORK=""   # yes, no, or empty: ask, or leave an existing .env as it is
while [ $# -gt 0 ]; do
  case "$1" in
    --groups) GROUPS_WANTED="${2:-}"; ASKED=1; shift 2 ;;
    --groups=*) GROUPS_WANTED="${1#--groups=}"; ASKED=1; shift ;;
    --no-groups) GROUPS_WANTED=""; ASKED=1; shift ;;
    --network) NETWORK=yes; shift ;;
    --local) NETWORK=no; shift ;;
    *) echo "Unknown option: $1" >&2; exit 2 ;;
  esac
done
[ -n "$GROUPS_WANTED" ] && ASKED=1

if [ "$(id -u)" -ne 0 ]; then
  echo "Please run as root: sudo sh $0" >&2
  exit 1
fi

HERE="$(cd "$(dirname "$0")/.." && pwd)"
case "$(uname -m)" in
  x86_64|amd64)  BIN=mcptracker-linux-amd64 ;;
  aarch64|arm64) BIN=mcptracker-linux-arm64 ;;
  armv7l|armv8l) BIN=mcptracker-linux-armv7 ;;
  armv6l)        BIN=mcptracker-linux-armv6 ;;   # Pi Zero / Pi 1
  *) echo "Unsupported CPU: $(uname -m)" >&2; exit 1 ;;
esac

SRC="$HERE/dist/$BIN"
[ -f "$SRC" ] || SRC="$HERE/$BIN"
if [ ! -f "$SRC" ]; then
  VERSION="$(sed -n 's/^[[:space:]]*AppVersion = "\(.*\)"$/\1/p' "$HERE/main.go")"
  URL="https://github.com/Mahamudul8611/MCPtracker/releases/download/v$VERSION"
  TMP="$(mktemp -d)"
  trap 'rm -rf "$TMP"' EXIT
  echo "==> Downloading $BIN $VERSION"
  for f in "$BIN" SHA256SUMS; do
    if command -v curl >/dev/null 2>&1; then curl -fsSL -o "$TMP/$f" "$URL/$f"; else wget -qO "$TMP/$f" "$URL/$f"; fi || {
      echo "Could not download $URL/$f" >&2
      echo "Put $BIN in $HERE yourself, or build it with ./build.sh, and run this again." >&2
      exit 1
    }
  done
  (cd "$TMP" && grep " $BIN\$" SHA256SUMS > wanted && sha256sum -c wanted) || { echo "The download is damaged or was changed. Nothing was installed." >&2; exit 1; }
  SRC="$TMP/$BIN"
fi

echo "==> Installing $BIN to /opt/mcptracker"
id mcptracker >/dev/null 2>&1 || useradd --system --home /opt/mcptracker --shell /usr/sbin/nologin mcptracker
# Docker / KVM control needs these groups. They are root-equivalent, so ask.
if [ "$ASKED" -eq 0 ] && [ -t 0 ]; then
  echo
  echo "MCPTRACKER can start and stop Docker containers and VMs, but only if its"
  echo "service user is in the docker / libvirt groups. Those groups give"
  echo "root-equivalent access to this machine."
  printf "Groups to add (e.g. docker,libvirt,kvm,vboxusers), or Enter for none: "
  read -r GROUPS_WANTED || GROUPS_WANTED=""
fi
for g in $(echo "$GROUPS_WANTED" | tr ',' ' '); do
  if getent group "$g" >/dev/null 2>&1; then
    usermod -aG "$g" mcptracker
    echo "==> Added mcptracker to group $g"
    case "$g" in docker|libvirt) echo "    WARNING: $g is root-equivalent. Keep ALLOW_ARBITRARY_SHELL off." ;; esac
  else
    echo "==> Group $g does not exist here, skipped"
  fi
done

set_env() { # KEY VALUE: change the line in .env, or add it
  if grep -q "^$1=" /opt/mcptracker/.env; then sed -i "s/^$1=.*/$1=$2/" /opt/mcptracker/.env; else echo "$1=$2" >> /opt/mcptracker/.env; fi
}

mkdir -p /opt/mcptracker
install -m 0755 "$SRC" /opt/mcptracker/mcptracker
if [ ! -f /opt/mcptracker/.env ]; then
  install -m 0600 "$HERE/.env.example" /opt/mcptracker/.env
  TOKEN="$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')"
  set_env MCPTRACKER_TOKEN "$TOKEN"
  set_env TLS_SELF_SIGNED 1
  echo "==> Generated an API token in /opt/mcptracker/.env and turned on HTTPS (self-signed)"
  if [ -z "$NETWORK" ] && [ -t 0 ]; then
    echo
    echo "Should other devices on your network be able to open MCPTRACKER?"
    printf "They still need the token. [y/N]: "
    read -r REPLY || REPLY=""
    case "$REPLY" in y|Y|yes|YES|Yes) NETWORK=yes ;; esac
  fi
fi
case "$NETWORK" in
  yes) set_env HOST 0.0.0.0 ;;
  no)  set_env HOST 127.0.0.1 ;;
esac
chown -R mcptracker:mcptracker /opt/mcptracker

install -m 0644 "$HERE/deploy/mcptracker.service" /etc/systemd/system/mcptracker.service
systemctl daemon-reload
systemctl enable mcptracker
systemctl restart mcptracker   # also picks up the new binary on an update

PORT="$(sed -n 's/^PORT=//p' /opt/mcptracker/.env)"
HOST="$(sed -n 's/^HOST=//p' /opt/mcptracker/.env)"
SCHEME=http
grep -Eq '^(TLS_SELF_SIGNED=(1|true|yes|on)|TLS_CERT_FILE=.+)' /opt/mcptracker/.env && SCHEME=https
case "$HOST" in
  ""|127.*|localhost|::1) ADDR=localhost ;;
  *) ADDR="$(hostname -I 2>/dev/null | awk '{print $1}')" ;;
esac
echo
echo "MCPTRACKER is running:  ${SCHEME}://${ADDR:-localhost}:${PORT:-3000}"
[ "${ADDR:-localhost}" != localhost ] || echo "Only this computer can connect. To open it to your network: sudo sh deploy/install.sh --network"
[ "$SCHEME" = https ] || echo "Tip: set TLS_SELF_SIGNED=1 (or TLS_CERT_FILE/TLS_KEY_FILE) in /opt/mcptracker/.env for HTTPS."
echo "Token (paste it into the dashboard's settings):"
grep '^MCPTRACKER_TOKEN=' /opt/mcptracker/.env | cut -d= -f2
echo "Logs:  journalctl -u mcptracker -f"
