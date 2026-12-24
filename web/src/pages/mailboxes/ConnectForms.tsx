import { type FormEvent, type Ref, useCallback, useEffect, useId, useRef, useState } from 'react'
import { useNavigate } from 'react-router'
import { Button } from '../../components/ui/index.ts'
import * as api from '../../lib/api.ts'
import { kindNames, leaveFor, useCameBack } from '../../lib/providers.ts'
import { useSession } from '../../lib/session.tsx'
import { cx, focusRing } from '../../lib/styles.ts'
import { CopyButton } from '../accounts/shared.tsx'
import { Field } from '../auth/Field.tsx'
import { messageFor } from '../auth/messages.ts'
import { FactList, HistoryChoice, labelFits } from './shared.tsx'
import {
  appPasswordKept,
  connectFailed,
  gmailWeeklyWords,
  historyChoices,
  outlookOffered,
  readingFacts,
} from './words.ts'

/** Where a provider mailbox's page is: where the trip lands too, through `/mailboxes/<id>`. */
export function mailboxPage(id: string): string {
  return `/accounts/${encodeURIComponent(id)}`
}

/** The account a provider's trip goes to: the provider that holds the mail. */
const tripTo: Record<'gmail' | 'outlook', string> = { gmail: 'Google', outlook: 'Microsoft' }

/**
 * Starts the trip to Google or Microsoft (ADR 0042, "The trip"), for a new mailbox or to connect one again, and leaves
 * for the address the server answered, through `leaveFor` only. The person comes back to `/mailboxes/<id>`, or to
 * `/mailboxes#connect_error=<reason>`. While the browser leaves the control waits; Back undoes the wait.
 */
export function useTrip(outlook: boolean) {
  const { failed } = useSession()
  const [pending, setPending] = useState(false)
  const [error, setError] = useState<string | null>(null)
  useCameBack(useCallback(() => setPending(false), []))

  async function go(start: api.ConnectStart, nothing: string) {
    if (pending) return
    setPending(true)
    setError(null)
    try {
      const { url } = await api.startConnect(start)
      if (!leaveFor(url)) {
        setPending(false)
        setError(`${nothing} ${connectFailed('provider_failed', outlook)}`)
      }
    } catch (failure) {
      setPending(false)
      const code = failed(failure)
      if (code) setError(`${nothing} ${connectFailed(code, outlook)}`)
    }
  }
  return { pending, error, go, setError }
}

/** Connecting a new Gmail or Outlook mailbox: what Permaily will do, how far back, a label, then the provider. */
export function ProviderStart({
  kind,
  providers,
}: {
  kind: 'gmail' | 'outlook'
  providers: api.MailboxProviders
}) {
  const history = historyChoices(providers)
  const [days, setDays] = useState(history.first)
  const [label, setLabel] = useState('')
  const [labelError, setLabelError] = useState<string | null>(null)
  const trip = useTrip(outlookOffered(providers))
  const labelRef = useRef<HTMLInputElement>(null)
  const id = useId()

  function start(event: FormEvent) {
    event.preventDefault()
    const typed = label.trim()
    if (!labelFits(typed)) {
      setLabelError(messageFor('invalid_label'))
      labelRef.current?.focus()
      return
    }
    setLabelError(null)
    void trip.go({ provider: kind, history_days: days, label: typed }, 'Nothing was connected.')
  }

  const facts = readingFacts(kind)
  if (kind === 'gmail' && providers.gmail_weekly) facts.push(gmailWeeklyWords)
  return (
    <form noValidate onSubmit={start} className="flex flex-col gap-6">
      <FactList title={`What Permaily does with your ${kindNames[kind]}`} facts={facts} />
      <HistoryChoice days={history.days} value={days} onChange={setDays} />
      <Field
        id={`${id}-label`}
        label="Label (optional)"
        hint="Only you see it, such as Personal or Work."
        autoComplete="off"
        inputRef={labelRef}
        value={label}
        onChange={(event) => setLabel(event.target.value)}
        error={labelError}
      />
      <div className="flex flex-col items-start gap-2">
        <p className="text-small text-ink-2">
          {tripTo[kind]} asks you to let Permaily read your mail, then sends you back here.
        </p>
        <Button type="submit" aria-disabled={trip.pending}>
          Continue to {tripTo[kind]}
        </Button>
        <p role="alert" className="text-small text-danger empty:hidden">
          {trip.error}
        </p>
      </div>
    </form>
  )
}

/**
 * Where a provider explains its app passwords: its own page, as text to copy, never a link (`IMAPProvider`): the app
 * leaves for no address a list names.
 */
