import { useMemo, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { useMutation, useQuery } from '@tanstack/react-query'
import { Plus, Trash2 } from 'lucide-react'
import * as gw from '../api/gatewayapi'
import * as resources from '../api/resources'
import type { Origin } from '../api/flux'
import { Alert, Badge, Button, Field, FieldGroup, Input, Modal, Select, Spinner } from './ui'
import { apiErrorText } from '../lib/errors'
import { useFluxOverride } from '../hooks/useFluxOverride'

const METHODS = ['GET', 'HEAD', 'POST', 'PUT', 'DELETE', 'PATCH', 'OPTIONS', 'CONNECT', 'TRACE']
const PATH_TYPES: gw.PathMatchType[] = ['PathPrefix', 'Exact', 'RegularExpression']
const ICON = 'h-4 w-4'

function emptyRule(): gw.HTTPRouteRule {
  return { source: -1, matches: [{ pathType: 'PathPrefix', pathValue: '/' }], backends: [{ name: '', port: 80 }] }
}

/**
 * Create or edit an HTTPRoute without writing YAML: its Gateways (and
 * listener), hostnames, and rules with their matches and weighted backends
 * (a canary is two backends with weights). The server rebuilds the route on
 * top of the existing one, so what the form does not show (filters, timeouts,
 * a backend's filters, a backend of another kind) is kept: each rule says so.
 */
export function HTTPRouteModal({
  clusterId,
  existing,
  defaultNamespace,
  onClose,
  onSaved,
}: {
  clusterId: number
  /** The route to edit; absent to create one. */
  existing?: { namespace: string; name: string }
  /** Namespace preselected when creating (the page's filter). */
  defaultNamespace?: string
  onClose: () => void
  onSaved: () => void
}) {
  const { t } = useTranslation()
  const editing = existing !== undefined
  const loaded = useQuery({
    queryKey: ['httproute-form', clusterId, existing?.namespace, existing?.name],
    queryFn: () => gw.getHTTPRouteForm(clusterId, existing!.namespace, existing!.name),
    enabled: editing,
    staleTime: Infinity,
    gcTime: 0,
  })
  if (editing && !loaded.data) {
    return (
      <Modal onClose={onClose} variant="center" size="xl" title={t('routeForm.editTitle', { name: existing.name })}>
        {loaded.isError ? <Alert tone="danger">{apiErrorText(loaded.error, t('common.error'))}</Alert> : <Spinner />}
      </Modal>
    )
  }
  const initial: gw.HTTPRouteSpec = loaded.data?.spec ?? { namespace: defaultNamespace ?? 'default', name: '', parents: [{ name: '' }], hostnames: [], rules: [emptyRule()] }
  return <HTTPRouteForm clusterId={clusterId} initial={initial} editing={editing} origin={loaded.data?.origin} onClose={onClose} onSaved={onSaved} />
}

function HTTPRouteForm({
  clusterId,
  initial,
  editing,
  origin,
  onClose,
  onSaved,
}: {
  clusterId: number
  initial: gw.HTTPRouteSpec
  editing: boolean
  origin?: Origin
  onClose: () => void
  onSaved: () => void
}) {
  const { t } = useTranslation()
  const withFluxOverride = useFluxOverride()
  const [spec, setSpec] = useState<gw.HTTPRouteSpec>(initial)
  const [hostsText, setHostsText] = useState(initial.hostnames.join(', '))
  const [checked, setChecked] = useState(false)
  const set = (patch: Partial<gw.HTTPRouteSpec>) => {
    setChecked(false)
    setSpec((s) => ({ ...s, ...patch }))
  }
  const setRule = (i: number, patch: Partial<gw.HTTPRouteRule>) => set({ rules: spec.rules.map((r, j) => (j === i ? { ...r, ...patch } : r)) })

  const namespacesQuery = useQuery({ queryKey: ['namespaces', clusterId], queryFn: () => resources.listNamespaces(clusterId), enabled: !editing })
  // Every Gateway of the cluster: a route usually attaches to a shared one in
  // another namespace (allowedRoutes decides whether it may).
  const gatewaysQuery = useQuery({ queryKey: ['gateways', clusterId, ''], queryFn: () => resources.listKind<resources.GatewaySummary>(clusterId, 'gateways', []) })
  const servicesQuery = useQuery({ queryKey: ['services', clusterId, ''], queryFn: () => resources.listServices(clusterId, []) })
  const gateways = useMemo(() => gatewaysQuery.data ?? [], [gatewaysQuery.data])
  // The route's own namespace first: a backend elsewhere needs a ReferenceGrant.
  const services = useMemo(
    () =>
      [...(servicesQuery.data ?? [])].sort(
        (a, b) => Number(b.namespace === spec.namespace) - Number(a.namespace === spec.namespace) || a.namespace.localeCompare(b.namespace) || a.name.localeCompare(b.name),
      ),
    [servicesQuery.data, spec.namespace],
  )

  const body = (): gw.HTTPRouteSpec => ({
    ...spec,
    hostnames: hostsText
      .split(/[\s,]+/)
      .map((h) => h.trim())
      .filter(Boolean),
  })
  const apply = (dryRun: boolean) => withFluxOverride((o) => gw.applyHTTPRouteForm(clusterId, body(), { create: !editing, dryRun, fluxOverride: o }))
  // The message shown is the one of the last run: an old Save error must
  // not hide a Check that passed afterwards.
  const [lastRun, setLastRun] = useState<'check' | 'save'>('check')
  const check = useMutation({ mutationFn: () => apply(true), onMutate: () => setLastRun('check'), onSuccess: () => setChecked(true) })
  const save = useMutation({ mutationFn: () => apply(false), onMutate: () => setLastRun('save'), onSuccess: onSaved })
  const error = lastRun === 'save' ? save.error : check.error
  // The buttons live in the modal footer, outside the form: the browser's
  // own check of the required fields runs only when asked.
  const formRef = useRef<HTMLFormElement>(null)
  const validForm = () => formRef.current?.reportValidity() ?? true

  // Hostnames the chosen listeners accept: a hint, the Gateway has the last word.
  const listenerHosts = useMemo(() => {
    const out = new Set<string>()
    for (const p of spec.parents) {
      const g = gateways.find((x) => x.name === p.name && x.namespace === (p.namespace || spec.namespace))
      for (const line of g?.listeners ?? []) {
        if (p.sectionName && gw.listenerName(line) !== p.sectionName) continue
        const host = line.split(' ')[2]
        if (host) out.add(host)
      }
    }
    return [...out]
  }, [spec.parents, spec.namespace, gateways])

  const title = editing ? t('routeForm.editTitle', { name: spec.name }) : t('routeForm.createTitle')
  return (
    <Modal
      onClose={onClose}
      variant="center"
      size="xl"
      title={title}
      footer={
        <>
          <Button onClick={onClose}>{t('confirm.cancel')}</Button>
          <Button disabled={check.isPending || save.isPending} onClick={() => validForm() && check.mutate()}>
            {t('routeForm.check')}
          </Button>
          <Button variant="primary" disabled={save.isPending} onClick={() => validForm() && save.mutate()}>
            {save.isPending ? t('yaml.applying') : editing ? t('routeForm.save') : t('routeForm.create')}
          </Button>
        </>
      }
    >
      <form
        ref={formRef}
        onSubmit={(e) => {
          e.preventDefault()
          save.mutate()
        }}
      >
        <FieldGroup>
          {origin?.owner && <Alert tone="warning">{t('fluxForm.managedBy', { owner: `${origin.owner.kind}/${origin.owner.namespace}/${origin.owner.name}` })}</Alert>}
          <div className="grid grid-cols-2 gap-3">
            <Field label={t('routeForm.namespace')}>
              {editing ? (
                <Input mono value={spec.namespace} disabled />
              ) : (
                <Select
                  value={spec.namespace}
                  onChange={(e) => {
                    // Backends picked in the old namespace keep pointing there:
                    // "same namespace as the route" would otherwise follow the
                    // change to Services of the same name elsewhere.
                    const prev = spec.namespace
                    set({
                      namespace: e.target.value,
                      rules: spec.rules.map((rl) => ({ ...rl, backends: rl.backends.map((b) => (b.namespace ? b : { ...b, namespace: prev })) })),
                    })
                  }}
                  required
                >
                  {!(namespacesQuery.data ?? []).some((n) => n.name === spec.namespace) && <option value={spec.namespace}>{spec.namespace}</option>}
                  {(namespacesQuery.data ?? []).map((n) => (
                    <option key={n.name} value={n.name}>
                      {n.name}
                    </option>
                  ))}
                </Select>
              )}
            </Field>
            <Field label={t('routeForm.name')}>
              <Input mono value={spec.name} disabled={editing} onChange={(e) => set({ name: e.target.value.trim() })} required placeholder="shop" />
            </Field>
          </div>

          <section className="space-y-2">
            <h3 className="text-sm font-medium">{t('routeForm.gateways')}</h3>
            {spec.parents.map((p, i) => {
              const setParent = (patch: Partial<gw.HTTPRouteParent>) => set({ parents: spec.parents.map((x, j) => (j === i ? { ...x, ...patch } : x)) })
              const remove = () => set({ parents: spec.parents.filter((_, j) => j !== i) })
              if (p.kind && p.kind !== 'Gateway') {
                return (
                  <div key={i} className="flex items-center gap-2 text-xs text-fg-muted">
                    <Badge tone="neutral">{p.kind}</Badge>
                    <span className="font-mono">{`${p.namespace || spec.namespace}/${p.name}`}</span>
                    <span>{t('routeForm.keptParent')}</span>
                  </div>
                )
              }
              const value = p.name ? `${p.namespace || spec.namespace}/${p.name}` : ''
              const listed = gateways.some((g) => `${g.namespace}/${g.name}` === value)
              const chosen = gateways.find((g) => `${g.namespace}/${g.name}` === value)
              return (
                <div key={i} className="flex gap-2">
                  <Select
                    aria-label={t('routeForm.gateway')}
                    value={value}
                    onChange={(e) => {
                      const [ns, name] = e.target.value.split('/')
                      // Listener and port belong to the old Gateway.
                      setParent({ namespace: ns, name, sectionName: '', port: undefined })
                    }}
                    required
                  >
                    <option value="">—</option>
                    {!listed && value && <option value={value}>{value}</option>}
                    {gateways.map((g) => (
                      <option key={`${g.namespace}/${g.name}`} value={`${g.namespace}/${g.name}`}>
                        {`${g.namespace}/${g.name}`}
                      </option>
                    ))}
                  </Select>
                  <Select aria-label={t('routeForm.listener')} className="w-72 shrink-0" value={p.sectionName ?? ''} onChange={(e) => setParent({ sectionName: e.target.value })}>
                    <option value="">{t('routeForm.allListeners')}</option>
                    {p.sectionName && !(chosen?.listeners ?? []).some((l) => gw.listenerName(l) === p.sectionName) && <option value={p.sectionName}>{p.sectionName}</option>}
                    {(chosen?.listeners ?? []).map((l) => (
                      <option key={l} value={gw.listenerName(l)}>
                        {l}
                      </option>
                    ))}
                  </Select>
                  <Button variant="ghost" aria-label={t('routeForm.remove')} disabled={!editing && spec.parents.length === 1} onClick={remove}>
                    <Trash2 className={ICON} />
                  </Button>
                </div>
              )
            })}
            {gatewaysQuery.isSuccess && gateways.length === 0 && <p className="text-xs text-fg-muted">{t('routeForm.noGateways')}</p>}
            <Button size="sm" variant="ghost" onClick={() => set({ parents: [...spec.parents, { name: '' }] })}>
              <Plus className={ICON} /> {t('routeForm.addGateway')}
            </Button>
          </section>

          <Field label={t('routeForm.hostnames')} hint={listenerHosts.length > 0 ? t('routeForm.hostnamesHint', { hosts: listenerHosts.join(', ') }) : t('routeForm.hostnamesEmpty')}>
            <Input
              mono
              value={hostsText}
              onChange={(e) => {
                setChecked(false)
                setHostsText(e.target.value)
              }}
              placeholder="shop.example.com"
            />
          </Field>

          <section className="space-y-3">
            <h3 className="text-sm font-medium">{t('routeForm.rules')}</h3>
            {spec.rules.map((rule, i) => (
              <RuleEditor
                key={i}
                index={i}
                rule={rule}
                routeNamespace={spec.namespace}
                services={services}
                onChange={(patch) => setRule(i, patch)}
                onRemove={spec.rules.length > 1 ? () => set({ rules: spec.rules.filter((_, j) => j !== i) }) : undefined}
              />
            ))}
            <Button size="sm" variant="ghost" onClick={() => set({ rules: [...spec.rules, emptyRule()] })}>
              <Plus className={ICON} /> {t('routeForm.addRule')}
            </Button>
          </section>

          {checked && !error && <Alert tone="success">{t('routeForm.checked')}</Alert>}
          {error && <Alert tone="danger">{apiErrorText(error, t('routeForm.error'))}</Alert>}
        </FieldGroup>
      </form>
    </Modal>
  )
}

function RuleEditor({
  index,
  rule,
  routeNamespace,
  services,
  onChange,
  onRemove,
}: {
  index: number
  rule: gw.HTTPRouteRule
  routeNamespace: string
  services: resources.ServiceSummary[]
  onChange: (patch: Partial<gw.HTTPRouteRule>) => void
  onRemove?: () => void
}) {
  const { t } = useTranslation()
  const shares = gw.weightShares(rule.backends)
  const setMatch = (i: number, patch: Partial<gw.HTTPRouteMatch>) => onChange({ matches: rule.matches.map((m, j) => (j === i ? { ...m, ...patch } : m)) })
  const setBackend = (i: number, patch: Partial<gw.HTTPRouteBackend>) =>
    onChange({
      backends: rule.backends.map((b, j) =>
        j !== i ? b : { ...b, ...patch, filtersOf: b.hasFilters ? (b.filtersOf ?? gw.backendKey(b, routeNamespace)) : undefined },
      ),
    })

  return (
    <div className="space-y-3 rounded-md border border-border p-3">
      <div className="flex items-center justify-between gap-2">
        <span className="text-xs font-medium uppercase tracking-wide text-fg-muted">{t('routeForm.rule', { n: index + 1 })}</span>
        {onRemove && (
          <Button size="sm" variant="ghost" onClick={onRemove}>
            <Trash2 className={ICON} /> {t('routeForm.removeRule')}
          </Button>
        )}
      </div>
      {(rule.kept?.length ?? 0) > 0 && <p className="text-xs text-fg-muted">{t('routeForm.keptFields', { fields: rule.kept!.join(', ') })}</p>}

      <div className="space-y-2">
        <span className="text-xs text-fg-muted">{rule.matches.length === 0 ? t('routeForm.matchAll') : t('routeForm.matches')}</span>
        {rule.matches.map((m, i) => (
          <MatchEditor key={i} match={m} onChange={(patch) => setMatch(i, patch)} onRemove={() => onChange({ matches: rule.matches.filter((_, j) => j !== i) })} />
        ))}
        <Button size="sm" variant="ghost" onClick={() => onChange({ matches: [...rule.matches, { pathType: 'PathPrefix', pathValue: '/' }] })}>
          <Plus className={ICON} /> {t('routeForm.addMatch')}
        </Button>
      </div>

      <div className="space-y-2">
        <span className="text-xs text-fg-muted">{t('routeForm.backends')}</span>
        {rule.backends.map((b, i) => {
          const remove = () => onChange({ backends: rule.backends.filter((_, j) => j !== i) })
          if (b.kind && b.kind !== 'Service') {
            return (
              <div key={i} className="flex items-center gap-2 text-xs text-fg-muted">
                <Badge tone="neutral">{b.kind}</Badge>
                <span className="font-mono">{`${b.namespace || routeNamespace}/${b.name}`}</span>
                <span>{t('routeForm.keptBackend')}</span>
              </div>
            )
          }
          const value = b.name ? `${b.namespace || routeNamespace}/${b.name}` : ''
          const svc = services.find((s) => `${s.namespace}/${s.name}` === value)
          const ports = svc ? gw.servicePorts(svc.ports) : []
          return (
            <div key={i} className="flex items-center gap-2">
              <Select
                aria-label={t('routeForm.service')}
                value={value}
                onChange={(e) => {
                  const [ns, name] = e.target.value.split('/')
                  const next = services.find((s) => s.namespace === ns && s.name === name)
                  setBackend(i, { namespace: ns === routeNamespace ? '' : ns, name, port: next ? (gw.servicePorts(next.ports)[0] ?? b.port) : b.port })
                }}
                required
              >
                <option value="">—</option>
                {value && !svc && <option value={value}>{value}</option>}
                {services.map((s) => (
                  <option key={`${s.namespace}/${s.name}`} value={`${s.namespace}/${s.name}`}>
                    {s.namespace === routeNamespace ? s.name : `${s.namespace}/${s.name}`}
                  </option>
                ))}
              </Select>
              <Input
                mono
                type="number"
                min={1}
                max={65535}
                className="w-24 shrink-0"
                aria-label={t('routeForm.port')}
                list={ports.length > 0 ? `ports-${index}-${i}` : undefined}
                value={b.port ?? ''}
                onChange={(e) => setBackend(i, { port: e.target.value === '' ? undefined : Math.max(0, Math.trunc(Number(e.target.value))) })}
                required
              />
              {ports.length > 0 && (
                <datalist id={`ports-${index}-${i}`}>
                  {ports.map((p) => (
                    <option key={p} value={p} />
                  ))}
                </datalist>
              )}
              <Input
                mono
                type="number"
                min={0}
                step={1}
                className="w-24 shrink-0"
                aria-label={t('routeForm.weight')}
                placeholder="1"
                value={b.weight ?? ''}
                // Whole numbers only: the API's weight is an integer, and 1.5 would
                // fail the whole request instead of this field.
                onChange={(e) => setBackend(i, { weight: e.target.value === '' ? undefined : Math.max(0, Math.trunc(Number(e.target.value))) })}
              />
              <span className="w-12 shrink-0 text-right text-xs tabular-nums text-fg-muted">{rule.backends.length > 1 ? `${shares[i]}%` : ''}</span>
              {b.hasFilters &&
                (b.filtersOf === undefined || b.filtersOf === gw.backendKey(b, routeNamespace) ? (
                  <Badge tone="neutral">{t('routeForm.filtersKept')}</Badge>
                ) : (
                  <Badge tone="warning">{t('routeForm.filtersDropped')}</Badge>
                ))}
              <Button variant="ghost" aria-label={t('routeForm.remove')} onClick={remove}>
                <Trash2 className={ICON} />
              </Button>
            </div>
          )
        })}
        <Button size="sm" variant="ghost" onClick={() => onChange({ backends: [...rule.backends, { name: '', port: 80 }] })}>
          <Plus className={ICON} /> {t('routeForm.addBackend')}
        </Button>
        {rule.backends.length > 1 && <p className="text-xs text-fg-muted">{t('routeForm.weightHint')}</p>}
      </div>
    </div>
  )
}

/** One match: path, method, and header / query parameter conditions. */
function MatchEditor({ match, onChange, onRemove }: { match: gw.HTTPRouteMatch; onChange: (patch: Partial<gw.HTTPRouteMatch>) => void; onRemove: () => void }) {
  const { t } = useTranslation()
  type Cond = gw.HTTPValueMatch & { where: 'header' | 'query' }
  const conds: Cond[] = [...(match.headers ?? []).map((h) => ({ ...h, where: 'header' as const })), ...(match.queryParams ?? []).map((q) => ({ ...q, where: 'query' as const }))]
  const strip = (c: Cond): gw.HTTPValueMatch => ({ type: c.type, name: c.name, value: c.value })
  const setConds = (list: Cond[]) =>
    onChange({
      headers: list.filter((c) => c.where === 'header').map(strip),
      queryParams: list.filter((c) => c.where === 'query').map(strip),
    })
  return (
    <div className="space-y-2 rounded border border-border/60 p-2">
      <div className="flex gap-2">
        <Select aria-label={t('routeForm.method')} className="w-44 shrink-0" value={match.method ?? ''} onChange={(e) => onChange({ method: e.target.value || undefined })}>
          <option value="">{t('routeForm.anyMethod')}</option>
          {METHODS.map((m) => (
            <option key={m} value={m}>
              {m}
            </option>
          ))}
        </Select>
        <Select aria-label={t('routeForm.pathType')} className="w-48 shrink-0" value={match.pathType ?? 'PathPrefix'} onChange={(e) => onChange({ pathType: e.target.value as gw.PathMatchType })}>
          {PATH_TYPES.map((p) => (
            <option key={p} value={p}>
              {t(`routeForm.pathTypes.${p}`)}
            </option>
          ))}
        </Select>
        <Input mono aria-label={t('routeForm.path')} value={match.pathValue ?? ''} onChange={(e) => onChange({ pathValue: e.target.value })} placeholder="/" />
        <Button variant="ghost" aria-label={t('routeForm.remove')} onClick={onRemove}>
          <Trash2 className={ICON} />
        </Button>
      </div>
      {conds.map((c, i) => {
        const setCond = (patch: Partial<Cond>) => setConds(conds.map((x, j) => (j === i ? { ...x, ...patch } : x)))
        return (
          <div key={i} className="flex gap-2 pl-4">
            <Select aria-label={t('routeForm.conditionWhere')} className="w-32 shrink-0" value={c.where} onChange={(e) => setCond({ where: e.target.value as Cond['where'] })}>
              <option value="header">{t('routeForm.header')}</option>
              <option value="query">{t('routeForm.query')}</option>
            </Select>
            <Input mono aria-label={t('routeForm.conditionName')} value={c.name} onChange={(e) => setCond({ name: e.target.value })} placeholder="x-canary" required />
            <Select aria-label={t('routeForm.conditionType')} className="w-40 shrink-0" value={c.type ?? 'Exact'} onChange={(e) => setCond({ type: e.target.value as gw.ValueMatchType })}>
              <option value="Exact">{t('routeForm.equals')}</option>
              <option value="RegularExpression">{t('routeForm.regex')}</option>
            </Select>
            <Input mono required aria-label={t('routeForm.conditionValue')} value={c.value} onChange={(e) => setCond({ value: e.target.value })} />
            <Button variant="ghost" aria-label={t('routeForm.remove')} onClick={() => setConds(conds.filter((_, j) => j !== i))}>
              <Trash2 className={ICON} />
            </Button>
          </div>
        )
      })}
      <Button size="sm" variant="ghost" className="ml-4" onClick={() => setConds([...conds, { where: 'header', name: '', value: '' }])}>
        <Plus className={ICON} /> {t('routeForm.addCondition')}
      </Button>
    </div>
  )
}
