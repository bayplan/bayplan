import { useMemo, useState } from 'react'
import { useParams } from 'react-router-dom'
import { useTranslation } from 'react-i18next'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Pencil, Pause, Play, Plus, RefreshCw, Trash2, X } from 'lucide-react'
import * as fluxApi from '../api/flux'
import { listClusters } from '../api/clusters'
import { SearchInput } from '../components/SearchInput'
import { OriginBadge } from '../components/OriginBadge'
import { FluxInstallPanel } from '../components/FluxInstallPanel'
import { FluxDeleteModal, FluxObjectModal } from '../components/FluxObjectModal'
import { shortRevision } from '../lib/origin'
import { Age, Alert, Badge, Button, DataTable, Menu, MenuContent, MenuItem, MenuSeparator, MenuTrigger, PageHeader, RowActions, Spinner, Toolbar, Tooltip, type DataTableColumn } from '../components/ui'
import { useUrlState } from '../hooks/useUrlState'
import { apiErrorText } from '../lib/errors'
import { fluxReadyTone } from '../lib/status'
import { NotFound } from './NotFound'

// Cluster resources: same cadence as the other listings.
const POLL_INTERVAL_MS = 15000
const ICON = 'h-4 w-4 shrink-0'

/**
 * The cluster's Flux, read from the backend's informers: what is applied from
 * Git, from which revision, and whether it is healthy. Flux is the deployment
 * engine of the clusters where it runs; Bayplan observes it and only offers
 * what an operator needs in an incident (reconcile now, suspend/resume), to
 * cluster admins, impersonated and audited. Anything else is changed in Git.
 */
