import { useCallback, useEffect, useRef, useState } from 'react'
import { Navigate, useParams } from 'react-router'
import { useConfirmed } from '../../components/Confirm.tsx'
import { Button, ButtonLink, TextAction, TextLink } from '../../components/ui/index.ts'
import * as api from '../../lib/api.ts'
import { isCancelled } from '../../lib/cancelled.ts'
import { useSession } from '../../lib/session.tsx'
import { cx, pagePadding } from '../../lib/styles.ts'
import { Fact, Retention } from '../accounts/AccountsPage.tsx'
import { DisconnectDialog } from '../accounts/DisconnectDialog.tsx'
import { formatWhen, LoadState, mailboxName, Support } from '../accounts/shared.tsx'
import { canChange, useStanding } from '../accounts/standing.ts'
import { messageFor } from '../auth/messages.ts'
import { formatDay } from '../settings/signin/shared.ts'
import { AppPasswordsPage, IMAPReconnect, useTrip } from './ConnectForms.tsx'
import { FactList, useMailboxProviders } from './shared.tsx'
import {
  disconnectedWords,
  historyWords,
  imapHostOf,
  importFacts,
  kindWords,
  offeredKinds,
  outlookAccessWords,
  outlookOffered,
  providerDisconnectProof,
  providerKind,
  providerStateWords,
  readingFacts,
  reauthWords,
  stateTone,
} from './words.ts'

/**
 * A mailbox read from a provider (ADR 0042, "Screens"): its kind and the account's address the provider gave, its
 * state and its sentence, what the import copied and did not, Connect again when it needs it (a trip for Gmail and
 * Outlook, a new app password for IMAP), and Disconnect. Where the trip lands, through `/mailboxes/<id>`. A forwarding
 * mailbox has its set-up instead.
 */
export function MailboxPage() {
  const { mailboxId = '' } = useParams()
  return <ProviderMailbox key={mailboxId} mailboxId={mailboxId} />
}

