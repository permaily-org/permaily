import { useId, useState } from 'react'
import { Checkbox, Notice, SectionHeading, TermRow } from '../../components/ui/index.ts'
import type * as api from '../../lib/api.ts'
import { REMOVED_MARKER } from '../../lib/api.ts'
import { modelNotice, modelNoticeTitle } from '../../lib/model-notice.ts'
import { cx, focusRing } from '../../lib/styles.ts'
import {
  devicesMax,
  mailboxWords,
  partsWords,
  resourceWords,
  Sentence,
  sinceWords,
  timeZones,
  webhookLines,
  webhookNeverWords,
} from '../connections/words.tsx'
import { AppliedList, appliedOf, useRuleList } from '../rules/shared.tsx'
import { formatDay } from '../settings/signin/shared.ts'
import { type Choice, ChoiceTerm } from './ChoiceDialog.tsx'

const day = 86_400_000

/** The choices of mail since a request without a query offers, and the ones a request with a date allows. */
export type Since = 'new' | 'kept' | 'asked' | 'month' | 'year' | 'all'

function sinceOf(choice: Since, request: api.AuthorizationRequest): api.MailSince {
  switch (choice) {
    case 'new':
      return { new: true }
    case 'kept':
      return { new: false, ...(request.draft.since.at ? { at: request.draft.since.at } : {}) }
    case 'asked':
      return { new: false, ...(request.since.at ? { at: request.since.at } : {}) }
    case 'month':
      return { new: false, at: new Date(Date.now() - 30 * day).toISOString() }
    case 'year':
      return { new: false, at: new Date(Date.now() - 365 * day).toISOString() }
    default:
      return { new: false }
  }
}

/** The choice the screen starts on, from where the request's draft starts. */
function startingSince(request: api.AuthorizationRequest): Since {
  const { since } = request.draft
  if (since.new) return 'new'
  if (since.at) return request.query ? 'asked' : 'kept'
  return 'all'
}

/** What the person may choose of the mail since: only narrower than asked for a request with a query. */
function sinceChoices(request: api.AuthorizationRequest): Choice[] {
  if (request.query) {
    if (!request.since.at) return []
    return [
      { value: 'asked', label: sinceWords(request.since), note: 'What the app asked for' },
      { value: 'new', label: 'New mail only', note: 'Mail that arrives from when you allow' },
    ]
  }
  const choices: Choice[] = [
    { value: 'new', label: 'New mail only', note: 'Mail that arrives from when you allow' },
  ]
  if (request.draft.since.at && !request.draft.since.new) {
    choices.push({
      value: 'kept',
      label: sinceWords(request.draft.since),
      note: 'What your connection reads now',
    })
  }
  choices.push(
    { value: 'month', label: 'The last 30 days' },
    { value: 'year', label: 'The last year' },
    { value: 'all', label: 'All the mail Permaily keeps' },
  )
  return choices
}

/**
 * What the person chose themselves on a screen that had to load the request again (`consent_changed`,
 * `model_notice_changed`): the mailboxes they picked, the mail since they saved and the time zone they set. Anything
 * they did not touch is the request's again.
 */
export type OwnChoices = {
  mailboxes?: string[]
  since?: { choice: Since; value: api.MailSince }
  timeZone?: string
}

/**
 * The draft a request loaded again starts from: the person's own choices that the request still allows, the request's
 * for the rest (a mailbox gone from the account, a mail since it no longer offers). `own` is what of them was kept.
 */
export function draftAgain(
  request: api.AuthorizationRequest,
  choices: OwnChoices = {},
): { draft: api.ConsentDraft; since: Since; own: OwnChoices } {
  const own: OwnChoices = {}
  let { mailboxes, since: value } = request.draft
  let since = startingSince(request)
  const picked = choices.mailboxes
  if (
    picked &&
    picked.length > 0 &&
    picked.every((m) => request.mailboxes.includes(m)) &&
    (!request.query || picked.length === request.mailboxes.length)
  ) {
    mailboxes = request.mailboxes.filter((m) => picked.includes(m))
    own.mailboxes = mailboxes
  }
  const saved = choices.since
  if (saved && sinceChoices(request).some((c) => c.value === saved.choice)) {
    since = saved.choice
    // What the connection reads now and what the app asked for are the request's own, as it is now.
    value = since === 'kept' || since === 'asked' ? sinceOf(since, request) : saved.value
    own.since = { choice: since, value }
  }
  if (choices.timeZone !== undefined) own.timeZone = choices.timeZone
  return { draft: { mailboxes, since: value }, since, own }
}

