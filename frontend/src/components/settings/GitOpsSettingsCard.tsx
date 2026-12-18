import { useState, type FormEvent } from 'react'
import { useTranslation } from 'react-i18next'
import { useMutation, useQuery } from '@tanstack/react-query'
import { Plus, Trash2 } from 'lucide-react'
import * as settingsApi from '../../api/settings'
import { listClusters } from '../../api/clusters'
import { Alert, Button, Card, Field, Input, Select } from '../ui'
import { apiErrorText } from '../../lib/errors'

interface ScopeForm {
  own: string
  platform: string
  ownName: string
  platformName: string
  /** Who may force a write on what Flux applies; '' = inherit (cluster rows). */
  override: '' | settingsApi.FluxOverridePolicy
}

interface OverrideRow extends ScopeForm {
  clusterId: string
}

const OVERRIDE_POLICIES: settingsApi.FluxOverridePolicy[] = ['admins-not-platform', 'admins', 'nobody']

const toText = (list?: string[] | null) => (list ?? []).join(', ')

function formFrom(initial: settingsApi.GitOpsSettings): { global: ScopeForm; rows: OverrideRow[] } {
  return {
    global: {
      own: toText(initial.ownNamespaces),
      platform: toText(initial.platformNamespaces),
      ownName: initial.ownName ?? '',
      platformName: initial.platformName ?? '',
      override: initial.override ?? 'admins-not-platform',
    },
    rows: Object.entries(initial.clusters ?? {}).map(([clusterId, s]) => ({
      clusterId,
      own: toText(s.ownNamespaces),
      platform: toText(s.platformNamespaces),
      ownName: s.ownName ?? '',
      platformName: s.platformName ?? '',
      override: s.override ?? '',
    })),
  }
}

/** "a, b c" -> ["a","b","c"]; null for an empty field when `emptyIsInherit`. */
function toList(text: string, emptyIsInherit: boolean): string[] | null {
  const items = text.split(/[\s,]+/).map((s) => s.trim()).filter(Boolean)
  return items.length === 0 && emptyIsInherit ? null : items
}

/**
 * Origin of the objects (k8s/origin.go): which namespaces hold the team's
 * own Flux Kustomizations/HelmReleases and which the platform's. Changes apply
 * at once to the badges and the guard's messages. A cluster override only
 * replaces what it fills in. The form is initialized once: after saving it
 * already shows what was saved, and remounting it on every refetch would
 * also wipe the "saved" notice.
 */
