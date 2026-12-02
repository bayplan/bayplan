import { useMemo, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { useMutation, useQuery } from '@tanstack/react-query'
import * as fluxApi from '../api/flux'
import { Alert, Button, Checkbox, Field, FieldGroup, Input, Modal, Select, Spinner, Textarea } from './ui'
import { apiErrorText } from '../lib/errors'
import { useFluxOverride } from '../hooks/useFluxOverride'

const SOURCE_KINDS: Record<'Kustomization' | 'HelmRelease', fluxApi.FluxFormKind[]> = {
  Kustomization: ['GitRepository', 'OCIRepository'],
  HelmRelease: ['HelmRepository', 'GitRepository', 'OCIRepository'],
}

const REF_TYPES: Partial<Record<fluxApi.FluxFormKind, string[]>> = {
  GitRepository: ['branch', 'tag', 'semver', 'commit'],
  OCIRepository: ['tag', 'semver', 'digest'],
}

function emptySpec(kind: fluxApi.FluxFormKind, namespace: string): fluxApi.FluxObjectSpec {
  const base = { kind, namespace, name: '', interval: kind === 'HelmRepository' ? '1h' : kind === 'Kustomization' || kind === 'HelmRelease' ? '10m' : '1m' }
  switch (kind) {
    case 'GitRepository':
      return { ...base, url: '', refType: 'branch', ref: 'main' }
    case 'OCIRepository':
      return { ...base, url: '', refType: 'tag', ref: 'latest' }
    case 'HelmRepository':
      return { ...base, url: '', repoType: 'default' }
    case 'Kustomization':
      return { ...base, sourceKind: 'GitRepository', sourceName: '', path: './', prune: true }
    case 'HelmRelease':
      return { ...base, sourceKind: 'HelmRepository', sourceName: '', chart: '' }
  }
}

/**
 * Create or edit a Flux object without writing YAML. Edits only touch the
 * fields shown (server-side apply). Writing needs the admin's identity to be
 * cluster-admin in the cluster: a Kustomization or HelmRelease applies
 * anything as Flux's controllers, so the backend checks it and says so.
 */
export function FluxObjectModal({
  clusterId,
  kind,
  existing,
  sources,
  onClose,
  onSaved,
}: {
  clusterId: number
  kind: fluxApi.FluxFormKind
  /** The object to edit; absent to create one. */
  existing?: fluxApi.FluxResource
  /** The cluster's sources, for the Kustomization/HelmRelease source picker. */
  sources: fluxApi.FluxResource[]
  onClose: () => void
  onSaved: () => void
}) {
  const { t } = useTranslation()
  const withFluxOverride = useFluxOverride()
  const editing = existing !== undefined
  const loaded = useQuery({
    queryKey: ['flux-spec', clusterId, existing?.resource, existing?.namespace, existing?.name],
    queryFn: () => fluxApi.getFluxObjectSpec(clusterId, existing!),
    enabled: editing,
    staleTime: Infinity,
    gcTime: 0,
  })
  const initial = editing ? loaded.data?.spec : emptySpec(kind, 'flux-system')
  if (editing && !initial) {
    return (
      <Modal onClose={onClose} variant="center" size="lg" title={t('fluxForm.editTitle', { kind, name: existing.name })}>
        {loaded.isError ? <Alert tone="danger">{apiErrorText(loaded.error, t('common.error'))}</Alert> : <Spinner />}
      </Modal>
    )
  }
  return <FluxObjectForm clusterId={clusterId} initial={initial!} editing={editing} origin={loaded.data?.origin} sources={sources} onClose={onClose} onSaved={onSaved} withFluxOverride={withFluxOverride} />
}

function FluxObjectForm({
  clusterId,
  initial,
  editing,
  origin,
  sources,
  onClose,
  onSaved,
  withFluxOverride,
}: {
  clusterId: number
  initial: fluxApi.FluxObjectSpec
  editing: boolean
  origin?: fluxApi.Origin
  sources: fluxApi.FluxResource[]
  onClose: () => void
  onSaved: () => void
  withFluxOverride: ReturnType<typeof useFluxOverride>
}) {
  const { t } = useTranslation()
  const [spec, setSpec] = useState<fluxApi.FluxObjectSpec>(initial)
  const [withCreds, setWithCreds] = useState(false)
  const [creds, setCreds] = useState<fluxApi.FluxCredentials>({ username: '', password: '' })
  const set = (patch: Partial<fluxApi.FluxObjectSpec>) => setSpec((s) => ({ ...s, ...patch }))
  const kind = spec.kind
  const isSource = kind === 'GitRepository' || kind === 'OCIRepository' || kind === 'HelmRepository'

  const save = useMutation({
    mutationFn: () => {
      const credentials = withCreds ? creds : undefined
      const body: fluxApi.FluxObjectSpec = credentials && !spec.secretName ? { ...spec, secretName: `${spec.name}-auth` } : spec
      return editing ? withFluxOverride((o) => fluxApi.updateFluxObject(clusterId, body, credentials, o)) : fluxApi.createFluxObject(clusterId, body, credentials)
    },
    onSuccess: onSaved,
  })

  // Sources of the kinds this object takes, as "Kind/namespace/name" options.
  const sourceOptions = useMemo(() => {
    if (kind !== 'Kustomization' && kind !== 'HelmRelease') return []
    const allowed = SOURCE_KINDS[kind]
    return sources.filter((s) => allowed.includes(s.kind as fluxApi.FluxFormKind))
  }, [kind, sources])
  const sourceValue = spec.sourceName ? `${spec.sourceKind}/${spec.sourceNamespace || spec.namespace}/${spec.sourceName}` : ''
  const sourceListed = sourceOptions.some((s) => `${s.kind}/${s.namespace}/${s.name}` === sourceValue)

  const title = editing ? t('fluxForm.editTitle', { kind, name: spec.name }) : t('fluxForm.createTitle', { kind })
  return (
    <Modal
      onClose={onClose}
      variant="center"
      size="lg"
      title={title}
      footer={
        <>
          <Button onClick={onClose}>{t('confirm.cancel')}</Button>
          <Button variant="primary" disabled={save.isPending} onClick={() => save.mutate()}>
            {save.isPending ? t('yaml.applying') : editing ? t('fluxForm.save') : t('fluxForm.create')}
          </Button>
        </>
      }
    >
      <form
        onSubmit={(e) => {
          e.preventDefault()
          save.mutate()
        }}
      >
        <FieldGroup>
          {origin?.owner && <Alert tone="warning">{t('fluxForm.managedBy', { owner: `${origin.owner.kind}/${origin.owner.namespace}/${origin.owner.name}` })}</Alert>}
          <div className="grid grid-cols-2 gap-3">
            <Field label={t('fluxForm.namespace')}>
              <Input mono value={spec.namespace} disabled={editing} onChange={(e) => set({ namespace: e.target.value.trim() })} required />
            </Field>
            <Field label={t('fluxForm.name')}>
              <Input mono value={spec.name} disabled={editing} onChange={(e) => set({ name: e.target.value.trim() })} required placeholder="my-app" />
            </Field>
          </div>

          {isSource && (
            <Field label={t('fluxForm.url')} hint={t(`fluxForm.urlHint.${kind === 'HelmRepository' && spec.repoType === 'oci' ? 'HelmOCI' : kind}`)}>
              <Input mono value={spec.url ?? ''} onChange={(e) => set({ url: e.target.value.trim() })} required />
            </Field>
          )}
          {kind === 'HelmRepository' && (
            <Field label={t('fluxForm.repoType')}>
              <Select value={spec.repoType ?? 'default'} onChange={(e) => set({ repoType: e.target.value })}>
                <option value="default">{t('fluxForm.repoTypeDefault')}</option>
                <option value="oci">OCI</option>
              </Select>
            </Field>
          )}
          {REF_TYPES[kind] && (
            <Field label={t('fluxForm.ref')}>
              <div className="flex gap-2">
                <Select value={spec.refType} onChange={(e) => set({ refType: e.target.value, ref: '' })} className="w-32 shrink-0" aria-label={t('fluxForm.refType')}>
                  {REF_TYPES[kind]!.map((r) => (
                    <option key={r} value={r}>
                      {t(`fluxForm.refTypes.${r}`)}
                    </option>
                  ))}
                </Select>
                <Input mono value={spec.ref ?? ''} onChange={(e) => set({ ref: e.target.value.trim() })} required />
              </div>
            </Field>
          )}

          {(kind === 'Kustomization' || kind === 'HelmRelease') && (
            <Field label={t('fluxForm.source')} hint={sourceOptions.length === 0 ? t('fluxForm.noSources') : undefined}>
              <Select
                value={sourceValue}
                onChange={(e) => {
                  const [sk, sns, sn] = e.target.value.split('/')
                  set({ sourceKind: sk, sourceNamespace: sns === spec.namespace ? '' : sns, sourceName: sn })
                }}
                required
              >
                <option value="">—</option>
                {!sourceListed && sourceValue && <option value={sourceValue}>{sourceValue}</option>}
                {sourceOptions.map((s) => {
                  const v = `${s.kind}/${s.namespace}/${s.name}`
                  return (
                    <option key={v} value={v}>
                      {v}
                    </option>
                  )
                })}
              </Select>
            </Field>
          )}
          {kind === 'Kustomization' && (
            <Field label={t('fluxForm.path')} hint={t('fluxForm.pathHint')}>
              <Input mono value={spec.path ?? ''} onChange={(e) => set({ path: e.target.value.trim() })} placeholder="./deploy" />
            </Field>
          )}
          {kind === 'HelmRelease' && spec.sourceKind !== 'OCIRepository' && (
            <div className="grid grid-cols-2 gap-3">
              <Field label={t('fluxForm.chart')} hint={spec.sourceKind === 'GitRepository' ? t('fluxForm.chartGitHint') : undefined}>
                <Input mono value={spec.chart ?? ''} onChange={(e) => set({ chart: e.target.value.trim() })} required />
              </Field>
              <Field label={t('fluxForm.version')} hint={t('fluxForm.versionHint')}>
                <Input mono value={spec.version ?? ''} onChange={(e) => set({ version: e.target.value.trim() })} placeholder="*" />
              </Field>
            </div>
          )}
          {(kind === 'Kustomization' || kind === 'HelmRelease') && (
            <div className="grid grid-cols-2 gap-3">
              <Field label={t('fluxForm.targetNamespace')} hint={t('fluxForm.targetNamespaceHint')}>
                <Input mono value={spec.targetNamespace ?? ''} onChange={(e) => set({ targetNamespace: e.target.value.trim() })} />
              </Field>
              {kind === 'HelmRelease' ? (
                <Field label={t('fluxForm.releaseName')}>
                  <Input mono value={spec.releaseName ?? ''} onChange={(e) => set({ releaseName: e.target.value.trim() })} placeholder={spec.name} />
                </Field>
              ) : (
                <div />
              )}
            </div>
          )}
          {kind === 'HelmRelease' && (
            <Field label={t('fluxForm.values')}>
              <Textarea mono rows={8} value={spec.values ?? ''} onChange={(e) => set({ values: e.target.value })} placeholder="replicaCount: 2" />
            </Field>
          )}
          {kind === 'Kustomization' && (
            <div className="space-y-2">
              <Checkbox label={t('fluxForm.prune')} hint={t('fluxForm.pruneHint')} checked={spec.prune ?? false} onChange={(e) => set({ prune: e.target.checked })} />
              <Checkbox label={t('fluxForm.wait')} hint={t('fluxForm.waitHint')} checked={spec.wait ?? false} onChange={(e) => set({ wait: e.target.checked })} />
            </div>
          )}
          <Field label={t('fluxForm.interval')} hint={t('fluxForm.intervalHint')}>
            <Input mono value={spec.interval} onChange={(e) => set({ interval: e.target.value.trim() })} required className="w-32" />
          </Field>

          {isSource && (
            <div className="space-y-2 rounded-md border border-border p-3">
              <Field label={t('fluxForm.secretName')} hint={t('fluxForm.secretNameHint')}>
                <Input mono value={spec.secretName ?? ''} onChange={(e) => set({ secretName: e.target.value.trim() })} placeholder={withCreds ? `${spec.name || 'my-app'}-auth` : ''} />
              </Field>
              <Checkbox label={editing ? t('fluxForm.replaceCredentials') : t('fluxForm.setCredentials')} hint={t('fluxForm.credentialsHint')} checked={withCreds} onChange={(e) => setWithCreds(e.target.checked)} />
              {withCreds && (
                <div className="grid grid-cols-2 gap-3">
                  <Field label={t('fluxForm.username')}>
                    <Input value={creds.username} onChange={(e) => setCreds((c) => ({ ...c, username: e.target.value }))} autoComplete="off" required />
                  </Field>
                  <Field label={t('fluxForm.password')}>
                    <Input type="password" value={creds.password} onChange={(e) => setCreds((c) => ({ ...c, password: e.target.value }))} autoComplete="new-password" required />
                  </Field>
                </div>
              )}
            </div>
          )}
          <p className="text-xs text-fg-muted">{t('fluxForm.clusterAdminNote')}</p>
          {save.isError && <Alert tone="danger">{apiErrorText(save.error, t('fluxForm.error'))}</Alert>}
        </FieldGroup>
      </form>
    </Modal>
  )
}

/**
 * Deleting a Flux object. A Kustomization with prune deletes what it applied,
 * and a HelmRelease uninstalls its release, unless "keep" is ticked: the
 * backend suspends it first and Flux then lets it go without touching what it
 * deployed. A source can take along the credentials Secret Bayplan made for it.
 */
export function FluxDeleteModal({ clusterId, resource, onClose, onDeleted }: { clusterId: number; resource: fluxApi.FluxResource; onClose: () => void; onDeleted: () => void }) {
  const { t } = useTranslation()
  const withFluxOverride = useFluxOverride()
  const deploys = resource.resource === 'kustomizations' || resource.resource === 'helmreleases'
  const destructive = resource.resource === 'helmreleases' || (resource.resource === 'kustomizations' && resource.prune)
  const [keep, setKeep] = useState(true)
  const [deleteSecret, setDeleteSecret] = useState(true)
  const del = useMutation({
    mutationFn: () => withFluxOverride((o) => fluxApi.deleteFluxObject(clusterId, resource, { keep: deploys && keep, deleteSecret: !deploys && deleteSecret, fluxOverride: o })),
    onSuccess: onDeleted,
  })
  return (
    <Modal
      onClose={onClose}
      variant="center"
      size="md"
      title={t('fluxForm.deleteTitle', { kind: resource.kind, name: resource.name })}
      footer={
        <>
          <Button onClick={onClose}>{t('confirm.cancel')}</Button>
          <Button variant="danger" disabled={del.isPending} onClick={() => del.mutate()}>
            {t('clusterAdmin.delete')}
          </Button>
        </>
      }
    >
      <div className="space-y-3 text-sm">
        {deploys ? (
          <>
            {destructive && !keep && (
              <Alert tone="danger">{resource.resource === 'helmreleases' ? t('fluxForm.deleteUninstalls') : t('fluxForm.deletePrunes')}</Alert>
            )}
            <Checkbox
              label={t('fluxForm.deleteKeep')}
              hint={resource.resource === 'helmreleases' ? t('fluxForm.deleteKeepHelmHint') : t('fluxForm.deleteKeepHint')}
              checked={keep}
              onChange={(e) => setKeep(e.target.checked)}
            />
          </>
        ) : (
          <>
            <p className="text-fg-muted">{t('fluxForm.deleteSourceIntro')}</p>
            <Checkbox label={t('fluxForm.deleteSecret')} hint={t('fluxForm.deleteSecretHint')} checked={deleteSecret} onChange={(e) => setDeleteSecret(e.target.checked)} />
          </>
        )}
        {del.isError && <Alert tone="danger">{apiErrorText(del.error, t('fluxForm.error'))}</Alert>}
      </div>
    </Modal>
  )
}
