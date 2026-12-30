#!/bin/sh
# Scan a published image for known vulnerabilities with grype: the programs as
# they were built, and the base image. It lists those that have a fix, and
# fails when one of them is high or critical. Unlike scripts/vuln.sh it does not know
# whether the code can reach a problem.
# Usage: scripts/scan-image.sh [image]     (default: the :beta image)
# The version of grype is pinned; its database is always the current one.
set -eu
cd "$(dirname "$0")/.."
image="${1:-ghcr.io/voidgrid/voidgrid-backup:beta}"
mkdir -p .cache/grype
exec docker run --rm \
  --user "$(id -u):$(id -g)" \
  --tmpfs /tmp:mode=1777 \
  -v "$PWD/.cache/grype:/cache" -w /cache \
  -e HOME=/tmp -e GRYPE_DB_CACHE_DIR=/cache/db -e GRYPE_CHECK_FOR_APP_UPDATE=false \
  anchore/grype:v0.124.0 "registry:${image}" --only-fixed --fail-on high
