#!/bin/sh
# Look for known vulnerabilities in the Go code, its libraries and Go itself
# that this code can reach. The release workflow runs this before building the
# image, so a finding blocks a release.
# Usage: scripts/vuln.sh
# A finding in the standard library means the local golang:1.27 image is old:
# `docker pull golang:1.27`. The version of govulncheck is pinned; its database
# is always the current one.
set -eu
cd "$(dirname "$0")/.."
exec scripts/go.sh run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...
