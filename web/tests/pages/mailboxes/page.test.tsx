import { screen, waitFor, within } from '@testing-library/react'
import { describe, expect, it, vi } from 'vitest'
import { current, expectNotKept, named, open, settle, watchLeaving } from '../../helpers/app.tsx'
import { expectAccessible } from '../../helpers/axe.ts'
import {
  gmailOf,
  mailboxOf,
  openProviders,
  personal,
  providersRoute,
  summaryOf,
  yahoo,
} from '../../helpers/mailboxes.ts'
import {
  type Account,
  ana,
  confirmationNeeded,
  meOf,
  network,
  ok,
  refused,
  server,
} from '../../helpers/server.ts'

// ADR 0042, pull request 8: a provider mailbox's page in every state (T51), its reconnect form (T50), disconnecting
// each kind, and the inbox's delete words.

const page = 'GET /api/v1/mailboxes/mbx_gmail'
const list = 'GET /api/v1/mailboxes'
const now = '2026-12-24T10:00:00Z'

function at(when: string) {
  vi.useFakeTimers({ toFake: ['Date'], now: Date.parse(when) })
}

function state() {
  return within(screen.getByRole('region', { name: 'State' }))
}

/** The page's facts, label and words, in order. */
function facts(): string[][] {
  return [...document.querySelectorAll('dl > div')].map((row) => [
    row.querySelector('dt')?.textContent ?? '',
    row.querySelector('dd')?.textContent ?? '',
  ])
}

async function openPage(mailbox: unknown, providers: unknown = openProviders()) {
  server.signedIn().on(page, ok(mailbox)).on(providersRoute, ok(providers))
  const view = await open('/accounts/mbx_gmail')
  await screen.findByRole('region', { name: 'State' })
  return view
}

