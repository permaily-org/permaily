#!/usr/bin/env bash
# Brings the certificate authorities compiled into the enclave (Mozilla's list,
# in golang.org/x/crypto/x509roots/fallback) to the newest that Go publishes,
# with the Nix hash of the Go modules, and prints which ones changed.
#
#   scripts/root-certificates.sh        # update go.mod, go.sum and nix/go.nix
#   scripts/root-certificates.sh --pr   # and open the pull request, or refresh it
#
# Dependabot cannot: the module has commits and no versions, and Dependabot asks
# for the version of x/crypto instead and fails, so .github/dependabot.yml leaves
# the module out. The workflow root-certificates runs this every week.
#
# Every commit of x/crypto is a new version of the module, so it is updated only
# when the list or the code that reads it changed.
#
# Needs go, jq and nix. --pr also needs gh, GITHUB_REPOSITORY and GH_TOKEN, a
# token that can push a branch and open a pull request.
set -euo pipefail

cd "$(dirname "$0")/.."
module=golang.org/x/crypto/x509roots/fallback
branch=build/root-certificates
title="build: update the enclave's root certificates"
files=(go.mod go.sum nix/go.nix)

pr=false
case ${1:-} in
  '') ;;
  --pr) pr=true ;;
  *) echo "usage: scripts/root-certificates.sh [--pr]" >&2; exit 2 ;;
esac
git diff --quiet HEAD -- "${files[@]}" || { echo "commit or undo the changes to ${files[*]} first" >&2; exit 2; }
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# list DIR: one line per authority of the module in DIR, with its constraint.
list() {
  awk '
    /^\t\{/ { cn = sha = after = "" }
    /^\t\tcn:/ { sub(/^[^"]*"/, ""); sub(/",$/, ""); cn = $0 }
    /^\t\tsha256Hash:/ { split($0, v, "\""); sha = v[2] }
    /^\t\tdistrustAfter:/ { split($0, v, "\""); after = ", only for certificates issued until " v[2] }
    /^\t\},/ { print cn " (" substr(sha, 1, 16) after ")" }
  ' "$1/bundle/bundle.go" | LC_ALL=C sort
}

from=$(go list -m -f '{{.Version}}' "$module")
old=$(go mod download -json "$module@$from" | jq -er .Dir)
latest=$(go mod download -json "$module@latest")
to=$(jq -er .Version <<<"$latest")
new=$(jq -er .Dir <<<"$latest")
if diff -r "$old" "$new" >/dev/null; then
  echo "The root certificates are the newest: $to changes nothing in them."
  exit 0
fi
list "$old" >"$work/old"
list "$new" >"$work/new"
[[ -s $work/old && -s $work/new ]] || { echo "could not read the list of $module: its format changed" >&2; exit 1; }

# Only the module's own line of go.mod may change.
go get "$module@$to"
go mod tidy
if git diff -U0 -- go.mod | grep '^[-+][^-+]' | grep -vF "$module "; then
  echo "updating $module to $to changes more than its own line of go.mod: do it by hand" >&2
  exit 1
fi

# Nix says the hash of the modules when the one it is given is wrong.
fake=sha256-AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=
sed -i "s#vendorHash = \"[^\"]*\"#vendorHash = \"$fake\"#" nix/go.nix
nix build .#permaily-verify --no-link >"$work/nix" 2>&1 || true
hash=$(sed -nE 's/^ *got: +(sha256-[A-Za-z0-9+/]{43}=).*$/\1/p' "$work/nix")
if [[ $(wc -l <<<"$hash") != 1 || -z $hash ]]; then
  cat "$work/nix" >&2
  echo "Nix did not say the hash of the Go modules" >&2
  exit 1
fi
sed -i "s#$fake#$hash#" nix/go.nix

{
  echo "Go published a newer list of the certificate authorities compiled into the enclave (\`$module\`, Mozilla's list), which decide whose certificates it accepts when it calls out. It goes from \`$from\` to \`$to\`, with the Nix hash of the Go modules."
  echo
  if cmp -s "$work/old" "$work/new"; then
    echo "The authorities are the same: only the module's code changed."
  else
    echo "Removed (\`-\`) and added (\`+\`), a changed limit being both:"
    echo
    echo '```diff'
    diff -U0 "$work/old" "$work/new" | grep '^[-+][^-+]' || true
    echo '```'
    echo
    echo "Before merging, check that no service the enclave calls has a certificate from an authority that was removed."
  fi
} >"$work/body"
cat "$work/body"
$pr || exit 0

git checkout -q -B "$branch"
git -c user.name="github-actions[bot]" -c user.email="41898282+github-actions[bot]@users.noreply.github.com" \
  commit -q -m "$title" -- "${files[@]}"
remote="https://x-access-token:${GH_TOKEN}@github.com/${GITHUB_REPOSITORY}.git"
# Push only when the branch does not hold these files already, so that a run
# with nothing new does not start CI again.
if ! git fetch -q "$remote" "$branch" 2>/dev/null || ! git diff --quiet FETCH_HEAD -- "${files[@]}"; then
  git push -q --force "$remote" "$branch"
fi
url=$(gh pr list --repo "$GITHUB_REPOSITORY" --head "$branch" --base develop --state open --json url --jq '.[0].url // empty')
if [[ -z $url ]]; then
  url=$(gh pr create --repo "$GITHUB_REPOSITORY" --base develop --head "$branch" --title "$title" --label dependencies --body-file "$work/body")
else
  gh pr edit "$url" --repo "$GITHUB_REPOSITORY" --body-file "$work/body" >/dev/null
fi
echo "Pull request: $url"