/**
 * What the request asks for and what approving it does, in "The consent screen"'s order: where the browser goes, what
 * is read (the sentence, or all mail of the mailboxes the person picks), from when, which parts, until when, what never
 * leaves, the model, and what approving does to the client's connection. A request with a webhook (ADR 0039) adds what
 * the vendor is told and, for a schedule, the person's time zone.
 */
export function ConsentTerms({
  request,
  draft,
  onDraft,
  mailboxes,
  snapshot,
  timeZone,
  onTimeZone,
  startSince,
}: {
  request: api.AuthorizationRequest
  draft: api.ConsentDraft
  /** A change of the draft by the person, with the mail since they chose when that is what they changed. */
  onDraft: (draft: api.ConsentDraft, since?: Since) => void
  mailboxes: ReadonlyMap<string, api.Mailbox>
  snapshot?: api.ConsentSnapshot
  /** The time zone the schedule of the request's webhook follows, sent with the approval. */
  timeZone: string
  onTimeZone: (zone: string) => void
  /** The mail since chosen when the screen opens: the request's, or the person's own kept by `draftAgain`. */
  startSince?: Since
}) {
  const [since, setSince] = useState<Since>(() => startSince ?? startingSince(request))
  const choices = sinceChoices(request)
  const name = request.client_name || request.vendor.domain
  const label = (id: string) => mailboxWords(id, mailboxes)

  function pick(id: string, on: boolean) {
    // The draft keeps the order of the request's mailboxes.
    const chosen = request.mailboxes.filter((m) => (m === id ? on : draft.mailboxes.includes(m)))
    onDraft({ ...draft, mailboxes: chosen })
  }

  return (
    <>
      <div className="mt-5 border-t border-rule-strong">
        <TermRow label="Asks for">
          {request.query ? <Sentence sentence={request.query.sentence} /> : 'All mail'}
        </TermRow>
        {request.query ? (
          <TermRow label={request.mailboxes.length === 1 ? 'Mailbox' : 'Mailboxes'}>
            <MailboxList ids={draft.mailboxes} label={label} />
          </TermRow>
        ) : (
          <fieldset className="flex items-start gap-4 border-b border-rule py-[11px]">
            <legend className="sr-only">Mailboxes</legend>
            <div aria-hidden className="w-[84px] shrink-0 text-small text-ink-2">
              Mailboxes
            </div>
            <div className="flex min-w-0 flex-1 flex-col gap-2">
              {request.mailboxes.map((id) => (
                <Checkbox
                  key={id}
                  top
                  checked={draft.mailboxes.includes(id)}
                  onChange={(event) => pick(id, event.target.checked)}
                  label={<bdi className="break-words">{label(id)}</bdi>}
                />
              ))}
            </div>
          </fieldset>
        )}
        {choices.length > 0 ? (
          <ChoiceTerm
            label="Mail since"
            title={`From when ${name} can read`}
            choices={choices}
            value={since}
            display={sinceWords(draft.since)}
            onSave={(value) => {
              const chosen = value as Since
              setSince(chosen)
              onDraft({ ...draft, since: sinceOf(chosen, request) }, chosen)
            }}
          />
        ) : (
          <TermRow label="Mail since">{sinceWords(draft.since)}</TermRow>
        )}
        <TermRow label="Parts">{partsWords(request.parts)}</TermRow>
        <TermRow label="Through">{resourceWords(request.resource)}</TermRow>
        <TermRow label="Ends">
          {snapshot
            ? `${formatDay(snapshot.ends_at)}, on its own`
            : `In ${request.ends_in_days} days, on its own`}
        </TermRow>
        {request.webhook && <WebhookTerm webhook={request.webhook} timeZone={timeZone} />}
        <TermRow label="Goes back to">
          <bdi className="font-mono text-mono break-all">{request.redirect_host}</bdi>
        </TermRow>
      </div>

      {request.webhook?.schedule && <TimeZonePicker value={timeZone} onChange={onTimeZone} />}

      {request.loopback && (
        <div className="mt-4">
          <Notice title="This app runs on your computer.">
            Any program on your computer can say it is <bdi>{name}</bdi>.
          </Notice>
        </div>
      )}

      <Change request={request} snapshot={snapshot} />

      <ConsentRules request={request} />

      <section aria-labelledby="model-heading" className="mt-7">
        <SectionHeading id="model-heading" title={modelNoticeTitle} />
        <div className="mt-2.5 flex flex-col gap-2.5 text-small text-ink-2">
          {modelNotice.map((paragraph) => (
            <p key={paragraph}>{paragraph}</p>
          ))}
          <p className="text-ink">
            If Permaily can't ask its model (no key, or a spend limit reached), this connection gets
            no mail until it can.
          </p>
        </div>
      </section>
    </>
  )
}

