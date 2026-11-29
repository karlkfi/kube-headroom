#!/usr/bin/env bash
# Refuse a final release tag on code no release candidate ran.
#
# Usage: check-release-candidate.sh <tag>
#
# A tag must be vX.Y.Z or vX.Y.Z-<suffix>. A pre-release (v1.2.3-rc.1) passes. A final
# tag vX.Y.Z needs a vX.Y.Z-rc.N tag, and every path that changed between the
# newest such candidate and the final tag must be docs-only: under docs/ or
# website/, or a Markdown file at the repo root.
#
# Needs the candidate tags locally (actions/checkout with fetch-depth: 0).
#
# When GITHUB_OUTPUT is set, a passing run writes prerelease=true or
# prerelease=false to it, which release.yml uses to decide whether to move
# `latest` and mark the GitHub Release as a pre-release.
set -euo pipefail

tag=${1:?usage: check-release-candidate.sh <tag>}

output() {
  if [[ -n ${GITHUB_OUTPUT:-} ]]; then echo "$1" >>"$GITHUB_OUTPUT"; fi
}

# SemVer 2.0.0 without build metadata: no leading zeros, dot-separated
# pre-release identifiers that are never empty.
num='(0|[1-9][0-9]*)'
ident="($num|[0-9]*[A-Za-z-][0-9A-Za-z-]*)"
semver="^v$num\.$num\.$num(-$ident(\.$ident)*)?$"
if [[ ! $tag =~ $semver ]]; then
  echo "check-release-candidate: $tag is not vX.Y.Z or a pre-release of one." >&2
  exit 1
fi

if [[ $tag == *-* ]]; then
  echo "check-release-candidate: $tag is a pre-release; nothing to check."
  output prerelease=true
  exit 0
fi

newest_rc=$(git tag -l "${tag}-rc.*" |
  sed -nE "s/^${tag//./\\.}-rc\.([0-9]+)$/\1 &/p" |
  sort -n -k1,1 | tail -n 1 | cut -d' ' -f2)

if [[ -z $newest_rc ]]; then
  echo "check-release-candidate: no ${tag}-rc.N tag exists. Cut and validate a candidate first (docs/development/releasing.md, step 2)." >&2
  exit 1
fi

# --no-renames lists both sides of a move, so code moved into docs/ still counts.
changed=$(git diff --no-renames --name-only "${newest_rc}^{commit}" "${tag}^{commit}")
code_paths=$(grep -vE '^(docs/|website/|[^/]+\.md$)' <<<"$changed" || true)

if [[ -n $code_paths ]]; then
  echo "check-release-candidate: these paths changed after $newest_rc and are not docs-only; cut a new candidate:" >&2
  sed 's/^/  /' <<<"$code_paths" >&2
  exit 1
fi

echo "check-release-candidate: $tag matches $newest_rc apart from docs-only paths."
output prerelease=false
