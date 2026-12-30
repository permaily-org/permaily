#!/usr/bin/env bash
# The hashes Nix wants of the dependencies it downloads: the Go modules
# (vendorHash in nix/go.nix) and the web app's node_modules (nix/web.nix, one
# per platform, because some packages ship native binaries). They change with
# go.sum and web/bun.lock, and only Nix can say them.
#
#   scripts/nix-hashes.sh compute go [DIR]    # update the Go modules' hash
#   scripts/nix-hashes.sh compute web [DIR]   # update node_modules' for this platform
#   scripts/nix-hashes.sh set [DIR]           # write the hashes read from standard input
#
# DIR is a checkout (this one by default). compute needs nix and network, and
# prints what it wrote, a line "go sha256-..." or "x86_64-linux sha256-...",
# which is what set reads. set takes nothing else: the workflow
# dependabot-hashes gives it lines from a job that ran a pull request's code.
set -euo pipefail

usage() { sed -n '7,9s/^# *//p' "$0" >&2; exit 2; }
fail() { echo "nix-hashes: $*" >&2; exit 1; }

# write KEY HASH: puts HASH in the one place KEY has in the checkout.
write() {
  local key=$1 hash=$2 file name
  [[ $hash =~ ^sha256-[A-Za-z0-9+/]{43}=$ ]] || fail "not a hash: ${hash@Q}"
  case $key in
    go) file=nix/go.nix name=vendorHash ;;
    x86_64-linux | aarch64-linux) file=nix/web.nix name=$key ;;
    *) fail "not a hash this repository has: ${key@Q}" ;;
  esac
  [[ -f $file && ! -L $file ]] || fail "$file is not a file"
  [[ $(grep -cE "^ *$name = \"sha256-[^\"]*\";\$" "$file") == 1 ]] || fail "$file does not hold one $name"
  sed -i -E "s#^( *$name = \")sha256-[^\"]*(\";)\$#\1$hash\2#" "$file"
}

command=${1:-}
case $command in
  compute) what=${2:-} dir=${3:-} ;;
  set) dir=${2:-} ;;
  *) usage ;;
esac
cd "${dir:-$(dirname "$0")/..}"

if [[ $command == set ]]; then
  while read -r key hash rest; do
    [[ -z $rest ]] || fail "not a line of hashes: ${rest@Q}"
    write "$key" "$hash"
  done
  exit 0
fi

case $what in
  go) key=go file=nix/go.nix target=permaily-verify ;;
  web)
    file=nix/web.nix target=web
    case $(uname -sm) in
      'Linux x86_64') key=x86_64-linux ;;
      'Linux aarch64') key=aarch64-linux ;;
      *) fail "the image is not built on $(uname -sm)" ;;
    esac
    ;;
  *) usage ;;
esac
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cp "$file" "$work/before"
# Nix says the right hash when it is given a wrong one.
write "$key" sha256-AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=
nix build ".#$target" --no-link >"$work/log" 2>&1 || true
hash=$(sed -nE 's/^ *got: +(sha256-[A-Za-z0-9+/]{43}=).*$/\1/p' "$work/log")
if [[ -z $hash || $hash == *$'\n'* ]]; then
  cp "$work/before" "$file"
  cat "$work/log" >&2
  fail "Nix did not say the hash for $what"
fi
write "$key" "$hash"
echo "$key $hash"
