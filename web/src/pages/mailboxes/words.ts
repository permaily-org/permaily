import * as api from '../../lib/api.ts'
import { kindNames } from '../../lib/providers.ts'
import { messageFor } from '../auth/messages.ts'
import { formatDay } from '../settings/signin/shared.ts'

/**
 * The words of a mailbox read from a provider (ADR 0042, "What changes for the person"; docs/web.md, "Mailboxes from a
 * provider"): what adding offers and says before the person leaves, a mailbox's state and its facts, why connecting
 * ended, what disconnecting and deleting do. Every sentence is fixed here; nothing a provider wrote is shown but the
 * account's address it gave (`sync.display`), as text.
 */

/** The kind of a mailbox read from a provider, or null for a forwarding one. */
export function providerKind(mailbox: api.Mailbox): api.ProviderKind | null {
  return api.PROVIDER_KINDS.find((kind) => kind === mailbox.kind) ?? null
}

/**
 * The kinds adding a mailbox offers, in the order it offers them. Gmail and IMAP open together, and only together
 * (ADR 0042, decisions 13 and 18, "Joint readiness"): an answer with one and not the other offers neither. Outlook is
 * offered only beside them, when the server says it is switched on. An IMAP choice needs a host to choose.
 */
export function offeredKinds(providers: api.MailboxProviders | null): api.ProviderKind[] {
  if (!providers) return []
  const ready =
    providers.kinds.includes('gmail') &&
    providers.kinds.includes('imap') &&
    providers.imap.length > 0
  return ready ? api.PROVIDER_KINDS.filter((kind) => providers.kinds.includes(kind)) : []
}

/** Outlook is offered now: the one case where a screen may name it without a mailbox of that kind. */
export function outlookOffered(providers: api.MailboxProviders | null): boolean {
  return offeredKinds(providers).includes('outlook')
}

/**
 * How far back a new mailbox may copy mail: the server's choices that fit the retention a new mailbox gets (ADR 0042,
 * choice 5), and the one chosen first.
 */
export function historyChoices(providers: api.MailboxProviders): { days: number[]; first: number } {
  const days = providers.history_days.filter((d) => d <= api.MAILBOX_RETENTION_DEFAULT)
  const fallback = days.includes(api.PROVIDER_HISTORY_DEFAULT) ? api.PROVIDER_HISTORY_DEFAULT : 0
  const first = days.includes(providers.history_default) ? providers.history_default : fallback
  return { days: days.length > 0 ? days : [0], first }
}

/** One history choice in words. */
export function historyWords(days: number): string {
  return days === 0 ? 'From when you connect' : `The last ${days} days`
}

/** The brands of the IMAP list, each once, in the list's order: "Yahoo, AOL, iCloud or Fastmail". */
export function imapBrands(hosts: api.IMAPProvider[]): string {
  const brands = [...new Set(hosts.map((host) => host.brand))]
  if (brands.length < 2) return brands.join('')
  return `${brands.slice(0, -1).join(', ')} or ${brands[brands.length - 1]}`
}

/** The host of an IMAP mailbox, when the list the server answered names it. */
export function imapHostOf(
  mailbox: api.Mailbox,
  hosts: api.IMAPProvider[] | undefined,
): api.IMAPProvider | null {
  const id = mailbox.sync?.imap_host
  return (id && hosts?.find((host) => host.id === id)) || null
}

/**
 * Who a mailbox is read from, by name: Gmail, Outlook, or an IMAP host's brand when the list names it, else "your
 * provider" (`subject` true: "Your provider", at the start of a sentence).
 */
export function readFrom(
  mailbox: api.Mailbox,
  host?: api.IMAPProvider | null,
  subject = false,
): string {
  const kind = providerKind(mailbox)
  if (kind && kind !== 'imap') return kindNames[kind]
  if (host) return host.brand
  return subject ? 'Your provider' : 'your provider'
}

/** The kind of a mailbox in words, for its facts: "Gmail", "Outlook", "IMAP: Fastmail", "Forwarding". */
export function kindWords(mailbox: api.Mailbox, host?: api.IMAPProvider | null): string {
  const kind = providerKind(mailbox)
  if (!kind) return 'Forwarding'
  if (kind !== 'imap') return kindNames[kind]
  return host ? `IMAP: ${host.brand}` : 'IMAP'
}

