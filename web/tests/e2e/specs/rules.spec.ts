import { expect, test } from '@playwright/test'
import { AppApi, addressFor, codeSentBy, confirmSubject, olderProof, Vendor } from './world.ts'

/*
  U32 (ADR 0040, pull request 7): making a rule and seeing it on the consent screen, in Chromium, Firefox and WebKit,
  against a dev enclave. The person builds a rule from conditions, reads the sentence the server wrote, saves it with the
  question that says an answer already being prepared can finish, and a fresh proof; then a vendor sends the browser to
  the consent screen, which lists the rule with what it does and who for, under the default rule.
*/

let vendor: Vendor

test.beforeEach(async () => {
  vendor = new Vendor()
  await vendor.start()
})

test.afterEach(async () => {
  await vendor.stop()
})

test('makes a rule from conditions, saves it with a fresh proof, and sees it on the consent screen', async ({
  page,
  context,
}, info) => {
  const address = addressFor(info, 'eli')
  const api = new AppApi(context)
  await api.signUp(address, 'Eli')
  await api.mailbox('Personal')

  await page.goto('/rules/new')
  await expect(page.getByRole('heading', { name: 'What you save' })).toBeVisible()
  await page.getByLabel('Name').fill('Bank')
  await page.getByRole('button', { name: 'Add criteria' }).click()
  const criteria = page.getByRole('group', { name: 'Criteria 1, where every condition holds' })
  await criteria.getByRole('combobox', { name: 'Field' }).selectOption('from_domain')
  await criteria.getByRole('textbox', { name: 'Add to Sender domain is' }).fill('bank.example')
  await criteria.getByRole('textbox', { name: 'Add to Sender domain is' }).press('Enter')

  // The sentence is the server's.
  const saving = page.getByRole('region', { name: 'What you save' })
  await expect(saving.getByText(/bank\.example/)).toBeVisible()

  await page.getByRole('button', { name: 'Save rule' }).click()
  const question = page.getByRole('dialog', { name: 'Save this rule?' })
  await expect(
    question.getByText(
      'Applies to every request that begins after you save; an answer already being prepared can still finish.',
    ),
  ).toBeVisible()
  // A sign-in older than ten minutes needs the dev clock moved, which only Go's tests can: the save's first answer and
  // the ways to confirm are played as the server answers them then (olderProof). The proof, by the code of the message,
  // and the save after it are the enclave's.
  await olderProof(page, /^\/api\/v1\/rules$/)
  await question.getByRole('button', { name: 'Save' }).click()
  const proof = page.getByRole('dialog', { name: "Confirm it's you" })
  const code = await codeSentBy(address, confirmSubject, () =>
    proof.getByRole('button', { name: 'Email me a code' }).click(),
  )
  await proof.getByLabel('Code from the message').fill(code)
  await proof.getByRole('button', { name: 'Confirm' }).click()
  await expect(page.getByRole('heading', { level: 1, name: '1 rule of your own.' })).toBeVisible()
  expect(new URL(page.url()).pathname).toBe('/rules')
  const { rules } = await api.ok<{ rules: Array<{ check: { draft: Record<string, unknown> } }> }>(
    'GET',
    '/api/v1/rules',
  )
  expect(rules.map((r) => r.check.draft)).toMatchObject([
    {
      name: 'Bank',
      effect: 'hold',
      scope: { to: 'all' },
      criteria: [
        { v: 1, all: [{ any: [{ var: 'from_domain', op: 'is', value: 'bank.example' }] }] },
      ],
    },
  ])

  await vendor.connect(page)
  await expect(page.getByRole('heading', { name: /asks to read your mail\.$/ })).toBeVisible()
  // The default rule first, in the server's words, then the person's own.
  const listed = page.getByRole('region', { name: 'Your rules apply first' }).getByRole('listitem')
  await expect(listed).toHaveCount(2)
  await expect(listed.nth(0)).toContainText('a sign-in, login or verification code')
  await expect(listed.nth(1).getByText('Bank', { exact: true })).toBeVisible()
  await expect(listed.nth(1)).toContainText('Mail sent from an address at bank.example')
  await expect(listed.nth(1)).toContainText('Holds the email back')
})
