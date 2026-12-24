import { Check, ChevronDown, Search, X } from 'lucide-react'
import { type ComponentProps, type InputHTMLAttributes, type ReactNode, useId } from 'react'
import { cx, focusRing } from '../../lib/styles.ts'

/**
 * Segmented choice between views, such as Whole inbox and Only shared. Each segment is a native radio, hidden
 * inside its label, so the arrow keys move between them as in any radio group.
 */
export function ViewSwitch<T extends string>({
  options,
  value,
  onChange,
  label,
  size = 'md',
}: {
  options: Array<{ value: T; label: ReactNode }>
  value: T
  onChange: (value: T) => void
  label: string
  /** sm fits beside a section heading. */
  size?: 'md' | 'sm'
}) {
  const name = useId()
  return (
    <div role="radiogroup" aria-label={label} className="inline-flex">
      {options.map((option, i) => {
        const selected = option.value === value
        return (
          <label
            key={option.value}
            className={cx(
              'border border-ink font-medium',
              size === 'sm' ? 'px-2 py-px text-mono' : 'px-2.75 py-1.25 text-small',
              i > 0 && '-ml-px',
              selected ? 'bg-ink text-paper' : 'text-ink hover:bg-sunken',
              'has-focus-visible:outline-2 has-focus-visible:outline-offset-2 has-focus-visible:outline-ink',
            )}
          >
            <input
              type="radio"
              name={name}
              value={option.value}
              checked={selected}
              onChange={() => onChange(option.value)}
              className="sr-only"
            />
            {option.label}
          </label>
        )
      })}
    </div>
  )
}

/** Looks like a dropdown trigger. Wire it to a menu when the page needs one. */
export function FilterButton({ children, onClick }: { children: ReactNode; onClick?: () => void }) {
  return (
    <button
      type="button"
      onClick={onClick}
      className={cx(
        'inline-flex items-center gap-1.5 rounded-sm border border-rule px-2.5 py-1.25 text-small hover:border-ink',
        focusRing,
      )}
    >
      {children}
      <ChevronDown aria-hidden size={14} className="text-ink-2" />
    </button>
  )
}

export function SearchField({
  label,
  className,
  ...props
}: InputHTMLAttributes<HTMLInputElement> & { label: string }) {
  return (
    <label
      className={cx(
        'flex items-center gap-2 rounded-sm border border-ink px-2.5 py-1.25 focus-within:outline-2 focus-within:outline-offset-2 focus-within:outline-ink',
        className,
      )}
    >
      <Search aria-hidden size={14} className="shrink-0 text-ink-2" />
      <span className="sr-only">{label}</span>
      <input
        type="search"
        {...props}
        className="min-w-0 flex-1 bg-transparent text-small outline-none placeholder:text-ink-3"
      />
    </label>
  )
}

export function Checkbox({
  label,
  className,
  top,
  ...props
}: ComponentProps<'input'> & {
  label: ReactNode
  /** The box sits by the first line of a label that may wrap, instead of its middle. */
  top?: boolean
}) {
  return (
    <label className={cx('inline-flex gap-2.5', top ? 'items-start' : 'items-center', className)}>
      <span className={cx('relative inline-flex size-4.5 shrink-0', top && 'mt-0.5')}>
        <input
          type="checkbox"
          {...props}
          className={cx(
            'peer size-4.5 appearance-none rounded-sm border border-ink bg-transparent checked:bg-ink',
            focusRing,
          )}
        />
        <Check
          aria-hidden
          size={14}
          strokeWidth={2.5}
          className="pointer-events-none absolute top-0.5 left-0.5 hidden text-paper peer-checked:block"
        />
      </span>
      <span className="min-w-0 flex-1">{label}</span>
    </label>
  )
}

export function Switch({
  checked,
  onChange,
  label,
}: {
  checked: boolean
  onChange: (checked: boolean) => void
  label: string
}) {
  return (
    <button
      type="button"
      role="switch"
      aria-checked={checked}
      aria-label={label}
      onClick={() => onChange(!checked)}
      className={cx(
        'relative inline-flex h-4.5 w-8.5 shrink-0 items-center rounded-sm border border-ink',
        checked ? 'bg-ink' : 'bg-paper',
        focusRing,
      )}
    >
      <span
        className={cx(
          'absolute size-3 rounded-xs transition-left',
          checked ? 'left-4.5 bg-paper' : 'left-0.5 bg-ink-3',
        )}
      />
    </button>
  )
}

export type StepState = 'done' | 'current' | 'next' | 'failed'

export function StepMarker({ state, number }: { state: StepState; number: number }) {
  const label = { done: 'Done', current: 'Current step', next: 'Not started', failed: 'Failed' }[
    state
  ]
  return (
    <span
      role="img"
      aria-label={`Step ${number}: ${label}`}
      className={cx(
        'inline-flex size-7 shrink-0 items-center justify-center font-mono text-mono font-medium',
        state === 'done' && 'border border-ok text-ok',
        state === 'current' && 'border-2 border-ink text-ink',
        state === 'next' && 'border border-rule text-ink-3',
        state === 'failed' && 'border border-danger text-danger',
      )}
    >
      {state === 'done' ? <Check size={16} /> : state === 'failed' ? <X size={16} /> : number}
    </span>
  )
}
