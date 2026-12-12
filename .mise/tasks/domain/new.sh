#!/usr/bin/env bash
#MISE description="Scaffold a new domain and Protobuf contract from server/domains/_template (NAME=<domain> [PREFIX=<prefix>])"
set -euo pipefail

if [ -z "${NAME:-}" ]; then
  echo "Usage: NAME=<domain> [PREFIX=<prefix>] mise run domain:new" >&2
  exit 1
fi
args=(-name "${NAME}")
if [ -n "${PREFIX:-}" ]; then
  args+=(-prefix "${PREFIX}")
fi
go run ./server/tools/scaffold "${args[@]}"
buf generate
