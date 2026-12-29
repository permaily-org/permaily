import { screen, waitFor, within } from '@testing-library/react'
import { describe, expect, it } from 'vitest'
import { current, expectNotKept, open, settle, watchLeaving } from '../../helpers/app.tsx'
import { expectAccessible } from '../../helpers/axe.ts'
import {
  dormantProviders,
  fastmail,
  gmailOf,
  openProviders,
  providersRoute,
  yahoo,
} from '../../helpers/mailboxes.ts'
import { later, network, ok, refused, server } from '../../helpers/server.ts'

// ADR 0042, pull request 8: adding a mailbox by kind (T49), the IMAP form (T50) and the start of the trip's hand-off.

const start = 'POST /api/v1/mailboxes/connect/start'
const imap = 'POST /api/v1/mailboxes/connect/imap'
const googleAddress = 'https://accounts.google.com/o/oauth2/v2/auth?state=s&code_challenge=c'

function choices() {
  return within(screen.getByRole('group', { name: 'How Permaily gets your mail' }))
}

/** What the add screen offers, read from its radios in order. */
function offered(): string[] {
  return choices()
    .getAllByRole('radio')
    .map((radio) => radio.getAttribute('aria-labelledby') ?? '')
    .map((id) => document.getElementById(id)?.textContent ?? '')
}

/** The screen as it is today: forwarding only, nothing of providers. */
async function expectForwardingOnly() {
  await screen.findByRole('heading', { level: 1, name: 'Connect a mailbox' })
  await settle()
  expect(
    screen.getByText(
      'Permaily makes an address of your own. You forward your Gmail to it, and read the mail here.',
    ),
  ).toBeTruthy()
  expect(screen.getByText('Connecting with a Google account is coming later.')).toBeTruthy()
  expect(screen.getByRole('button', { name: 'Make the address' })).toBeTruthy()
  expect(screen.queryByRole('radio')).toBeNull()
  expect(screen.queryByText(/Outlook|Microsoft|IMAP|app password/)).toBeNull()
}

