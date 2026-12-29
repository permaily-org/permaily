// @vitest-environment node

import { describe, expect, it } from 'vitest'
import * as api from '../../src/lib/api.ts'
import { ok, refused, server } from '../helpers/server.ts'

// ADR 0042, pull request 0: the web app's shapes of a mailbox read from a provider, and of connecting one, are the
// contract's. Each value is typed with api.ts's type, every member set where the Go value sets it, so the type checker
// refuses a member the type lacks; its JSON is the contract's JSON byte for byte, as internal/contracts'
// TestProviderMailboxShapes writes it (the same values, in Go's member order).

const at = '2026-12-24T10:00:00Z'

describe('the shapes of a provider mailbox are the contract’s', () => {
  it('writes what the contract writes', () => {
    const cases: [string, unknown, string][] = [
      [
        'a Gmail mailbox importing',
        {
          id: 'mbx_g',
          kind: 'gmail',
          address: '',
          label: 'Personal',
          state: 'importing',
          created_at: at,
          retention_days: 90,
          retention_options: [7, 30, 90, 180, 365],
          confirmations: [],
          sync: {
            display: 'me@gmail.com',
            connected_at: at,
            history_days: 30,
            checked_at: at,
            imported: { stored: 1240, bounded: false },
            too_large: 0,
            too_complex: 0,
            partial_folders: false,
            caught_up: false,
          },
        } satisfies api.Mailbox,
        '{"id":"mbx_g","kind":"gmail","address":"","label":"Personal","state":"importing","created_at":"2026-12-24T10:00:00Z","retention_days":90,"retention_options":[7,30,90,180,365],"confirmations":[],"sync":{"display":"me@gmail.com","connected_at":"2026-12-24T10:00:00Z","history_days":30,"checked_at":"2026-12-24T10:00:00Z","imported":{"stored":1240,"bounded":false},"too_large":0,"too_complex":0,"partial_folders":false,"caught_up":false}}',
      ],
      [
        'an IMAP mailbox that needs its app password again',
        {
          id: 'mbx_i',
          kind: 'imap',
          address: '',
          label: '',
          state: 'needs_reauth',
          created_at: at,
          retention_days: 30,
          retention_options: [7, 30, 90, 180, 365],
          confirmations: [],
          sync: {
            connected_at: at,
            history_days: 0,
            imap_host: 'zoho-eu',
            reauth_why: 'imap_disabled',
            imported: { stored: 20000, bounded: true },
            too_large: 2,
            too_complex: 1,
            partial_folders: true,
            deletions_deferred: true,
            caught_up: true,
          },
        } satisfies api.Mailbox,
        '{"id":"mbx_i","kind":"imap","address":"","label":"","state":"needs_reauth","created_at":"2026-12-24T10:00:00Z","retention_days":30,"retention_options":[7,30,90,180,365],"confirmations":[],"sync":{"connected_at":"2026-12-24T10:00:00Z","history_days":0,"imap_host":"zoho-eu","reauth_why":"imap_disabled","imported":{"stored":20000,"bounded":true},"too_large":2,"too_complex":1,"partial_folders":true,"deletions_deferred":true,"caught_up":true}}',
      ],
      [
        'an Outlook mailbox in backoff',
        {
          connected_at: at,
          history_days: 90,
          backoff_until: at,
          imported: { stored: 0, bounded: false },
          too_large: 0,
          too_complex: 0,
          partial_folders: false,
          caught_up: false,
        } satisfies api.MailboxSync,
        '{"connected_at":"2026-12-24T10:00:00Z","history_days":90,"backoff_until":"2026-12-24T10:00:00Z","imported":{"stored":0,"bounded":false},"too_large":0,"too_complex":0,"partial_folders":false,"caught_up":false}',
      ],
      [
        'starting a new connection',
        { provider: 'gmail', history_days: 30, label: 'Work' } satisfies api.ConnectStart,
        '{"provider":"gmail","history_days":30,"label":"Work"}',
      ],
      [
        'starting to connect again',
        {
          provider: 'outlook',
          history_days: 0,
          label: '',
          mailbox: 'mbx_o',
        } satisfies api.ConnectStart,
        '{"provider":"outlook","history_days":0,"label":"","mailbox":"mbx_o"}',
      ],
      [
        'where the browser goes',
        {
          url: 'https://accounts.google.com/o/oauth2/v2/auth?state=s',
          expires_in: 600,
        } satisfies Required<api.ConnectStarted>,
        '{"url":"https://accounts.google.com/o/oauth2/v2/auth?state=s","expires_in":600}',
      ],
      [
        'an IMAP connection',
        {
          host: 'fastmail',
          username: 'me@fastmail.com',
          app_password: 'abcd efgh',
          history_days: 0,
          label: '',
        } satisfies Required<api.ConnectIMAP>,
        '{"host":"fastmail","username":"me@fastmail.com","app_password":"abcd efgh","history_days":0,"label":""}',
      ],
      [
        'an IMAP reconnection',
        { app_password: 'wxyz' } satisfies Required<api.ReconnectIMAP>,
        '{"app_password":"wxyz"}',
      ],
      [
        'what adding offers',
        {
          kinds: ['gmail', 'imap'],
          imap: [
            {
              id: 'yahoo',
              brand: 'Yahoo',
              host: 'imap.mail.yahoo.com',
              app_passwords: 'https://help.yahoo.com/kb/SLN15241.html',
            },
          ],
          history_days: [0, 30, 90],
          history_default: 30,
          gmail_weekly: true,
        } satisfies Required<api.MailboxProviders>,
        '{"kinds":["gmail","imap"],"imap":[{"id":"yahoo","brand":"Yahoo","host":"imap.mail.yahoo.com","app_passwords":"https://help.yahoo.com/kb/SLN15241.html"}],"history_days":[0,30,90],"history_default":30,"gmail_weekly":true}',
      ],
      [
        'what a dormant image offers',
        {
          kinds: [],
          imap: [],
          history_days: [0, 30, 90],
          history_default: 30,
          gmail_weekly: false,
        } satisfies Required<api.MailboxProviders>,
        '{"kinds":[],"imap":[],"history_days":[0,30,90],"history_default":30,"gmail_weekly":false}',
      ],
    ]
    for (const [name, value, json] of cases) {
      expect(JSON.stringify(value), name).toBe(json)
    }
  })

  it('has the contract’s members and fixed words, each of them', () => {
    const sync: Required<api.MailboxSync> = {
      display: '',
      connected_at: at,
      history_days: 0,
      imap_host: '',
      checked_at: at,
      backoff_until: at,
      reauth_why: '',
      imported: { stored: 0, bounded: false },
      too_large: 0,
      too_complex: 0,
      partial_folders: false,
      deletions_deferred: true,
      caught_up: false,
    }
    // MailboxSync's json tags in internal/contracts/mailboxes.go, in order.
    expect(Object.keys(sync)).toEqual([
      'display',
      'connected_at',
      'history_days',
      'imap_host',
      'checked_at',
      'backoff_until',
      'reauth_why',
      'imported',
      'too_large',
      'too_complex',
      'partial_folders',
      'deletions_deferred',
      'caught_up',
    ])
    const start: Required<api.ConnectStart> = {
      provider: 'gmail',
      history_days: 0,
      label: '',
      mailbox: '',
    }
    expect(Object.keys(start)).toEqual(['provider', 'history_days', 'label', 'mailbox'])
    expect(api.PROVIDER_KINDS).toEqual(['gmail', 'outlook', 'imap'])
    expect(api.PROVIDER_HISTORY_DAYS).toEqual([0, 30, 90])
    expect(api.PROVIDER_HISTORY_DEFAULT).toBe(30)
    expect(api.MAILBOX_PROVIDER_STATES).toEqual([
      'importing',
      'syncing',
      'backoff',
      'resyncing',
      'needs_reauth',
      'provider_off',
    ])
    expect(api.REAUTH_REASONS).toEqual(['missing', 'broken', 'login_failed', 'imap_disabled'])
    // contracts.ConnectReasons, in order.
    expect(api.CONNECT_REASONS).toEqual([
      'cancelled',
      'admin_approval_needed',
      'scope_not_granted',
      'provider_account_in_use',
      'provider_account_mismatch',
      'too_many_mailboxes',
      'too_many_reconnects',
      'signed_out',
      'providers_closed',
      'provider_failed',
    ])
    const kinds: Record<api.MailboxKind, true> = {
      forwarding: true,
      gmail: true,
      outlook: true,
      imap: true,
    }
    expect(Object.keys(kinds)).toEqual(['forwarding', 'gmail', 'outlook', 'imap'])
  })

  it('reads a connection’s reason, and nothing else as one', () => {
    for (const reason of api.CONNECT_REASONS) expect(api.connectReasonOf(reason)).toBe(reason)
    for (const other of [
      '',
      null,
      undefined,
      'AADSTS65001',
      'scope',
      'Cancelled',
      'provider_failed ',
    ]) {
      expect(api.connectReasonOf(other)).toBe('provider_failed')
    }
  })

  it('takes a provider mailbox’s answer, and lists the new refusals', async () => {
    const answer = {
      id: 'mbx_g',
      kind: 'gmail',
      address: '',
      label: '',
      state: 'syncing',
      created_at: at,
      retention_days: 90,
      retention_options: [7, 30, 90, 180, 365],
      confirmations: [],
      sync: {
        connected_at: at,
        history_days: 30,
        imported: { stored: 3, bounded: false },
        too_large: 0,
        too_complex: 0,
        partial_folders: false,
        caught_up: false,
      },
    }
    server.on('GET /api/v1/mailboxes/mbx_g', ok(answer))
    const got = await api.mailbox('mbx_g')
    expect(got.kind).toBe('gmail')
    expect(got.sync?.imported.stored).toBe(3)
    for (const value of [true, false, 'true', 1, undefined]) {
      const sync = { ...answer.sync, deletions_deferred: value }
      server.on('GET /api/v1/mailboxes/mbx_g', ok({ ...answer, sync }))
      expect((await api.mailbox('mbx_g')).sync?.deletions_deferred).toBe(
        value === true ? true : undefined,
      )
    }
    // ApiErrorCodes since pull request 8 gave them words: each fails as itself.
    expect(api.CONNECT_ERROR_CODES).toEqual([
      'cancelled',
      'admin_approval_needed',
      'scope_not_granted',
      'provider_account_in_use',
      'provider_account_mismatch',
      'too_many_reconnects',
      'signed_out',
      'providers_closed',
      'invalid_history',
      'imap_host_unknown',
      'imap_login_failed',
      'imap_disabled',
      'source_closed',
    ])
    for (const code of api.CONNECT_ERROR_CODES) {
      server.on('GET /api/v1/mailboxes/mbx_x', refused(409, code))
      await expect(api.mailbox('mbx_x')).rejects.toMatchObject({ code })
    }
  })
})

