import { expect, type Page, type TestInfo, test } from '@playwright/test'
import {
  AppApi,
  addressFor,
  apiResource,
  appOrigin,
  claudeCode,
  connectByApi,
  modelOn,
  refuseOnce,
  Vendor,
} from './world.ts'

/*
  V63 (ADR 0030), what only the server decides, as the dev enclave serves the built app: its router's security headers,
  framing, every spelling of the consent page it serves, opening a page of the app directly or by a reload, and Back
  within the app after leaving the screen by its own link. In Chromium, Firefox and WebKit.
*/

let vendor: Vendor

test.beforeEach(async () => {
  vendor = new Vendor()
  await vendor.start()
})

test.afterEach(async () => {
  await vendor.stop()
})

/** Nothing of the vendor's request is in the address bar, the history's state or storage. */
async function expectNothingKept(page: Page) {
  const kept = await page.evaluate(() =>
    JSON.stringify([
      window.location.href,
      window.history.state,
      { ...localStorage },
      { ...sessionStorage },
    ]),
  )
  for (const secret of [vendor.state, 'claude-code-client-metadata', 'pmq_'])
    expect(kept).not.toContain(secret)
}

async function signedIn(page: Page, info: TestInfo, who: string) {
  const api = new AppApi(page.context())
  await api.signUp(addressFor(info, who), who)
  return { api, mailbox: await api.mailbox('Personal') }
}

const screenHeading = /asks to read your mail\.$/

test('the consent page has the production headers, and sends no Referer and logs nothing through Deny', async ({
  page,
  context,
  browserName,
}, info) => {
  await signedIn(page, info, 'kim')
  const refers: string[] = []
  const logs: string[] = []
  page.on('request', (r) => {
    // Every Referer but the vendor's own page's, which the browser sends on the way in to the app.
    const referer = r.headers().referer
    if (referer && referer !== `${vendor.origin}/`) refers.push(referer)
  })
  // What the app's own scripts log: Firefox also tells of the layout Playwright's own evaluation forced.
  page.on('console', (m) => {
    if (m.location().url.startsWith(appOrigin)) logs.push(m.text())
  })
  const response = page.waitForResponse((r) => new URL(r.url()).pathname === '/oauth/authorize')
  await vendor.connect(page)
  const headers = (await response).headers()
  expect(headers['referrer-policy']).toBe('no-referrer')
  expect(headers['content-security-policy']).toContain("frame-ancestors 'none'")
  await expect(page.getByRole('heading', { name: screenHeading })).toBeVisible()
  await expectNothingKept(page)
  if (browserName === 'chromium') {
    // What is enforced of the history: the entry the app shows is the cleaned address. The browser may keep the
    // address it was first sent to elsewhere in its own records of the navigation (docs/threat-model.md).
    const cdp = await context.newCDPSession(page)
    const history = await cdp.send('Page.getNavigationHistory')
    expect(history.entries[history.currentIndex].url).toBe(`${appOrigin}/oauth/authorize`)
  }
  await page.getByRole('button', { name: /^Deny/ }).click()
  await expect(page.getByRole('heading', { name: 'The vendor got an answer' })).toBeVisible()
  // The only Referer is the vendor's own, on the way in: none of the app's requests carries one.
  expect(refers).toEqual([])
  expect(logs).toEqual([])
})

test('the consent page will not open inside a vendor’s frame', async ({ page }, info) => {
  await signedIn(page, info, 'lou')
  await page.goto(vendor.origin)
  const asked: string[] = []
  page.on('request', (r) => {
    if (r.url().startsWith(appOrigin)) asked.push(new URL(r.url()).pathname)
  })
  // Every browser says so in its console, each in its own words.
  const refused = page.waitForEvent('console', (m) => m.text().includes('frame-ancestors'))
  await page.evaluate((src) => {
    const frame = document.createElement('iframe')
    frame.src = src
    document.body.append(frame)
  }, `${appOrigin}/oauth/authorize?${vendor.query()}`)
  await refused
  // The document was asked for and refused: none of the app's scripts, and so none of its API, was reached.
  expect(asked).toEqual(['/oauth/authorize'])
})

for (const path of ['/oauth/authorize/', '/OAuth/Authorize']) {
  test(`${path}, which the server serves as the consent page, is cleaned before signing in`, async ({
    page,
  }) => {
    const response = page.waitForResponse((r) => new URL(r.url()).pathname === path)
    await vendor.connect(page, path)
    expect((await response).status()).toBe(200)
    await expect(page.getByLabel('Email address')).toBeVisible()
    await expectNothingKept(page)
  })

  test(`${path} signed in shows the request, with the address cleaned`, async ({ page }, info) => {
    await signedIn(page, info, 'max')
    await vendor.connect(page, path)
    await expect(page.getByRole('heading', { name: screenHeading })).toBeVisible()
    expect(new URL(page.url()).pathname).toBe('/oauth/authorize')
    expect(new URL(page.url()).search).toBe('')
    await expectNothingKept(page)
  })
}

test('a vendor’s overview opens directly and on a reload', async ({ page }, info) => {
  const { api, mailbox } = await signedIn(page, info, 'ned')
  await modelOn()
  const app = new Vendor(claudeCode, apiResource)
  await app.start()
  try {
    await connectByApi(api, app, mailbox.id)
  } finally {
    await app.stop()
  }
  const response = await page.goto('/connections/claude.ai/overview')
  expect(response?.status()).toBe(200)
  await expect(page.getByRole('heading', { level: 1, name: '1 connection.' })).toBeVisible()
  const again = await page.reload()
  expect(again?.status()).toBe(200)
  await expect(page.getByRole('heading', { level: 1, name: '1 connection.' })).toBeVisible()
  // The list leads there.
  await page.goto('/connections')
  await page.getByRole('link', { name: 'claude.ai' }).click()
  await expect(page).toHaveURL(`${appOrigin}/connections/claude.ai/overview`)
})

test('Back within the app, after leaving the screen by its own link, finds nothing', async ({
  page,
}, info) => {
  await signedIn(page, info, 'oda')
  const started: string[] = []
  page.on('request', (r) => {
    if (new URL(r.url()).pathname === '/api/v1/oauth/requests') started.push(r.method())
  })
  await vendor.connect(page)
  await expect(page.getByRole('heading', { name: screenHeading })).toBeVisible()
  // An account with 64 connections is not one a test makes: the decision's answer is the refusal the server gives it.
  await refuseOnce(page, /\/decision$/, 409, 'too_many_connections')
  await page.getByRole('button', { name: /^Allow/ }).click()
  await expect(page.getByText(/Going there forgets this request/)).toBeVisible()
  await page.getByRole('link', { name: 'Your connections' }).click()
  await expect(page.getByRole('heading', { level: 1, name: 'No connections.' })).toBeVisible()
  await page.goBack()
  await expect(
    page.getByRole('heading', { name: "This request isn't here any more" }),
  ).toBeVisible()
  expect(started).toEqual(['POST'])
})