describe('T49: the add screen offers a provider only when the server does', () => {
  it('looks as it does today while providers are dormant, not ready, unanswered or half open', async () => {
    for (const answer of [
      ok(dormantProviders),
      // Not ready: Google's secret missing or the IMAP list empty, the server offers none.
      ok({ ...dormantProviders, kinds: [] }),
      // One without the other is not joint readiness: neither is offered.
      ok(openProviders({ kinds: ['gmail'] })),
      ok(openProviders({ kinds: ['imap'] })),
      ok(openProviders({ imap: [] })),
      // Outlook alone, or Outlook with only one of the two, offers nothing either.
      ok(openProviders({ kinds: ['outlook'] })),
      ok(openProviders({ kinds: ['gmail', 'outlook'] })),
      // An answer that is not one, a refusal, no answer.
      ok({ kinds: 'gmail' }),
      refused(404, 'not_found'),
      network,
    ]) {
      server.signedIn().on(providersRoute, answer)
      await open('/accounts/new')
      await expectForwardingOnly()
    }
    await expectAccessible()
  })

  it('offers forwarding, Gmail and IMAP together once both are ready, and never Outlook while it is off', async () => {
    server.signedIn().on(providersRoute, ok(openProviders()))
    await open('/accounts/new')
    await screen.findByRole('group', { name: 'How Permaily gets your mail' })
    expect(offered()).toEqual([
      'Forward mail to Permaily',
      'Connect Gmail',
      'Connect another provider (IMAP)',
    ])
    expect(choices().getByRole('radio', { name: 'Forward mail to Permaily' })).toHaveProperty(
      'checked',
      true,
    )
    expect(
      screen.getByText('Yahoo or Fastmail, with an app password you make for Permaily.'),
    ).toBeTruthy()
    // Forwarding is still today's form, chosen first; "coming later" is no longer true, and goes.
    expect(screen.getByRole('button', { name: 'Make the address' })).toBeTruthy()
    expect(screen.queryByText('Connecting with a Google account is coming later.')).toBeNull()
    expect(screen.queryByText(/Outlook|Microsoft/)).toBeNull()
    await expectAccessible()
  })

  it('offers Outlook only when the answer says it is switched on and set, beside the other two', async () => {
    server.signedIn().on(providersRoute, ok(openProviders({ kinds: ['gmail', 'outlook', 'imap'] })))
    const { user } = await open('/accounts/new')
    await screen.findByRole('group', { name: 'How Permaily gets your mail' })
    expect(offered()).toEqual([
      'Forward mail to Permaily',
      'Connect Gmail',
      'Connect Outlook',
      'Connect another provider (IMAP)',
    ])
    await user.click(choices().getByRole('radio', { name: 'Connect Outlook' }))
    expect(await screen.findByRole('button', { name: 'Continue to Microsoft' })).toBeTruthy()
    // Google's weekly reconnection is Gmail's, not Outlook's.
    expect(screen.queryByText("You'll need to connect Gmail again every 7 days.")).toBeNull()
    await expectAccessible()
  })

  it('says what Permaily will do before the person leaves, and offers the history choices that fit', async () => {
    server
      .signedIn()
      // A choice longer than a new mailbox keeps mail, or one the app does not know, is not offered.
      .on(providersRoute, ok(openProviders({ history_days: [0, 30, 90, 180, 7] })))
    const { user } = await open('/accounts/new')
    await user.click(await screen.findByRole('radio', { name: 'Connect Gmail' }))
    const facts = within(screen.getByRole('region', { name: 'What Permaily does with your Gmail' }))
      .getAllByRole('listitem')
      .map((item) => item.textContent)
    expect(facts).toEqual([
      'Permaily reads all your mail except spam, trash, sent and drafts.',
      'It never changes, moves or sends anything in your mailbox: it only reads.',
      'It checks for new mail every five minutes.',
      'It keeps a sealed copy in its enclave, each message for 90 days from when it copies it (you can change that later), and deletes the copy when you disconnect.',
      'A message you delete in Gmail, or move to spam or trash, is deleted here too.',
      'Permaily removes up to 300 copies per hour per mailbox after changes at your provider. You can still delete copies here yourself.',
      "You'll need to connect Gmail again every 7 days.",
    ])
    const history = within(
      screen.getByRole('group', {
        name: 'Copy older mail',
        description: /up to 10 minutes earlier/,
      }),
    )
    expect(history.getAllByRole('radio').map((r) => r.closest('label')?.textContent)).toEqual([
      'From when you connect',
      'The last 30 days',
      'The last 90 days',
    ])
    expect(history.getByRole('radio', { name: 'The last 30 days' })).toHaveProperty('checked', true)
    expect(
      screen.getByText('Google asks you to let Permaily read your mail, then sends you back here.'),
    ).toBeTruthy()
    await expectAccessible()
  })

  it('says nothing of the weekly reconnection outside Google’s testing mode', async () => {
    server.signedIn().on(providersRoute, ok(openProviders({ gmail_weekly: false })))
    const { user } = await open('/accounts/new')
    await user.click(await screen.findByRole('radio', { name: 'Connect Gmail' }))
    await screen.findByRole('button', { name: 'Continue to Google' })
    expect(screen.queryByText(/every 7 days/)).toBeNull()
  })
})

describe('forwarding, once providers are offered', () => {
  it('is still today’s form, chosen again after another', async () => {
    const made = { id: 'mbx_new', state: 'waiting' }
    server
      .signedIn()
      .on(providersRoute, ok(openProviders()))
      .on('POST /api/v1/mailboxes', ok({ ...gmailOf(made), kind: undefined }))
      .on(
        'GET /api/v1/mailboxes/mbx_new',
        ok({ ...gmailOf(made), kind: undefined, sync: undefined, address: 'x@inbox.permaily.com' }),
      )
    const { user } = await open('/accounts/new')
    await user.click(await screen.findByRole('radio', { name: 'Connect Gmail' }))
    expect(screen.queryByRole('button', { name: 'Make the address' })).toBeNull()
    await user.click(screen.getByRole('radio', { name: 'Forward mail to Permaily' }))
    await user.type(screen.getByLabelText('Label (optional)'), 'Trips')
    await user.click(screen.getByRole('button', { name: 'Make the address' }))
    await screen.findByRole('heading', { level: 1, name: 'Forward your Gmail here' })
    expect(server.asked('POST /api/v1/mailboxes')[0].body).toEqual({ label: 'Trips' })
  })
})

