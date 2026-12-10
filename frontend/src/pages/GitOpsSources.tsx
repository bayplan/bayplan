import { useId, useMemo, useState, type FormEvent } from 'react'
import { Link, useParams } from 'react-router-dom'
import { useTranslation } from 'react-i18next'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Copy, Eye, GitBranch, GitCommitHorizontal, GitCompare, KeyRound, Pause, Pencil, Play, Plus, RefreshCw, Tag, Trash2, X } from 'lucide-react'
import * as gitopsApi from '../api/gitops'
import { listClusters } from '../api/clusters'
import { SearchInput } from '../components/SearchInput'
import { useConnectionTest } from '../components/ConnectionTest'
import { Age, Alert, Badge, Button, Checkbox, DataTable, Field, Input, MenuItem, Modal, PageHeader, RowActions, Select, Textarea, Toolbar, useConfirm, type BadgeTone, type DataTableColumn } from '../components/ui'
import { useTableState } from '../hooks/useTableState'
import { useUrlState } from '../hooks/useUrlState'
import { splitNamespaces } from '../lib/namespaces'
import { NotFound } from './NotFound'
import { apiErrorText } from '../lib/errors'
import { useCopy } from '../hooks/useCopy'

// Configuration, not cluster resources: one minute is enough.
const POLL_INTERVAL_MS = 60000
const ICON = 'h-4 w-4 shrink-0'

function statusTone(s: gitopsApi.GitSource): BadgeTone {
  if (!s.enabled) return 'neutral'
  if (s.lastStatus === 'synced') return 'success'
  if (s.lastStatus === 'error') return 'danger'
  return 'warning'
}

/**
 * GitOps sources of the cluster: repo + branch + path applied with server-side
 * apply every N seconds or by webhook, with optional prune (admin only). No
 * health or sync waves on purpose: a full GitOps controller is for that.
 */