export function AppPasswordsPage({
  host,
  first = false,
}: {
  host: api.IMAPProvider
  first?: boolean
}) {
  return (
    <div className="flex flex-col gap-1.5 rounded-sm bg-sunken px-3 py-3 text-small">
      <p>
        {first ? `Make an app password for Permaily at ${host.brand} first. ` : ''}
        {host.brand} explains how at:
      </p>
      <p className="flex flex-wrap items-baseline gap-x-3 gap-y-1">
        <bdi dir="ltr" className="font-mono wrap-anywhere">
          {host.app_passwords}
        </bdi>
        <CopyButton value={host.app_passwords} what={`the address of ${host.brand}'s page`} />
      </p>
    </div>
  )
}

/** The bounds of what the IMAP routes take (`contracts.MaxIMAPUsername`, `MaxIMAPAppPassword`). */
const maxUsername = 254
const maxAppPassword = 128

/** Printable ASCII, with no space at either end: what an IMAP username and an app password are. */
function printable(value: string, max: number): boolean {
  return (
    value.length > 0 && value.length <= max && /^[\x21-\x7e]([\x20-\x7e]*[\x21-\x7e])?$/.test(value)
  )
}

const usernameWords = 'Enter the username your provider gives for IMAP, usually your full address.'
const passwordWords = 'Enter the app password your provider made for Permaily.'

/**
 * Takes the app password out of its field when the page is put away, so a page the browser brings back from its
 * back/forward cache does not bring the password back with it.
 */
function useForgetOnHide(forget: () => void) {
  useEffect(() => {
    window.addEventListener('pagehide', forget)
    return () => window.removeEventListener('pagehide', forget)
  }, [forget])
}

/** The app password's field: never filled by the browser, never kept, emptied as soon as it is sent. */
function AppPassword({
  id,
  value,
  onChange,
  error,
  inputRef,
}: {
  id: string
  value: string
  onChange: (value: string) => void
  error: string | null
  inputRef: Ref<HTMLInputElement>
}) {
  return (
    <Field
      id={id}
      label="App password"
      type="password"
      autoComplete="off"
      spellCheck={false}
      autoCapitalize="none"
      maxLength={maxAppPassword * 2}
      hint={appPasswordKept}
      inputRef={inputRef}
      value={value}
      onChange={(event) => onChange(event.target.value)}
      error={error}
    />
  )
}

/**
 * Connecting an IMAP mailbox (ADR 0042, "IMAP"): its provider from the closed list, the provider's page about app
 * passwords as text, the username and the app password, how far back and a label. The app password is in its field
 * only until it is sent: the field is emptied at once, whatever the answer, and it is never kept, logged or put in an
 * address.
 */
