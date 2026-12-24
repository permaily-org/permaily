import { Button, Dialog } from '../../components/ui/index.ts'
import type * as api from '../../lib/api.ts'
import { cx } from '../../lib/styles.ts'
import { providerDisconnectWords, providerKind } from '../mailboxes/words.ts'

/**
 * What disconnecting does, in words that say what the server does and nothing stronger (ADR 0026, "What
 * disconnecting does to the key"; docs/web.md, "Disconnecting").
 */
export const disconnectWords = [
  'Its address stops accepting mail now, and nobody can open its mail in Permaily any more.',
  "Permaily deletes the messages it holds, usually within minutes. Mail that was arriving at that moment can't be opened and expires on its own.",
  'Gmail keeps its own copy of your mail, and so does anything you downloaded.',
  "Permaily's code never opens this mailbox's key again, but the key isn't destroyed: a copy of Permaily's storage saved before now could still be opened by someone who also got Permaily's root secret, which only Permaily's published servers hold. A record that a mailbox with this number existed, with times and fingerprints and no content, stays in a locked log for ten years.",
  'Turn forwarding to it off in Gmail, or Gmail will tell you forwarding fails.',
]

/**
 * Asks before a mailbox is disconnected. Both actions have the same weight, and the question takes focus, so
 * Enter disconnects nothing unread. A mailbox read from a provider has its own words (ADR 0042, "Disconnecting"):
 * `host` names an IMAP mailbox's provider when the screen knows it.
 */
export function DisconnectDialog({
  mailbox,
  host = null,
  pending,
  error,
  onCancel,
  onConfirm,
}: {
  mailbox: api.Mailbox | null
  host?: api.IMAPProvider | null
  pending: boolean
  error: string | null
  onCancel: () => void
  onConfirm: (mailbox: api.Mailbox) => void
}) {
  return (
    <Dialog
      open={mailbox !== null}
      dismissable={!pending}
      onClose={onCancel}
      labelledBy="disconnect-title"
    >
      {mailbox && (
        <Asking
          mailbox={mailbox}
          host={host}
          pending={pending}
          error={error}
          onCancel={onCancel}
          onConfirm={onConfirm}
        />
      )}
    </Dialog>
  )
}

function Asking({
  mailbox,
  host,
  pending,
  error,
  onCancel,
  onConfirm,
}: {
  mailbox: api.Mailbox
  host: api.IMAPProvider | null
  pending: boolean
  error: string | null
  onCancel: () => void
  onConfirm: (mailbox: api.Mailbox) => void
}) {
  const kind = providerKind(mailbox)
  const words = kind ? providerDisconnectWords(kind, host) : disconnectWords
  const address = kind ? (mailbox.sync?.display ?? '') : mailbox.address
  return (
    <>
      <h2
        id="disconnect-title"
        tabIndex={-1}
        data-dialog-focus
        className="text-heading font-medium outline-none"
      >
        Disconnect this mailbox?
      </h2>
      {(mailbox.label || address) && (
        <p className="mt-2 text-small">
          {mailbox.label && <span className="font-medium">{mailbox.label} </span>}
          <bdi className="font-mono wrap-anywhere text-ink-2">{address}</bdi>
        </p>
      )}
      <div className="mt-5 flex flex-col gap-3 text-body">
        {words.map((said, i) => (
          <p key={said} className={cx(i > 0 && 'text-ink-2')}>
            {said}
          </p>
        ))}
      </div>
      <p role="alert" className="mt-4 text-small text-danger empty:hidden">
        {error}
      </p>
      <div className="mt-6 flex flex-wrap gap-3">
        {/* Never `disabled`: focus comes back here after confirming it's you (web/AGENTS.md). */}
        <Button
          variant="secondary"
          aria-disabled={pending}
          onClick={() => !pending && onConfirm(mailbox)}
        >
          {kind ? "Disconnect and delete Permaily's copy" : 'Disconnect and delete mail'}
        </Button>
        <Button variant="secondary" disabled={pending} onClick={onCancel}>
          Keep it
        </Button>
      </div>
    </>
  )
}
