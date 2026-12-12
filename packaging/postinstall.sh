#!/bin/bash
set -e

CONFIG="/etc/feathernest/config.yml"

case "${1:-}" in
  configure)
    ;;
  *)
    exit 0
    ;;
esac

mkdir -p /etc/feathernest /var/lib/feathernest
chmod 700 /etc/feathernest

systemctl daemon-reload || true

if systemctl list-unit-files docker.service >/dev/null 2>&1; then
  systemctl enable docker.service >/dev/null 2>&1 || true
  systemctl start docker.service >/dev/null 2>&1 || true
elif ! command -v docker >/dev/null 2>&1; then
  echo ""
  echo "Warning: Docker is not installed or not available as docker.service." >&2
  echo "Install Docker Engine first: https://docs.docker.com/engine/install/" >&2
  echo ""
fi

if [ -f "${CONFIG}" ]; then
  systemctl enable feathernest.service >/dev/null 2>&1 || true
  systemctl restart feathernest.service >/dev/null 2>&1 || systemctl start feathernest.service >/dev/null 2>&1 || true
  echo "FeatherNest upgraded. Existing configuration preserved and service restarted."
  exit 0
fi

systemctl disable feathernest.service >/dev/null 2>&1 || true

echo ""
echo "FeatherNest installed successfully."
echo "Docker Engine (docker-ce) must be installed before starting FeatherNest."
echo ""
echo "Next steps:"
echo "  1. sudo feathernest configure --public-host <address clients connect to>"
echo "     (prints the token ID and token to add the node in FeatherPanel)"
echo "  2. sudo systemctl enable --now feathernest"
echo ""

exit 0
