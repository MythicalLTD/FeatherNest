#!/bin/bash
set -e

# Stop the agent on removal only. Upgrades and channel switches are handled by
# preinstall/postinstall, and instance containers keep running either way.
case "${1:-}" in
  remove|deconfigure)
    if systemctl is-active --quiet feathernest.service 2>/dev/null; then
      systemctl stop feathernest.service || true
    fi
    systemctl disable feathernest.service >/dev/null 2>&1 || true
    ;;
esac

exit 0
