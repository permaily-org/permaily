#!/usr/bin/env bash
# The dev enclave of the real-browser tests (playwright.config.ts). `build <dir>` builds the web app, embeds it as the
# image's build does (docs/build.md, "Local development"), and builds into <dir> cmd/permaily-enclave in dev mode with
# it and the played vendors of web/tests/e2e/vendor, both static; internal/webui/dist is left as it was found when it
# held only its placeholder. `<port>` runs them, from E2E_ENCLAVE_BUILD when it names a directory `build` filled (as
# run.sh does), else built first: the enclave for the domain permaily.localhost (every browser resolves a .localhost
# name to the loopback address by itself) on <port>, its SMTP on <port>+1, and the played vendors on 127.0.0.1:<port>+2
# as the only vendors it reaches (-dev-vendors, -dev-vendors-ca). The model is decidetest's fake, which never reaches
# OpenAI; the providers are dev mode's own. Building needs go and bun (`nix develop`); running needs neither.
#
# Usage: web/tests/e2e/enclave.sh build <dir>
#        web/tests/e2e/enclave.sh <port>
set -euo pipefail
cd "$(dirname "$0")/../../.."

build() {
  local out=$1
  (cd web && bun run build >/dev/null)
  local dist=internal/webui/dist placeholder_only=false status=0
  if [[ $(find "$dist" -mindepth 1 -not -name .gitkeep | head -1) == "" ]]; then placeholder_only=true; fi
  cp -R web/dist/. "$dist/"
  CGO_ENABLED=0 go build -tags dev -o "$out/permaily-enclave" ./cmd/permaily-enclave || status=$?
  if [[ $placeholder_only == true ]]; then
    find "$dist" -mindepth 1 -maxdepth 1 -not -name .gitkeep -exec rm -rf {} +
  fi
  [[ $status -eq 0 ]] || exit $status
  CGO_ENABLED=0 go test -c -o "$out/vendor.test" ./web/tests/e2e/vendor
}

if [[ ${1:-} == build ]]; then
  build "${2:?usage: enclave.sh build <dir>}"
  exit 0
fi

port=${1:?usage: enclave.sh <port>}
work=$(mktemp -d)
pids=()
cleanup() {
  for pid in "${pids[@]}"; do kill "$pid" 2>/dev/null || true; done
  for pid in "${pids[@]}"; do wait "$pid" 2>/dev/null || true; done
  rm -rf "$work"
}
trap cleanup EXIT INT TERM
bin=${E2E_ENCLAVE_BUILD:-}
if [[ -z $bin ]]; then
  bin=$work
  build "$bin"
fi

PERMAILY_E2E_VENDORS_ADDR="127.0.0.1:$((port + 2))" PERMAILY_E2E_VENDORS_CA="$work/vendors.pem" \
  "$bin/vendor.test" -test.run '^TestServe$' -test.timeout 0 &
pids+=($!)
for _ in $(seq 1 100); do [[ -s $work/vendors.pem ]] && break; sleep 0.1; done
[[ -s $work/vendors.pem ]] || { echo "the played vendors did not start" >&2; exit 1; }

# The operator's token the tests use (specs/world.ts, operatorToken): its SHA-256 is all the enclave holds.
token_sha256=$(printf %s 'web-e2e-operator' | sha256sum | cut -d' ' -f1)
"$bin/permaily-enclave" -domain permaily.localhost -port "$port" -smtp-port "$((port + 1))" \
  -admin-token-sha256 "$token_sha256" -dev-vendors "127.0.0.1:$((port + 2))" -dev-vendors-ca "$work/vendors.pem" \
  >"$work/enclave.log" 2>&1 &
pids+=($!)
# The enclave's log goes to the terminal only when it stops on its own: the tests' output stays readable.
status=0
wait -n "${pids[@]}" || status=$?
echo "the dev enclave or the played vendors stopped ($status); the enclave's log:" >&2
tail -40 "$work/enclave.log" >&2
exit 1
