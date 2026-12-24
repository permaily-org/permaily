# 0044 The web app's real-browser tests run against a dev enclave

Status: Accepted
Date: 2026-12-24

## Context

The real-browser tests of the web app (`web/tests/e2e`, ADR 0030's V63 and ADR 0040's U32) played the API in the browser's context, on the app's dev server and on the built app behind a test server that composed only the enclave's router, app host and SPA handler, in Chromium alone. The routes they played are all composed into `cmd/permaily-enclave` now, and its dev mode plays what is outside it: the providers, the vendors (`-dev-vendors`, `-dev-vendors-ca`) and the model (decidetest's fake). Played answers drift from the server's: the default rule's words and a sign-in that counts as a fresh proof were the server's otherwise. axe had run only in jsdom, which measures no contrast, and Activity's downloads only in jsdom.

## Options

1. **Keep the played API**, and add Firefox and WebKit to it.
2. **A dev enclave serving the built app**, every account made by the tests through its routes, and only what it cannot be brought to in a test's time played in the browser.
3. **A dev enclave behind the app's dev server**, as `bun run dev` develops against one.

## Decision

2, in Chromium, Firefox and WebKit, in the required `web` check (`web-e2e`).

- **The enclave.** `web/tests/e2e/enclave.sh` builds the app, embeds it and builds `cmd/permaily-enclave` with `-tags dev`; it runs for the domain `permaily.localhost`, which every browser resolves to the loopback address by itself, so no browser needs a proxy or a resolver rule. The vendors are `web/tests/e2e/vendor`, a test-only Go package that serves their documents over HTTP/2 under an authority of its own. The dev server is gone from the tests: it is not what anybody is served.
- **No network.** `web/tests/e2e/run.sh` builds the enclave on the runner and runs it with the browsers in Playwright's image with `--network none`: nothing a test does can reach OpenAI, a vendor or a provider.
- **Played, one answer at a time.** A proof older than ten minutes (dev mode's clock moves only from Go's tests) and an account with 64 connections: the next answer of one route is the server's refusal, and everything after it is the enclave's. A record past 16 MiB, which a connection's 20 searches a minute cannot make in a test's time, is the enclave's own pages repeated, for the download in parts.
- **Passkeys** in Chromium alone, by its virtual authenticator. axe on the signed-in screens in Chromium and WebKit: Firefox's content process crashes under it there, one run in three (docs/accessibility.md).
- **Accounts.** Each test makes its own, so the tests share nothing but the enclave and need no reset.

## Consequences

- The suite runs in under two minutes for the three browsers on a laptop; the job builds the enclave and pulls Playwright's image, which `message-frame` also uses.
- A change to a route the app calls is now tested by the app's own flows in three browsers, and axe measures contrast in both themes.
- Not covered: real Safari and a phone, real authenticators, the browser's question about several downloads (Playwright's browsers do not ask), the admin panel's screens under axe, and the focus ring as drawn (docs/web.md, docs/accessibility.md).
- Amends ADR 0030's V63 (choice 6): "against a played vendor and the dev server" is now against a played vendor and a dev enclave.