export function ClusterFlux() {
  const { id } = useParams<{ id: string }>()
  const { t } = useTranslation()
  const queryClient = useQueryClient()
  const clusterId = Number(id)
  const validCluster = Number.isInteger(clusterId) && clusterId > 0

  const clustersQuery = useQuery({ queryKey: ['clusters'], queryFn: listClusters })
  const cluster = clustersQuery.data?.find((c) => c.id === clusterId)
  const isAdmin = cluster?.role === 'admin'
  const [filters, setFilters] = useUrlState(['q'] as const)
  const query = filters.q.trim().toLowerCase()
  const [actionError, setActionError] = useState<string | null>(null)
  const [form, setForm] = useState<{ kind: fluxApi.FluxFormKind; existing?: fluxApi.FluxResource } | null>(null)
  const [deleting, setDeleting] = useState<fluxApi.FluxResource | null>(null)

  const fluxQuery = useQuery({
    queryKey: ['flux', clusterId],
    queryFn: () => fluxApi.getFlux(clusterId),
    enabled: validCluster,
    refetchInterval: POLL_INTERVAL_MS,
  })
  const invalidate = () => void queryClient.invalidateQueries({ queryKey: ['flux', clusterId] })

  const reconcileMutation = useMutation({
    mutationFn: (r: fluxApi.FluxResource) => fluxApi.reconcileFlux(clusterId, r),
    onSuccess: () => {
      setActionError(null)
      invalidate()
    },
    onError: (err) => setActionError(apiErrorText(err, t('cluster.actionError'))),
  })
  const suspendMutation = useMutation({
    mutationFn: ({ r, suspend }: { r: fluxApi.FluxResource; suspend: boolean }) => fluxApi.suspendFlux(clusterId, r, suspend),
    onSuccess: () => {
      setActionError(null)
      invalidate()
    },
    onError: (err) => setActionError(apiErrorText(err, t('cluster.actionError'))),
  })

  const data = fluxQuery.data
  const { kustomizations, sources, helmReleases } = useMemo(() => {
    const matches = (r: fluxApi.FluxResource) =>
      !query ||
      [r.name, r.namespace, r.kind, r.source, r.url, r.path, r.chart, r.origin?.owner?.name].some((v) => (v ?? '').toLowerCase().includes(query))
    return {
      kustomizations: (data?.kustomizations ?? []).filter(matches),
      sources: (data?.sources ?? []).filter(matches),
      helmReleases: (data?.helmReleases ?? []).filter(matches),
    }
  }, [data, query])
  // Only kinds whose watch failed: right after Flux is installed the informers
  // are simply still syncing, which is not an RBAC problem.
  const unsynced = Object.entries(data?.kinds ?? {}).filter(([, st]) => st && !st.synced && st.error)

  const nameColumn: DataTableColumn<fluxApi.FluxResource> = {
    key: 'name',
    header: t('cluster.columns.name'),
    primary: true,
    render: (r) => (
      <div className="min-w-0">
        <div className="flex flex-wrap items-center gap-2">
          <span className="font-mono">{r.name}</span>
          {r.suspended && <Badge tone="warning">{t('flux.suspended')}</Badge>}
          {r.origin && <OriginBadge origin={r.origin} clusterId={clusterId} compact />}
        </div>
        <div className="text-xs text-fg-muted">
          {r.namespace}
          {r.kind !== 'Kustomization' && r.kind !== 'HelmRelease' && ` · ${r.kind}`}
        </div>
      </div>
    ),
  }
  const readyColumn: DataTableColumn<fluxApi.FluxResource> = {
    key: 'ready',
    header: t('flux.ready'),
    primary: true,
    render: (r) => (
      <div className="min-w-0 max-w-md">
        <Badge tone={fluxReadyTone(r.ready, r.suspended)}>{r.reason || t(`flux.readyState.${r.ready}`, { defaultValue: r.ready })}</Badge>
        {r.message && r.ready !== 'True' && <p className="mt-1 line-clamp-3 text-xs break-words text-fg-muted">{r.message}</p>}
      </div>
    ),
  }
  const revisionColumn: DataTableColumn<fluxApi.FluxResource> = {
    key: 'revision',
    header: t('flux.revision'),
    cellClassName: 'font-mono text-xs',
    render: (r) => {
      const applied = r.lastAppliedRevision || r.revision
      const attempted = r.lastAttemptedRevision
      return (
        <div className="min-w-0">
          <div title={applied}>{shortRevision(applied)}</div>
          {attempted && attempted !== applied && (
            <Tooltip content={t('flux.attemptedHint')}>
              <div className="text-warning" title={attempted}>
                {t('flux.attempted')}: {shortRevision(attempted)}
              </div>
            </Tooltip>
          )}
        </div>
      )
    },
  }
  const ageColumn: DataTableColumn<fluxApi.FluxResource> = {
    key: 'createdAt',
    header: t('cluster.columns.age'),
    cellClassName: 'whitespace-nowrap text-fg-muted',
    render: (r) => <Age createdAt={r.createdAt} />,
  }

  const kustomizationColumns: DataTableColumn<fluxApi.FluxResource>[] = [
    nameColumn,
    readyColumn,
    {
      key: 'source',
      header: t('flux.source'),
      cellClassName: 'font-mono text-xs text-fg-muted',
      render: (r) => (
        <div className="min-w-0">
          <div className="truncate">{r.source ?? '—'}</div>
          {r.path && <div className="truncate">{r.path}</div>}
        </div>
      ),
    },
    revisionColumn,
    ageColumn,
  ]
  const sourceColumns: DataTableColumn<fluxApi.FluxResource>[] = [
    nameColumn,
    readyColumn,
    { key: 'url', header: t('flux.url'), cellClassName: 'font-mono text-xs text-fg-muted break-all', render: (r) => r.url ?? '—' },
    revisionColumn,
    ageColumn,
  ]
  const helmColumns: DataTableColumn<fluxApi.FluxResource>[] = [
    nameColumn,
    readyColumn,
    {
      key: 'chart',
      header: t('helm.chart'),
      cellClassName: 'font-mono text-xs text-fg-muted',
      render: (r) => (
        <div className="min-w-0">
          <div className="truncate">{r.chart ?? '—'}</div>
          {r.source && <div className="truncate">{r.source}</div>}
        </div>
      ),
    },
    revisionColumn,
    ageColumn,
  ]

  // Suspend/resume exists on every Flux type; reconcile too. Admin only: the
  // backend enforces it (and the impersonated admins group carries the patch).
  const rowActions = isAdmin
    ? (r: fluxApi.FluxResource) => (
        <RowActions>
          <MenuItem onSelect={() => reconcileMutation.mutate(r)} disabled={r.suspended}>
            <RefreshCw className={ICON} aria-hidden="true" />
            {t('flux.reconcile')}
          </MenuItem>
          <MenuItem onSelect={() => suspendMutation.mutate({ r, suspend: !r.suspended })}>
            {r.suspended ? <Play className={ICON} aria-hidden="true" /> : <Pause className={ICON} aria-hidden="true" />}
            {r.suspended ? t('flux.resume') : t('flux.suspend')}
          </MenuItem>
          <MenuSeparator />
          <MenuItem onSelect={() => setForm({ kind: r.kind as fluxApi.FluxFormKind, existing: r })}>
            <Pencil className={ICON} aria-hidden="true" />
            {t('fluxForm.edit')}
          </MenuItem>
          <MenuItem danger onSelect={() => setDeleting(r)}>
            <Trash2 className={ICON} aria-hidden="true" />
            {t('clusterAdmin.delete')}
          </MenuItem>
        </RowActions>
      )
    : undefined

  if (!validCluster) return <NotFound />

  const section = (title: string, rows: fluxApi.FluxResource[], columns: DataTableColumn<fluxApi.FluxResource>[], empty: string) => (
    <section className="space-y-2">
      <h2 className="text-sm font-semibold">
        {title} <span className="font-normal text-fg-muted">({rows.length})</span>
      </h2>
      <DataTable
        columns={columns}
        data={rows}
        rowKey={(r) => `${r.resource}/${r.namespace}/${r.name}`}
        filtered={query !== ''}
        emptyMessage={empty}
        actions={rowActions}
      />
    </section>
  )

  return (
    <div>
      <PageHeader
        title={t('flux.title')}
        description={t('flux.hint')}
        breadcrumb={[{ label: t('nav.dashboard'), to: '/' }, { label: cluster?.displayName ?? t('cluster.title'), to: `/clusters/${clusterId}` }, { label: t('nav.sectionGitops') }, { label: t('flux.title') }]}
      />

      {actionError && (
        <Alert tone="danger" onClose={() => setActionError(null)} className="mb-3">
          {actionError}
        </Alert>
      )}

      {fluxQuery.isPending && <Spinner />}
      {fluxQuery.isError && <Alert tone="danger">{apiErrorText(fluxQuery.error, t('common.error'))}</Alert>}
      {data && !data.installed && <FluxInstallPanel clusterId={clusterId} isAdmin={isAdmin} />}
      {data?.installed && (
        <div className="space-y-6">
          <FluxInstallPanel clusterId={clusterId} isAdmin={isAdmin} compact />
          {unsynced.length > 0 && (
            <Alert tone="warning">
              <p>{t('flux.kindsUnavailable')}</p>
              <ul className="mt-1 list-disc pl-5 text-xs">
                {unsynced.map(([kind, st]) => (
                  <li key={kind}>
                    <span className="font-mono">{kind}</span>
                    {st?.error ? `: ${st.error}` : ''}
                  </li>
                ))}
              </ul>
            </Alert>
          )}
          <Toolbar>
            <SearchInput value={filters.q} onChange={(v) => setFilters({ q: v })} placeholder={t('common.searchPlaceholder')} />
            {query !== '' && (
              <Button size="sm" variant="ghost" onClick={() => setFilters({ q: '' })}>
                <X className="h-3.5 w-3.5" aria-hidden="true" />
                {t('common.clearFilters')}
              </Button>
            )}
            {isAdmin && (
              <Menu>
                <MenuTrigger asChild>
                  <Button size="sm" variant="primary" className="ml-auto">
                    <Plus className="h-3.5 w-3.5" aria-hidden="true" />
                    {t('fluxForm.add')}
                  </Button>
                </MenuTrigger>
                <MenuContent>
                  {(['GitRepository', 'OCIRepository', 'HelmRepository', 'Kustomization', 'HelmRelease'] as const).map((k) => (
                    <MenuItem key={k} onSelect={() => setForm({ kind: k })}>
                      {k}
                    </MenuItem>
                  ))}
                </MenuContent>
              </Menu>
            )}
          </Toolbar>
          {section(t('flux.kustomizations'), kustomizations, kustomizationColumns, t('flux.emptyKustomizations'))}
          {section(t('flux.helmReleases'), helmReleases, helmColumns, t('flux.emptyHelmReleases'))}
          {section(t('flux.sources'), sources, sourceColumns, t('flux.emptySources'))}
        </div>
      )}
      {form && (
        <FluxObjectModal
          clusterId={clusterId}
          kind={form.kind}
          existing={form.existing}
          sources={data?.sources ?? []}
          onClose={() => setForm(null)}
          onSaved={() => {
            setForm(null)
            invalidate()
          }}
        />
      )}
      {deleting && (
        <FluxDeleteModal
          clusterId={clusterId}
          resource={deleting}
          onClose={() => setDeleting(null)}
          onDeleted={() => {
            setDeleting(null)
            invalidate()
          }}
        />
      )}
    </div>
  )
}
