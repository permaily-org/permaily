import AxeBuilder from '@axe-core/playwright'
import { expect, type Page, test } from '@playwright/test'
import { AppApi, addressFor, apiResource, claudeCode, seedRecord, Vendor } from './world.ts'

/*
  Accessibility in real browsers (docs/accessibility.md): axe, WCAG 2.0, 2.1 and 2.2 at A and AA, on the app's main
  screens as a dev enclave serves them, signed out and signed in, in the light and the dark theme (the system's, as the
  app follows it with nothing stored), with real layout and colours, so contrast is measured. Any violation fails.
*/

const tags = ['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa', 'wcag22a', 'wcag22aa']

/** axe on the page as it is, every violation named by its rule and where. */
async function violations(page: Page): Promise<string[]> {
  const results = await new AxeBuilder({ page }).withTags(tags).analyze()
  return results.violations.flatMap((v) =>
    v.nodes.map(
      (n) =>
        `${v.id} (${v.impact}): ${n.target.join(' ')} — ${n.failureSummary?.split('\n')[1]?.trim() ?? ''}`,
    ),
  )
}

/** Opens a screen and waits until it has drawn what it read: its h1, and nothing still loading. */
async function open(page: Page, path: string, heading?: string | RegExp) {
  await page.goto(path)
  await expect(
    page.getByRole('heading', { level: 1, ...(heading ? { name: heading } : {}) }).first(),
  ).toBeVisible()
  await expect(page.locator('[aria-busy="true"]')).toHaveCount(0)
  await expect(page.getByRole('status').filter({ hasText: /^Loading/ })).toHaveCount(0)
}

/** The page is drawn in the theme asked for: the body's background is light or dark. */
async function expectTheme(page: Page, theme: 'light' | 'dark') {
  const [r, g, b] = (await page.evaluate(() => getComputedStyle(document.body).backgroundColor))
    .match(/\d+/g)
    ?.map(Number) ?? [0, 0, 0]
  expect((r + g + b) / 3 > 128 ? 'light' : 'dark').toBe(theme)
}

async function check(page: Page, screen: string) {
  expect.soft(await violations(page), `axe on ${screen}`).toEqual([])
}

for (const theme of ['light', 'dark'] as const) {
  test.describe(`${theme} theme`, () => {
    test.beforeEach(async ({ page }) => {
      await page.emulateMedia({ colorScheme: theme, reducedMotion: 'reduce' })
    })

    test('signed out: signing in and signing up', async ({ page }, info) => {
      await open(page, '/sign-in')
      await expectTheme(page, theme)
      await check(page, '/sign-in')
      await page.getByLabel('Email address').fill(addressFor(info, 'nobody'))
      await page.getByRole('button', { name: 'Continue', exact: true }).click()
      await expect(page.getByLabel('Code from the message')).toBeVisible()
      await check(page, 'the sign-in code step')
      await open(page, '/sign-up')
      await check(page, '/sign-up')
    })

    test('signed in: every main screen', async ({ page, context, browserName }, info) => {
      // Firefox's content process dies (SIGSEGV) in about one run in three while axe analyzes a connection's page or
      // the consent screen after the screens before them, in Playwright's Firefox (1.65) here and in CI; neither page
      // alone, analyzed 40 times, does it. Until that is understood these screens are checked in Chromium and WebKit
      // (docs/accessibility.md, TODO). The signed-out screens run in Firefox too.
      test.skip(
        browserName === 'firefox',
        "Firefox's content process crashes under axe on these screens",
      )
      test.setTimeout(120_000)
      const vendor = new Vendor(claudeCode, apiResource)
      await vendor.start()
      try {
        const api = new AppApi(context)
        const { mailbox } = await seedRecord(api, addressFor(info, 'ida'), vendor)
        const { messages } = await api.ok<{ messages: Array<{ id: string }> }>(
          'GET',
          `/api/v1/mailboxes/${mailbox.id}/messages`,
        )
        const { connections } = await api.ok<{ connections: Array<{ id: string }> }>(
          'GET',
          '/api/v1/connections',
        )
        const { version } = await api.ok<{ version: number }>('GET', '/api/v1/rules')
        const draft = {
          name: 'Bank',
          effect: 'hold',
          on: true,
          scope: { to: 'all' },
          criteria: [
            { v: 1, all: [{ any: [{ var: 'from_domain', op: 'is', value: 'bank.example' }] }] },
          ],
        }
        const checked = await api.ok<{ draft_id: string; draft: unknown }>(
          'POST',
          '/api/v1/rules/check',
          { draft },
        )
        const saved = await api.ok<{ id: string }>('POST', '/api/v1/rules', {
          draft_id: checked.draft_id,
          draft: checked.draft,
          version,
        })

        const screens: Array<[string, string | RegExp | undefined]> = [
          ['/', undefined],
          ['/inbox', undefined],
          [`/inbox/${mailbox.id}`, undefined],
          [`/inbox/${mailbox.id}/${messages[0].id}`, undefined],
          ['/accounts', undefined],
          [`/accounts/${mailbox.id}/forwarding`, undefined],
          ['/accounts/new', undefined],
          ['/connections', undefined],
          ['/connections/claude.ai/overview', undefined],
          [`/connections/claude.ai/${connections[0].id}`, undefined],
          ['/rules', undefined],
          ['/rules/new', undefined],
          [`/rules/${saved.id}`, undefined],
          ['/activity', 'Activity'],
          ['/settings', undefined],
        ]
        await open(page, '/')
        await expectTheme(page, theme)
        for (const [path, heading] of screens) {
          await open(page, path, heading)
          await check(page, path)
        }
        // A receipt's panel, open beside the list.
        await open(page, '/activity', 'Activity')
        await page
          .getByRole('button', { name: /Made available/ })
          .first()
          .click()
        await check(page, '/activity with a receipt open')

        // The consent screen, from a vendor on another site.
        await vendor.connect(page)
        await expect(page.getByRole('heading', { name: /asks to read your mail\.$/ })).toBeVisible()
        await check(page, 'the consent screen')
      } finally {
        await vendor.stop()
      }
    })
  })
}
