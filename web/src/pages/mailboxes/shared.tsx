import { type ReactNode, useEffect, useId, useState } from 'react'
import * as api from '../../lib/api.ts'
import { useSession } from '../../lib/session.tsx'
import { cx, focusRing } from '../../lib/styles.ts'
import { maxLabel } from '../accounts/AccountsPage.tsx'
import { historyWords } from './words.ts'

/**
 * What adding a mailbox offers, asked once when `asking`: null until the server answers, and nothing offered when it
 * does not (`api.mailboxProviders`). Nothing of a screen waits for it.
 */
export function useMailboxProviders(asking = true): api.MailboxProviders | null {
  const { failed } = useSession()
  const [providers, setProviders] = useState<api.MailboxProviders | null>(null)
  useEffect(() => {
    if (!asking) return
    let live = true
    api.mailboxProviders().then(
      (answer) => live && setProviders(answer),
      (error) => {
        if (live) failed(error)
      },
    )
    return () => {
      live = false
    }
  }, [asking, failed])
  return providers
}

/** Whether a label can be sent: one line of at most 64 characters, or empty. */
export function labelFits(label: string): boolean {
  return [...label].length <= maxLabel && !/[\p{Cc}\p{Zl}\p{Zp}]/u.test(label)
}

/**
 * A choice among a few, each a native radio inside its label, so the arrow keys move between them and the whole card
 * takes a click. The radio is named by its title and described by the line under it.
 */
export function Choice({
  name,
  checked,
  onChange,
  title,
  children,
}: {
  name: string
  checked: boolean
  onChange: () => void
  title: ReactNode
  children?: ReactNode
}) {
  const id = useId()
  return (
    <label
      className={cx(
        'flex cursor-pointer items-start gap-3 rounded-sm border px-4 py-3',
        checked ? 'border-ink' : 'border-rule hover:border-ink-2',
      )}
    >
      <input
        type="radio"
        name={name}
        checked={checked}
        onChange={onChange}
        aria-labelledby={`${id}-title`}
        aria-describedby={children ? `${id}-text` : undefined}
        className={cx('mt-1 size-4 shrink-0 accent-ink', focusRing)}
      />
      <span className="flex min-w-0 flex-1 flex-col gap-0.5">
        <span id={`${id}-title`} className="text-body font-medium">
          {title}
        </span>
        {children && (
          <span id={`${id}-text`} className="text-small text-ink-2">
            {children}
          </span>
        )}
      </span>
    </label>
  )
}

/** How far back a new mailbox copies mail: the choices that fit the retention, one of them chosen. */
export function HistoryChoice({
  days,
  value,
  onChange,
}: {
  days: number[]
  value: number
  onChange: (days: number) => void
}) {
  const name = useId()
  return (
    <fieldset className="flex flex-col gap-2" aria-describedby={`${name}-margin`}>
      <legend className="mb-1.5 text-small text-ink-2">Copy older mail</legend>
      <p id={`${name}-margin`} className="text-small text-ink-2">
        Each choice may include mail dated up to 10 minutes earlier to allow for clock differences.
      </p>
      {days.map((d) => (
        <label key={d} className="inline-flex items-start gap-2.5 text-body">
          <input
            type="radio"
            name={name}
            checked={value === d}
            onChange={() => onChange(d)}
            className={cx('mt-1 size-4 shrink-0 accent-ink', focusRing)}
          />
          <span>{historyWords(d)}</span>
        </label>
      ))}
    </fieldset>
  )
}

/** A short list of facts, each a sentence, under a heading of its own. */
export function FactList({ title, facts }: { title: string; facts: string[] }) {
  const id = useId()
  return (
    <section aria-labelledby={id} className="border-t border-rule pt-4">
      <h2 id={id} className="text-title font-medium">
        {title}
      </h2>
      <ul className="mt-2 flex list-disc flex-col gap-1.5 pl-5 text-body text-ink-2">
        {facts.map((fact) => (
          <li key={fact}>{fact}</li>
        ))}
      </ul>
    </section>
  )
}
