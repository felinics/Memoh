#!/usr/bin/env bash
#MISE description="Build and pack offline npm packages for the unified memoh client"
set -euo pipefail
umask 077

export GOWORK=off GOENV=off GOFLAGS='' GOTOOLCHAIN=local GOPROXY=off GONOPROXY=none GOSUMDB=off GOVCS='*:off'
export CGO_ENABLED=0
unset GOOS GOARCH GOAMD64 GOARM64 GOEXPERIMENT
exec node cli/npm/scripts/pack.mjs "$@"
