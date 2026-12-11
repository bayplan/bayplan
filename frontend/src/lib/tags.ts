import type { Tag } from '../api/tags'

// Mirror of backend/internal/tags (ParseSelector, Matches): the lists filter
// in the browser, the global search on the server, and both must agree.

// 'invalid': a term the server would reject (bad key or value, e.g. "!env=prod").
// It matches nothing, so the list empties as the global search answers 400,
// instead of being ignored and showing everything.
export type TagTerm = { key: string; value: string; op: 'exists' | '!exists' | '=' | '!=' | 'invalid' }

export function tagText(t: Tag): string {
  return t.value ? `${t.key}=${t.value}` : t.key
}

/** Parses "env=prod,critical,!deprecated,team!=payments", validating like the server. */
export function parseSelector(s: string): TagTerm[] {
  const out: TagTerm[] = []
  for (const raw of s.split(',')) {
    const p = raw.trim()
    if (!p) continue
    let term: TagTerm
    if (p.startsWith('!')) term = { key: p.slice(1), value: '', op: '!exists' }
    else if (p.includes('!=')) {
      const i = p.indexOf('!=')
      term = { key: p.slice(0, i), value: p.slice(i + 2), op: '!=' }
    } else if (p.includes('=')) {
      const i = p.indexOf('=')
      term = { key: p.slice(0, i), value: p.slice(i + 1), op: '=' }
    } else term = { key: p, value: '', op: 'exists' }
    term.key = term.key.trim().toLowerCase()
    term.value = term.value.trim()
    if (!KEY_RE.test(term.key) || (term.value !== '' && !VALUE_RE.test(term.value))) term = { ...term, op: 'invalid' }
    out.push(term)
  }
  return out
}

export function matchesSelector(tags: Tag[] | undefined, terms: TagTerm[]): boolean {
  const list = tags ?? []
  return terms.every((t) => {
    const found = list.find((x) => x.key === t.key)
    switch (t.op) {
      case 'exists':
        return Boolean(found)
      case '!exists':
        return !found
      case '=':
        return Boolean(found) && found!.value === t.value
      case '!=':
        // Like Kubernetes: without the key, key!=value holds.
        return !found || found.value !== t.value
      case 'invalid':
        return false
    }
  })
}

/** Key of an object in the map returned by objectTagIndex. */
export function objectKey(kind: string, namespace: string | undefined, name: string): string {
  return `${kind}/${namespace ?? ''}/${name}`
}

/** Builds kind/namespace/name -> tags from the /object-tags answer. */
export function objectTagIndex(list: { kind: string; namespace: string; name: string; tags: Tag[] }[] | undefined) {
  const m = new Map<string, Tag[]>()
  for (const o of list ?? []) m.set(objectKey(o.kind, o.namespace, o.name), o.tags)
  return m
}

const KEY_RE = /^([a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?\/)?[a-z0-9]([a-z0-9._-]{0,61}[a-z0-9])?$/
const VALUE_RE = /^[A-Za-z0-9]([A-Za-z0-9._-]{0,61}[A-Za-z0-9])?$/

/** Parses "key" or "key=value" typed by the user; null if it is not a valid tag. */
export function parseTag(s: string): Tag | null {
  const p = s.trim()
  const i = p.indexOf('=')
  const key = (i < 0 ? p : p.slice(0, i)).trim().toLowerCase()
  const value = i < 0 ? '' : p.slice(i + 1).trim()
  if (!KEY_RE.test(key)) return null
  if (value && !VALUE_RE.test(value)) return null
  return { key, value }
}

/** Whether a selector has a term the server would reject. */
export function selectorInvalid(s: string): boolean {
  return parseSelector(s).some((t) => t.op === 'invalid')
}
