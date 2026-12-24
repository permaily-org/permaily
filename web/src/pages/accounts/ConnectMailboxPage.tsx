import { type FormEvent, useId, useRef, useState } from 'react'
import { useNavigate } from 'react-router'
import { Button, Headline } from '../../components/ui/index.ts'
import * as api from '../../lib/api.ts'
import { kindNames } from '../../lib/providers.ts'
import { useSession } from '../../lib/session.tsx'
import { Field } from '../auth/Field.tsx'
import { messageFor } from '../auth/messages.ts'
import { IMAPConnect, ProviderStart } from '../mailboxes/ConnectForms.tsx'
import { Choice, labelFits, useMailboxProviders } from '../mailboxes/shared.tsx'
import { imapBrands, offeredKinds } from '../mailboxes/words.ts'
import { FlowFrame } from './MailboxLayout.tsx'

type How = 'forwarding' | api.ProviderKind

/**
 * Connecting a mailbox. While the server offers no provider (dormant, not ready, or not answering), exactly the
 * forwarding flow: a label, then the server makes the mailbox and its address, and the forwarding set-up opens.
 * Once it offers Gmail and IMAP, together (ADR 0042, "Screens"), it asks first how: forwarding, Gmail, Outlook when
 * the server offers it, or another provider over IMAP.
 */
export function ConnectMailboxPage() {
  const providers = useMailboxProviders()
  const offered = offeredKinds(providers)
  const [how, setHow] = useState<How>('forwarding')
  const name = useId()

  if (!providers || offered.length === 0) {
    return (
      <FlowFrame>
        <div className="max-w-xl">
          <Headline className="mt-10">Connect a mailbox</Headline>
          <p className="mt-3 text-lead text-ink-2">
            Permaily makes an address of your own. You forward your Gmail to it, and read the mail
            here.
          </p>
          <ForwardingForm />
          <p className="mt-10 border-t border-rule pt-4 text-small text-ink-2">
            Connecting with a Google account is coming later.
          </p>
        </div>
      </FlowFrame>
    )
  }

  const chosen: How = how === 'forwarding' || offered.includes(how) ? how : 'forwarding'
  return (
    <FlowFrame>
      <div className="max-w-xl">
        <Headline className="mt-10">Connect a mailbox</Headline>
        <p className="mt-3 text-lead text-ink-2">
          Choose how Permaily gets your mail. Either way it only reads it.
        </p>
        <fieldset className="mt-8 flex flex-col gap-2.5">
          <legend className="mb-2 text-small text-ink-2">How Permaily gets your mail</legend>
          <Choice
            name={name}
            checked={chosen === 'forwarding'}
            onChange={() => setHow('forwarding')}
            title="Forward mail to Permaily"
          >
            Permaily makes an address of your own, and you forward your Gmail to it.
          </Choice>
          {offered.map((kind) => (
            <Choice
              key={kind}
              name={name}
              checked={chosen === kind}
              onChange={() => setHow(kind)}
              title={
                kind === 'imap' ? 'Connect another provider (IMAP)' : `Connect ${kindNames[kind]}`
              }
            >
              {kind === 'imap'
                ? `${imapBrands(providers.imap)}, with an app password you make for Permaily.`
                : `Permaily reads your ${kindNames[kind]} with the permission you give it at ${kind === 'gmail' ? 'Google' : 'Microsoft'}.`}
            </Choice>
          ))}
        </fieldset>
        <div className="mt-8">
          {chosen === 'forwarding' ? (
            <ForwardingForm />
          ) : chosen === 'imap' ? (
            <IMAPConnect providers={providers} />
          ) : (
            <ProviderStart key={chosen} kind={chosen} providers={providers} />
          )}
        </div>
      </div>
    </FlowFrame>
  )
}

/** Forwarding: a label, then the mailbox and its address, and its set-up. */
function ForwardingForm() {
  const { failed } = useSession()
  const navigate = useNavigate()
  const [label, setLabel] = useState('')
  const [error, setError] = useState<string | null>(null)
  const [pending, setPending] = useState(false)
  const fieldRef = useRef<HTMLInputElement>(null)

  async function make(event: FormEvent) {
    event.preventDefault()
    if (pending) return
    const typed = label.trim()
    if (!labelFits(typed)) {
      setError(messageFor('invalid_label'))
      fieldRef.current?.focus()
      return
    }
    setError(null)
    setPending(true)
    try {
      const made = await api.createMailbox(typed)
      navigate(`/accounts/${encodeURIComponent(made.id)}/forwarding`)
    } catch (failure) {
      setPending(false)
      const code = failed(failure)
      if (code === 'invalid_label') {
        setError(messageFor(code))
        fieldRef.current?.focus()
      } else if (code) {
        setError(`No mailbox was made. ${messageFor(code)}`)
      }
    }
  }

  return (
    <form noValidate onSubmit={make} className="mt-8 flex flex-col gap-5">
      <Field
        id="mailbox-label"
        label="Label (optional)"
        hint="Only you see it, such as Personal or Work."
        autoComplete="off"
        inputRef={fieldRef}
        value={label}
        onChange={(event) => setLabel(event.target.value)}
        error={error}
      />
      <div>
        <Button type="submit" aria-disabled={pending}>
          Make the address
        </Button>
      </div>
    </form>
  )
}
