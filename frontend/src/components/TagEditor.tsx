import { useId, useState, type FormEvent, type KeyboardEvent } from 'react'
import { useTranslation } from 'react-i18next'
import { useMutation, useQuery } from '@tanstack/react-query'
import { X } from 'lucide-react'
import { listTagKeys, type Tag } from '../api/tags'
import { parseTag, tagText } from '../lib/tags'
import { apiErrorText, httpStatus } from '../lib/errors'
import { Alert, Button, Field, Input, Modal } from './ui'

const MAX_TAGS = 20

/**
 * Edits the tags of a cluster or an object. Adding a key that is already
 * there replaces its value (one value per key, like Kubernetes labels).
 */
export function TagEditor({
  title,
  initial,
  save,
  onClose,
  onSaved,
}: {
  title: string
  initial: Tag[]
  /** before is the set the editor opened with, for the server's conflict check. */
  save: (tags: Tag[], before: Tag[]) => Promise<unknown>
  onClose: () => void
  onSaved: () => void
}) {
  const { t } = useTranslation()
  const formId = useId()
  const listId = useId()
  const [list, setList] = useState<Tag[]>(initial)
  // What the editor opened with, kept fixed: the page refreshes `initial` while
  // the editor is open, and the conflict check must compare with this.
  const [original] = useState<Tag[]>(initial)
  const [draft, setDraft] = useState('')
  const [error, setError] = useState<string | null>(null)
  const keys = useQuery({ queryKey: ['tagKeys'], queryFn: listTagKeys, staleTime: 60_000 })
  const suggestions = Object.entries(keys.data ?? {}).flatMap(([k, values]) => [k, ...values.map((v) => `${k}=${v}`)])

  const mutation = useMutation({
    mutationFn: (tags: Tag[]) => save(tags, original),
    onSuccess: () => {
      onSaved()
      onClose()
    },
    onError: (err) => {
      setError(apiErrorText(err, t('tags.saveError')))
      // 409: someone changed them meanwhile. Refresh the page's copy so that
      // reopening the editor starts from the current tags, as the message says.
      if (httpStatus(err) === 409) onSaved()
    },
  })

  // Adds the draft; false if it is not a valid tag.
  function add(): boolean {
    if (!draft.trim()) return true
    const tag = parseTag(draft)
    if (!tag) {
      setError(t('tags.invalid'))
      return false
    }
    const next = [...list.filter((x) => x.key !== tag.key), tag]
    if (next.length > MAX_TAGS) {
      setError(t('tags.tooMany', { max: MAX_TAGS }))
      return false
    }
    setList(next)
    setDraft('')
    setError(null)
    return true
  }

  function onKeyDown(e: KeyboardEvent<HTMLInputElement>) {
    if (e.key === 'Enter' || e.key === ',') {
      e.preventDefault()
      add()
    }
  }

  function submit(e: FormEvent) {
    e.preventDefault()
    // What is typed but not added yet is saved too: losing it would surprise.
    if (!add()) return
    const tag = draft.trim() ? parseTag(draft) : null
    const final = tag ? [...list.filter((x) => x.key !== tag.key), tag] : list
    mutation.mutate(final)
  }

  return (
    <Modal
      onClose={onClose}
      size="sm"
      variant="center"
      title={title}
      description={t('tags.editorHelp')}
      footer={
        <>
          <Button variant="secondary" onClick={onClose} disabled={mutation.isPending}>
            {t('clusterAdmin.cancel')}
          </Button>
          <Button type="submit" form={formId} variant="primary" disabled={mutation.isPending}>
            {t('tags.save')}
          </Button>
        </>
      }
    >
      <form id={formId} onSubmit={submit} className="space-y-4">
        <div className="flex min-h-8 flex-wrap gap-1.5">
          {list.length === 0 && <span className="text-sm text-fg-muted">{t('tags.none')}</span>}
          {list.map((tag) => (
            <span key={tag.key} className="inline-flex items-center gap-1 rounded-full border border-border bg-neutral-soft py-0.5 pr-1 pl-2 font-mono text-xs">
              {tagText(tag)}
              <button
                type="button"
                aria-label={t('tags.remove', { tag: tagText(tag) })}
                onClick={() => setList(list.filter((x) => x.key !== tag.key))}
                className="rounded-full p-0.5 text-fg-muted hover:text-fg"
              >
                <X className="h-3 w-3" aria-hidden="true" />
              </button>
            </span>
          ))}
        </div>
        <Field label={t('tags.add')} hint={t('tags.addHint')}>
          <Input
            mono
            value={draft}
            list={listId}
            autoFocus
            placeholder="env=prod"
            onChange={(e) => {
              setDraft(e.target.value)
              setError(null)
            }}
            onKeyDown={onKeyDown}
          />
        </Field>
        <datalist id={listId}>
          {suggestions.map((s) => (
            <option key={s} value={s} />
          ))}
        </datalist>
        {error && <Alert tone="danger">{error}</Alert>}
      </form>
    </Modal>
  )
}
