#!/usr/bin/env bash
# Release build wrapper (Go port).
#
# Requires the release tag to exist first (it is baked into the binary
# via -ldflags and names the archives):
#   git tag vX.Y.Z && ./build.sh
set -euo pipefail

git_tag=$(git describe --tags --abbrev=0)
echo "${git_tag}"

make dist VERSION="${git_tag}"
