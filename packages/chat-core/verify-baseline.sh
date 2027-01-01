#!/bin/sh
# Verify both contracts without a Git checkout. Never refresh the historical
# inputs from a live schema when adding fields to the current protocol.
set -eu
cd "$(dirname "$0")"
if [ "$#" != 0 ]; then echo 'Usage: sh verify-baseline.sh' >&2; exit 1; fi
exec cargo test --locked --test compatibility
