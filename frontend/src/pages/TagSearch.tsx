import { useState, type FormEvent } from 'react'
import { Link } from 'react-router-dom'
import { useTranslation } from 'react-i18next'
import { useQuery, keepPreviousData } from '@tanstack/react-query'
import { Search, Tags } from 'lucide-react'
import { searchTags, type TagSearchResult } from '../api/tags'
import { OPTIONAL_KINDS } from '../api/resources'
import { TagChips } from '../components/TagChips'
import { TagFilterInput } from '../components/TagFilterInput'
import { Alert, Button, Card, DataTable, EmptyState, PageHeader, Select, Toolbar, type DataTableColumn } from '../components/ui'
import { useUrlState } from '../hooks/useUrlState'
import { useTableState } from '../hooks/useTableState'
import { apiErrorText } from '../lib/errors'

type ObjectRow = TagSearchResult['objects'][number]

// Same set as k8s.TaggableKind: every kind with a detail page except pods.
const KINDS = ['deployments', 'statefulsets', 'daemonsets', 'services', 'nodes', 'namespaces', ...OPTIONAL_KINDS]

/**
 * Search by tag across every cluster the user can see: clusters and objects
 * whose tags match a selector. The lists of one cluster filter by tag on their
 * own; this is the view across clusters.
 */
export function TagSearch() {
  const { t } = useTranslation()
  const [filters, setFilters] = useUrlState(['tag', 'kind'] as const)
  // The selector is typed in a draft and searched on submit (or when a
  // suggestion or a chip sets it): a request per keystroke would mostly be
  // half-typed selectors the server rejects.
  const [draft, setDraft] = useState(filters.tag)
  // The URL can change with the page mounted (Ctrl+K tag mode, back/forward):
  // the input follows it, or Search would bring the previous selector back.
  // Adjusting state during render, React's pattern for "reset on prop change".
  const [shownTag, setShownTag] = useState(filters.tag)
  if (shownTag !== filters.tag) {
    setShownTag(filters.tag)
    setDraft(filters.tag)
  }
  const selector = filters.tag.trim()
  const [tableState, setTableState] = useTableState()

  const query = useQuery({
    queryKey: ['tag-search', selector, filters.kind],
    queryFn: () => searchTags(selector, filters.kind || undefined),
    enabled: selector !== '',
    placeholderData: keepPreviousData,
    retry: false,
  })

  function submit(e: FormEvent) {
    e.preventDefault()
    setFilters({ tag: draft.trim() })
  }
  const addTag = (sel: string) => {
    const cur = selector.split(',').map((x) => x.trim()).filter(Boolean)
    const next = cur.includes(sel) ? selector : [...cur, sel].join(',')
    setDraft(next)
    setFilters({ tag: next })
  }

  const kindLabel = (k: string) => t(`cluster.tabs.${k}`, { defaultValue: k })
  // Where a result opens. Namespaces have no detail page: they open the
  // cluster's pods filtered by that namespace.
  const hrefOf = (o: ObjectRow) =>
    o.kind === 'namespaces'
      ? `/clusters/${o.clusterId}/pods?ns=${encodeURIComponent(o.name)}`
      : `/clusters/${o.clusterId}/${o.kind}/${o.namespace || '-'}/${o.name}`
  const columns: DataTableColumn<ObjectRow>[] = [
    {
      key: 'name',
      header: t('cluster.columns.name'),
      primary: true,
      render: (o) =>
        o.missing ? (
          <span className="font-mono text-fg-subtle line-through" title={t('tags.missing')}>
            {o.name}
          </span>
        ) : (
          <Link to={hrefOf(o)} className="font-mono text-link hover:underline">
            {o.name}
          </Link>
        ),
      sortValue: (o) => o.name,
    },
    { key: 'kind', header: t('tags.kind'), render: (o) => kindLabel(o.kind), sortValue: (o) => o.kind },
    { key: 'namespace', header: t('cluster.columns.namespace'), render: (o) => <span className="font-mono text-xs">{o.namespace || '—'}</span>, sortValue: (o) => o.namespace },
    {
      key: 'cluster',
      header: t('tags.cluster'),
      render: (o) => (
        <Link to={`/clusters/${o.clusterId}`} className="font-mono text-link hover:underline">
          {o.clusterName}
        </Link>
      ),
      sortValue: (o) => o.clusterName,
    },
    { key: 'tags', header: t('tags.title'), primary: true, render: (o) => <TagChips tags={o.tags} onSelect={addTag} /> },
  ]

  const data = query.data
  return (
    <div>
      <PageHeader title={t('tags.searchTitle')} description={t('tags.searchHelp')} />

      <form onSubmit={submit}>
        <Toolbar>
          <TagFilterInput value={draft} onChange={setDraft} />
          <Select value={filters.kind} onChange={(e) => setFilters({ kind: e.target.value })} className="w-auto" aria-label={t('tags.kind')}>
            <option value="">{t('tags.allKinds')}</option>
            <option value="cluster">{t('tags.clustersOnly')}</option>
            {KINDS.map((k) => (
              <option key={k} value={k}>
                {kindLabel(k)}
              </option>
            ))}
          </Select>
          <Button type="submit" size="sm" variant="primary">
            <Search aria-hidden="true" />
            {t('tags.search')}
          </Button>
        </Toolbar>
      </form>

      {query.isError && <Alert tone="danger">{apiErrorText(query.error, t('common.error'))}</Alert>}

      {selector === '' && (
        <Card className="p-8">
          <EmptyState icon={Tags} title={t('tags.searchEmpty')} description={t('tags.filterHelp')} />
        </Card>
      )}

      {selector !== '' && data && (
        <div className="space-y-6">
          {filters.kind !== '' && filters.kind !== 'cluster' ? null : (
            <section>
              <h2 className="mb-2 text-sm font-semibold">{t('tags.clusters', { count: data.clusters.length })}</h2>
              {data.clusters.length === 0 ? (
                <p className="text-sm text-fg-muted">{t('common.noResults')}</p>
              ) : (
                <div className="grid gap-3 sm:grid-cols-2 xl:grid-cols-3">
                  {data.clusters.map((c) => (
                    <Card key={c.id} className="p-4">
                      <Link to={`/clusters/${c.id}`} className="font-mono font-semibold text-link hover:underline">
                        {c.name}
                      </Link>
                      <TagChips tags={c.tags} onSelect={addTag} className="mt-2" />
                    </Card>
                  ))}
                </div>
              )}
            </section>
          )}
          {filters.kind !== 'cluster' && (
            <section>
              <h2 className="mb-2 text-sm font-semibold">{t('tags.objects', { count: data.objects.length })}</h2>
              {data.truncated && <Alert tone="warning" className="mb-2">{t('tags.truncated', { count: data.objects.length })}</Alert>}
              <DataTable
                columns={columns}
                data={data.objects}
                rowKey={(o) => `${o.clusterId}/${o.kind}/${o.namespace}/${o.name}`}
                rowHref={(o) => (o.missing ? undefined : hrefOf(o))}
                filtered
                isLoading={query.isFetching && !data}
                state={tableState}
                onStateChange={setTableState}
              />
            </section>
          )}
        </div>
      )}
    </div>
  )
}