function ProviderMailbox({ mailboxId }: { mailboxId: string }) {
  const { failed } = useSession()
  const standing = useStanding()
  const confirmed = useConfirmed()
  const providers = useMailboxProviders()
  const [mailbox, setMailbox] = useState<api.Mailbox | null>(null)
  const [failure, setFailure] = useState<{ code: api.ApiErrorCode; text: string } | null>(null)
  const [asking, setAsking] = useState(false)
  const [pending, setPending] = useState(false)
  const [dialogError, setDialogError] = useState<string | null>(null)
  const [gone, setGone] = useState<string | null>(null)
  const [said, setSaid] = useState('')
  const headingRef = useRef<HTMLHeadingElement>(null)
  const now = Date.now()

  const load = useCallback(async () => {
    setFailure(null)
    try {
      setMailbox(await api.mailbox(mailboxId))
    } catch (error) {
      const code = failed(error)
      if (code) setFailure({ code, text: messageFor(code) })
    }
  }, [failed, mailboxId])

  useEffect(() => {
    void load()
  }, [load])

  const kind = mailbox ? providerKind(mailbox) : null
  const host = mailbox ? imapHostOf(mailbox, providers?.imap) : null
  const outlook = outlookOffered(providers)
  const trip = useTrip(outlook)

  async function disconnect(target: api.Mailbox) {
    if (pending || !kind) return
    setPending(true)
    setDialogError(null)
    try {
      await confirmed(() => api.disconnectMailbox(target.id), providerDisconnectProof)
      setAsking(false)
      setGone(`Mailbox disconnected. Its mail is being deleted. ${disconnectedWords(kind, host)}`)
      // The page's actions are gone: the heading takes focus, and the words under it say why.
      headingRef.current?.focus()
    } catch (error) {
      if (isCancelled(error)) return
      const code = failed(error)
      if (code) {
        setDialogError(`The mailbox wasn't disconnected. ${messageFor(code)}`)
      }
    } finally {
      setPending(false)
    }
  }

  if (mailbox && !kind && mailbox.state !== 'unreadable') {
    return <Navigate to={`/accounts/${encodeURIComponent(mailbox.id)}/forwarding`} replace />
  }

  const back = (
    <TextLink to="/accounts" size="sm">
      Back to accounts
    </TextLink>
  )
  const heading = (
    <h1
      ref={headingRef}
      tabIndex={-1}
      className="mt-6 text-display-s font-medium outline-none wrap-anywhere md:text-display"
    >
      {mailbox ? mailboxName(mailbox) : failure?.code === 'not_found' ? 'Mailbox' : 'A mailbox'}
    </h1>
  )

  if (!mailbox || !kind) {
    return (
      <div className={pagePadding}>
        {back}
        {heading}
        <div className="mt-6 max-w-3xl border-t border-rule-strong">
          {failure?.code === 'not_found' ? (
            <p className="py-5 text-body text-ink-2">That mailbox isn't there any more.</p>
          ) : mailbox ? (
            <p className="py-5 text-body text-ink-2">
              This mailbox can't be read: its mail can't be opened. Disconnect it in{' '}
              <TextLink to="/accounts">Accounts</TextLink>, and write to <Support />.
            </p>
          ) : (
            <LoadState failure={failure?.text ?? null} what="The mailbox" onRetry={load} />
          )}
        </div>
      </div>
    )
  }

  const changing = canChange(standing)
  const tone = stateTone(mailbox)
  const sync = mailbox.sync
  const offered = offeredKinds(providers).includes(kind)
  const reconnecting = mailbox.state === 'needs_reauth' && changing && offered
  const facts = importFacts(mailbox, host)

  if (gone) {
    return (
      <div className={pagePadding}>
        {back}
        {heading}
        <p role="status" className="mt-4 max-w-3xl text-body font-medium">
          {gone}
        </p>
      </div>
    )
  }

  return (
    <div className={pagePadding}>
      {back}
      {heading}
      <p className="mt-1.5 flex flex-wrap items-baseline gap-x-3 gap-y-1 text-small">
        <span className="text-ink-2">{kindWords(mailbox, host)}</span>
        {/* Without a label the heading is the address already. */}
        {sync?.display && mailbox.label && (
          <bdi className="font-mono wrap-anywhere">{sync.display}</bdi>
        )}
      </p>

      <div className="mt-6 grid max-w-5xl gap-x-10 gap-y-8 lg:grid-cols-mailbox">
        <div className="flex min-w-0 flex-col gap-6">
          <section
            aria-label="State"
            className={cx(
              'rounded-sm px-3 py-3',
              tone === 'ok' && 'border border-rule',
              tone === 'attention' && 'bg-attention-bg text-attention',
              tone === 'danger' && 'bg-danger-bg text-danger',
            )}
          >
            <p className={cx('font-medium', tone === 'ok' && 'text-ok')}>
              {providerStateWords(mailbox, now, host)}
            </p>
            {sync?.deletions_deferred && (
              <p className="mt-1 text-small">
                Permaily will check your mailbox again before removing copies it held back. You can
                delete them now in your Permaily inbox.
              </p>
            )}
            {mailbox.state === 'needs_reauth' && (
              <p className="mt-1 text-small">
                {reauthWords(mailbox, host, providers?.gmail_weekly === true)} What it copied stays.
              </p>
            )}
            {mailbox.state === 'provider_off' && (
              <p className="mt-1 text-small">
                Permaily isn't reading it now. What it copied stays, and you can still read it.
              </p>
            )}
            {mailbox.state === 'paused' && (
              <p className="mt-1 text-small">
                Permaily isn't reading it until it resumes it. What it holds stays. Write to{' '}
                <Support /> to ask why.
              </p>
            )}
          </section>

          {reconnecting && (
            <section aria-labelledby="reconnect" className="flex flex-col gap-3">
              <h2 id="reconnect" className="text-title font-medium">
                Connect it again
              </h2>
              {kind === 'imap' ? (
                <>
                  <p className="text-body text-ink-2">
                    Make a new app password for Permaily at {host ? host.brand : 'your provider'},
                    then enter it here. The username stays the same.
                  </p>
                  {host && <AppPasswordsPage host={host} />}
                  <IMAPReconnect
                    mailbox={mailbox}
                    outlook={outlook}
                    onConnected={(again) => {
                      setMailbox(again)
                      setSaid('Connected again. Permaily reads it again from where it stopped.')
                    }}
                  />
                </>
              ) : (
                <div className="flex flex-col items-start gap-2">
                  <p className="text-body text-ink-2">
                    Sign in to the same {kind === 'gmail' ? 'Google' : 'Microsoft'} account, and
                    allow Permaily to read your mail again.
                  </p>
                  <Button
                    aria-disabled={trip.pending}
                    onClick={() =>
                      void trip.go(
                        { provider: kind, history_days: 0, label: '', mailbox: mailbox.id },
                        'Nothing changed.',
                      )
                    }
                  >
                    Connect again
                  </Button>
                  <p role="alert" className="text-small text-danger empty:hidden">
                    {trip.error}
                  </p>
                </div>
              )}
            </section>
          )}

          <div className="flex flex-wrap items-center gap-x-5 gap-y-3">
            <ButtonLink to={`/inbox/${encodeURIComponent(mailbox.id)}`} variant="secondary">
              Open inbox
            </ButtonLink>
            <TextAction
              tone="danger"
              onClick={() => {
                setDialogError(null)
                setAsking(true)
              }}
            >
              Disconnect<span className="sr-only"> {mailboxName(mailbox)}</span>
            </TextAction>
          </div>
          {kind === 'outlook' && <p className="text-small text-ink-2">{outlookAccessWords}</p>}
          <p role="status" className="text-body font-medium empty:hidden">
            {said}
          </p>

          <FactList
            title="What Permaily does with it"
            facts={readingFacts(kind, mailbox.retention_days)}
          />
        </div>

        <dl className="min-w-0 text-small">
          {host && (
            <Fact label="Reads">
              <span className="font-mono wrap-anywhere">{host.host}</span>, over IMAP
            </Fact>
          )}
          {sync && <Fact label="Connected">{formatWhen(sync.connected_at)}</Fact>}
          {sync && <Fact label="Older mail">{historyWords(sync.history_days)}</Fact>}
          {facts.length > 0 && (
            <Fact label="History">
              <ul className="flex flex-col gap-1.5">
                {facts.map((fact) => (
                  <li key={fact}>{fact}</li>
                ))}
              </ul>
            </Fact>
          )}
          <Fact label="Keeps mail">
            {changing ? (
              <Retention
                mailbox={mailbox}
                onChanged={(changed) => {
                  setMailbox(changed)
                  setSaid('')
                }}
              />
            ) : (
              `${mailbox.retention_days} days`
            )}
          </Fact>
          <Fact label="Added">{formatDay(mailbox.created_at)}</Fact>
        </dl>
      </div>

      <DisconnectDialog
        mailbox={asking ? mailbox : null}
        host={host}
        pending={pending}
        error={dialogError}
        onCancel={() => setAsking(false)}
        onConfirm={disconnect}
      />
    </div>
  )
}