export function GitOpsSettingsCard({ initial, onSaved }: { initial: settingsApi.GitOpsSettings; onSaved: () => void }) {
  const { t } = useTranslation()
  const clustersQuery = useQuery({ queryKey: ['clusters'], queryFn: listClusters })
  const clusters = (clustersQuery.data ?? []).filter((c) => c.kind !== 'docker')
  const [global, setGlobal] = useState<ScopeForm>(() => formFrom(initial).global)
  const [rows, setRows] = useState<OverrideRow[]>(() => formFrom(initial).rows)
  const [error, setError] = useState<string | null>(null)
  const [saved, setSaved] = useState(false)

  const mutation = useMutation({
    mutationFn: settingsApi.updateGitOps,
    onSuccess: () => {
      setError(null)
      setSaved(true)
      onSaved()
    },
    onError: (err) => {
      setSaved(false)
      setError(apiErrorText(err, t('settings.saveError')))
    },
  })

  function handleSubmit(e: FormEvent) {
    e.preventDefault()
    setSaved(false)
    const overrides: Record<string, settingsApi.GitOpsScope> = {}
    for (const r of rows) {
      if (!r.clusterId) continue
      overrides[r.clusterId] = {
        ownNamespaces: toList(r.own, true),
        platformNamespaces: toList(r.platform, true),
        ownName: r.ownName.trim() || undefined,
        platformName: r.platformName.trim() || undefined,
        override: r.override || undefined,
      }
    }
    mutation.mutate({
      ownNamespaces: toList(global.own, false),
      platformNamespaces: toList(global.platform, false),
      ownName: global.ownName.trim() || undefined,
      platformName: global.platformName.trim() || undefined,
      override: global.override || undefined,
      clusters: overrides,
    })
  }

  const scopeFields = (value: ScopeForm, set: (patch: Partial<ScopeForm>) => void, inherit: boolean) => (
    <div className="grid gap-3 sm:grid-cols-2">
      <Field label={t('settings.gitops.ownNamespaces')} hint={inherit ? t('settings.gitops.inheritHint') : t('settings.gitops.listHint')}>
        <Input mono value={value.own} onChange={(e) => set({ own: e.target.value })} placeholder={inherit ? '' : 'team-gitops'} />
      </Field>
      <Field label={t('settings.gitops.platformNamespaces')} hint={inherit ? t('settings.gitops.inheritHint') : t('settings.gitops.listHint')}>
        <Input mono value={value.platform} onChange={(e) => set({ platform: e.target.value })} placeholder={inherit ? '' : 'platform-system, platform-flux'} />
      </Field>
      <Field label={t('settings.gitops.ownName')}>
        <Input value={value.ownName} maxLength={64} onChange={(e) => set({ ownName: e.target.value })} placeholder="Team GitOps" />
      </Field>
      <Field label={t('settings.gitops.platformName')}>
        <Input value={value.platformName} maxLength={64} onChange={(e) => set({ platformName: e.target.value })} placeholder="platform" />
      </Field>
      <Field label={t('settings.gitops.override')} hint={t(`settings.gitops.overrideHint.${value.override || 'inherit'}`)} className="sm:col-span-2">
        <Select value={value.override} onChange={(e) => set({ override: e.target.value as ScopeForm['override'] })}>
          {inherit && <option value="">{t('settings.gitops.inherit')}</option>}
          {OVERRIDE_POLICIES.map((p) => (
            <option key={p} value={p}>
              {t(`settings.gitops.overridePolicy.${p}`)}
            </option>
          ))}
        </Select>
      </Field>
    </div>
  )

  return (
    <Card className="p-5">
      <h2 className="text-base font-semibold">{t('settings.gitops.title')}</h2>
      <p className="mt-1 text-sm text-fg-muted">{t('settings.gitops.hint')}</p>
      <form onSubmit={handleSubmit} className="mt-4 space-y-5">
        {scopeFields(global, (p) => setGlobal((g) => ({ ...g, ...p })), false)}

        <div className="space-y-3">
          <div className="flex items-center justify-between gap-2">
            <h3 className="text-sm font-medium">{t('settings.gitops.overrides')}</h3>
            <Button
              size="sm"
              onClick={() => setRows((rs) => [...rs, { clusterId: '', own: '', platform: '', ownName: '', platformName: '', override: '' }])}
            >
              <Plus aria-hidden="true" />
              {t('settings.gitops.addOverride')}
            </Button>
          </div>
          {rows.length === 0 && <p className="text-xs text-fg-muted">{t('settings.gitops.noOverrides')}</p>}
          {rows.map((r, i) => {
            const set = (patch: Partial<OverrideRow>) => setRows((rs) => rs.map((x, j) => (j === i ? { ...x, ...patch } : x)))
            return (
              <div key={i} className="space-y-3 rounded-md border border-border p-3">
                <div className="flex items-end gap-2">
                  <Field label={t('settings.gitops.cluster')} className="flex-1">
                    <Select value={r.clusterId} onChange={(e) => set({ clusterId: e.target.value })} required>
                      <option value="">—</option>
                      {clusters.map((c) => (
                        <option key={c.id} value={String(c.id)} disabled={rows.some((x, j) => j !== i && x.clusterId === String(c.id))}>
                          {c.displayName}
                        </option>
                      ))}
                    </Select>
                  </Field>
                  <Button size="sm" variant="ghost" onClick={() => setRows((rs) => rs.filter((_, j) => j !== i))} aria-label={t('settings.gitops.removeOverride')}>
                    <Trash2 aria-hidden="true" />
                  </Button>
                </div>
                {scopeFields(r, set, true)}
              </div>
            )
          })}
        </div>

        {error && <Alert tone="danger">{error}</Alert>}
        {saved && <Alert tone="success">{t('settings.saved')}</Alert>}
        <Button type="submit" variant="primary" disabled={mutation.isPending}>
          {t('settings.save')}
        </Button>
      </form>
    </Card>
  )
}