/** The name a provider mailbox goes by without a label: the account's address it gave, or the kind's. */
export function providerMailboxName(mailbox: api.Mailbox): string {
  const kind = providerKind(mailbox)
  if (mailbox.sync?.display) return mailbox.sync.display
  if (kind === 'gmail') return 'Gmail account'
  if (kind === 'outlook') return 'Outlook account'
  return 'IMAP mailbox'
}

const count = new Intl.NumberFormat('en-GB')

function messages(n: number): string {
  return `${count.format(n)} ${n === 1 ? 'message' : 'messages'}`
}

function inUnits(ms: number): string {
  const minutes = Math.max(1, Math.round(ms / 60_000))
  if (minutes < 60) return `${minutes} ${minutes === 1 ? 'minute' : 'minutes'}`
  const hours = Math.round(minutes / 60)
  if (hours < 24) return `${hours} ${hours === 1 ? 'hour' : 'hours'}`
  const days = Math.round(hours / 24)
  return `${days} ${days === 1 ? 'day' : 'days'}`
}

/** "3 minutes ago", "just now": when a poll last read the provider. */
export function ago(iso: string, now: number): string {
  const ms = now - Date.parse(iso)
  if (!Number.isFinite(ms)) return ''
  if (ms < 60_000) return 'just now'
  return `${inUnits(ms)} ago`
}

/**
 * The state of a provider mailbox and its sentence (ADR 0042, "What the person sees"), as its row, its page, its inbox
 * and the overview say it. `host` names an IMAP mailbox's provider where the screen knows it.
 */
export function providerStateWords(
  mailbox: api.Mailbox,
  now: number,
  host?: api.IMAPProvider | null,
): string {
  const sync = mailbox.sync
  const from = readFrom(mailbox, host)
  const From = readFrom(mailbox, host, true)
  switch (mailbox.state) {
    case 'importing': {
      const stored = messages(sync?.imported.stored ?? 0)
      return sync && sync.history_days > 0
        ? `Importing: ${stored} so far from the last ${sync.history_days} days`
        : `Importing: ${stored} so far`
    }
    case 'syncing':
      if (sync?.deletions_deferred) return 'Some copies are waiting for removal'
      return sync?.checked_at
        ? `Up to date, checked ${ago(sync.checked_at, now)}`
        : 'Up to date, not checked yet'
    case 'backoff': {
      const until = sync?.backoff_until ? Date.parse(sync.backoff_until) - now : Number.NaN
      const when = Number.isFinite(until) && until > 0 ? `in ${inUnits(until)}` : 'soon'
      // The state holds for a provider that asked to slow down and for one that did not answer: it says both.
      return `Checking again ${when}: ${from} asked us to slow down, or didn't answer`
    }
    case 'resyncing':
      return `Catching up after ${from} lost our place`
    case 'needs_reauth':
      return "Permaily can't read this mailbox any more. Connect it again"
    case 'provider_off':
      return `${From} isn't available right now`
    case 'paused':
      return 'Paused by Permaily'
    default:
      return "Can't be read"
  }
}

/** Whether a provider mailbox's state reads as fine, as waiting on something, or as needing the person. */
export function stateTone(mailbox: api.Mailbox): 'ok' | 'attention' | 'danger' {
  if (mailbox.state === 'needs_reauth' || mailbox.state === 'unreadable') return 'danger'
  if (mailbox.sync?.deletions_deferred) return 'attention'
  if (mailbox.state === 'syncing' || mailbox.state === 'importing') return 'ok'
  return 'attention'
}

/** Why a mailbox needs connecting again (`sync.reauth_why`): an unknown reason reads as `broken`. */
export function reauthWords(
  mailbox: api.Mailbox,
  host: api.IMAPProvider | null,
  gmailWeekly: boolean,
): string {
  const From = readFrom(mailbox, host, true)
  const why = api.REAUTH_REASONS.find((r) => r === mailbox.sync?.reauth_why) ?? 'broken'
  switch (why) {
    case 'missing':
      return "Connecting it didn't finish, so Permaily has no access to it."
    case 'login_failed':
      return `${From} refused its app password twice in a row: it may have been deleted or changed.`
    case 'imap_disabled':
      return `${From} says IMAP is off for this account. Turn it on in its settings, then connect again.`
    default:
      return providerKind(mailbox) === 'gmail' && gmailWeekly
        ? "Gmail stopped accepting Permaily's access. While Google tests Permaily, that happens every 7 days."
        : `${From} stopped accepting Permaily's access.`
  }
}

