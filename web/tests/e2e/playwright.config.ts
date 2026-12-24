import { defineConfig, devices } from '@playwright/test'

// The web app in real browsers, against a dev enclave (enclave.sh: cmd/permaily-enclave in dev mode, serving the built
// app with its played providers, vendors and model; every account is made by the tests, its mail read from
// /dev/outbox). The app is on app.permaily.localhost, which every browser resolves to the loopback address by itself;
// the vendor is a small server on another site (127.0.0.1), so the browser arrives at the consent screen by a
// cross-site navigation. Chromium, Firefox and WebKit run every spec; passkeys are given by Chromium's virtual
// authenticator, which only Chromium has. CI runs them all (.github/workflows/ci.yml, `web-e2e`).
const enclavePort = Number(process.env.E2E_ENCLAVE_PORT ?? 18443)
const browsers = (process.env.E2E_BROWSERS ?? 'chromium,firefox,webkit').split(',')

export default defineConfig({
  testDir: 'specs',
  // A flaky test hides a race; fix it instead of retrying.
  retries: 0,
  forbidOnly: true,
  // One enclave, one outbox: tests run one at a time.
  workers: 1,
  fullyParallel: false,
  timeout: 60_000,
  reporter: process.env.CI ? [['github'], ['list']] : 'list',
  use: {
    baseURL: `https://app.permaily.localhost:${enclavePort}`,
    // The dev enclave's certificate is its own.
    ignoreHTTPSErrors: true,
    trace: 'retain-on-failure',
  },
  webServer: {
    // Builds the app and the dev enclave and runs it, with the played vendors (enclave.sh, which needs go and bun).
    command: `./enclave.sh ${enclavePort}`,
    url: `https://app.permaily.localhost:${enclavePort}/`,
    ignoreHTTPSErrors: true,
    reuseExistingServer: !process.env.CI,
    timeout: 300_000,
  },
  projects: (
    [
      ['chromium', devices['Desktop Chrome']],
      ['firefox', devices['Desktop Firefox']],
      ['webkit', devices['Desktop Safari']],
    ] as const
  )
    .filter(([name]) => browsers.includes(name))
    .map(([name, device]) => ({ name, use: { ...device } })),
})
