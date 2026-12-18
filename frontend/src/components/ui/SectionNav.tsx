import type { ReactNode } from 'react'
import { Link, useNavigate } from 'react-router-dom'
import { cn } from '../../lib/cn'
import { Select } from './Input'

export interface SectionNavItem<K extends string> {
  id: K
  label: string
  icon?: ReactNode
  /** Route of the section; without it, onSelect is called (sections kept in a query parameter). */
  to?: string
  /**
   * Dot after the label: green when set up, hollow when not, amber when it
   * needs attention. Undefined shows nothing.
   */
  status?: 'ok' | 'off' | 'warn'
  statusLabel?: string
}

export interface SectionNavGroup<K extends string> {
  /** Small heading above the group; omitted for an ungrouped list. */
  label?: string
  items: SectionNavItem<K>[]
}

interface SectionNavProps<K extends string> {
  groups: SectionNavGroup<K>[]
  active: K
  onSelect?: (id: K) => void
  /** Accessible name of the navigation (and the phone select). */
  label: string
  /** The section itself. */
  children: ReactNode
}

const DOT: Record<NonNullable<SectionNavItem<string>['status']>, string> = {
  ok: 'bg-success',
  off: 'border border-border-strong',
  warn: 'bg-warning',
}

/**
 * Page with a side menu of sections and one section shown at a time: the
 * layout of Settings and My account. On a phone the menu becomes a select,
 * since a side column would push the section below the fold.
 */
export function SectionNav<K extends string>({ groups, active, onSelect, label, children }: SectionNavProps<K>) {
  const navigate = useNavigate()
  const items = groups.flatMap((g) => g.items)
  const go = (id: K) => {
    const item = items.find((i) => i.id === id)
    if (item?.to) navigate(item.to)
    else onSelect?.(id)
  }

  return (
    <div className="flex flex-col gap-6 md:flex-row md:items-start">
      <div className="md:hidden">
        <PhoneSelect groups={groups} active={active} label={label} onSelect={go} />
      </div>
      <nav aria-label={label} className="hidden w-64 shrink-0 md:block">
        {groups.map((g, gi) => (
          // Groups are separated by a rule; headings look like the main
          // sidebar's (small caps, semibold, dark) so the two menus match.
          <div key={g.label ?? gi} className={cn(gi > 0 && 'mt-3 border-t border-border pt-3')}>
            {g.label && <p className="px-3 pt-1 pb-1.5 text-xs font-bold tracking-wider text-fg uppercase">{g.label}</p>}
            <ul className="space-y-0.5">
              {g.items.map((s) => {
                const content = (
                  <>
                    {s.icon && <span className="shrink-0 text-fg-muted [&_svg]:h-4 [&_svg]:w-4">{s.icon}</span>}
                    <span className="min-w-0 flex-1 truncate" title={s.label}>
                      {s.label}
                    </span>
                    {s.status && (
                      <>
                        <span className={cn('h-2 w-2 shrink-0 rounded-full', DOT[s.status])} title={s.statusLabel} />
                        {s.statusLabel && <span className="sr-only">{s.statusLabel}</span>}
                      </>
                    )}
                  </>
                )
                const cls = cn(
                  'flex w-full items-center gap-2.5 rounded-md px-3 py-2.5 text-left text-sm text-fg/80 hover:bg-surface-hover hover:text-fg md:py-1.5',
                  // Only colour and background mark the active item: a bolder
                  // weight made long labels wrap when selected.
                  active === s.id && 'bg-primary-soft text-fg',
                )
                return (
                  <li key={s.id}>
                    {s.to ? (
                      <Link to={s.to} aria-current={active === s.id ? 'page' : undefined} className={cls}>
                        {content}
                      </Link>
                    ) : (
                      <button type="button" onClick={() => onSelect?.(s.id)} aria-current={active === s.id ? 'page' : undefined} className={cls}>
                        {content}
                      </button>
                    )}
                  </li>
                )
              })}
            </ul>
          </div>
        ))}
      </nav>
      <div className="min-w-0 max-w-3xl flex-1">{children}</div>
    </div>
  )
}

function PhoneSelect<K extends string>({ groups, active, label, onSelect }: { groups: SectionNavGroup<K>[]; active: K; label: string; onSelect: (id: K) => void }) {
  return (
    <Select
      value={active}
      aria-label={label}
      onChange={(e) => onSelect(e.target.value as K)}
    >
      {groups.map((g, gi) =>
        g.label ? (
          <optgroup key={g.label} label={g.label}>
            {g.items.map((s) => (
              <option key={s.id} value={s.id}>
                {s.label}
                {s.statusLabel ? ` · ${s.statusLabel}` : ''}
              </option>
            ))}
          </optgroup>
        ) : (
          g.items.map((s) => (
            <option key={`${gi}-${s.id}`} value={s.id}>
              {s.label}
              {s.statusLabel ? ` · ${s.statusLabel}` : ''}
            </option>
          ))
        ),
      )}
    </Select>
  )
}