/** What the import copied and did not, each a sentence: nothing of which messages, folders or why beyond these. */
export function importFacts(mailbox: api.Mailbox, host?: api.IMAPProvider | null): string[] {
  const sync = mailbox.sync
  if (!sync) return []
  const facts: string[] = []
  const days = sync.history_days
  if (sync.imported.bounded) {
    facts.push(
      `Copied ${messages(sync.imported.stored)} from the last ${days} days; some older ones weren't copied.`,
    )
  } else if (days === 0) {
    facts.push(
      'Mail dated up to 10 minutes before you connected may be included to allow for clock differences.',
    )
  } else if (mailbox.state !== 'importing') {
    facts.push(`Copied ${messages(sync.imported.stored)} from the last ${days} days.`)
  }
  const were = (n: number) => (n === 1 ? "wasn't" : "weren't")
  if (sync.too_large > 0) {
    facts.push(`${messages(sync.too_large)} over 25 MiB ${were(sync.too_large)} copied.`)
  }
  if (sync.too_complex > 0) {
    facts.push(
      `${messages(sync.too_complex)} too complex for Permaily to read ${were(sync.too_complex)} copied.`,
    )
  }
  if (sync.partial_folders) {
    facts.push(
      "Permaily couldn't list every folder of this mailbox: mail in the folders it couldn't list isn't copied.",
    )
  }
  if (sync.caught_up) {
    const start = new Date(Date.parse(sync.connected_at) - days * 86_400_000).toISOString()
    facts.push(
      `${readFrom(mailbox, host, true)} lost Permaily's place once: mail added meanwhile and dated before ${formatDay(start)} may not have been copied.`,
    )
  }
  return facts
}

/**
 * What Permaily does with a mailbox read from a provider, said before the person leaves and on the mailbox's page:
 * what it reads, that it only reads, how often, what it keeps and for how long (a new mailbox's retention, or the
 * mailbox's own), and what deleting there does.
 */
export function readingFacts(kind: api.ProviderKind, retention?: number): string[] {
  const kept =
    retention === undefined
      ? `each message for ${api.MAILBOX_RETENTION_DEFAULT} days from when it copies it (you can change that later)`
      : `each message for ${retention} days from when it copied it`
  return [
    'Permaily reads all your mail except spam, trash, sent and drafts.',
    'It never changes, moves or sends anything in your mailbox: it only reads.',
    'It checks for new mail every five minutes.',
    `It keeps a sealed copy in its enclave, ${kept}, and deletes the copy when you disconnect.`,
    kind === 'imap'
      ? 'A message you delete there, or move to spam or trash, is deleted here too.'
      : `A message you delete in ${kindNames[kind]}, or move to spam or trash, is deleted here too.`,
    'Permaily removes up to 300 copies per hour per mailbox after changes at your provider. You can still delete copies here yourself.',
    ...(kind === 'imap'
      ? [
          'Moving a message between folders can create a new copy. Permaily checks its date and skips mail outside your history or retention period. Mail dated before you connected is copied as history without triggering a webhook.',
        ]
      : []),
  ]
}

/** Said beside "Connect Gmail" while Google tests Permaily (ADR 0042, choice 6). */
export const gmailWeeklyWords = "You'll need to connect Gmail again every 7 days."

/** What Permaily keeps of an app password, said beside its field. */
export const appPasswordKept =
  'Permaily seals the app password in its enclave and uses it only to read this mailbox. It never shows it again.'

/**
 * The failure of starting or finishing a connection, in words: `provider_failed` is connecting's, not signing in's,
 * and for Outlook says that an organisation's administrator may need to approve Permaily (ADR 0042,
 * "admin_approval_needed is best effort"), only while Outlook is offered.
 */
export function connectFailed(code: api.ApiErrorCode, outlook: boolean): string {
  if (code !== 'provider_failed') return messageFor(code)
  return outlook
    ? "Connecting didn't work. Try again. For a work or school Microsoft account, its organisation's administrator may need to approve Permaily first."
    : "Connecting didn't work. Try again."
}

/**
 * Why a trip to a provider came back without a mailbox (`/mailboxes#connect_error=<reason>`), in fixed words: the
 * reason says no more than its name, and any other value was read as `provider_failed`.
 */