describe('T51: a provider mailbox’s page in every state', () => {
  it('says each state in its sentence', async () => {
    at(now)
    const cases: [Record<string, unknown>, Record<string, unknown>, string][] = [
      [
        { state: 'importing' },
        { checked_at: undefined },
        'Importing: 1,240 messages so far from the last 30 days',
      ],
      [
        { state: 'importing' },
        { history_days: 0, imported: { stored: 1, bounded: false } },
        'Importing: 1 message so far',
      ],
      [{ state: 'syncing' }, {}, 'Up to date, checked 3 minutes ago'],
      [
        { state: 'syncing' },
        { checked_at: '2026-12-24T09:59:40Z' },
        'Up to date, checked just now',
      ],
      [
        { state: 'syncing' },
        { checked_at: '2026-12-24T07:00:00Z' },
        'Up to date, checked 3 hours ago',
      ],
      [
        { state: 'syncing' },
        { checked_at: '2026-12-22T10:00:00Z' },
        'Up to date, checked 2 days ago',
      ],
      [{ state: 'syncing' }, { checked_at: undefined }, 'Up to date, not checked yet'],
      [
        { state: 'backoff' },
        { backoff_until: '2026-12-24T10:15:00Z' },
        "Checking again in 15 minutes: Gmail asked us to slow down, or didn't answer",
      ],
      [
        { state: 'backoff' },
        { backoff_until: '2026-12-24T11:00:00Z' },
        "Checking again in 1 hour: Gmail asked us to slow down, or didn't answer",
      ],
      [
        { state: 'backoff' },
        {},
        "Checking again soon: Gmail asked us to slow down, or didn't answer",
      ],
      [{ state: 'resyncing' }, {}, 'Catching up after Gmail lost our place'],
      [
        { state: 'needs_reauth' },
        { reauth_why: 'broken' },
        "Permaily can't read this mailbox any more. Connect it again",
      ],
      [{ state: 'provider_off' }, {}, "Gmail isn't available right now"],
      [{ state: 'paused', paused_at: now }, {}, 'Paused by Permaily'],
    ]
    for (const [mailbox, sync, words] of cases) {
      await openPage(gmailOf(mailbox, sync))
      expect(state().getAllByText(words)).toHaveLength(1)
    }
    await expectAccessible()
  })

  it('shows delayed removals in the state and keeps more urgent notices visible', async () => {
    at(now)
    await openPage(gmailOf({}, { deletions_deferred: true }))
    expect(state().getByText('Some copies are waiting for removal')).toBeTruthy()
    expect(state().getByText(/Permaily will check your mailbox again before removing/)).toBeTruthy()
    expect(state().queryByText(/Up to date/)).toBeNull()
    await expectAccessible()
    await openPage(gmailOf({ state: 'backoff' }, { deletions_deferred: true }))
    expect(state().getByText(/Checking again/)).toBeTruthy()
    expect(state().getByText(/Permaily will check your mailbox again before removing/)).toBeTruthy()
    await openPage(gmailOf({}, {}))
    expect(state().queryByText(/waiting for removal/)).toBeNull()
  })

  it('shows the kind, the account, when it was connected, how far back, and what the import copied and did not', async () => {
    at(now)
    await openPage(
      gmailOf(
        {},
        {
          history_days: 90,
          imported: { stored: 20000, bounded: true },
          too_large: 3,
          too_complex: 1,
          partial_folders: true,
          caught_up: true,
        },
      ),
    )
    expect(screen.getByRole('heading', { level: 1, name: 'Personal' })).toBeTruthy()
    expect(screen.getByText('Gmail')).toBeTruthy()
    expect(screen.getByText('ana.ruiz@gmail.com').tagName).toBe('BDI')
    expect(facts()).toEqual([
      ['Connected', '20 Dec 2026, 10:00 UTC'],
      ['Older mail', 'The last 90 days'],
      [
        'History',
        "Copied 20,000 messages from the last 90 days; some older ones weren't copied." +
          "3 messages over 25 MiB weren't copied." +
          "1 message too complex for Permaily to read wasn't copied." +
          "Permaily couldn't list every folder of this mailbox: mail in the folders it couldn't list isn't copied." +
          "Gmail lost Permaily's place once: mail added meanwhile and dated before 21 Sept 2026 may not have been copied.",
      ],
      ['Keeps mail', 'Keep mail for7 days30 days90 days180 days365 days'],
      ['Added', '20 Dec 2026'],
    ])
    expect(
      within(screen.getByRole('region', { name: 'What Permaily does with it' }))
        .getAllByRole('listitem')
        .map((item) => item.textContent),
    ).toEqual([
      'Permaily reads all your mail except spam, trash, sent and drafts.',
      'It never changes, moves or sends anything in your mailbox: it only reads.',
      'It checks for new mail every five minutes.',
      'It keeps a sealed copy in its enclave, each message for 90 days from when it copied it, and deletes the copy when you disconnect.',
      'A message you delete in Gmail, or move to spam or trash, is deleted here too.',
      'Permaily removes up to 300 copies per hour per mailbox after changes at your provider. You can still delete copies here yourself.',
    ])
    expect(screen.getByRole('link', { name: 'Open inbox' }).getAttribute('href')).toBe(
      '/inbox/mbx_gmail',
    )
    await expectAccessible()
  })

  it('says what was copied once the import is done, or that none was asked for, and nothing of a clean one', async () => {
    await openPage(gmailOf({}, { imported: { stored: 1, bounded: false } }))
    expect(facts()[2]).toEqual(['History', 'Copied 1 message from the last 30 days.'])
    await openPage(gmailOf({}, { history_days: 0, imported: { stored: 0, bounded: false } }))
    expect(facts()[2]).toEqual([
      'History',
      'Mail dated up to 10 minutes before you connected may be included to allow for clock differences.',
    ])
    // While importing, the state says how far it got; the facts add nothing.
    await openPage(gmailOf({ state: 'importing' }))
    expect(facts().map(([label]) => label)).toEqual([
      'Connected',
      'Older mail',
      'Keeps mail',
      'Added',
    ])
  })

  it('names an IMAP mailbox by its host, without a label by its account, and says why it needs connecting again', async () => {
    const imap = gmailOf(
      { kind: 'imap', label: '', state: 'needs_reauth' },
      { display: 'ana.ruiz@yahoo.com', imap_host: 'yahoo', reauth_why: 'login_failed' },
    )
    await openPage(imap)
    expect(screen.getByRole('heading', { level: 1, name: 'ana.ruiz@yahoo.com' })).toBeTruthy()
    expect(screen.getByText('IMAP: Yahoo')).toBeTruthy()
    expect(facts()[0]).toEqual(['Reads', 'imap.mail.yahoo.com, over IMAP'])
    expect(
      state().getByText(
        'Yahoo refused its app password twice in a row: it may have been deleted or changed. What it copied stays.',
      ),
    ).toBeTruthy()

    for (const [why, words] of [
      [
        'imap_disabled',
        'Yahoo says IMAP is off for this account. Turn it on in its settings, then connect again.',
      ],
      ['missing', "Connecting it didn't finish, so Permaily has no access to it."],
      ['broken', "Yahoo stopped accepting Permaily's access."],
      ['something_new', "Yahoo stopped accepting Permaily's access."],
    ]) {
      await openPage({ ...imap, sync: { ...imap.sync, reauth_why: why } })
      expect(state().getByText(`${words} What it copied stays.`)).toBeTruthy()
    }
    // A host the list does not name (the list is empty while providers are closed) is "your provider".
    await openPage({ ...imap, state: 'resyncing' }, { ...openProviders(), kinds: [], imap: [] })
    expect(state().getByText('Catching up after your provider lost our place')).toBeTruthy()
    expect(screen.getByText('IMAP')).toBeTruthy()
    await openPage({ ...imap, state: 'provider_off' }, { ...openProviders(), kinds: [], imap: [] })
    expect(state().getByText("Your provider isn't available right now")).toBeTruthy()
    expect(
      state().getByText(
        "Permaily isn't reading it now. What it copied stays, and you can still read it.",
      ),
    ).toBeTruthy()
    await expectAccessible()
  })

  it('says Google’s weekly reconnection when Gmail ends the access during testing', async () => {
    await openPage(gmailOf({ state: 'needs_reauth' }, { reauth_why: 'broken' }))
    expect(
      state().getByText(
        "Gmail stopped accepting Permaily's access. While Google tests Permaily, that happens every 7 days. What it copied stays.",
      ),
    ).toBeTruthy()
    await openPage(
      gmailOf({ state: 'needs_reauth' }, { reauth_why: 'broken' }),
      openProviders({ gmail_weekly: false }),
    )
    expect(
      state().getByText("Gmail stopped accepting Permaily's access. What it copied stays."),
    ).toBeTruthy()
  })

  it('says a pause is Permaily’s, and leads a forwarding mailbox to its set-up', async () => {
    await openPage(gmailOf({ state: 'paused', paused_at: now }))
    expect(
      state().getByText(/Permaily isn't reading it until it resumes it\. What it holds stays\./),
    ).toBeTruthy()
    expect(state().getByRole('link', { name: 'support@permaily.com' })).toBeTruthy()

    server
      .signedIn()
      .on('GET /api/v1/mailboxes/mbx_personal', ok(personal))
      .on(providersRoute, ok(openProviders()))
    await open('/accounts/mbx_personal')
    await screen.findByRole('heading', { level: 1, name: 'Forward your Gmail here' })
    expect(current()).toBe('/accounts/mbx_personal/forwarding')
  })

  it('leads a provider mailbox away from forwarding set-up', async () => {
    server.signedIn().on(page, ok(gmailOf())).on(providersRoute, ok(openProviders()))
    await open('/accounts/mbx_gmail/forwarding')
    await screen.findByRole('region', { name: 'State' })
    expect(current()).toBe('/accounts/mbx_gmail')
  })

  it('says when the mailbox is gone, can’t be read, or couldn’t load', async () => {
    server.signedIn().on(page, refused(404, 'not_found')).on(providersRoute, ok(openProviders()))
    await open('/accounts/mbx_gmail')
    await screen.findByText("That mailbox isn't there any more.")
    expect(screen.getByRole('heading', { level: 1, name: 'Mailbox' })).toBeTruthy()

    server.on(page, ok({ id: 'mbx_gmail', state: 'unreadable', created_at: now }))
    await open('/accounts/mbx_gmail')
    const unreadable = await screen.findByText(
      /This mailbox can't be read: its mail can't be opened\. Disconnect it in/,
    )
    expect(within(unreadable).getByRole('link', { name: 'Accounts' }).getAttribute('href')).toBe(
      '/accounts',
    )

    server.on(page, network)
    const { user } = await open('/accounts/mbx_gmail')
    await screen.findByText(
      "The mailbox couldn't load. Permaily can't be reached. Check your connection, then try again.",
    )
    await expectAccessible()
    server.on(page, ok(gmailOf()))
    await user.click(screen.getByRole('button', { name: 'Try again' }))
    await screen.findByRole('region', { name: 'State' })
  })
})

describe('a provider mailbox’s retention', () => {
  it('changes how long it keeps mail on its page, and keeps the mailbox when the person keeps it', async () => {
    server.on('PATCH /api/v1/mailboxes/mbx_gmail', (asked) =>
      ok(gmailOf({ ...(asked.body as object) })),
    )
    const { user } = await openPage(gmailOf())
    await user.selectOptions(screen.getByLabelText('Keep mail for'), '30')
    await screen.findByText('Saved. It applies to mail from now on.')
    expect(server.asked('PATCH /api/v1/mailboxes/mbx_gmail')[0].body).toEqual({
      retention_days: 30,
    })
    expect(
      screen.getByText(
        'It keeps a sealed copy in its enclave, each message for 30 days from when it copied it, and deletes the copy when you disconnect.',
      ),
    ).toBeTruthy()
    await user.click(screen.getByRole('button', { name: named('Disconnect Personal') }))
    await user.click(await screen.findByRole('button', { name: 'Keep it' }))
    await settle()
    expect(screen.queryByRole('dialog')).toBeNull()
    expect(server.asked('DELETE /api/v1/mailboxes/mbx_gmail')).toHaveLength(0)
  })
})

describe('T51: connecting again', () => {
  it('starts the trip again for the mailbox, to the same account', async () => {
    const leaving = watchLeaving()
    server.on(
      'POST /api/v1/mailboxes/connect/start',
      ok({ url: 'https://accounts.google.com/x', expires_in: 600 }),
    )
    const { user } = await openPage(gmailOf({ state: 'needs_reauth' }, { reauth_why: 'broken' }))
    const again = within(screen.getByRole('region', { name: 'Connect it again' }))
    expect(
      again.getByText(
        'Sign in to the same Google account, and allow Permaily to read your mail again.',
      ),
    ).toBeTruthy()
    await user.click(again.getByRole('button', { name: 'Connect again' }))
    await waitFor(() => expect(leaving).toHaveBeenCalledWith('https://accounts.google.com/x'))
    expect(server.asked('POST /api/v1/mailboxes/connect/start')[0].body).toEqual({
      provider: 'gmail',
      history_days: 0,
      label: '',
      mailbox: 'mbx_gmail',
    })
  })

  it('says why connecting again was refused, and offers it only when the kind can be connected', async () => {
    watchLeaving()
    server.on('POST /api/v1/mailboxes/connect/start', refused(429, 'too_many_reconnects'))
    const { user } = await openPage(gmailOf({ state: 'needs_reauth' }))
    await user.click(screen.getByRole('button', { name: 'Connect again' }))
    await screen.findByText(
      'Nothing changed. This mailbox was connected again too many times lately. Try again in a few days.',
    )
    await expectAccessible()

    // Not offered while providers are closed, nor for a kind that is off, nor in any other state.
    for (const [mailbox, providers] of [
      [gmailOf({ state: 'needs_reauth' }), { ...openProviders(), kinds: [], imap: [] }],
      [gmailOf({ kind: 'outlook', state: 'needs_reauth' }), openProviders()],
      [gmailOf({ state: 'syncing' }), openProviders()],
      [gmailOf({ state: 'provider_off' }), openProviders()],
    ]) {
      await openPage(mailbox, providers)
      await settle()
      expect(screen.queryByRole('button', { name: 'Connect again' })).toBeNull()
    }
  })

  it('T50: takes a new app password for IMAP, empties it at once, and says what the host refused', async () => {
    const imap = gmailOf(
      { kind: 'imap', label: 'Yahoo', state: 'needs_reauth' },
      { display: 'ana.ruiz@yahoo.com', imap_host: 'yahoo', reauth_why: 'login_failed' },
    )
    const reconnect = 'POST /api/v1/mailboxes/mbx_gmail/reconnect/imap'
    server.on(reconnect, refused(400, 'imap_login_failed'))
    const { user } = await openPage(imap)
    const again = within(screen.getByRole('region', { name: 'Connect it again' }))
    expect(
      again.getByText(
        'Make a new app password for Permaily at Yahoo, then enter it here. The username stays the same.',
      ),
    ).toBeTruthy()
    expect(again.getByText(yahoo.app_passwords).closest('a')).toBeNull()
    const field = again.getByLabelText('App password') as HTMLInputElement
    expect(field.type).toBe('password')
    await user.click(again.getByRole('button', { name: 'Connect again' }))
    await again.findByText('Enter the app password your provider made for Permaily.')
    expect(server.asked(reconnect)).toHaveLength(0)

    await user.type(field, ' new-secret-1 ')
    await user.click(again.getByRole('button', { name: 'Connect again' }))
    await again.findByText(
      'Nothing changed. The provider refused that username and app password. Check both, or make a new app password.',
    )
    expect(server.asked(reconnect)[0].body).toEqual({ app_password: 'new-secret-1' })
    expect(field.value).toBe('')
    await waitFor(() => expect(document.activeElement).toBe(field))

    server.on(reconnect, ok({ ...imap, state: 'syncing' }))
    await user.type(field, 'new-secret-2')
    await user.click(again.getByRole('button', { name: 'Connect again' }))
    await screen.findByText('Connected again. Permaily reads it again from where it stopped.')
    expect(state().getByText(/^Up to date/)).toBeTruthy()
    expect(screen.queryByRole('region', { name: 'Connect it again' })).toBeNull()
    expectNotKept('new-secret-1', 'new-secret-2')
    expect(document.body.innerHTML).not.toContain('new-secret')
    await expectAccessible()
  })
})

describe('T51: disconnecting, in each kind’s words', () => {
  const dialogWords = (kind: string, last: string) => [
    'Permaily stops reading it now, and nobody can open its mail in Permaily any more.',
    "Permaily deletes the copies it holds, usually within minutes. Mail it was copying at that moment can't be opened and expires on its own.",
    `Your mail stays ${kind}: Permaily never changed it. So does anything you downloaded.`,
    expect.stringMatching(
      /^Permaily's code never opens this mailbox's key again, nor .+, but the key isn't destroyed/,
    ),
    last,
  ]

  function words(): string[] {
    return [
      ...screen.getByRole('dialog', { name: 'Disconnect this mailbox?' }).querySelectorAll('p'),
    ]
      .map((p) => p.textContent ?? '')
      .filter((text) => text !== '')
      .slice(1)
  }

  it('says what Gmail keeps and where to remove Permaily, confirms, then says Permaily deleted its access', async () => {
    server
      .on('DELETE /api/v1/mailboxes/mbx_gmail', confirmationNeeded)
      .on('GET /api/v1/auth/confirm', ok({ ways: ['email'] }))
      .on('POST /api/v1/auth/confirm/email/start', ok({ attempt: 'att_1', expires_in: 600 }))
      .on(
        'POST /api/v1/auth/confirm/email/finish',
        ok(meOf(undefined, { confirmed_until: '2026-12-24T10:10:00Z' })),
      )
    const { user } = await openPage(gmailOf())
    await user.click(screen.getByRole('button', { name: named('Disconnect Personal') }))
    const dialog = within(await screen.findByRole('dialog', { name: 'Disconnect this mailbox?' }))
    expect(dialog.getByText('ana.ruiz@gmail.com')).toBeTruthy()
    expect(words()).toEqual(
      dialogWords(
        'in your Gmail',
        'Google keeps listing Permaily as having access until you remove it at myaccount.google.com/permissions.',
      ),
    )
    const go = dialog.getByRole('button', { name: "Disconnect and delete Permaily's copy" })
    expect(go.className).toBe(dialog.getByRole('button', { name: 'Keep it' }).className)
    await expectAccessible()
    server.on('DELETE /api/v1/mailboxes/mbx_gmail', () =>
      server.asked('DELETE /api/v1/mailboxes/mbx_gmail').length > 1 ? ok() : confirmationNeeded,
    )
    await user.click(go)
    const confirming = within(await screen.findByRole('dialog', { name: "Confirm it's you" }))
    expect(
      confirming.getByText(
        "Disconnecting stops Permaily reading this mailbox and deletes its copy for good, which can't be undone, so Permaily asks you to show it's you again. It counts for the next 10 minutes.",
      ),
    ).toBeTruthy()
    await user.click(await confirming.findByRole('button', { name: 'Email me a code' }))
    await user.type(await confirming.findByLabelText('Code from the message'), '123456')
    await user.click(confirming.getByRole('button', { name: 'Confirm' }))
    await screen.findByText(
      'Mailbox disconnected. Its mail is being deleted. Permaily deleted its access. To remove Permaily from your Google account too, open myaccount.google.com/permissions.',
    )
    expect(screen.queryByRole('link', { name: 'Open inbox' })).toBeNull()
    await waitFor(() =>
      expect(document.activeElement).toBe(screen.getByRole('heading', { level: 1 })),
    )
  })

  it('says Outlook’s words beside Disconnect and in the dialog, and never suggests a password change', async () => {
    const outlook = gmailOf({ kind: 'outlook', label: 'School' }, { display: 'ana@school.example' })
    const { user } = await openPage(outlook, openProviders({ kinds: ['gmail', 'outlook', 'imap'] }))
    expect(
      screen.getByText(
        "Changing your Microsoft password doesn't remove Permaily's access. Disconnecting here does, and so does removing Permaily at account.live.com/consent/Manage, or myapps.microsoft.com for a work or school account.",
      ),
    ).toBeTruthy()
    await user.click(screen.getByRole('button', { name: named('Disconnect School') }))
    await screen.findByRole('dialog', { name: 'Disconnect this mailbox?' })
    expect(words()).toEqual(
      dialogWords(
        'in your Outlook',
        "Microsoft keeps listing Permaily as having access until you remove it at account.live.com/consent/Manage, or myapps.microsoft.com for a work or school account. Changing your Microsoft password doesn't remove it.",
      ),
    )
    server.on('DELETE /api/v1/mailboxes/mbx_gmail', ok())
    await user.click(screen.getByRole('button', { name: "Disconnect and delete Permaily's copy" }))
    await screen.findByText(
      "Mailbox disconnected. Its mail is being deleted. Permaily deleted its access. To remove Permaily from your Microsoft account too, open account.live.com/consent/Manage, or myapps.microsoft.com for a work or school account. Changing your Microsoft password doesn't remove it.",
    )
  })

  it('says where an IMAP host’s app password is deleted, or that it is the account’s to delete', async () => {
    const imap = gmailOf(
      { kind: 'imap', label: 'Yahoo' },
      { display: 'ana@yahoo.com', imap_host: 'yahoo' },
    )
    const { user } = await openPage(imap)
    await user.click(screen.getByRole('button', { name: named('Disconnect Yahoo') }))
    await screen.findByRole('dialog', { name: 'Disconnect this mailbox?' })
    expect(words()).toEqual(
      dialogWords(
        'at your provider',
        `The app password still works at Yahoo until you delete it at ${yahoo.app_passwords}.`,
      ),
    )
    server.on('DELETE /api/v1/mailboxes/mbx_gmail', refused(409, 'mailbox_unreadable'))
    await user.click(screen.getByRole('button', { name: "Disconnect and delete Permaily's copy" }))
    await screen.findByText(
      "The mailbox wasn't disconnected. This mailbox can't be read. Disconnect it, and write to support@permaily.com.",
    )
    server.on('DELETE /api/v1/mailboxes/mbx_gmail', ok())
    await user.click(screen.getByRole('button', { name: "Disconnect and delete Permaily's copy" }))
    await screen.findByText(
      `Mailbox disconnected. Its mail is being deleted. Permaily deleted its access. To remove Permaily from your Yahoo account too, delete its app password at ${yahoo.app_passwords}.`,
    )

    await openPage(imap, { ...openProviders(), kinds: [], imap: [] })
    await user.click(screen.getByRole('button', { name: named('Disconnect Yahoo') }))
    await screen.findByRole('dialog', { name: 'Disconnect this mailbox?' })
    expect(words().at(-1)).toBe(
      "The app password still works at your provider until you delete it in the account's settings.",
    )
    server.on('DELETE /api/v1/mailboxes/mbx_gmail', ok())
    await user.click(screen.getByRole('button', { name: "Disconnect and delete Permaily's copy" }))
    await screen.findByText(
      "Mailbox disconnected. Its mail is being deleted. Permaily deleted its access. To remove Permaily from that account too, delete the app password you made for it in the account's settings.",
    )
  })
})

describe('the list of mailboxes and a provider mailbox', () => {
  it('shows each kind’s row: no address to forward to, its state, its page, and disconnecting in its words', async () => {
    at(now)
    const imap = gmailOf(
      { id: 'mbx_imap', kind: 'imap', label: '', state: 'needs_reauth' },
      { display: 'ana@yahoo.com', imap_host: 'yahoo', reauth_why: 'login_failed' },
    )
    server
      .signedIn()
      .on(list, ok({ mailboxes: [mailboxOf({ label: 'Work' }), gmailOf(), imap], limit: 5 }))
      .on(providersRoute, ok(openProviders()))
      .on('DELETE /api/v1/mailboxes/mbx_imap', ok())
    const { user } = await open('/accounts')
    const gmail = within(await screen.findByRole('listitem', { name: 'Personal' }))
    expect(gmail.getByText('Gmail')).toBeTruthy()
    expect(gmail.getByText('Up to date, checked 3 minutes ago')).toBeTruthy()
    expect(gmail.queryByText(/Forwarding set-up|Verified by Google|Not verified/)).toBeNull()
    expect(gmail.queryByRole('button', { name: /^Copy/ })).toBeNull()
    expect(
      gmail.getByRole('link', { name: named('Details of Personal') }).getAttribute('href'),
    ).toBe('/accounts/mbx_gmail')
    const yahooRow = within(screen.getByRole('listitem', { name: 'No label' }))
    // The host's brand comes from the list adding a mailbox offers, asked because the list has an IMAP mailbox.
    expect(await yahooRow.findByText('IMAP: Yahoo')).toBeTruthy()
    expect(
      yahooRow.getByText("Permaily can't read this mailbox any more. Connect it again"),
    ).toBeTruthy()
    expect(
      yahooRow
        .getByRole('link', { name: named('Connect again of ana@yahoo.com') })
        .getAttribute('href'),
    ).toBe('/accounts/mbx_imap')
    await expectAccessible()

    await user.click(yahooRow.getByRole('button', { name: named('Disconnect ana@yahoo.com') }))
    await screen.findByRole('dialog', { name: 'Disconnect this mailbox?' })
    await user.click(screen.getByRole('button', { name: "Disconnect and delete Permaily's copy" }))
    await screen.findByText(
      `Mailbox disconnected. Its mail is being deleted. Permaily deleted its access. To remove Permaily from your Yahoo account too, delete its app password at ${yahoo.app_passwords}.`,
    )
    expect(screen.getByRole('heading', { level: 1, name: '2 mailboxes connected.' })).toBeTruthy()
  })

  it('asks nothing of providers for a list without IMAP, and says a Gmail mailbox’s words after disconnecting', async () => {
    server
      .signedIn()
      .on(list, ok({ mailboxes: [gmailOf()], limit: 5 }))
      .on('DELETE /api/v1/mailboxes/mbx_gmail', ok())
    const { user } = await open('/accounts')
    await user.click(await screen.findByRole('button', { name: named('Disconnect Personal') }))
    await user.click(
      await screen.findByRole('button', { name: "Disconnect and delete Permaily's copy" }),
    )
    await screen.findByText(
      'Mailbox disconnected. Its mail is being deleted. Permaily deleted its access. To remove Permaily from your Google account too, open myaccount.google.com/permissions.',
    )
    expect(server.asked(providersRoute)).toHaveLength(0)
  })

  it('shows a closing account the page without connecting again or changing the retention, and still disconnects', async () => {
    const closing: Account = {
      ...ana,
      state: 'closing',
      closes_at: '2026-12-31T10:00:00Z',
      closing_by: 'person',
    }
    server
      .on('GET /api/v1/me', ok(meOf(closing)))
      .on(page, ok(gmailOf({ state: 'needs_reauth' })))
      .on(providersRoute, ok(openProviders()))
    await open('/accounts/mbx_gmail')
    await screen.findByRole('region', { name: 'State' })
    expect(screen.getByRole('region', { name: 'Your account is being deleted' })).toBeTruthy()
    expect(screen.queryByRole('button', { name: 'Connect again' })).toBeNull()
    expect(screen.queryByLabelText('Keep mail for')).toBeNull()
    expect(facts().find(([label]) => label === 'Keeps mail')).toEqual(['Keeps mail', '90 days'])
    expect(screen.getByRole('button', { name: named('Disconnect Personal') })).toBeTruthy()
    await expectAccessible()
  })
})

describe('the inbox of a provider mailbox', () => {
  const inbox = 'GET /api/v1/mailboxes/mbx_gmail/messages?limit=50'

  it('names the kind and the account, says deleting leaves the mail at the provider, and draws no forwarding horizon', async () => {
    server
      .signedIn()
      .on(list, ok({ mailboxes: [gmailOf({ receiving_since: '2026-12-20T10:00:00Z' })], limit: 5 }))
      .on(inbox, ok({ messages: [summaryOf(1)] }))
    await open('/inbox/mbx_gmail')
    await screen.findByText('Subject 1')
    expect(screen.getByText('ana.ruiz@gmail.com')).toBeTruthy()
    expect(screen.getByText("Deletes Permaily's copy; it stays in your Gmail.")).toBeTruthy()
    expect(screen.queryByText(/Permaily only sees mail forwarded after that/)).toBeNull()
    await expectAccessible()

    for (const [kind, words] of [
      ['outlook', "Deletes Permaily's copy; it stays in your Outlook."],
      ['imap', "Deletes Permaily's copy; it stays in your mailbox at your provider."],
    ]) {
      server.on(list, ok({ mailboxes: [gmailOf({ kind })], limit: 5 }))
      await open('/inbox/mbx_gmail')
      await screen.findByText(words)
    }
  })

  it('says when Permaily can’t read it any more, and a pause in a provider’s words', async () => {
    server
      .signedIn()
      .on(list, ok({ mailboxes: [gmailOf({ state: 'needs_reauth' })], limit: 5 }))
      .on(inbox, ok({ messages: [] }))
    await open('/inbox/mbx_gmail')
    await screen.findByText(/Permaily can't read this mailbox any more: no new mail comes in\./)
    expect(screen.getByRole('link', { name: 'See why' }).getAttribute('href')).toBe(
      '/accounts/mbx_gmail',
    )
    server.on(list, ok({ mailboxes: [gmailOf({ state: 'paused' })], limit: 5 }))
    await open('/inbox/mbx_gmail')
    await screen.findByText(/Paused by Permaily: it isn't read until Permaily resumes it\./)
    server.on(list, ok({ mailboxes: [gmailOf({ state: 'provider_off' })], limit: 5 }))
    await open('/inbox/mbx_gmail')
    await screen.findByText("Gmail isn't available right now")
  })

  it('says it beside a message’s Delete too', async () => {
    const id = summaryOf(1).id
    server
      .signedIn()
      .on(page, ok(gmailOf()))
      .on(
        `GET /api/v1/mailboxes/mbx_gmail/messages/${id}`,
        ok({ ...summaryOf(1), to: [], cc: [], reply_to: [], text: 'Hi', auth: [] }),
      )
    await open(`/inbox/mbx_gmail/${id}`)
    await screen.findByRole('button', { name: 'Delete' })
    await screen.findByText("Deletes Permaily's copy; it stays in your Gmail.")
    await expectAccessible()
  })
})
