#!/bin/sh
# MCPTRACKER installer for Linux / Raspberry Pi (systemd).
# Run from the folder that contains the dist/ binaries:
#   sudo sh deploy/install.sh
set -eu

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
# Docker / KVM control needs these groups if present
for g in docker libvirt kvm vboxusers; do
  getent group "$g" >/dev/null 2>&1 && usermod -aG "$g" mcptracker || true
done

mkdir -p /opt/mcptracker
install -m 0755 "$SRC" /opt/mcptracker/mcptracker
if [ ! -f /opt/mcptracker/.env ]; then
  install -m 0600 "$HERE/.env.example" /opt/mcptracker/.env
  TOKEN="$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')"
  sed -i "s/^MCPTRACKER_TOKEN=.*/MCPTRACKER_TOKEN=$TOKEN/" /opt/mcptracker/.env
  echo "==> Generated an API token in /opt/mcptracker/.env"
fi
chown -R mcptracker:mcptracker /opt/mcptracker

install -m 0644 "$HERE/deploy/mcptracker.service" /etc/systemd/system/mcptracker.service
systemctl daemon-reload
systemctl enable --now mcptracker

IP="$(hostname -I 2>/dev/null | awk '{print $1}')"
echo
echo "MCPTRACKER is running:  http://${IP:-localhost}:3000"
echo "Token (paste it into the dashboard's settings):"
grep '^MCPTRACKER_TOKEN=' /opt/mcptracker/.env | cut -d= -f2
echo "Logs:  journalctl -u mcptracker -f"
