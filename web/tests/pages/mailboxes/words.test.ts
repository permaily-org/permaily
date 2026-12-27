// @vitest-environment node

import { describe, expect, it } from 'vitest'
import type * as api from '../../../src/lib/api.ts'
import {
  ago,
  historyChoices,
  imapBrands,
  importFacts,
  kindWords,
  offeredKinds,
  providerMailboxName,
  providerStateWords,
  readFrom,
  stateTone,
} from '../../../src/pages/mailboxes/words.ts'
import { gmailOf, openProviders, yahoo } from '../../helpers/mailboxes.ts'

// The fixed words of a provider mailbox, each branch of them (docs/web.md, "Mailboxes from a provider").

const now = Date.parse('2026-12-24T10:00:00Z')

function mailbox(overrides: Record<string, unknown> = {}, sync: Record<string, unknown> = {}) {
  return gmailOf(overrides, sync) as unknown as api.Mailbox
}

describe('the words of a provider mailbox', () => {
  it('names a mailbox without a label by the account, or by its kind', () => {
    expect(providerMailboxName(mailbox({ label: '' }))).toBe('ana.ruiz@gmail.com')
    expect(providerMailboxName(mailbox({ label: '' }, { display: undefined }))).toBe(
      'Gmail account',
    )
    expect(providerMailboxName(mailbox({ kind: 'outlook' }, { display: undefined }))).toBe(
      'Outlook account',
    )
    expect(providerMailboxName(mailbox({ kind: 'imap' }, { display: '' }))).toBe('IMAP mailbox')
  })

  it('names the kind, and an IMAP host only when the list names it', () => {
    expect(kindWords(mailbox({ kind: undefined }))).toBe('Forwarding')
    expect(kindWords(mailbox({ kind: 'imap' }))).toBe('IMAP')
    expect(kindWords(mailbox({ kind: 'imap' }), yahoo)).toBe('IMAP: Yahoo')
    expect(readFrom(mailbox({ kind: 'imap' }), yahoo)).toBe('Yahoo')
    expect(readFrom(mailbox({ kind: 'imap' }), null, true)).toBe('Your provider')
    expect(readFrom(mailbox({ kind: 'outlook' }))).toBe('Outlook')
  })

  it('says a state it does not know as one that cannot be read, and tones each', () => {
    expect(providerStateWords(mailbox({ state: 'unreadable' }), now)).toBe("Can't be read")
    expect(stateTone(mailbox({ state: 'importing' }))).toBe('ok')
    expect(stateTone(mailbox({ state: 'unreadable' }))).toBe('danger')
    expect(stateTone(mailbox({ state: 'paused' }))).toBe('attention')
    // A backoff whose time passed already says soon.
    expect(
      providerStateWords(
        mailbox({ state: 'backoff' }, { backoff_until: '2026-12-24T09:00:00Z' }),
        now,
      ),
    ).toBe("Checking again soon: Gmail asked us to slow down, or didn't answer")
    expect(
      providerStateWords(
        mailbox({ state: 'backoff' }, { backoff_until: '2026-12-26T10:00:00Z' }),
        now,
      ),
    ).toBe("Checking again in 2 days: Gmail asked us to slow down, or didn't answer")
    expect(providerStateWords(mailbox({ state: 'importing', sync: undefined }), now)).toBe(
      'Importing: 0 messages so far',
    )
  })

  it('says nothing of a time it cannot read, and minutes, hours and days in their numbers', () => {
    expect(ago('not a time', now)).toBe('')
    expect(ago('2026-12-24T09:59:00Z', now)).toBe('1 minute ago')
    expect(ago('2026-12-24T09:00:00Z', now)).toBe('1 hour ago')
    expect(ago('2026-12-23T10:00:00Z', now)).toBe('1 day ago')
  })

  it('has no import facts without a reading', () => {
    expect(importFacts(mailbox({ sync: undefined }))).toEqual([])
  })
})

describe('what adding a mailbox offers', () => {
  it('offers nothing without an answer, and history only as far as a new mailbox keeps mail', () => {
    expect(offeredKinds(null)).toEqual([])
    const providers = openProviders() as unknown as api.MailboxProviders
    expect(historyChoices({ ...providers, history_days: [0, 90], history_default: 30 })).toEqual({
      days: [0, 90],
      first: 0,
    })
    expect(historyChoices({ ...providers, history_days: [], history_default: 30 })).toEqual({
      days: [0],
      first: 0,
    })
    expect(historyChoices({ ...providers, history_days: [0, 30], history_default: 7 })).toEqual({
      days: [0, 30],
      first: 30,
    })
  })

  it('lists the IMAP brands each once', () => {
    expect(imapBrands([])).toBe('')
    expect(imapBrands([yahoo])).toBe('Yahoo')
    expect(
      imapBrands([yahoo, { ...yahoo, id: 'aol', brand: 'AOL' }, { ...yahoo, id: 'yahoo-2' }]),
    ).toBe('Yahoo or AOL')
  })
})