describe('the hand-off to Google', () => {
  it('starts the trip with the history and label chosen, and leaves only for the address the server answered', async () => {
    const leaving = watchLeaving()
    server
      .signedIn()
      .on(providersRoute, ok(openProviders()))
      .on(start, ok({ url: googleAddress, expires_in: 600 }))
    const { user } = await open('/accounts/new')
    await user.click(await screen.findByRole('radio', { name: 'Connect Gmail' }))
    await user.click(screen.getByRole('radio', { name: 'The last 90 days' }))
    await user.type(screen.getByLabelText('Label (optional)'), ' Personal ')
    await user.click(screen.getByRole('button', { name: 'Continue to Google' }))
    await waitFor(() => expect(leaving).toHaveBeenCalledWith(googleAddress))
    expect(server.asked(start)[0].body).toEqual({
      provider: 'gmail',
      history_days: 90,
      label: 'Personal',
    })
    // A second press while the browser leaves starts nothing.
    await user.click(screen.getByRole('button', { name: 'Continue to Google' }))
    expect(server.asked(start)).toHaveLength(1)
    expect(
      screen.getByRole('button', { name: 'Continue to Google' }).getAttribute('aria-disabled'),
    ).toBe('true')
    // Back from Google, the page from the browser's cache works again.
    window.dispatchEvent(new PageTransitionEvent('pageshow', { persisted: true }))
    await waitFor(() =>
      expect(
        screen.getByRole('button', { name: 'Continue to Google' }).getAttribute('aria-disabled'),
      ).toBe('false'),
    )
  })

  it('goes nowhere but https, says each refusal in its words, and checks the label first', async () => {
    const leaving = watchLeaving()
    server
      .signedIn()
      .on(providersRoute, ok(openProviders({ kinds: ['gmail', 'outlook', 'imap'] })))
      .on(start, ok({ url: 'javascript:alert(1)', expires_in: 600 }))
    const { user } = await open('/accounts/new')
    await user.click(await screen.findByRole('radio', { name: 'Connect Gmail' }))
    await user.type(screen.getByLabelText('Label (optional)'), 'x'.repeat(65))
    await user.click(screen.getByRole('button', { name: 'Continue to Google' }))
    expect(await screen.findByText('A label is one line of at most 64 characters.')).toBeTruthy()
    expect(server.asked(start)).toHaveLength(0)
    await user.clear(screen.getByLabelText('Label (optional)'))

    await user.click(screen.getByRole('button', { name: 'Continue to Google' }))
    // While Outlook is offered, the generic failure says an administrator may need to approve (T10).
    await screen.findByText(
      "Nothing was connected. Connecting didn't work. Try again. For a work or school Microsoft account, its organisation's administrator may need to approve Permaily first.",
    )
    expect(leaving).not.toHaveBeenCalled()

    for (const [code, words] of [
      [
        'too_many_mailboxes',
        'This account has as many mailboxes as it can have. Disconnect one first.',
      ],
      ['providers_closed', "Connecting that kind of mailbox isn't available right now."],
      ['invalid_history', 'Choose how far back to copy mail: none, 30 or 90 days.'],
      ['too_many_requests', 'Too many attempts. Wait a few minutes, then try again.'],
    ]) {
      server.on(start, refused(409, code))
      await user.click(screen.getByRole('button', { name: 'Continue to Google' }))
      await screen.findByText(`Nothing was connected. ${words}`)
    }
    server.on(start, network)
    await user.click(screen.getByRole('button', { name: 'Continue to Google' }))
    await screen.findByText(
      "Nothing was connected. Permaily can't be reached. Check your connection, then try again.",
    )
    expect(leaving).not.toHaveBeenCalled()
  })
})

