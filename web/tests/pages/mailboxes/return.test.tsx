import { screen, waitFor } from '@testing-library/react'
import { describe, expect, it } from 'vitest'
import { current, expectNotKept, open, settle } from '../../helpers/app.tsx'
import { expectAccessible } from '../../helpers/axe.ts'
import { gmailOf, openProviders, providersRoute } from '../../helpers/mailboxes.ts'
import { ok, server } from '../../helpers/server.ts'

// ADR 0042, pull request 8: where the trip comes back to (T52), and Microsoft's redirect error on the screen (T10).

const list = 'GET /api/v1/mailboxes'
const title = "The mailbox wasn't connected"

/** The words each fixed reason ends with, with Outlook switched off. */
const words: Record<string, string> = {
  cancelled: 'You cancelled at the provider, so Permaily has no access.',
  admin_approval_needed:
    "Your organisation's administrator needs to approve Permaily first. Ask them, then connect again.",
  scope_not_granted:
    'Permaily needs permission to read your mail, and only that. Nothing was kept. Connect again and allow it.',
  provider_account_in_use: 'That account is connected to another of your mailboxes already.',
  provider_account_mismatch:
    "That's another account than the one this mailbox reads. Connect again with the same account.",
  too_many_mailboxes: 'This account has as many mailboxes as it can have. Disconnect one first.',
  too_many_reconnects:
    'This mailbox was connected again too many times lately. Try again in a few days.',
  signed_out: 'You were signed out while connecting. Sign in, then connect again.',
  providers_closed: "Connecting that kind of mailbox isn't available right now.",
  provider_failed: "Connecting didn't work. Try again.",
}

async function said(text: string) {
  const notice = await screen.findByText(title)
  expect(notice.parentElement?.textContent).toBe(`${title}${text}`)
}

describe('T52: the callback’s fixed reasons, each in its words', () => {
  it('says each reason on the list of mailboxes, and takes it out of the address bar', async () => {
    server
      .signedIn()
      .on(list, ok({ mailboxes: [], limit: 5 }))
      .on(providersRoute, ok(openProviders()))
    for (const [reason, text] of Object.entries(words)) {
      await open(`/mailboxes#connect_error=${reason}`)
      await said(text)
      expect(current()).toBe('/accounts')
    }
    await expectAccessible()
  })

  it('reads any other value as provider_failed, and shows nothing of what came with it', async () => {
    server
      .signedIn()
      .on(list, ok({ mailboxes: [], limit: 5 }))
      .on(providersRoute, ok(openProviders()))
    for (const value of [
      '',
      'Cancelled',
      'access_denied',
      '<b>x</b>',
      'AADSTS65001:%20needs%20admin',
    ]) {
      await open(
        `/mailboxes#connect_error=${value}&error_description=Sign%20in%20at%20evil.example`,
      )
      await said(words.provider_failed)
      expect(current()).toBe('/accounts')
      expect(document.body.textContent).not.toContain('evil.example')
      expect(document.body.textContent).not.toContain('AADSTS')
      expectNotKept('evil.example', 'AADSTS')
    }
  })

  it('says it once: a reload, or coming back to the list, says nothing', async () => {
    server
      .signedIn()
      .on(list, ok({ mailboxes: [], limit: 5 }))
      .on(providersRoute, ok(openProviders()))
    const { user } = await open('/mailboxes#connect_error=cancelled')
    await said(words.cancelled)
    // Away and back within the page: the reason was said, and is gone from memory.
    await user.click(await screen.findByRole('link', { name: 'Connect a mailbox' }))
    await user.click(await screen.findByRole('link', { name: 'Back to accounts' }))
    await screen.findByRole('heading', { level: 1, name: 'No mailboxes connected.' })
    await settle()
    expect(screen.queryByText(title)).toBeNull()
    // And a reload has nothing to say either.
    await open('/accounts')
    await screen.findByRole('heading', { level: 1, name: 'No mailboxes connected.' })
    await settle()
    expect(screen.queryByText(title)).toBeNull()
  })

  it('leaves a fragment without a reason alone, and asks nothing of providers', async () => {
    server.signedIn().on(list, ok({ mailboxes: [], limit: 5 }))
    await open('/mailboxes#something=else')
    await screen.findByRole('heading', { level: 1, name: 'No mailboxes connected.' })
    await settle()
    expect(screen.queryByText(title)).toBeNull()
    expect(server.asked(providersRoute)).toHaveLength(0)
  })

  it('lands a connected mailbox on its page', async () => {
    server
      .signedIn()
      .on('GET /api/v1/mailboxes/mbx_gmail', ok(gmailOf({ state: 'importing' })))
      .on(providersRoute, ok(openProviders()))
    await open('/mailboxes/mbx_gmail')
    await screen.findByRole('heading', { level: 1, name: 'Personal' })
    expect(current()).toBe('/accounts/mbx_gmail')
  })
})

describe('T10: Microsoft’s redirect error, on the screen', () => {
  it('says that an administrator may need to approve Permaily when connecting fails while Outlook is offered', async () => {
    server
      .signedIn()
      .on(list, ok({ mailboxes: [], limit: 5 }))
      .on(providersRoute, ok(openProviders({ kinds: ['gmail', 'outlook', 'imap'] })))
    await open(
      '/mailboxes#connect_error=provider_failed&error_description=AADSTS90094%3A%20The%20grant%20requires%20admin%20permission',
    )
    await waitFor(() =>
      expect(screen.getByText(title).parentElement?.textContent).toBe(
        `${title}Connecting didn't work. Try again. For a work or school Microsoft account, its organisation's administrator may need to approve Permaily first.`,
      ),
    )
    // Never the provider's own words.
    expect(document.body.textContent).not.toContain('grant requires')
    expectNotKept('AADSTS90094', 'grant requires')

    await open('/mailboxes#connect_error=admin_approval_needed')
    await said(words.admin_approval_needed)
    await expectAccessible()
  })

  it('never names Microsoft while Outlook is off', async () => {
    server
      .signedIn()
      .on(list, ok({ mailboxes: [], limit: 5 }))
      .on(providersRoute, ok(openProviders()))
    await open('/mailboxes#connect_error=provider_failed')
    await said(words.provider_failed)
    await settle()
    expect(document.body.textContent).not.toMatch(/Microsoft|Outlook/)
  })
})