export function IMAPConnect({ providers }: { providers: api.MailboxProviders }) {
  const { failed } = useSession()
  const navigate = useNavigate()
  const id = useId()
  const history = historyChoices(providers)
  const [host, setHost] = useState('')
  const [username, setUsername] = useState('')
  const [password, setPassword] = useState('')
  const [days, setDays] = useState(history.first)
  const [label, setLabel] = useState('')
  const [errors, setErrors] = useState<{
    host?: string
    username?: string
    password?: string
    label?: string
  }>({})
  const [error, setError] = useState<string | null>(null)
  const [pending, setPending] = useState(false)
  const hostRef = useRef<HTMLSelectElement>(null)
  const usernameRef = useRef<HTMLInputElement>(null)
  const passwordRef = useRef<HTMLInputElement>(null)
  const labelRef = useRef<HTMLInputElement>(null)
  useForgetOnHide(useCallback(() => setPassword(''), []))

  const chosen = providers.imap.find((h) => h.id === host) ?? null

  async function connect(event: FormEvent) {
    event.preventDefault()
    if (pending) return
    const user = username.trim()
    const secret = password.trim()
    const typed = label.trim()
    const found = {
      ...(chosen ? {} : { host: 'Choose your provider.' }),
      ...(printable(user, maxUsername) ? {} : { username: usernameWords }),
      ...(printable(secret, maxAppPassword) ? {} : { password: passwordWords }),
      ...(labelFits(typed) ? {} : { label: messageFor('invalid_label') }),
    }
    setErrors(found)
    setError(null)
    if (!chosen || found.host) return hostRef.current?.focus()
    if (found.username) return usernameRef.current?.focus()
    if (found.password) return passwordRef.current?.focus()
    if (found.label) return labelRef.current?.focus()
    // Sent once, then out of the field: a second try is typed again.
    setPassword('')
    setPending(true)
    try {
      const made = await api.connectIMAP({
        host: chosen.id,
        username: user,
        app_password: secret,
        history_days: days,
        label: typed,
      })
      navigate(mailboxPage(made.id))
    } catch (failure) {
      setPending(false)
      const code = failed(failure)
      if (!code) return
      if (code === 'imap_login_failed' || code === 'imap_disabled') {
        setErrors({ password: messageFor(code) })
        passwordRef.current?.focus()
      } else if (code === 'invalid_label') {
        setErrors({ label: messageFor(code) })
        labelRef.current?.focus()
      } else {
        setError(`Nothing was connected. ${connectFailed(code, outlookOffered(providers))}`)
      }
    }
  }

  return (
    <form noValidate onSubmit={connect} className="flex flex-col gap-6">
      <FactList title="What Permaily does with this mailbox" facts={readingFacts('imap')} />
      <div className="flex flex-col gap-1.5">
        <label htmlFor={`${id}-host`} className="text-small text-ink-2">
          Provider
        </label>
        <select
          id={`${id}-host`}
          ref={hostRef}
          value={host}
          aria-invalid={errors.host ? true : undefined}
          aria-describedby={`${id}-host-error`}
          onChange={(event) => setHost(event.target.value)}
          className={cx(
            'w-full rounded-sm border bg-paper px-3 py-2.5 text-body text-ink',
            errors.host ? 'border-danger' : 'border-ink',
            focusRing,
          )}
        >
          <option value="">Choose your provider</option>
          {providers.imap.map((h) => (
            <option key={h.id} value={h.id}>
              {h.brand} ({h.host})
            </option>
          ))}
        </select>
        <p id={`${id}-host-error`} role="alert" className="text-small text-danger empty:hidden">
          {errors.host}
        </p>
      </div>
      {chosen && <AppPasswordsPage host={chosen} first />}
      <Field
        id={`${id}-username`}
        label="Username"
        hint="Usually your full email address."
        autoComplete="off"
        spellCheck={false}
        autoCapitalize="none"
        maxLength={maxUsername * 2}
        inputRef={usernameRef}
        value={username}
        onChange={(event) => setUsername(event.target.value)}
        error={errors.username}
      />
      <AppPassword
        id={`${id}-password`}
        value={password}
        onChange={setPassword}
        error={errors.password ?? null}
        inputRef={passwordRef}
      />
      <HistoryChoice days={history.days} value={days} onChange={setDays} />
      <Field
        id={`${id}-label`}
        label="Label (optional)"
        hint="Only you see it, such as Personal or Work."
        autoComplete="off"
        inputRef={labelRef}
        value={label}
        onChange={(event) => setLabel(event.target.value)}
        error={errors.label}
      />
      <div className="flex flex-col items-start gap-2">
        <p className="text-small text-ink-2">
          Permaily tries the app password once before it makes anything.
        </p>
        <Button type="submit" aria-disabled={pending}>
          Connect
        </Button>
        <p role="alert" className="text-small text-danger empty:hidden">
          {error}
        </p>
      </div>
    </form>
  )
}

/**
 * A new app password for an IMAP mailbox that needs one (`POST mailboxes/{id}/reconnect/imap`): the same host and
 * username. Like connecting, the field is emptied as soon as it is sent.
 */
export function IMAPReconnect({
  mailbox,
  outlook,
  onConnected,
}: {
  mailbox: api.Mailbox
  outlook: boolean
  onConnected: (mailbox: api.Mailbox) => void
}) {
  const { failed } = useSession()
  const id = useId()
  const [password, setPassword] = useState('')
  const [error, setError] = useState<string | null>(null)
  const [pending, setPending] = useState(false)
  const passwordRef = useRef<HTMLInputElement>(null)
  useForgetOnHide(useCallback(() => setPassword(''), []))

  async function reconnect(event: FormEvent) {
    event.preventDefault()
    if (pending) return
    const secret = password.trim()
    if (!printable(secret, maxAppPassword)) {
      setError(passwordWords)
      passwordRef.current?.focus()
      return
    }
    setPassword('')
    setError(null)
    setPending(true)
    try {
      onConnected(await api.reconnectIMAP(mailbox.id, { app_password: secret }))
    } catch (failure) {
      const code = failed(failure)
      if (code) {
        setError(`Nothing changed. ${connectFailed(code, outlook)}`)
        passwordRef.current?.focus()
      }
    } finally {
      setPending(false)
    }
  }

  return (
    <form noValidate onSubmit={reconnect} className="flex max-w-md flex-col gap-4">
      <AppPassword
        id={`${id}-password`}
        value={password}
        onChange={setPassword}
        error={error}
        inputRef={passwordRef}
      />
      <div>
        <Button type="submit" aria-disabled={pending}>
          Connect again
        </Button>
      </div>
    </form>
  )
}
