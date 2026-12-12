#!/bin/bash
set -e

case "${1:-}" in
  upgrade|install)
    if systemctl is-active --quiet feathernest.service 2>/dev/null; then
      systemctl stop feathernest.service || true
    fi
    ;;
esac

exit 0