describe('T50: the IMAP form', () => {
  const password = 'abcd efgh ijkl mnop'

  it('sends the contract’s body once, empties the password at once, and opens the mailbox made', async () => {
    const answer = later()
    const made = gmailOf(
      { id: 'mbx_imap', kind: 'imap', label: 'Yahoo', state: 'importing' },
      { display: 'ana.ruiz@yahoo.com', imap_host: 'yahoo', checked_at: undefined },
    )
    server
      .signedIn()
      .on(providersRoute, ok(openProviders()))
      .on(imap, answer.answer)
      .on('GET /api/v1/mailboxes/mbx_imap', ok(made))
    const { user } = await open('/accounts/new')
    await user.click(await screen.findByRole('radio', { name: 'Connect another provider (IMAP)' }))
    expect(
      within(
        screen.getByRole('region', { name: 'What Permaily does with this mailbox' }),
      ).getByText(
        'Moving a message between folders can create a new copy. Permaily checks its date and skips mail outside your history or retention period. Mail dated before you connected is copied as history without triggering a webhook.',
      ),
    ).toBeTruthy()
    const provider = screen.getByLabelText('Provider') as HTMLSelectElement
    expect([...provider.options].map((o) => o.textContent)).toEqual([
      'Choose your provider',
      'Yahoo (imap.mail.yahoo.com)',
      'Fastmail (imap.fastmail.com)',
    ])
    await user.selectOptions(provider, 'yahoo')
    // The provider's own page about app passwords, as text to copy: never a link.
    const page = screen.getByText(yahoo.app_passwords)
    expect(page.closest('a')).toBeNull()
    expect(document.querySelector(`[href*="yahoo"]`)).toBeNull()
    expect(
      screen.getByText('Make an app password for Permaily at Yahoo first. Yahoo explains how at:'),
    ).toBeTruthy()

    const field = screen.getByLabelText('App password') as HTMLInputElement
    expect(field.type).toBe('password')
    expect(field.autocomplete).toBe('off')
    expect(
      screen.getByText(
        'Permaily seals the app password in its enclave and uses it only to read this mailbox. It never shows it again.',
      ),
    ).toBeTruthy()
    await user.type(screen.getByLabelText('Username'), ' ana.ruiz@yahoo.com ')
    await user.type(field, ` ${password} `)
    await user.click(screen.getByRole('radio', { name: 'From when you connect' }))
    await user.type(screen.getByLabelText('Label (optional)'), 'Yahoo')
    await expectAccessible()
    await user.click(screen.getByRole('button', { name: 'Connect' }))
    // Out of the field while the server tries it.
    await waitFor(() => expect(field.value).toBe(''))
    expect(server.asked(imap)).toHaveLength(1)
    expect(server.asked(imap)[0].body).toEqual({
      host: 'yahoo',
      username: 'ana.ruiz@yahoo.com',
      app_password: password,
      history_days: 0,
      label: 'Yahoo',
    })
    await user.click(screen.getByRole('button', { name: 'Connect' }))
    expect(server.asked(imap)).toHaveLength(1)
    answer.give(ok(made))
    await screen.findByRole('heading', { level: 1, name: 'Yahoo' })
    expect(current()).toBe('/accounts/mbx_imap')
    expectNotKept(password, password.replaceAll(' ', ''))
    expect(document.body.innerHTML).not.toContain(password)
  })

  it('checks what it can before sending, and empties the password whatever the answer', async () => {
    server
      .signedIn()
      .on(providersRoute, ok(openProviders()))
      .on(imap, refused(400, 'imap_login_failed'))
    const { user } = await open('/accounts/new')
    await user.click(await screen.findByRole('radio', { name: 'Connect another provider (IMAP)' }))
    await user.click(screen.getByRole('button', { name: 'Connect' }))
    expect(await screen.findByText('Choose your provider.')).toBeTruthy()
    expect(
      screen.getByText(
        'Enter the username your provider gives for IMAP, usually your full address.',
      ),
    ).toBeTruthy()
    expect(screen.getByText('Enter the app password your provider made for Permaily.')).toBeTruthy()
    await waitFor(() => expect(document.activeElement).toBe(screen.getByLabelText('Provider')))
    await user.selectOptions(screen.getByLabelText('Provider'), 'fastmail')
    expect(screen.getByText(fastmail.app_passwords)).toBeTruthy()
    await user.type(screen.getByLabelText('Username'), 'añá@fastmail.com')
    await user.type(screen.getByLabelText('App password'), 'pässword')
    await user.click(screen.getByRole('button', { name: 'Connect' }))
    await waitFor(() => expect(document.activeElement).toBe(screen.getByLabelText('Username')))
    expect(server.asked(imap)).toHaveLength(0)
    await user.clear(screen.getByLabelText('Username'))
    await user.type(screen.getByLabelText('Username'), 'ana@fastmail.com')
    await user.click(screen.getByRole('button', { name: 'Connect' }))
    await waitFor(() => expect(document.activeElement).toBe(screen.getByLabelText('App password')))
    expect(server.asked(imap)).toHaveLength(0)
    await user.clear(screen.getByLabelText('App password'))
    await user.type(screen.getByLabelText('App password'), 'wrong-one')
    await user.click(screen.getByRole('button', { name: 'Connect' }))
    await screen.findByText(
      'The provider refused that username and app password. Check both, or make a new app password.',
    )
    await waitFor(() => expect(document.activeElement).toBe(screen.getByLabelText('App password')))
    expect((screen.getByLabelText('App password') as HTMLInputElement).value).toBe('')

    for (const [code, words] of [
      [
        'imap_disabled',
        'IMAP is off for that account. Turn it on in its settings, then try again.',
      ],
    ]) {
      server.on(imap, refused(400, code))
      await user.type(screen.getByLabelText('App password'), 'another')
      await user.click(screen.getByRole('button', { name: 'Connect' }))
      await screen.findByText(words)
      expect((screen.getByLabelText('App password') as HTMLInputElement).value).toBe('')
    }
    for (const [code, words] of [
      ['imap_host_unknown', "Permaily doesn't connect to that provider. Choose one from the list."],
      [
        'provider_account_in_use',
        'That account is connected to another of your mailboxes already.',
      ],
      [
        'too_many_mailboxes',
        'This account has as many mailboxes as it can have. Disconnect one first.',
      ],
      ['provider_failed', "Connecting didn't work. Try again."],
    ]) {
      server.on(imap, refused(400, code))
      await user.type(screen.getByLabelText('App password'), 'another')
      await user.click(screen.getByRole('button', { name: 'Connect' }))
      await screen.findByText(`Nothing was connected. ${words}`)
      expect((screen.getByLabelText('App password') as HTMLInputElement).value).toBe('')
    }
    server.on(imap, refused(400, 'invalid_label'))
    await user.type(screen.getByLabelText('App password'), 'another')
    await user.click(screen.getByRole('button', { name: 'Connect' }))
    await screen.findByText('A label is one line of at most 64 characters.')
    await waitFor(() =>
      expect(document.activeElement).toBe(screen.getByLabelText('Label (optional)')),
    )
    expectNotKept('wrong-one', 'another', 'pässword')
    await expectAccessible()
  })

  it('takes a typed password out of its field when the page is put away', async () => {
    server.signedIn().on(providersRoute, ok(openProviders()))
    const { user } = await open('/accounts/new')
    await user.click(await screen.findByRole('radio', { name: 'Connect another provider (IMAP)' }))
    await user.type(screen.getByLabelText('App password'), 'typed-not-sent')
    window.dispatchEvent(new PageTransitionEvent('pagehide', { persisted: true }))
    await waitFor(() =>
      expect((screen.getByLabelText('App password') as HTMLInputElement).value).toBe(''),
    )
    expect(server.asked(imap)).toHaveLength(0)
  })
})
