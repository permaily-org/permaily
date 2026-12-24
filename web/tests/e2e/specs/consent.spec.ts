import { expect, type Page, test } from '@playwright/test'
import {
  AppApi,
  addressFor,
  apiOrigin,
  codeSentBy,
  confirmSubject,
  olderProof,
  signInSubject,
  Vendor,
  withAuthenticator,
} from './world.ts'

/*
  V63 (ADR 0030): the hand-off between a vendor, the app and a dev enclave, in Chromium, Firefox and WebKit. The browser
  arrives at the consent screen from the vendor's site, signed out or signed in; signs in by the code of the message in
  the same tab, or by a passkey (Chromium's virtual authenticator); allows, at once after a sign-in or with a fresh
  proof asked and given after an older one, and the vendor's code is exchanged for a token; or denies; and a request
  that ended says so. The enclave's own routes answer everything; its mail is read from /dev/outbox.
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
  for (const secret of [
    vendor.state,
    vendor.query().split('code_challenge=')[1].split('&')[0],
    'claude-code-client-metadata',
    'pmq_',
  ]) {
    expect(kept).not.toContain(secret)
  }
}

const screenHeading = /asks to read your mail\.$/

test('signed out, signs in by code in the same tab, and allows', async ({
  page,
  context,
}, info) => {
  const address = addressFor(info, 'ana')
  const api = new AppApi(context)
  await api.signUp(address, 'Ana')
  await api.mailbox('Personal')
  await context.clearCookies()

  expect(await vendor.connect(page)).toBe(`${vendor.origin}/`)
  await expect(page.getByLabel('Email address')).toBeVisible()
  await expectNothingKept(page)

  await page.getByLabel('Email address').fill(address)
  const code = await codeSentBy(address, signInSubject, () =>
    page.getByRole('button', { name: 'Continue', exact: true }).click(),
  )
  await page.getByLabel('Code from the message').fill(code)
  await page.getByRole('button', { name: 'Sign in' }).click()
  await expect(page.getByRole('heading', { name: screenHeading })).toBeVisible()
  expect(new URL(page.url()).pathname).toBe('/oauth/authorize')
  expect(new URL(page.url()).search).toBe('')
  await expectNothingKept(page)

  // The sign-in was a fresh proof: Allow goes on at once, and the browser leaves for the vendor.
  await page.getByRole('button', { name: /^Allow/ }).click()
  await expect(page.getByRole('heading', { name: 'The vendor got an answer' })).toBeVisible()
  const back = new URLSearchParams(vendor.callbacks.at(-1))
  expect(back.get('state')).toBe(vendor.state)
  expect(back.get('code')).toMatch(/^pmc_/)
  expect(back.get('iss')).toBe(apiOrigin)

  // The code is the vendor's: it gets a token for it, and the connection is listed.
  expect((await vendor.exchange()).access_token).toMatch(/^pma_/)
  const { connections } = await api.ok<{ connections: Array<{ client_name: string }> }>(
    'GET',
    '/api/v1/connections',
  )
  expect(connections.map((c) => c.client_name)).toEqual(['Claude Code'])

  // Back to the app: the request is not there any more.
  await page.goBack()
  await expect(
    page.getByRole('heading', { name: "This request isn't here any more" }),
  ).toBeVisible()
  await expectNothingKept(page)
})

test('Allow after an older sign-in asks for a fresh proof, then goes on by itself', async ({
  page,
  context,
}, info) => {
  const address = addressFor(info, 'eva')
  const api = new AppApi(context)
  await api.signUp(address, 'Eva')
  await api.mailbox('Personal')
  await vendor.connect(page)
  await expect(page.getByRole('heading', { name: screenHeading })).toBeVisible()
  // A sign-in older than ten minutes needs the dev clock moved, which only Go's tests can: the decision's first answer
  // and the ways to confirm are played as the server answers them then (olderProof). The proof and the decision after it are the enclave's.
  await olderProof(page, /\/decision$/)
  await page.getByRole('button', { name: /^Allow/ }).click()
  const dialog = page.getByRole('dialog', { name: "Confirm it's you" })
  const proof = await codeSentBy(address, confirmSubject, () =>
    dialog.getByRole('button', { name: 'Email me a code' }).click(),
  )
  await dialog.getByLabel('Code from the message').fill(proof)
  await dialog.getByRole('button', { name: 'Confirm' }).click()
  await expect(page.getByRole('heading', { name: 'The vendor got an answer' })).toBeVisible()
  const back = new URLSearchParams(vendor.callbacks.at(-1))
  expect(back.get('code')).toMatch(/^pmc_/)
  expect(back.get('state')).toBe(vendor.state)
})

test('signed out, signs in by passkey in the same tab, and denies', async ({
  page,
  context,
  browserName,
}, info) => {
  test.skip(
    browserName !== 'chromium',
    'a passkey needs a virtual authenticator, which only Chromium has',
  )
  const api = new AppApi(context)
  await api.signUp(addressFor(info, 'dov'), 'Dov')
  await api.mailbox('Personal')
  // The passkey is made as a person makes one, in Settings, by the browser's authenticator.
  await withAuthenticator(page)
  await page.goto('/settings')
  await page.getByRole('button', { name: 'Add a passkey' }).click()
  await page.getByLabel('New passkey name').fill('Laptop')
  await page.getByRole('button', { name: 'Continue', exact: true }).click()
  await expect(page.getByText('Laptop', { exact: true })).toBeVisible()
  await context.clearCookies()

  await vendor.connect(page)
  await page.getByRole('button', { name: 'Sign in with a passkey' }).click()
  await expect(page.getByRole('heading', { name: screenHeading })).toBeVisible()
  await page.getByRole('button', { name: /^Deny/ }).click()
  await expect(page.getByRole('heading', { name: 'The vendor got an answer' })).toBeVisible()
  expect(new URLSearchParams(vendor.callbacks.at(-1)).get('error')).toBe('access_denied')
})

test('signed in, arrives from the vendor straight on the screen, denies, and a reload finds nothing', async ({
  page,
  context,
}, info) => {
  const api = new AppApi(context)
  await api.signUp(addressFor(info, 'bea'), 'Bea')
  await api.mailbox('Personal')

  expect(await vendor.connect(page)).toBe(`${vendor.origin}/`)
  await expect(page.getByRole('heading', { name: screenHeading })).toBeVisible()
  await expect(page.getByText('This app runs on your computer.')).toBeVisible()
  await expectNothingKept(page)
  await page.reload()
  await expect(
    page.getByRole('heading', { name: "This request isn't here any more" }),
  ).toBeVisible()

  await vendor.connect(page)
  await page.getByRole('button', { name: /^Deny/ }).click()
  await expect(page.getByRole('heading', { name: 'The vendor got an answer' })).toBeVisible()
  const denied = new URLSearchParams(vendor.callbacks.at(-1))
  expect([...denied.keys()].sort()).toEqual(['error', 'iss', 'state'])
  expect(denied.get('error')).toBe('access_denied')
  expect(denied.get('state')).toBe(vendor.state)
  expect(denied.get('iss')).toBe(apiOrigin)
})

test('a request that ended says so, and the browser stays', async ({ page, context }, info) => {
  const api = new AppApi(context)
  await api.signUp(addressFor(info, 'cai'), 'Cai')
  await api.mailbox('Personal')
  const started = page.waitForResponse(
    (r) => new URL(r.url()).pathname === '/api/v1/oauth/requests',
  )
  await vendor.connect(page)
  const { request } = (await (await started).json()) as { request: { id: string } }
  await expect(page.getByRole('heading', { name: screenHeading })).toBeVisible()
  // Decided elsewhere (another tab of the same session) before this one answers.
  await api.ok('POST', `/api/v1/oauth/requests/${request.id}/decision`, { allow: false })
  const before = vendor.callbacks.length
  await page.getByRole('button', { name: /^Deny/ }).click()
  await expect(page.getByRole('heading', { name: 'That request ended' })).toBeVisible()
  expect(new URL(page.url()).pathname).toBe('/oauth/authorize')
  expect(vendor.callbacks).toHaveLength(before)
})
