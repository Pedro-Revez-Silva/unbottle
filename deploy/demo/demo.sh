#!/bin/sh
set -eu
for tool in bun go git curl grep head cat dirname; do
  command -v "$tool" >/dev/null 2>&1 || { echo "demo: $tool is needed and isn't on PATH" >&2; exit 1; }
done
exec bun "$(dirname "$0")/demo.ts" "$@"
