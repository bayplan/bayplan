import { Tag as TagIcon } from 'lucide-react'
import type { Tag } from '../api/tags'
import { cn } from '../lib/cn'

/**
 * A row of Bayplan tags. Neutral pills (the palette has no per-tag colors on
 * purpose: color is kept for status). With onSelect, clicking a tag filters
 * by it.
 */
export function TagChips({
  tags,
  onSelect,
  className,
  max,
  inheritedFrom,
}: {
  tags: Tag[] | undefined
  onSelect?: (selector: string) => void
  className?: string
  /** Show at most this many and a "+N". */
  max?: number
  /** Tags of another object (a pod's workload): drawn dashed, with this as tooltip. */
  inheritedFrom?: string
}) {
  if (!tags || tags.length === 0) return null
  const shown = max && tags.length > max ? tags.slice(0, max) : tags
  const rest = tags.length - shown.length
  return (
    <span className={cn('inline-flex flex-wrap items-center gap-1', className)}>
      {shown.map((t) => {
        const text = (t.value ? `${t.key}=${t.value}` : t.key) + (inheritedFrom ? ` · ${inheritedFrom}` : '')
        const body = (
          <>
            <TagIcon aria-hidden="true" className="h-3 w-3 text-fg-subtle" />
            <span>
              <span className="text-fg-muted">{t.key}</span>
              {t.value && <span className="font-medium text-fg">={t.value}</span>}
            </span>
          </>
        )
        const cls = cn(
          'inline-flex items-center gap-0.5 rounded-full border border-border px-1.5 py-0 text-[11px] leading-5',
          inheritedFrom ? 'border-dashed opacity-80' : 'bg-neutral-soft',
        )
        return onSelect ? (
          <button
            key={t.key}
            type="button"
            title={text}
            onClick={(e) => {
              e.preventDefault()
              e.stopPropagation()
              onSelect(t.value ? `${t.key}=${t.value}` : t.key)
            }}
            className={cn(cls, 'hover:border-primary')}
          >
            {body}
          </button>
        ) : (
          <span key={t.key} title={text} className={cls}>
            {body}
          </span>
        )
      })}
      {rest > 0 && <span className="text-[11px] text-fg-muted">+{rest}</span>}
    </span>
  )
}