export function GitOpsSources() {
  const { id } = useParams<{ id: string }>()
  const { t } = useTranslation()
  const queryClient = useQueryClient()
  const confirm = useConfirm()
  const clusterId = Number(id)
  const validCluster = Number.isInteger(clusterId) && clusterId > 0

  const clustersQuery = useQuery({ queryKey: ['clusters'], queryFn: listClusters })
  const cluster = clustersQuery.data?.find((c) => c.id === clusterId)
  const isAdmin = cluster?.role === 'admin'
  const canWrite = isAdmin || cluster?.role === 'editor'
  const [filters, setFilters] = useUrlState(['ns', 'q'] as const)
  const namespaces = splitNamespaces(filters.ns)
  const query = filters.q.trim().toLowerCase()

  const sourcesQuery = useQuery({
    queryKey: ['gitops', clusterId],
    queryFn: () => gitopsApi.listGitSources(clusterId),
    enabled: validCluster,
    refetchInterval: POLL_INTERVAL_MS,
  })
  const invalidate = () => void queryClient.invalidateQueries({ queryKey: ['gitops', clusterId] })
  const [tableState, setTableState] = useTableState({ sortKey: 'name' })
  const [actionError, setActionError] = useState<string | null>(null)
  // The webhook token, shown once: right after creating a source or rotating its token.
  const [webhook, setWebhook] = useState<{ source: gitopsApi.CreatedGitSource; rotated: boolean } | null>(null)
  const [detailSnap, setDetail] = useState<gitopsApi.GitSource | null>(null)
  // The open detail follows the list's refreshes (a check or sync updates it).
  const detail = detailSnap ? (sourcesQuery.data?.find((x) => x.id === detailSnap.id) ?? detailSnap) : null
  const [editing, setEditing] = useState<gitopsApi.GitSource | null>(null)
  // The create form lives in a centered modal opened from the header: as a
  // side column it took a third of the width even when unused.
  const [creating, setCreating] = useState(false)

  const createMutation = useMutation({
    mutationFn: (p: gitopsApi.CreateGitSourcePayload) => gitopsApi.createGitSource(clusterId, p),
    onSuccess: (res) => {
      invalidate()
      setWebhook({ source: res, rotated: false })
      setCreating(false)
    },
  })
  const updateMutation = useMutation({
    mutationFn: ({ sid, payload }: { sid: number; payload: gitopsApi.UpdateGitSourcePayload }) => gitopsApi.updateGitSource(clusterId, sid, payload),
    onSuccess: () => {
      invalidate()
      setEditing(null)
    },
  })
  const rotateMutation = useMutation({
    mutationFn: (sid: number) => gitopsApi.rotateWebhookToken(clusterId, sid),
    onSuccess: (res) => setWebhook({ source: res, rotated: true }),
    onError: (err) => setActionError(apiErrorText(err, t('gitops.error'))),
  })
  const toggleMutation = useMutation({
    mutationFn: ({ sid, enabled }: { sid: number; enabled: boolean }) => gitopsApi.setGitSourceEnabled(clusterId, sid, enabled),
    onSuccess: invalidate,
    onError: (err) => setActionError(apiErrorText(err, t('gitops.error'))),
  })
  const [actionInfo, setActionInfo] = useState<string | null>(null)
  const syncMutation = useMutation({
    mutationFn: (sid: number) => gitopsApi.syncGitSource(clusterId, sid),
    onSuccess: (res) => {
      invalidate()
      void queryClient.invalidateQueries({ queryKey: ['gitops-syncs', clusterId] })
      // Another sync was running: this one is queued and runs when it ends.
      setActionInfo(res.skipped ? t('gitops.syncQueued') : null)
    },
    onError: (err) => {
      invalidate()
      setActionError(apiErrorText(err, t('gitops.error')))
    },
  })
  const checkMutation = useMutation({
    mutationFn: (sid: number) => gitopsApi.checkGitSource(clusterId, sid),
    onSuccess: () => invalidate(),
    onError: (err) => setActionError(apiErrorText(err, t('gitops.error'))),
  })
  const [deleting, setDeleting] = useState<gitopsApi.GitSource | null>(null)

  const filtered = useMemo(() => {
    const items = sourcesQuery.data ?? []
    if (!query) return items
    return items.filter((s) => s.name.toLowerCase().includes(query) || s.repoUrl.toLowerCase().includes(query) || (s.namespace ?? '').toLowerCase().includes(query))
  }, [sourcesQuery.data, query])

  const columns: DataTableColumn<gitopsApi.GitSource>[] = [
    {
      key: 'status',
      header: t('cluster.columns.status'),
      primary: true,
      render: (s) => (
        <div className="flex flex-wrap gap-1">
          {/* "Synced" next to "Out of sync" would contradict itself: the last sync worked, the cluster moved since. */}
          {!(s.enabled && s.lastStatus === 'synced' && s.drift?.outOfSync) && <Badge tone={statusTone(s)}>{s.enabled ? t(`gitops.status.${s.lastStatus}`) : t('gitops.paused')}</Badge>}
          {s.drift?.outOfSync && <Badge tone="warning">{t('gitops.outOfSync')}</Badge>}
        </div>
      ),
      sortValue: (s) => (s.enabled ? s.lastStatus : 'zz'),
    },
    {
      key: 'name',
      header: t('cluster.columns.name'),
      primary: true,
      render: (s) => (
        <button type="button" onClick={() => setDetail(s)} className="font-mono text-link hover:underline">
          {s.name}
        </button>
      ),
      sortValue: (s) => s.name,
    },
    {
      key: 'repo',
      header: t('gitops.repo'),
      cellClassName: 'font-mono text-xs text-fg-muted',
      render: (s) => (
        <div className="min-w-0">
          {/* break-all, not truncate: in an auto-layout table a nowrap URL sets
              the column's minimum width and pushes the actions out of view. */}
          <div className="break-all">{s.repoUrl}</div>
          <div className="flex flex-wrap items-center gap-x-1">
            <RefIcon type={s.refType} />
            {s.refType === 'commit' ? s.branch.slice(0, 8) : s.branch}
            {s.path !== '.' && ` · /${s.path}`}
            {s.namespace && ` · ns ${s.namespace}`}
          </div>
          <div className="mt-0.5 flex flex-wrap gap-1">
            {s.authType === 'ssh' && <Badge tone="neutral">SSH</Badge>}
            {s.authType === 'ssh' && !s.hasHostKey && <Badge tone="warning">{t('gitops.hostKeyUnverified')}</Badge>}
            {s.syncMode === 'manual' && <Badge tone="neutral">{t('gitops.manualBadge')}</Badge>}
            {s.kustomize && <Badge tone="neutral">Kustomize</Badge>}
            {s.prune && <Badge tone="warning">{t('gitops.prune')}</Badge>}
            {s.applyAsAdmin && <Badge tone="warning">{t('gitops.asAdmin')}</Badge>}
            {s.commitStatus && <Badge tone={s.commitStatusError ? 'danger' : 'neutral'}>{t('gitops.commitStatus')}</Badge>}
          </div>
        </div>
      ),
      sortValue: (s) => s.repoUrl,
    },
    {
      key: 'commit',
      header: t('gitops.commit'),
      cellClassName: 'font-mono text-xs',
      render: (s) => (s.lastCommit ? s.lastCommit.slice(0, 8) : '—'),
    },
    {
      key: 'lastSync',
      header: t('gitops.lastSync'),
      primary: true,
      cellClassName: 'whitespace-nowrap text-fg-muted',
      render: (s) => (s.lastSyncAt ? <Age createdAt={s.lastSyncAt} /> : '—'),
      sortValue: (s) => (s.lastSyncAt ? -new Date(s.lastSyncAt).getTime() : 0),
    },
    {
      key: 'interval',
      header: t('gitops.interval'),
      cellClassName: 'text-xs text-fg-muted',
      render: (s) => t('gitops.everySeconds', { count: s.intervalSeconds }),
      sortValue: (s) => s.intervalSeconds,
    },
  ]

  const rowActions = (s: gitopsApi.GitSource) => (
    <RowActions>
      <MenuItem onSelect={() => setDetail(s)}>
        <Eye className={ICON} aria-hidden="true" />
        {t('helm.details')}
      </MenuItem>
      {canWrite && (
        <>
          <MenuItem onSelect={() => syncMutation.mutate(s.id)} disabled={syncMutation.isPending}>
            <RefreshCw className={`${ICON} ${syncMutation.isPending && syncMutation.variables === s.id ? 'animate-spin' : ''}`} aria-hidden="true" />
            {t('gitops.syncNow')}
          </MenuItem>
          <MenuItem onSelect={() => checkMutation.mutate(s.id)} disabled={checkMutation.isPending}>
            <GitCompare className={ICON} aria-hidden="true" />
            {t('gitops.check')}
          </MenuItem>
          <MenuItem onSelect={() => toggleMutation.mutate({ sid: s.id, enabled: !s.enabled })}>
            {s.enabled ? <Pause className={ICON} aria-hidden="true" /> : <Play className={ICON} aria-hidden="true" />}
            {s.enabled ? t('gitops.pause') : t('gitops.resume')}
          </MenuItem>
          {((!s.prune && !s.applyAsAdmin) || isAdmin) && (
            <MenuItem
              onSelect={() => {
                updateMutation.reset()
                setEditing(s)
              }}
            >
              <Pencil className={ICON} aria-hidden="true" />
              {t('gitops.edit')}
            </MenuItem>
          )}
          <MenuItem
            onSelect={async () => {
              if (!(await confirm({ title: t('gitops.rotateWebhook'), description: t('gitops.confirmRotateWebhook', { name: s.name }) }))) return
              rotateMutation.mutate(s.id)
            }}
          >
            <KeyRound className={ICON} aria-hidden="true" />
            {t('gitops.rotateWebhook')}
          </MenuItem>
        </>
      )}
      {isAdmin && (
        <MenuItem
          danger
          onSelect={() => setDeleting(s)}
        >
          <Trash2 className={ICON} aria-hidden="true" />
          {t('clusterAdmin.delete')}
        </MenuItem>
      )}
    </RowActions>
  )

  if (!validCluster) return <NotFound />

  return (
    <div>
      {webhook && (
        <Modal
          onClose={() => setWebhook(null)}
          variant="center"
          size="md"
          title={t(webhook.rotated ? 'gitops.rotatedTitle' : 'gitops.createdTitle', { name: webhook.source.name })}
          footer={
            <Button variant="primary" onClick={() => setWebhook(null)}>
              {t('common.close')}
            </Button>
          }
        >
          <p className="text-sm text-fg-muted">{t('gitops.webhookHint')}</p>
          <WebhookBox path={webhook.source.webhookPath} token={webhook.source.webhookToken} />
        </Modal>
      )}
      {deleting && (
        <DeleteSourceModal
          clusterId={clusterId}
          source={deleting}
          onClose={() => setDeleting(null)}
          onDeleted={() => {
            setDeleting(null)
            invalidate()
          }}
        />
      )}
      {editing && (
        <SourceForm
          clusterId={clusterId}
          title={t('gitops.editTitle', { name: editing.name })}
          submitLabel={t('gitops.save')}
          pending={updateMutation.isPending}
          onClose={() => setEditing(null)}
          source={editing}
          isAdmin={isAdmin}
          error={updateMutation.isError ? apiErrorText(updateMutation.error, t('gitops.error')) : null}
          onSubmit={(payload) => {
            const { name: _name, ...rest } = payload
            updateMutation.mutate({ sid: editing.id, payload: rest })
          }}
        />
      )}
      {detail && (
        <Modal onClose={() => setDetail(null)} size="lg" title={<span className="font-mono">{detail.name}</span>}>
          <div className="space-y-4 text-sm">
            <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1 text-xs">
              <dt className="text-fg-muted">{t('gitops.repo')}</dt>
              <dd className="font-mono break-all">{detail.repoUrl}</dd>
              <dt className="text-fg-muted">{t(`gitops.refType.${detail.refType}`)}</dt>
              <dd className="font-mono">{detail.branch}</dd>
              <dt className="text-fg-muted">{t('gitops.path')}</dt>
              <dd className="font-mono">{detail.path}</dd>
              <dt className="text-fg-muted">{t('gitops.commit')}</dt>
              <dd className="font-mono">{detail.lastCommit ?? '—'}</dd>
              <dt className="text-fg-muted">Webhook</dt>
              <dd className="font-mono break-all">
                POST {window.location.origin}/api/gitops/webhook/{detail.id}
                <span className="block text-fg-muted">{t('gitops.webhookTokenHidden')}</span>
              </dd>
            </dl>
            {detail.lastError && (
              <Alert tone="danger" className="text-xs">
                {detail.lastError}
              </Alert>
            )}
            {detail.commitStatusError && (
              <Alert tone="warning" className="text-xs">
                {t('gitops.commitStatusFailed')} {detail.commitStatusError}
              </Alert>
            )}
            <DriftSection source={detail} canCheck={canWrite} checking={checkMutation.isPending && checkMutation.variables === detail.id} onCheck={() => checkMutation.mutate(detail.id)} />
            <div>
              <h3 className="text-xs font-semibold text-fg-muted uppercase">{t('gitops.lastApplied')}</h3>
              {detail.lastApplied && detail.lastApplied.length > 0 ? (
                <ul className="mt-1 space-y-0.5 font-mono text-xs">
                  {detail.lastApplied.map((a) => (
                    <li key={`${a.kind}/${a.namespace}/${a.name}`} className="flex items-center gap-2">
                      <Badge tone={a.operation === 'created' ? 'success' : 'neutral'}>{t(`yaml.op.${a.operation}`)}</Badge>
                      {a.kind} {a.namespace ? `${a.namespace}/` : ''}
                      {a.name}
                    </li>
                  ))}
                </ul>
              ) : (
                <p className="mt-1 text-xs text-fg-muted">—</p>
              )}
            </div>
            {detail.lastPruned && detail.lastPruned.length > 0 && (
              <div>
                <h3 className="text-xs font-semibold text-fg-muted uppercase">{t('gitops.lastPruned')}</h3>
                <ul className="mt-1 space-y-0.5 font-mono text-xs">
                  {detail.lastPruned.map((a) => (
                    <li key={`${a.kind}/${a.namespace}/${a.name}`} className="flex items-center gap-2">
                      <Badge tone="danger">{t('gitops.pruned')}</Badge>
                      {a.kind} {a.namespace ? `${a.namespace}/` : ''}
                      {a.name}
                    </li>
                  ))}
                </ul>
              </div>
            )}
            <SyncHistory clusterId={clusterId} sourceId={detail.id} />
          </div>
        </Modal>
      )}

      <PageHeader
        title={t('gitops.title')}
        description={t('gitops.hint')}
        breadcrumb={[{ label: t('nav.dashboard'), to: '/' }, { label: cluster?.displayName ?? t('cluster.title'), to: `/clusters/${clusterId}` }, { label: t('nav.sectionGitops') }, { label: t('gitops.title') }]}
        actions={
          canWrite && (
            <Button
              variant="primary"
              size="sm"
              onClick={() => {
                // A new form must not open with the last failed attempt's error.
                createMutation.reset()
                setCreating(true)
              }}
            >
              <Plus className="h-3.5 w-3.5" aria-hidden="true" />
              {t('gitops.addTitle')}
            </Button>
          )
        }
      />

      {/* Two controllers applying the same objects fight each other: each
          apply reverts the other's, forever. Where Flux runs it is the
          deployment engine; this lightweight GitOps is for clusters without it. */}
      {cluster?.status.flux && (
        <Alert tone="warning" className="mb-3">
          {t('flux.gitopsWarning')}{' '}
          <Link to={`/clusters/${clusterId}/flux`} className="font-medium text-link hover:underline">
            {t('flux.title')}
          </Link>
        </Alert>
      )}
      {actionInfo && (
        <Alert tone="info" onClose={() => setActionInfo(null)} className="mb-3">
          {actionInfo}
        </Alert>
      )}
      {actionError && (
        <Alert tone="danger" onClose={() => setActionError(null)} className="mb-3">
          {actionError}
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
      </Toolbar>

      <DataTable
        columns={columns}
        data={filtered}
        rowKey={(s) => String(s.id)}
        filtered={query !== ''}
        isLoading={sourcesQuery.isPending}
        error={sourcesQuery.isError ? apiErrorText(sourcesQuery.error, t('gitops.error')) : undefined}
        emptyMessage={t('gitops.empty')}
        actions={rowActions}
        state={tableState}
        onStateChange={setTableState}
      />

      {creating && (
        <SourceForm
          clusterId={clusterId}
          title={t('gitops.addTitle')}
          submitLabel={t('gitops.add')}
          pending={createMutation.isPending}
          onClose={() => setCreating(false)}
          defaultNamespace={namespaces.length === 1 ? namespaces[0] : ''}
          isAdmin={isAdmin}
          error={createMutation.isError ? apiErrorText(createMutation.error, t('gitops.error')) : null}
          onSubmit={async (payload) => {
            // The banner is easy to skip: ask once more at the moment it matters.
            if (
              cluster?.status.flux &&
              !(await confirm({
                title: t('flux.gitopsConfirmTitle'),
                description: t('flux.gitopsConfirm', { name: payload.name }),
                confirmLabel: t('flux.gitopsConfirmButton'),
                danger: true,
              }))
            )
              return
            createMutation.mutate(payload)
          }}
        />
      )}
    </div>
  )
}

/** scheme://host of an http(s)/ssh URL or of user@host:path; mirrors repoHost in the backend. */
function repoOrigin(raw: string): string {
  const v = raw.trim()
  if (v.includes('://')) {
    try {
      const u = new URL(v)
      return `${u.protocol.replace(':', '')}://${u.host}`.toLowerCase()
    } catch {
      return ''
    }
  }
  const host = v.slice(v.indexOf('@') + 1)
  const colon = host.indexOf(':')
  return colon > 0 ? `ssh://${host.slice(0, colon)}`.toLowerCase() : ''
}

/** Repository path without a trailing "/" or ".git"; mirrors repoPath in the backend. */
function repoPath(raw: string): string {
  let v = raw.trim()
  if (v.includes('://')) {
    try {
      v = new URL(v).pathname
    } catch {
      return ''
    }
  } else {
    const colon = v.indexOf(':')
    if (colon > 0) v = v.slice(colon + 1)
  }
  return v.replace(/^\/+|\/+$/g, '').replace(/\.git$/, '').replace(/^\/+|\/+$/g, '')
}

function objectLabel(r: { kind: string; namespace?: string; name: string }) {
  return `${r.kind} ${r.namespace ? `${r.namespace}/` : ''}${r.name}`
}

/**
 * The source's latest syncs: when, why (trigger), which commit, and what each
 * one applied, pruned, kept out of the prune (with the reason) or could not
 * parse. Newest first; a row opens to the detail.
 */
/**
 * The cluster against the branch: what a sync would create, change or prune
 * now, found with a server-side dry run (nothing is applied). A complete sync
 * leaves it in sync; a manual source checks at every interval.
 */
function DriftSection({ source, canCheck, checking, onCheck }: { source: gitopsApi.GitSource; canCheck: boolean; checking: boolean; onCheck: () => void }) {
  const { t } = useTranslation()
  const d = source.drift
  const newCommit = d?.commit && d.commit !== source.lastCommit ? d.commit : undefined
  return (
    <div>
      <div className="flex items-center justify-between gap-2">
        <h3 className="text-xs font-semibold text-fg-muted uppercase">{t('gitops.driftTitle')}</h3>
        {canCheck && (
          <Button size="sm" onClick={onCheck} disabled={checking}>
            <GitCompare className={`h-3.5 w-3.5 ${checking ? 'animate-pulse' : ''}`} aria-hidden="true" />
            {t('gitops.check')}
          </Button>
        )}
      </div>
      {!d ? (
        <p className="mt-1 text-xs text-fg-muted">{t('gitops.driftUnknown')}</p>
      ) : (
        <div className="mt-1 space-y-1.5 text-xs">
          <p className="flex flex-wrap items-center gap-2">
            <Badge tone={d.error ? 'warning' : d.outOfSync ? 'warning' : 'success'}>{d.outOfSync ? t('gitops.outOfSync') : d.error ? t('gitops.driftUnknownShort') : t('gitops.inSync')}</Badge>
            <span className="text-fg-muted">
              {t('gitops.driftChecked')} <Age createdAt={d.checkedAt} />
            </span>
          </p>
          {d.error && (
            <Alert tone="warning" className="text-xs">
              {t('gitops.driftCheckFailed')} {d.error}
            </Alert>
          )}
          {newCommit && <p>{t('gitops.driftNewCommit', { commit: newCommit.slice(0, 8), applied: source.lastCommit ? source.lastCommit.slice(0, 8) : '—' })}</p>}
          {(d.objects?.length ?? 0) + (d.prune?.length ?? 0) > 0 && (
            <ul className="space-y-0.5 font-mono">
              {d.objects?.map((a) => (
                <li key={objectLabel(a)} className="flex flex-wrap items-center gap-2">
                  <Badge tone="warning">{a.operation === 'configured' ? t('gitops.driftChanged') : t('gitops.driftMissing')}</Badge>
                  {objectLabel(a)}
                  {a.changes && a.changes.length > 0 && <span className="text-fg-muted">{a.changes.join(', ')}</span>}
                </li>
              ))}
              {d.prune?.map((r) => (
                <li key={`prune-${objectLabel(r)}`} className="flex items-center gap-2">
                  <Badge tone="danger">{t('gitops.driftPrune')}</Badge>
                  {objectLabel(r)}
                </li>
              ))}
            </ul>
          )}
        </div>
      )}
    </div>
  )
}

function RefIcon({ type }: { type: gitopsApi.RefType }) {
  const { t } = useTranslation()
  const Icon = type === 'tag' ? Tag : type === 'commit' ? GitCommitHorizontal : GitBranch
  return <Icon className="h-3 w-3 shrink-0" aria-label={t(`gitops.refType.${type}`)} />
}

/**
 * Deleting a source keeps what it applied unless asked otherwise. With the
 * option, the server deletes it first with the prune rules (only what this
 * source applied; never what is marked bayplan.io/prune: disabled, nor a
 * Namespace, PVC or PV unless marked enabled), and the list shows exactly
 * that before confirming.
 */
function DeleteSourceModal({ clusterId, source, onClose, onDeleted }: { clusterId: number; source: gitopsApi.GitSource; onClose: () => void; onDeleted: () => void }) {
  const { t } = useTranslation()
  const [withResources, setWithResources] = useState(false)
  const plan = useQuery({ queryKey: ['gitops-delete-plan', clusterId, source.id], queryFn: () => gitopsApi.getDeletePlan(clusterId, source.id) })
  const [failed, setFailed] = useState<gitopsApi.DeleteResult['failed']>(undefined)
  const del = useMutation({
    mutationFn: () => gitopsApi.deleteGitSource(clusterId, source.id, withResources),
    onSuccess: onDeleted,
    onError: (err) => {
      const data = (err as { response?: { data?: unknown } }).response?.data as gitopsApi.DeleteResult | undefined
      setFailed(data && typeof data === 'object' && data.failed ? data.failed : undefined)
    },
  })
  const toDelete = plan.data?.delete ?? []
  const kept = plan.data?.keep ?? []
  return (
    <Modal onClose={onClose} size="md" title={t('gitops.deleteTitle', { name: source.name })}>
      <div className="space-y-3 text-sm">
        <p>{t('gitops.deleteIntro')}</p>
        <Checkbox
          label={t('gitops.deleteResources', { count: toDelete.length })}
          hint={t('gitops.deleteResourcesHint')}
          checked={withResources}
          disabled={!plan.data || toDelete.length === 0}
          onChange={(e) => setWithResources(e.target.checked)}
        />
        {plan.isError && <Alert tone="warning" className="text-xs">{apiErrorText(plan.error, t('gitops.error'))}</Alert>}
        {withResources && toDelete.length > 0 && (
          <ul className="max-h-48 space-y-0.5 overflow-auto font-mono text-xs">
            {toDelete.map((r) => (
              <li key={objectLabel(r)} className="flex items-center gap-2">
                <Badge tone="danger">{t('gitops.willDelete')}</Badge>
                {objectLabel(r)}
              </li>
            ))}
          </ul>
        )}
        {withResources && kept.length > 0 && (
          <ul className="max-h-32 space-y-0.5 overflow-auto font-mono text-xs">
            {kept.map((k) => (
              <li key={`keep-${objectLabel(k.ref)}`} className="flex flex-wrap items-center gap-2">
                <Badge tone="neutral">{t('gitops.kept')}</Badge>
                {objectLabel(k.ref)}
                <span className="font-sans text-fg-muted">{t(`gitops.keptReason.${k.reason}`)}</span>
              </li>
            ))}
          </ul>
        )}
        {failed && failed.length > 0 ? (
          <Alert tone="danger" className="text-xs">
            {t('gitops.deleteFailed')}
            <ul className="mt-1 font-mono">
              {failed.map((f) => (
                <li key={objectLabel(f.ref)}>
                  {objectLabel(f.ref)}: {f.error}
                </li>
              ))}
            </ul>
          </Alert>
        ) : (
          del.isError && <Alert tone="danger" className="text-xs">{apiErrorText(del.error, t('gitops.error'))}</Alert>
        )}
        <div className="flex justify-end gap-2">
          <Button onClick={onClose}>{t('confirm.cancel')}</Button>
          <Button variant="danger" onClick={() => del.mutate()} disabled={del.isPending || (withResources && !plan.data)}>
            {withResources ? t('gitops.deleteWithResources', { count: toDelete.length }) : t('clusterAdmin.delete')}
          </Button>
        </div>
      </div>
    </Modal>
  )
}

function SyncHistory({ clusterId, sourceId }: { clusterId: number; sourceId: number }) {
  const { t } = useTranslation()
  const q = useQuery({
    queryKey: ['gitops-syncs', clusterId, sourceId],
    queryFn: () => gitopsApi.listSyncs(clusterId, sourceId),
    refetchInterval: 15000,
  })
  return (
    <div>
      <h3 className="text-xs font-semibold text-fg-muted uppercase">{t('gitops.history')}</h3>
      {q.isError && <Alert tone="danger" className="mt-1 text-xs">{apiErrorText(q.error, t('gitops.error'))}</Alert>}
      {q.data && q.data.length === 0 && <p className="mt-1 text-xs text-fg-muted">{t('gitops.noHistory')}</p>}
      <ul className="mt-1 divide-y divide-border rounded-md border border-border">
        {q.data?.map((h) => (
          <li key={h.id} className="text-xs">
            <details>
              <summary className="flex cursor-pointer flex-wrap items-center gap-2 px-2 py-1.5">
                <Badge tone={h.status === 'synced' ? 'success' : 'danger'}>{t(`gitops.status.${h.status}`)}</Badge>
                <Age createdAt={h.startedAt} />
                <span className="text-fg-muted">{t(`gitops.trigger.${h.trigger}`)}</span>
                {h.commit && <span className="font-mono">{h.commit.slice(0, 8)}</span>}
                <span className="text-fg-muted">
                  {t('gitops.historyCounts', { applied: h.applied?.length ?? 0, pruned: h.pruned?.length ?? 0, kept: h.pruneSkipped?.length ?? 0 })}
                </span>
              </summary>
              <div className="space-y-2 px-2 pb-2">
                {h.error && <Alert tone="danger" className="text-xs">{h.error}</Alert>}
                {h.invalidFiles && h.invalidFiles.length > 0 && (
                  <div>
                    <div className="font-semibold text-fg-muted">{t('gitops.invalidFiles')}</div>
                    <ul className="font-mono">
                      {h.invalidFiles.map((f) => (
                        <li key={f.path}>
                          {f.path}: <span className="text-fg-muted">{f.error}</span>
                        </li>
                      ))}
                    </ul>
                  </div>
                )}
                {h.pruned && h.pruned.length > 0 && (
                  <ul className="space-y-0.5 font-mono">
                    {h.pruned.map((r) => (
                      <li key={objectLabel(r)} className="flex items-center gap-2">
                        <Badge tone="danger">{t('gitops.pruned')}</Badge>
                        {objectLabel(r)}
                      </li>
                    ))}
                  </ul>
                )}
                {h.pruneSkipped && h.pruneSkipped.length > 0 && (
                  <ul className="space-y-0.5 font-mono">
                    {h.pruneSkipped.map((s) => (
                      <li key={objectLabel(s.ref)} className="flex items-center gap-2">
                        <Badge tone="neutral">{t('gitops.kept')}</Badge>
                        {objectLabel(s.ref)}
                        <span className="font-sans text-fg-muted">{t(`gitops.keptReason.${s.reason}`)}</span>
                      </li>
                    ))}
                  </ul>
                )}
                {h.applied && h.applied.length > 0 && (
                  <ul className="space-y-0.5 font-mono">
                    {h.applied.map((a) => (
                      <li key={objectLabel(a)} className="flex flex-wrap items-center gap-2">
                        <Badge tone={a.operation === 'created' ? 'success' : a.changes?.length ? 'warning' : 'neutral'}>
                          {a.operation === 'configured' && a.changes?.length ? t('gitops.driftChanged') : t(`yaml.op.${a.operation}`)}
                        </Badge>
                        {objectLabel(a)}
                        {a.changes && a.changes.length > 0 && <span className="text-fg-muted">{a.changes.join(', ')}</span>}
                      </li>
                    ))}
                  </ul>
                )}
              </div>
            </details>
          </li>
        ))}
      </ul>
    </div>
  )
}

type SourceFormPayload = gitopsApi.CreateGitSourcePayload & { clearToken?: boolean }


/**
 * Form shared by "add" and "edit". On edit the name is fixed (it is the
 * identity the cluster sees) and the credential and known_hosts are never sent
 * back by the server: left empty they keep the stored value.
 */
function SourceForm({
  clusterId,
  title,
  submitLabel,
  pending,
  onClose,
  source,
  defaultNamespace = '',
  isAdmin,
  error,
  onSubmit,
}: {
  clusterId: number
  title: string
  submitLabel: string
  pending: boolean
  onClose: () => void
  source?: gitopsApi.GitSource
  defaultNamespace?: string
  isAdmin: boolean
  error: string | null
  onSubmit: (payload: SourceFormPayload) => void | Promise<void>
}) {
  const { t } = useTranslation()
  const editing = source !== undefined
  const [form, setForm] = useState<SourceFormPayload>(() => ({
    name: source?.name ?? '',
    repoUrl: source?.repoUrl ?? '',
    branch: source?.branch ?? 'main',
    path: source?.path ?? '.',
    namespace: source ? (source.namespace ?? '') : defaultNamespace,
    username: source?.username ?? '',
    token: '',
    intervalSeconds: source?.intervalSeconds ?? 300,
    authType: source?.authType ?? 'https',
    sshKnownHosts: '',
    prune: source?.prune ?? false,
    kustomize: source?.kustomize ?? false,
    applyAsAdmin: source?.applyAsAdmin ?? false,
    commitStatus: source?.commitStatus ?? '',
    syncMode: source?.syncMode ?? 'auto',
    refType: source?.refType ?? 'branch',
    clearToken: false,
  }))
  // What is already stored and still usable. Switching the auth type drops
  // the old credential; the server only reuses the credential for the very
  // same repository (a token usually reaches other repos too) and
  // known_hosts for the same scheme + host. Otherwise they are required again.
  const sameAuth = editing && source.authType === form.authType
  const sameHost = sameAuth && repoOrigin(source.repoUrl) !== '' && repoOrigin(source.repoUrl) === repoOrigin(form.repoUrl)
  const storedToken = sameHost && repoPath(source.repoUrl) === repoPath(form.repoUrl) && source.hasToken
  const storedHostKey = sameHost && source.hasHostKey

  const formId = useId()
  // What is saved and what is tested are the same payload.
  const payload = (): SourceFormPayload => ({
    ...form,
    namespace: form.namespace || undefined,
    username: form.username || undefined,
    token: form.clearToken ? undefined : form.token || undefined,
    sshKnownHosts: form.authType === 'ssh' ? form.sshKnownHosts || undefined : undefined,
    clearToken: editing && form.authType === 'https' ? form.clearToken : undefined,
    commitStatus: form.authType === 'https' && !form.clearToken ? form.commitStatus : '',
  })
  // Lists the repository's refs with the typed credential (or, editing, the
  // stored one for the same repository); nothing is cloned nor applied.
  const test = useConnectionTest(
    () => gitopsApi.testGitSource(clusterId, { ...payload(), id: source?.id }),
    JSON.stringify(form),
    !form.repoUrl || form.clearToken,
  )

  function handleSubmit(e: FormEvent) {
    e.preventDefault()
    onSubmit(payload())
  }

  return (
    <Modal
      variant="center"
      onClose={onClose}
      size="md"
      title={title}
      footer={
        <>
          {test.button}
          <Button variant="secondary" onClick={onClose} disabled={pending}>
            {t('clusterAdmin.cancel')}
          </Button>
          <Button type="submit" form={formId} variant="primary" disabled={pending}>
            {submitLabel}
          </Button>
        </>
      }
    >
      <form id={formId} onSubmit={handleSubmit} className="space-y-3">
        {/* At the top: the form scrolls inside its modal, and an error or a
            test result at the bottom would be out of sight. */}
        {error && <Alert tone="danger">{error}</Alert>}
        {test.result}
        <Field label={t('cluster.columns.name')} hint={editing ? t('gitops.nameLocked') : undefined}>
          <Input mono value={form.name} onChange={(e) => setForm((f) => ({ ...f, name: e.target.value }))} required pattern="[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?" placeholder="my-app" disabled={editing} />
        </Field>
        <Field label={t('gitops.repo')}>
          <Input mono value={form.repoUrl} onChange={(e) => setForm((f) => ({ ...f, repoUrl: e.target.value }))} required placeholder="https://github.com/org/repo.git" />
        </Field>
        {/* Full width: a commit hash is 40 characters. */}
        <Field label={t('gitops.ref')} hint={form.refType === 'branch' ? undefined : t('gitops.refPinnedHint')}>
          <div className="flex gap-2">
            <Select
              value={form.refType ?? 'branch'}
              onChange={(e) => {
                const refType = e.target.value as gitopsApi.RefType
                // A branch name is not a tag or a commit: switching type starts empty (main for a branch).
                setForm((f) => ({ ...f, refType, branch: refType === 'branch' ? 'main' : '' }))
              }}
              className="w-32 shrink-0"
              aria-label={t('gitops.refTypeLabel')}
            >
              <option value="branch">{t('gitops.refType.branch')}</option>
              <option value="tag">{t('gitops.refType.tag')}</option>
              <option value="commit">{t('gitops.refType.commit')}</option>
            </Select>
            <Input
              mono
              value={form.branch ?? ''}
              onChange={(e) => setForm((f) => ({ ...f, branch: e.target.value.trim() }))}
              required={form.refType !== 'branch'}
              placeholder={form.refType === 'tag' ? 'v1.2.0' : form.refType === 'commit' ? t('gitops.commitPlaceholder') : 'main'}
            />
          </div>
        </Field>
        <div className="grid grid-cols-2 gap-3">
          <Field label={t('gitops.path')}>
            <Input mono value={form.path ?? ''} onChange={(e) => setForm((f) => ({ ...f, path: e.target.value }))} placeholder="deploy/k8s" />
          </Field>
          <Field label={t('gitops.defaultNamespace')}>
            <Input mono value={form.namespace ?? ''} onChange={(e) => setForm((f) => ({ ...f, namespace: e.target.value }))} placeholder="default" />
          </Field>
        </div>
        <div className="grid grid-cols-2 gap-3">
          <Field label={t('gitops.intervalSeconds')}>
            <Input type="number" min={30} max={86400} value={form.intervalSeconds ?? 300} onChange={(e) => setForm((f) => ({ ...f, intervalSeconds: Number(e.target.value) }))} />
          </Field>
          <Field label={t('gitops.syncMode')}>
            <Select value={form.syncMode ?? 'auto'} onChange={(e) => setForm((f) => ({ ...f, syncMode: e.target.value as gitopsApi.SyncMode }))}>
              <option value="auto">{t('gitops.syncModeAuto')}</option>
              <option value="manual">{t('gitops.syncModeManual')}</option>
            </Select>
          </Field>
        </div>
        <p className="-mt-1 text-xs text-fg-muted">{t('gitops.syncModeHint')}</p>
        <Field label={t('gitops.authType')}>
          <Select value={form.authType ?? 'https'} onChange={(e) => setForm((f) => ({ ...f, authType: e.target.value as 'https' | 'ssh', token: '', clearToken: false, commitStatus: '' }))}>
            <option value="https">HTTPS</option>
            <option value="ssh">SSH</option>
          </Select>
        </Field>
        {form.authType === 'ssh' ? (
          <>
            <Field label={t('gitops.sshKey')} hint={storedToken ? t('gitops.keepSecret') : undefined}>
              <Textarea mono value={form.token ?? ''} onChange={(e) => setForm((f) => ({ ...f, token: e.target.value }))} required={!storedToken} rows={4} placeholder="-----BEGIN OPENSSH PRIVATE KEY-----" />
            </Field>
            <Field label={t('gitops.knownHosts')} hint={storedHostKey ? `${t('gitops.keepSecret')} ${t('gitops.sshHint')}` : t('gitops.sshHint')}>
              <Textarea mono value={form.sshKnownHosts ?? ''} onChange={(e) => setForm((f) => ({ ...f, sshKnownHosts: e.target.value }))} required={!storedHostKey} rows={2} placeholder="github.com ssh-ed25519 AAAA…" className="min-h-16" />
            </Field>
          </>
        ) : (
          <>
            <div className="grid grid-cols-2 gap-3">
              <Field label={t('login.username')}>
                <Input value={form.username ?? ''} onChange={(e) => setForm((f) => ({ ...f, username: e.target.value }))} autoComplete="off" />
              </Field>
              <Field label={t('gitops.token')}>
                <Input type="password" value={form.token ?? ''} onChange={(e) => setForm((f) => ({ ...f, token: e.target.value }))} autoComplete="new-password" disabled={form.clearToken} placeholder={storedToken ? '••••••••' : undefined} />
              </Field>
            </div>
            <p className="text-xs text-fg-muted">
              {t('gitops.tokenHint')}
              {storedToken && ` ${t('gitops.keepSecret')}`}
            </p>
            {storedToken && (
              <Checkbox
                label={t('gitops.clearToken')}
                checked={form.clearToken ?? false}
                onChange={(e) => setForm((f) => ({ ...f, clearToken: e.target.checked, token: '', commitStatus: e.target.checked ? '' : f.commitStatus }))}
              />
            )}
            <Field label={t('gitops.commitStatus')} hint={t('gitops.commitStatusHint')}>
              <Select
                value={form.commitStatus ?? ''}
                disabled={form.clearToken}
                onChange={(e) => setForm((f) => ({ ...f, commitStatus: e.target.value as gitopsApi.CommitStatusProvider | '' }))}
              >
                <option value="">{t('gitops.commitStatusOff')}</option>
                <option value="github">GitHub</option>
                <option value="gitlab">GitLab</option>
                <option value="gitea">Gitea / Forgejo</option>
                <option value="bitbucket">Bitbucket Cloud</option>
              </Select>
            </Field>
          </>
        )}
        <Checkbox label={t('gitops.kustomize')} checked={form.kustomize ?? false} onChange={(e) => setForm((f) => ({ ...f, kustomize: e.target.checked }))} />
        <Checkbox
          label={t('gitops.prune')}
          hint={isAdmin ? t('gitops.pruneHint') : `${t('gitops.pruneHint')} ${t('gitops.pruneAdminOnly')}`}
          checked={form.prune ?? false}
          disabled={!isAdmin}
          onChange={(e) => setForm((f) => ({ ...f, prune: e.target.checked }))}
        />
        <Checkbox
          label={t('gitops.applyAsAdmin')}
          hint={isAdmin ? t('gitops.applyAsAdminHint') : `${t('gitops.applyAsAdminHint')} ${t('gitops.pruneAdminOnly')}`}
          checked={form.applyAsAdmin ?? false}
          disabled={!isAdmin}
          onChange={(e) => setForm((f) => ({ ...f, applyAsAdmin: e.target.checked }))}
        />
      </form>
    </Modal>
  )
}

function WebhookBox({ path, token }: { path: string; token: string }) {
  const { t } = useTranslation()
  const { copy, copiedKey: copied } = useCopy()
  const url = `${window.location.origin}${path}`
  return (
    <div className="mt-3 space-y-2 text-xs">
      <div>
        <span className="text-fg-muted">URL</span>
        <div className="mt-0.5 flex items-center gap-2">
          <code className="flex-1 truncate rounded-md bg-neutral-soft px-2 py-1.5 font-mono">POST {url}</code>
          <Button size="sm" onClick={() => void copy(url, 'url')}>
            <Copy className="h-3.5 w-3.5" aria-hidden="true" />
            {copied === 'url' ? t('common.copied') : t('common.copy')}
          </Button>
        </div>
      </div>
      <div>
        <span className="text-fg-muted">{t('gitops.webhookSecret', { headers: 'X-Webhook-Token / X-Gitlab-Token / HMAC X-Hub-Signature-256' })}</span>
        <div className="mt-0.5 flex items-center gap-2">
          <code className="flex-1 truncate rounded-md bg-neutral-soft px-2 py-1.5 font-mono">{token}</code>
          <Button size="sm" onClick={() => void copy(token, 'token')}>
            <Copy className="h-3.5 w-3.5" aria-hidden="true" />
            {copied === 'token' ? t('common.copied') : t('common.copy')}
          </Button>
        </div>
      </div>
    </div>
  )
}