describe('the calls of connecting a mailbox (pull request 8)', () => {
  const offered = '/api/v1/mailboxes/providers'

  it('takes of what adding offers only what the app knows, and nothing from an answer that is not one', async () => {
    server.on(
      `GET ${offered}`,
      ok({
        kinds: ['imap', 'pop3', 'gmail', 7],
        imap: [
          { id: 'yahoo', brand: 'Yahoo', host: 'imap.mail.yahoo.com', app_passwords: 'https://y' },
          { id: 'half', brand: 'Half' },
          { id: '', brand: 'Empty', host: 'h', app_passwords: 'p' },
          null,
          'zoho',
        ],
        history_days: [90, 7, 0, '30'],
        history_default: 90,
        gmail_weekly: 'yes',
      }),
    )
    expect(await api.mailboxProviders()).toEqual({
      kinds: ['gmail', 'imap'],
      imap: [
        { id: 'yahoo', brand: 'Yahoo', host: 'imap.mail.yahoo.com', app_passwords: 'https://y' },
      ],
      history_days: [0, 90],
      history_default: 90,
      gmail_weekly: false,
    })
    server.on(`GET ${offered}`, ok({ kinds: ['gmail'], gmail_weekly: true }))
    expect(await api.mailboxProviders()).toEqual({
      kinds: ['gmail'],
      imap: [],
      history_days: [],
      history_default: 30,
      gmail_weekly: true,
    })
    for (const answer of [null, {}, { kinds: 'gmail' }]) {
      server.on(`GET ${offered}`, ok(answer ?? undefined))
      expect((await api.mailboxProviders()).kinds).toEqual([])
    }
    server.on(`GET ${offered}`, refused(503, 'busy'))
    await expect(api.mailboxProviders()).rejects.toMatchObject({ code: 'busy' })
  })

  it('starts a trip and answers only an address', async () => {
    const start = { provider: 'gmail', history_days: 30, label: 'Work' } as const
    server.on('POST /api/v1/mailboxes/connect/start', ok({ url: 'https://accounts.google.com/x' }))
    expect(await api.startConnect(start)).toEqual({
      url: 'https://accounts.google.com/x',
      expires_in: 0,
    })
    expect(server.asked('POST /api/v1/mailboxes/connect/start')[0].body).toEqual(start)
    for (const answer of [{ url: '' }, { url: 7 }, {}]) {
      server.on('POST /api/v1/mailboxes/connect/start', ok(answer))
      await expect(api.startConnect(start)).rejects.toMatchObject({ code: 'other' })
    }
    server.on('POST /api/v1/mailboxes/connect/start', refused(403, 'providers_closed'))
    await expect(api.startConnect(start)).rejects.toMatchObject({ code: 'providers_closed' })
  })

  it('connects and reconnects IMAP, and reads the mailbox it answers with every count there', async () => {
    const made = {
      id: 'mbx_i',
      kind: 'imap',
      state: 'importing',
      created_at: at,
      sync: { connected_at: at, history_days: -3, imported: { stored: 'many' }, too_large: 2 },
    }
    server.on('POST /api/v1/mailboxes/connect/imap', ok(made))
    const connect = {
      host: 'yahoo',
      username: 'u',
      app_password: 'p',
      history_days: 0,
      label: '',
    }
    const got = await api.connectIMAP(connect)
    expect(server.asked('POST /api/v1/mailboxes/connect/imap')[0].body).toEqual(connect)
    expect(got.sync).toEqual({
      connected_at: at,
      history_days: 0,
      imported: { stored: 0, bounded: false },
      too_large: 2,
      too_complex: 0,
      partial_folders: false,
      caught_up: false,
    })
    expect(got.label).toBe('')
    // A reading without its time is no reading.
    server.on(
      'POST /api/v1/mailboxes/mbx_i/reconnect/imap',
      ok({ ...made, sync: { too_large: 1 } }),
    )
    expect((await api.reconnectIMAP('mbx_i', { app_password: 'q' })).sync).toBeUndefined()
    expect(server.asked('POST /api/v1/mailboxes/mbx_i/reconnect/imap')[0].body).toEqual({
      app_password: 'q',
    })
    server.on('POST /api/v1/mailboxes/mbx_i/reconnect/imap', refused(400, 'imap_disabled'))
    await expect(api.reconnectIMAP('mbx_i', { app_password: 'q' })).rejects.toMatchObject({
      code: 'imap_disabled',
    })
  })
})
