#!/usr/bin/env bash
# Verifies production with the verifier and the measurements published in the
# latest release, the way the scheduled `verify-production` workflow does.
#
#   scripts/verify-production.sh [extra permaily-verify flags]
#
# Between the publication of a release and its deployment production still runs
# the previous one, so when the latest release does not verify the previous one
# is tried: if that one passes, the result is a pass with a notice.
#
# Whether someone else holds a certificate for the service's names is asked of a
# Certificate Transparency search outside our control, which is sometimes down.
# When that is all that failed, the verifier is run again after each of the
# waits in PERMAILY_CT_WAITS (seconds); if the search never answers, nothing was
# found wrong but that one question has no answer, and the exit is 3.
#
# Exit: 0 every check passed, 1 production does not verify, 2 it could not be
# tried, 3 everything passed but the search did not answer (ADR 0046).
#
# This trusts the release files (checked against their Sigstore provenance)
# instead of a local rebuild; scripts/verify.sh is the full check. Needs gh.
set -euo pipefail

repo=${PERMAILY_REPO:-permaily-org/permaily}
case $(uname -m) in
  x86_64) arch=amd64 ;;
  aarch64 | arm64) arch=arm64 ;;
  *) echo "unsupported architecture $(uname -m)" >&2; exit 2 ;;
esac
read -ra ct_waits <<<"${PERMAILY_CT_WAITS-30 60 120}"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# ct_unanswered REPORT: the only check that failed is the certificates', and only
# because the search did not answer: too many requests, a server error, or no
# answer at all. The verifier asks it after the CAA records passed. Any other
# failure, a malformed answer included, is not this.
ct_unanswered() {
  [[ $(grep -c '^FAIL' "$1") == 1 ]] || return 1
  grep -A1 '^FAIL  certificates outside the enclave$' "$1" | tail -n 1 |
    grep -qE '^      certificate transparency: (HTTP (429|5[0-9][0-9]): |Get "|unexpected EOF|context deadline exceeded|net/http: )'
}

# check TAG [flags]: runs that release's verifier against production, once
# both of its files verify against their provenance. It returns 0 when every
# check passed, 3 when only the certificate search did not answer, and 1
# otherwise. It is called on the left of `||`, where bash ignores `set -e`
# inside it: every step returns on its own failure, so a verifier whose
# provenance does not verify never runs.
check() {
  local tag=$1; shift
  local dir=$work/$tag verifier=permaily-verify-linux-$arch f status wait
  mkdir -p "$dir" || return 1
  gh release download "$tag" --repo "$repo" --dir "$dir" --pattern pcrs.json --pattern "$verifier" || {
    echo "could not download $tag's pcrs.json and $verifier" >&2
    return 1
  }
  for f in pcrs.json "$verifier"; do
    gh attestation verify "$dir/$f" --repo "$repo" \
      --signer-workflow "$repo/.github/workflows/release.yml" --source-ref refs/heads/main >/dev/null || {
      echo "the provenance of $tag's $f does not verify: not running it" >&2
      return 1
    }
  done
  chmod +x "$dir/$verifier" || return 1
  echo "== permaily-verify $tag =="
  for wait in "${ct_waits[@]}" last; do
    status=0
    "$dir/$verifier" -pcrs "$dir/pcrs.json" "$@" >"$dir/report" 2>&1 || status=$?
    if [[ $status != 1 ]] || ! ct_unanswered "$dir/report"; then
      cat "$dir/report"
      [[ $status == 0 ]] || return 1
      return 0
    fi
    [[ $wait != last ]] || break
    echo "The Certificate Transparency search did not answer. Verifying again in $wait s."
    sleep "$wait" || return 1
  done
  cat "$dir/report"
  return 3
}

# unanswered TAG [note]: the result when only the search did not answer.
unanswered() {
  echo
  echo "RESULT: production runs $1 and passes every check that could be made${2:-}. The Certificate Transparency search did not answer, so this run does not say whether someone else holds a certificate for its names."
  exit 3
}

mapfile -t tags < <(gh release list --repo "$repo" --limit 2 --exclude-drafts --exclude-pre-releases --json tagName -q '.[].tagName')
[[ ${#tags[@]} -ge 1 ]] || { echo "no releases in $repo" >&2; exit 2; }

status=0
check "${tags[0]}" "$@" || status=$?
case $status in
  0)
    echo
    echo "RESULT: production runs ${tags[0]}, the latest release, and passes every check."
    exit 0
    ;;
  3) unanswered "${tags[0]}, the latest release," ;;
esac
if [[ ${#tags[@]} -ge 2 ]]; then
  echo
  echo "The latest release does not verify. Trying the previous one, in case it is not deployed yet."
  status=0
  check "${tags[1]}" "$@" || status=$?
  case $status in
    0)
      echo
      echo "RESULT: production runs ${tags[1]} and passes every check; the latest release ${tags[0]} is not deployed."
      echo "::notice::production runs ${tags[1]}; ${tags[0]} is not deployed yet"
      exit 0
      ;;
    3) unanswered "${tags[1]}" "; the latest release ${tags[0]} is not deployed" ;;
  esac
fi
echo
echo "RESULT: production does not verify against ${tags[*]}."
exit 1