export function connectEnded(
  reason: api.ConnectReason,
  outlook: boolean,
): { title: string; text: string } {
  const title = "The mailbox wasn't connected"
  switch (reason) {
    case 'cancelled':
      return { title, text: 'You cancelled at the provider, so Permaily has no access.' }
    case 'scope_not_granted':
      return {
        title,
        text: 'Permaily needs permission to read your mail, and only that. Nothing was kept. Connect again and allow it.',
      }
    default:
      return { title, text: connectFailed(reason, outlook) }
  }
}

/** Where to remove Permaily at the provider after disconnecting, and the page the provider keeps for it. */
function removeAt(kind: api.ProviderKind, host: api.IMAPProvider | null): string {
  switch (kind) {
    case 'gmail':
      return 'To remove Permaily from your Google account too, open myaccount.google.com/permissions.'
    case 'outlook':
      return "To remove Permaily from your Microsoft account too, open account.live.com/consent/Manage, or myapps.microsoft.com for a work or school account. Changing your Microsoft password doesn't remove it."
    default:
      return host
        ? `To remove Permaily from your ${host.brand} account too, delete its app password at ${host.app_passwords}.`
        : "To remove Permaily from that account too, delete the app password you made for it in the account's settings."
  }
}

/**
 * What the person is told once a provider mailbox is disconnected, as the disconnect's answer says it (ADR 0042,
 * "Disconnecting"): Permaily never asks the provider to revoke its access (choice 21).
 */
export function disconnectedWords(kind: api.ProviderKind, host: api.IMAPProvider | null): string {
  return `Permaily deleted its access. ${removeAt(kind, host)}`
}

/**
 * What disconnecting a provider mailbox does, before it is done: what the server does and nothing stronger, as
 * forwarding's words (ADR 0026, "What disconnecting does to the key"; ADR 0042, "Disconnecting", choices 14 and 21).
 */
export function providerDisconnectWords(
  kind: api.ProviderKind,
  host: api.IMAPProvider | null,
): string[] {
  const sealed = kind === 'imap' ? 'the app password' : 'the access the provider gave it'
  return [
    'Permaily stops reading it now, and nobody can open its mail in Permaily any more.',
    "Permaily deletes the copies it holds, usually within minutes. Mail it was copying at that moment can't be opened and expires on its own.",
    `Your mail stays ${kind === 'imap' ? 'at your provider' : `in your ${kindNames[kind]}`}: Permaily never changed it. So does anything you downloaded.`,
    `Permaily's code never opens this mailbox's key again, nor ${sealed}, but the key isn't destroyed: a copy of Permaily's storage saved before now could still be opened by someone who also got Permaily's root secret, which only Permaily's published servers hold. A record that a mailbox with this number existed, with times and fingerprints and no content, stays in a locked log for ten years.`,
    stillListed(kind, host),
  ]
}

/** What stays at the provider after disconnecting: Permaily asks no provider to revoke anything (choice 21). */
function stillListed(kind: api.ProviderKind, host: api.IMAPProvider | null): string {
  switch (kind) {
    case 'gmail':
      return 'Google keeps listing Permaily as having access until you remove it at myaccount.google.com/permissions.'
    case 'outlook':
      return "Microsoft keeps listing Permaily as having access until you remove it at account.live.com/consent/Manage, or myapps.microsoft.com for a work or school account. Changing your Microsoft password doesn't remove it."
    default:
      return host
        ? `The app password still works at ${host.brand} until you delete it at ${host.app_passwords}.`
        : "The app password still works at your provider until you delete it in the account's settings."
  }
}

/** Why disconnecting a provider mailbox asks the person to show it's them again. */
export const providerDisconnectProof = {
  says: "Disconnecting stops Permaily reading this mailbox and deletes its copy for good, which can't be undone, so Permaily asks you to show it's you again. It counts for the next 10 minutes.",
}

/** Said beside Disconnect on an Outlook mailbox's page (ADR 0042, "Screens"; choice 21). */
export const outlookAccessWords =
  "Changing your Microsoft password doesn't remove Permaily's access. Disconnecting here does, and so does removing Permaily at account.live.com/consent/Manage, or myapps.microsoft.com for a work or school account."

/** What deleting a message of a provider mailbox does, said beside Delete (ADR 0042, "Screens"; choice 11). */
export function deleteWords(kind: api.ProviderKind): string {
  switch (kind) {
    case 'gmail':
      return "Deletes Permaily's copy; it stays in your Gmail."
    case 'outlook':
      return "Deletes Permaily's copy; it stays in your Outlook."
    default:
      return "Deletes Permaily's copy; it stays in your mailbox at your provider."
  }
}
