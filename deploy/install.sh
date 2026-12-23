#!/bin/sh
# MCPTRACKER installer for Linux / Raspberry Pi (systemd).
# Run from the folder that contains the dist/ binaries:
#   sudo sh deploy/install.sh                      # no extra groups (safest)
#   sudo sh deploy/install.sh --groups docker,libvirt
#
# G12: membership of docker or libvirt is root-equivalent on this machine.
# MCPTRACKER needs it only to control containers or VMs, so it is opt-in:
# pass --groups, set MCPTRACKER_GROUPS, or answer the prompt.
set -eu

GROUPS_WANTED="${MCPTRACKER_GROUPS:-}"
ASKED=0
while [ $# -gt 0 ]; do
  case "$1" in
    --groups) GROUPS_WANTED="${2:-}"; ASKED=1; shift 2 ;;
    --groups=*) GROUPS_WANTED="${1#--groups=}"; ASKED=1; shift ;;
    --no-groups) GROUPS_WANTED=""; ASKED=1; shift ;;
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
[ -f "$SRC" ] || { echo "Binary $BIN not found (looked in dist/ and $HERE)" >&2; exit 1; }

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

mkdir -p /opt/mcptracker
install -m 0755 "$SRC" /opt/mcptracker/mcptracker
if [ ! -f /opt/mcptracker/.env ]; then
  install -m 0600 "$HERE/.env.example" /opt/mcptracker/.env
  TOKEN="$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')"
  sed -i "s/^MCPTRACKER_TOKEN=.*/MCPTRACKER_TOKEN=$TOKEN/" /opt/mcptracker/.env
  sed -i "s/^TLS_SELF_SIGNED=.*/TLS_SELF_SIGNED=1/" /opt/mcptracker/.env
  echo "==> Generated an API token in /opt/mcptracker/.env and turned on HTTPS (self-signed)"
fi
chown -R mcptracker:mcptracker /opt/mcptracker

install -m 0644 "$HERE/deploy/mcptracker.service" /etc/systemd/system/mcptracker.service
systemctl daemon-reload
systemctl enable mcptracker
systemctl restart mcptracker   # also picks up the new binary on an update

IP="$(hostname -I 2>/dev/null | awk '{print $1}')"
PORT="$(grep '^PORT=' /opt/mcptracker/.env | cut -d= -f2 || true)"
SCHEME=http
grep -Eq '^(TLS_SELF_SIGNED=(1|true|yes|on)|TLS_CERT_FILE=.+)' /opt/mcptracker/.env && SCHEME=https
echo
echo "MCPTRACKER is running:  ${SCHEME}://${IP:-localhost}:${PORT:-3000}"
[ "$SCHEME" = https ] || echo "Tip: set TLS_SELF_SIGNED=1 (or TLS_CERT_FILE/TLS_KEY_FILE) in /opt/mcptracker/.env for HTTPS."
echo "Token (paste it into the dashboard's settings):"
grep '^MCPTRACKER_TOKEN=' /opt/mcptracker/.env | cut -d= -f2
echo "Logs:  journalctl -u mcptracker -f"