/**
 * What the vendor's webhook is told, in the request's words, then what it is never told (ADR 0039, "The consent
 * screen"). It is accepted or refused with the request: the screen offers no way to remove it. Words drafted for the
 * designer's review.
 */
function WebhookTerm({ webhook, timeZone }: { webhook: api.WebhookAsked; timeZone: string }) {
  return (
    <TermRow label="Tells">
      <span className="flex flex-col gap-1">
        {webhookLines(webhook, timeZone).map((line) => (
          <bdi key={line} className="break-words">
            {line}
          </bdi>
        ))}
        <span className="text-small text-ink-2">
          <bdi>{webhookNeverWords(webhook.host)}</bdi>
        </span>
      </span>
    </TermRow>
  )
}

/**
 * The time zone a schedule follows: the browser's, preselected, and the others the browser knows. Kept with the
 * connection and never given to the vendor; fixed until the app asks again.
 */
function TimeZonePicker({ value, onChange }: { value: string; onChange: (zone: string) => void }) {
  const id = useId()
  const [own] = useState(value)
  const zones = timeZones(own)
  return (
    <div className="mt-4 flex flex-col gap-1.5">
      <label htmlFor={id} className="text-small font-medium">
        Your time zone
      </label>
      <select
        id={id}
        value={value}
        aria-describedby={`${id}-note`}
        onChange={(event) => onChange(event.target.value)}
        className={cx(
          'w-full max-w-xs rounded-sm border border-ink bg-paper px-2 py-1 text-small text-ink',
          focusRing,
        )}
      >
        {value === '' && <option value="">Choose a time zone</option>}
        {zones.map((zone) => (
          <option key={zone} value={zone}>
            {zone}
          </option>
        ))}
      </select>
      <p id={`${id}-note`} className="text-small text-ink-2">
        The schedule follows this time zone. The app isn't told it. To change it later, the app asks
        again.
      </p>
    </div>
  )
}

function MailboxList({ ids, label }: { ids: string[]; label: (id: string) => string }) {
  return (
    <span className="flex flex-col gap-0.5">
      {ids.map((id) => (
        <bdi key={id} className="break-words">
          {label(id)}
        </bdi>
      ))}
    </span>
  )
}

/** What approving does to the client's connection, for the draft on the screen. */
function Change({
  request,
  snapshot,
}: {
  request: api.AuthorizationRequest
  snapshot?: api.ConsentSnapshot
}) {
  const vendor = request.vendor.domain
  if (!snapshot) {
    return (
      <p role="status" className="mt-4 text-small text-ink-2">
        Working out what allowing does
      </p>
    )
  }
  if (snapshot.change === 'add_device') {
    const devices = request.connection?.devices.filter((d) => d.state === 'active').length ?? 0
    return (
      <div className="mt-4">
        <Notice tone="neutral" title="This adds another device to your connection.">
          It adds another device to your connection with <bdi>{vendor}</bdi>, which keeps working on
          your other devices. It is on {devices} of {devicesMax} devices.
        </Notice>
      </div>
    )
  }
  if (snapshot.change === 'replace') {
    return (
      <div className="mt-4">
        <Notice title="This replaces your connection.">
          It asks for more than your connection with <bdi>{vendor}</bdi> reads. Allowing replaces
          it, and that connection stops working on every device at once. Denying leaves it as it is.
        </Notice>
      </div>
    )
  }
  return null
}

/**
 * The rules that will apply to this app (ADR 0040, "Previews and consent"): each by the server's sentence, and what it
 * does and who for in the server's words, from the account's rules; the default rule as it always reads. A rule the
 * account's list doesn't have at that version is said by its sentence alone. Nothing here leaves the screen.
 */
function ConsentRules({ request }: { request: api.AuthorizationRequest }) {
  const { list } = useRuleList()
  return (
    <section aria-labelledby="rules-heading" className="mt-7">
      <SectionHeading id="rules-heading" title="Your rules apply first" />
      <AppliedList applied={appliedOf(request.rules, list)} />
      <p className="mt-2.5 text-small text-ink-2">
        They hold mail back, or take details out, before <bdi>{request.vendor.domain}</bdi> reads
        it. <bdi>{request.vendor.domain}</bdi> isn't told what they hold back, and sees “
        {REMOVED_MARKER}” where they took details out.
      </p>
    </section>
  )
}
