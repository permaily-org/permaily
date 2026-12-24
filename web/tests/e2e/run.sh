#!/usr/bin/env bash
# Runs the real-browser suite of the web app as CI does: builds the dev enclave and the played vendors here
# (enclave.sh build), then runs the browsers and the enclave in one container of Playwright's image with no network but
# its own loopback (--network none), so nothing the tests do can reach anything outside: not OpenAI, not a vendor, not a
# provider. The app's names are written in the container's hosts file for Node (the tests' own requests); the
# browsers resolve a .localhost name to the loopback address by themselves.
#
# Usage: web/tests/e2e/run.sh [playwright test arguments...]
# Needs: go, bun, docker, and `bun install` done in web/ and in web/tests/e2e.
set -euo pipefail
cd "$(dirname "$0")/../../.."
root=$(pwd)
image=mcr.microsoft.com/playwright:v1.65.0-noble@sha256:9beb546099e11f52d62e505537914870e01a67e0e6b00ae41da4775324e73dbe
test -d web/tests/e2e/node_modules/@playwright/test || { echo "run bun install in web/tests/e2e" >&2; exit 1; }

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
web/tests/e2e/enclave.sh build "$work"
chmod -R a+rX "$work"

hosts=()
for name in app api mcp inbox; do hosts+=(--add-host "$name.permaily.localhost:127.0.0.1"); done
docker run --rm --network none "${hosts[@]}" --ipc host -u "$(id -u):$(id -g)" \
  -e HOME=/tmp -e CI -e E2E_BROWSERS -e E2E_ENCLAVE_BUILD=/work -e NPM_CONFIG_UPDATE_NOTIFIER=false \
  -v "$root:/src" -v "$work:/work:ro" -w /src/web/tests/e2e \
  "$image" npx playwright test "$@"
