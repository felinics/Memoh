#!/usr/bin/env bash
#MISE description="Prepare a Workspace client signing request or seal an offline distribution"
set -euo pipefail
umask 077

# Use only the installed toolchain and cached modules, including for the packager.
export GOWORK=off GOENV=off GOFLAGS='' GOTOOLCHAIN=local GOPROXY=off GONOPROXY=none GOSUMDB=off GOVCS='*:off'
export CGO_ENABLED=0
unset GOOS GOARCH GOAMD64 GOARM64 GOEXPERIMENT
exec go run -mod=readonly ./server/tools/workspacedist "$@"
