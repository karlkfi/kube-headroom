#!/usr/bin/env bash
# Drive check-release-candidate.sh against a throwaway repo whose answers are known.
set -euo pipefail

check="$(cd "$(dirname "$0")" && pwd)/check-release-candidate.sh"
repo=$(mktemp -d)
trap 'rm -rf "$repo"' EXIT
cd "$repo"
git init -q -b main
git config user.email test@example.invalid
git config user.name test
git config commit.gpgsign false
git config tag.gpgsign false

commit() { # commit <path>... : touch each path and commit
  for p in "$@"; do mkdir -p "$(dirname "$p")"; echo "$RANDOM" >>"$p"; done
  git add -A && git commit -q -m "edit $*"
}

failures=0
expect() { # expect <pass|fail> <tag> <description>
  local want=$1 tag=$2 desc=$3 got=pass
  "$check" "$tag" >/dev/null 2>&1 || got=fail
  if [[ $got == "$want" ]]; then
    echo "ok   $desc"
  else
    echo "FAIL $desc: $tag should $want, did $got"
    failures=$((failures + 1))
  fi
}

commit internal/policy/policy.go
git tag v1.0.0-no-rc
git tag v1.0.0
expect pass v1.0.0-rc.1 "a pre-release tag passes without a candidate"
expect fail v1.0.0 "a final tag with no candidate fails"

git tag v1.1.0-rc.1
commit docs/runbook.md website/landing/index.html README.md SECURITY.md
git tag v1.1.0
expect pass v1.1.0 "docs, website and root Markdown after the candidate pass"

git tag v1.2.0-rc.1
commit internal/controller/node_controller.go
git tag v1.2.0
expect fail v1.2.0 "code after the candidate fails"

git tag v1.3.0-rc.1
commit docs/nested/README.md charts/kube-headroom/README.md
git tag v1.3.0
expect fail v1.3.0 "Markdown outside the root, docs/ and website/ fails"

commit internal/a.go
git tag v1.4.0-rc.2
commit internal/b.go
git tag v1.4.0-rc.10
commit docs/x.md
git tag v1.4.0
expect pass v1.4.0 "the newest candidate is rc.10, not rc.2"

git tag v1.5.0-rc.1
git mv internal/b.go docs/b.go
git commit -q -m "move code into docs"
git tag v1.5.0
expect fail v1.5.0 "code moved into docs/ fails"

git tag v1.6.0-rc.1
git tag v1.6.0
expect pass v1.6.0 "a final tag on the candidate's own commit passes"

expect fail v1.7 "a malformed tag fails"
expect fail vbogus-1 "a malformed pre-release tag fails"
expect fail v1.2-rc.1 "a pre-release of a malformed version fails"
expect fail v1.0.0-. "an empty pre-release identifier fails"
expect fail v1.0.0-rc..1 "an empty identifier between dots fails"
expect fail v01.0.0-rc.1 "a leading zero in the version fails"
expect fail v1.0.0-rc.01 "a leading zero in a numeric identifier fails"
expect pass v1.0.0-beta-2.x.7 "hyphens and alphanumerics in identifiers pass"
expect fail v9.9.9 "a final tag with no candidate and no tag object fails"

git tag v1.8.0
git tag v1.8.0-rc.1 "$(git hash-object -w --stdin <<<'not a commit')"
expect fail v1.8.0 "a candidate that names no commit fails rather than passing"

expect_output() { # expect_output <tag> <want GITHUB_OUTPUT contents> <description>
  local out="$repo/.gh-output" got
  : >"$out"
  GITHUB_OUTPUT=$out "$check" "$1" >/dev/null 2>&1 || true
  got=$(cat "$out")
  if [[ $got == "$2" ]]; then
    echo "ok   $3"
  else
    echo "FAIL $3: $1 wrote '$got', want '$2'"
    failures=$((failures + 1))
  fi
}

expect_output v1.1.0-rc.1 prerelease=true "a pre-release tag writes prerelease=true"
expect_output v1.1.0 prerelease=false "a passing final tag writes prerelease=false"
expect_output v1.2.0 "" "a refused final tag writes nothing"

if ((failures)); then
  echo "check-release-candidate_test: $failures failure(s)"
  exit 1
fi
echo "check-release-candidate_test: all cases passed"
