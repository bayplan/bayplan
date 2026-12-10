import { useId } from 'react'
import { useTranslation } from 'react-i18next'
import { useQuery } from '@tanstack/react-query'
import { Tag as TagIcon, X } from 'lucide-react'
import { listTagKeys } from '../api/tags'
import { selectorInvalid } from '../lib/tags'
import { Input } from './ui'

/**
 * Tag selector input of the lists ("env=prod,critical"), with the tags in use
 * as suggestions. The filtering itself is done by each page (lib/tags.ts).
 */
export function TagFilterInput({ value, onChange }: { value: string; onChange: (value: string) => void }) {
  const { t } = useTranslation()
  const listId = useId()
  const keys = useQuery({ queryKey: ['tagKeys'], queryFn: listTagKeys, staleTime: 60_000 })
  const suggestions = Object.entries(keys.data ?? {}).flatMap(([k, values]) => (values.length ? values.map((v) => `${k}=${v}`) : [k]))
  // Suggest completing the last term of the selector, not replacing it all.
  const head = value.includes(',') ? value.slice(0, value.lastIndexOf(',') + 1) : ''
  return (
    <div className="relative w-full max-w-[14rem]">
      <TagIcon aria-hidden="true" className="pointer-events-none absolute top-1/2 left-2.5 h-4 w-4 -translate-y-1/2 text-fg-muted" />
      <Input
        type="text"
        value={value}
        list={listId}
        onChange={(e) => onChange(e.target.value)}
        placeholder={t('tags.filterPlaceholder')}
        aria-label={t('tags.filterLabel')}
        title={t('tags.filterHelp')}
        className="pr-7 pl-8 font-mono text-xs"
        invalid={selectorInvalid(value)}
      />
      <datalist id={listId}>
        {suggestions.map((s) => (
          <option key={s} value={head + s} />
        ))}
      </datalist>
      {value && (
        <button
          type="button"
          onClick={() => onChange('')}
          aria-label={t('common.clearSearch')}
          className="absolute top-1/2 right-2 -translate-y-1/2 text-fg-muted hover:text-fg"
        >
          <X className="h-3.5 w-3.5" aria-hidden="true" />
        </button>
      )}
    </div>
  )
}
