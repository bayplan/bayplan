import { useEffect, useState, type FormEvent, type ReactNode } from 'react'
import { useTranslation } from 'react-i18next'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import * as settingsApi from '../api/settings'
import { Alert, Button, Card, Checkbox, Field, Input, PageHeader, SectionNav, Textarea, type SectionNavGroup } from '../components/ui'
import { OIDCSettingsCard } from '../components/settings/OIDCSettingsCard'
import { LDAPSettingsCard } from '../components/settings/LDAPSettingsCard'
import { MFAPolicyCard } from '../components/settings/MFAPolicyCard'
import { AISettingsCard } from '../components/settings/AISettingsCard'
import { GitOpsSettingsCard } from '../components/settings/GitOpsSettingsCard'
import { apiErrorText } from '../lib/errors'
import { Bot, Coins, GitBranch, Globe, LibraryBig, LogIn, Mail, ShieldCheck, Sparkles } from 'lucide-react'
import { useConnectionTest } from '../components/ConnectionTest'
import { useUrlState } from '../hooks/useUrlState'

type SectionId = 'general' | 'agents' | 'sso' | 'ldap' | 'mfa' | 'smtp' | 'ai' | 'gitops' | 'costs'

/**
 * Instance settings. What used to require environment variables and a
 * redeploy (hardcoded brand, SSO via AZURE_*) is edited here and applied
 * hot. Only the irreducible bootstrap remains in the environment: DB, encryption
 * key and port.
 *
 * One section at a time with a side menu: side by side cards of very different heights read as a pile. The section is in the
 * URL (a link can point at "the SSO settings"), and each entry says whether it
 * is configured so the admin sees what is missing without opening anything.
 */
export function Settings() {
  const { t } = useTranslation()
  const queryClient = useQueryClient()
  const settingsQuery = useQuery({ queryKey: ['settings'], queryFn: settingsApi.getSettings })
  const [filters, setFilters] = useUrlState(['section'] as const)
  const data = settingsQuery.data
  const onSaved = () => void queryClient.invalidateQueries({ queryKey: ['settings'] })

  const status = (on: boolean) => ({ status: on ? ('ok' as const) : ('off' as const), statusLabel: on ? t('settings.configured') : t('settings.notConfigured') })
  const ICONS: Record<SectionId, ReactNode> = {
    general: <Globe />,
    agents: <Bot />,
    sso: <LogIn />,
    ldap: <LibraryBig />,
    mfa: <ShieldCheck />,
    smtp: <Mail />,
    ai: <Sparkles />,
    gitops: <GitBranch />,
    costs: <Coins />,
  }
  const item = (id: SectionId, on: boolean) => ({ id, label: t(`settings.nav.${id}`), icon: ICONS[id], ...status(on) })
  const groups: SectionNavGroup<SectionId>[] = data
    ? [
        {
          label: t('settings.group.instance'),
          items: [
            item('general', data.server.publicURL.trim() !== ''),
            // Works with the defaults (same-version image, system CAs).
            item('agents', true),
          ],
        },
        {
          label: t('settings.group.auth'),
          items: [
            ...(data.oidc ? [item('sso', data.oidc.enabled)] : []),
            ...(data.ldap ? [item('ldap', data.ldap.enabled)] : []),
            item('mfa', data.mfa.require),
          ],
        },
        {
          label: t('settings.group.integrations'),
          items: [
            item('smtp', data.smtp.host.trim() !== ''),
            item('ai', data.ai.enabled && data.ai.model !== ''),
            // Works with the defaults (no team or platform namespaces: everything Flux applies is "Flux").
            item('gitops', true),
          ],
        },
        { label: t('settings.group.other'), items: [item('costs', data.costs.cpuCoreHour > 0 || data.costs.memoryGiBHour > 0)] },
      ]
    : []
  const ids = groups.flatMap((g) => g.items.map((i) => i.id))
  // A value from the URL is user input: an unknown one falls back to the
  // first. "auth" is the single sign-in section this page used to have.
  const wanted = filters.section === 'auth' ? 'sso' : filters.section
  const active: SectionId = ids.includes(wanted as SectionId) ? (wanted as SectionId) : 'general'
  const onAuthSaved = () => {
    onSaved()
    void queryClient.invalidateQueries({ queryKey: ['auth-status'] })
  }

  return (
    <div>
      <PageHeader
        title={t('settings.title')}
        description={t('settings.subtitle')}
        breadcrumb={[{ label: t('nav.dashboard'), to: '/' }, { label: t('nav.sectionAdmin') }, { label: t('settings.title') }]}
      />

      {settingsQuery.isPending && <p className="text-sm text-fg-muted">{t('common.loading')}</p>}
      {settingsQuery.isError && <Alert tone="danger">{apiErrorText(settingsQuery.error, t('common.error'))}</Alert>}

      {data && (
        <SectionNav groups={groups} active={active} onSelect={(id) => setFilters({ section: id === 'general' ? '' : id })} label={t('settings.sectionsLabel')}>
            {active === 'general' && <GeneralCard initial={data.server} onSaved={onSaved} />}
            {active === 'agents' && (
              <AgentsCard initial={data.server} serverVersion={data.serverVersion} defaultAgentImage={data.defaultAgentImage} agentCAAuto={data.agentCAAuto} onSaved={onSaved} />
            )}
            {active === 'sso' && data.oidc && <OIDCSettingsCard initial={data.oidc} publicURL={data.server.publicURL} onSaved={onAuthSaved} />}
            {active === 'ldap' && data.ldap && <LDAPSettingsCard initial={data.ldap} onSaved={onAuthSaved} />}
            {active === 'mfa' && <MFAPolicyCard initial={data.mfa} publicURL={data.server.publicURL} onSaved={onSaved} />}
            {active === 'smtp' && <SMTPCard initial={data.smtp} onSaved={onSaved} />}
            {active === 'ai' && <AISettingsCard initial={data.ai} onSaved={onSaved} />}
            {active === 'gitops' && <GitOpsSettingsCard initial={data.gitops} onSaved={onSaved} />}
            {active === 'costs' && <CostsCard initial={data.costs} onSaved={onSaved} />}
        </SectionNav>
      )}
    </div>
  )
}

/** Shared save flow of the two halves of the "server" section. */
function useServerSave(onSaved: () => void) {
  const { t } = useTranslation()
  const [error, setError] = useState<string | null>(null)
  const [saved, setSaved] = useState(false)
  const mutation = useMutation({
    mutationFn: settingsApi.updateServer,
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
  return { mutation, error, saved, setSaved }
}

// General and Agents are two screens over ONE settings section ("server"):
// each saves the whole section with its own fields changed and the other's
// as stored, so saving one never blanks the other.
function GeneralCard({ initial, onSaved }: { initial: settingsApi.ServerSettings; onSaved: () => void }) {
  const { t } = useTranslation()
  const [publicURL, setPublicURL] = useState(initial.publicURL)
  const { mutation, error, saved, setSaved } = useServerSave(onSaved)
  useEffect(() => setPublicURL(initial.publicURL), [initial])

  function handleSubmit(e: FormEvent) {
    e.preventDefault()
    setSaved(false)
    mutation.mutate({ ...initial, publicURL })
  }

  return (
    <Card className="p-5">
      <h2 className="text-base font-semibold">{t('settings.server.title')}</h2>
      <p className="mt-1 text-sm text-fg-muted">{t('settings.server.hint')}</p>
      <form onSubmit={handleSubmit} className="mt-4 space-y-3">
        <Field label={t('settings.server.publicURL')} hint={t('settings.server.publicURLHint')}>
          <Input mono type="url" value={publicURL} onChange={(e) => setPublicURL(e.target.value)} placeholder={window.location.origin} />
        </Field>
        {hostOf(initial.publicURL) !== '' && hostOf(publicURL) !== hostOf(initial.publicURL) && <Alert tone="warning">{t('settings.server.passkeysHostChange')}</Alert>}
        {error && <Alert tone="danger">{error}</Alert>}
        {saved && <Alert tone="success">{t('settings.saved')}</Alert>}
        <Button type="submit" variant="primary" disabled={mutation.isPending}>
          {t('settings.save')}
        </Button>
      </form>
    </Card>
  )
}

function AgentsCard({ initial, onSaved, serverVersion, defaultAgentImage, agentCAAuto }: { initial: settingsApi.ServerSettings; onSaved: () => void; serverVersion: string; defaultAgentImage: string; agentCAAuto: boolean }) {
  const { t } = useTranslation()
  const [agentImage, setAgentImage] = useState(initial.agentImage ?? '')
  const [agentCACert, setAgentCACert] = useState(initial.agentCACert ?? '')
  const { mutation, error, saved, setSaved } = useServerSave(onSaved)
  useEffect(() => {
    setAgentImage(initial.agentImage ?? '')
    setAgentCACert(initial.agentCACert ?? '')
  }, [initial])

  function handleSubmit(e: FormEvent) {
    e.preventDefault()
    setSaved(false)
    mutation.mutate({ ...initial, agentImage, agentCACert })
  }

  return (
    <Card className="p-5">
      <h2 className="text-base font-semibold">{t('settings.agents.title')}</h2>
      <p className="mt-1 text-sm text-fg-muted">{t('settings.agents.hint')}</p>
      <form onSubmit={handleSubmit} className="mt-4 space-y-3">
        <Field label={t('settings.server.agentImage')} hint={t('settings.server.agentImageHint', { version: serverVersion, image: defaultAgentImage })}>
          <Input mono value={agentImage} onChange={(e) => setAgentImage(e.target.value)} placeholder={defaultAgentImage} />
        </Field>
        <Field label={t('settings.server.agentCACert')} hint={agentCAAuto ? t('settings.server.agentCACertBuiltin') : t('settings.server.agentCACertHint')}>
          <Textarea mono rows={6} value={agentCACert} onChange={(e) => setAgentCACert(e.target.value)} placeholder="-----BEGIN CERTIFICATE-----" spellCheck={false} />
        </Field>
        {error && <Alert tone="danger">{error}</Alert>}
        {saved && <Alert tone="success">{t('settings.saved')}</Alert>}
        <Button type="submit" variant="primary" disabled={mutation.isPending}>
          {t('settings.save')}
        </Button>
      </form>
    </Card>
  )
}

/** Outgoing mail for the email notification channels. An empty password keeps the current one. */
function SMTPCard({ initial, onSaved }: { initial: settingsApi.SMTPSettings; onSaved: () => void }) {
  const { t } = useTranslation()
  const [form, setForm] = useState({ ...initial, password: '' })
  const [error, setError] = useState<string | null>(null)
  const [saved, setSaved] = useState(false)
  useEffect(() => {
    setForm({ ...initial, password: '' })
  }, [initial])
  const set = <K extends keyof typeof form>(k: K, v: (typeof form)[K]) => setForm((f) => ({ ...f, [k]: v }))
  const mutation = useMutation({
    mutationFn: settingsApi.updateSMTP,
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
  const [testTo, setTestTo] = useState('')
  /** The form as the API takes it (shared by save and test). */
  function payload(): settingsApi.SMTPSettingsPayload {
    const { passwordSet: _unused, ...rest } = form
    void _unused
    return { ...rest, port: Number(rest.port) || 0, password: rest.password || undefined }
  }
  const test = useConnectionTest(() => settingsApi.testSMTP(payload(), testTo.trim()), JSON.stringify([form, testTo]), !form.host || !form.from)
  function handleSubmit(e: FormEvent) {
    e.preventDefault()
    setSaved(false)
    mutation.mutate(payload())
  }
  return (
    <Card className="p-5">
      <h2 className="text-base font-semibold">{t('settings.smtp.title')}</h2>
      <p className="mt-1 text-sm text-fg-muted">{t('settings.smtp.hint')}</p>
      <form onSubmit={handleSubmit} className="mt-4 space-y-3">
        <div className="grid gap-3 sm:grid-cols-[2fr_1fr]">
          <Field label={t('settings.smtp.host')}>
            <Input mono value={form.host} onChange={(e) => set('host', e.target.value)} placeholder="smtp.example.com" />
          </Field>
          <Field label={t('settings.smtp.port')}>
            <Input mono type="number" min={0} max={65535} value={form.port || ''} onChange={(e) => set('port', Number(e.target.value))} placeholder={form.startTLS ? '587' : '465'} />
          </Field>
        </div>
        <Field label={t('settings.smtp.from')}>
          <Input mono type="email" value={form.from} onChange={(e) => set('from', e.target.value)} placeholder="bayplan@example.com" />
        </Field>
        <div className="grid gap-3 sm:grid-cols-2">
          <Field label={t('login.username')}>
            <Input value={form.username} onChange={(e) => set('username', e.target.value)} autoComplete="off" />
          </Field>
          <Field label={t('login.password')}>
            <Input type="password" value={form.password} onChange={(e) => set('password', e.target.value)} autoComplete="new-password" placeholder={initial.passwordSet ? t('settings.oidc.secretKept') : ''} />
          </Field>
        </div>
        <Checkbox label={t('settings.smtp.startTLS')} checked={form.startTLS} onChange={(e) => set('startTLS', e.target.checked)} />
        <Checkbox label={t('settings.smtp.insecure')} checked={form.insecureSkipVerify} onChange={(e) => set('insecureSkipVerify', e.target.checked)} />
        <Field label={t('connTest.smtpTo')} hint={t('connTest.smtpToHint')}>
          {/* Not type="email": it sits inside the SMTP form, and the browser would
              block Save over "Name <addr>", a valid recipient that is never saved. */}
          <Input mono value={testTo} onChange={(e) => setTestTo(e.target.value)} placeholder="admin@example.com" autoComplete="email" />
        </Field>
        {error && <Alert tone="danger">{error}</Alert>}
        {saved && <Alert tone="success">{t('settings.saved')}</Alert>}
        {test.result}
        <div className="flex flex-wrap gap-2">
          <Button type="submit" variant="primary" disabled={mutation.isPending}>
            {t('settings.save')}
          </Button>
          {test.button}
        </div>
      </form>
    </Card>
  )
}

function CostsCard({ initial, onSaved }: { initial: settingsApi.CostSettings; onSaved: () => void }) {
  const { t } = useTranslation()
  const [form, setForm] = useState({ cpu: String(initial.cpuCoreHour || ''), mem: String(initial.memoryGiBHour || ''), currency: initial.currency || 'EUR' })
  const [error, setError] = useState<string | null>(null)
  const [saved, setSaved] = useState(false)
  useEffect(() => {
    setForm({ cpu: String(initial.cpuCoreHour || ''), mem: String(initial.memoryGiBHour || ''), currency: initial.currency || 'EUR' })
  }, [initial])
  const mutation = useMutation({
    mutationFn: settingsApi.updateCosts,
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
    mutation.mutate({ cpuCoreHour: Number(form.cpu) || 0, memoryGiBHour: Number(form.mem) || 0, currency: form.currency.trim() || 'EUR' })
  }
  return (
    <Card className="p-5">
      <h2 className="text-base font-semibold">{t('settings.costs.title')}</h2>
      <p className="mt-1 text-sm text-fg-muted">{t('settings.costs.hint')}</p>
      <form onSubmit={handleSubmit} className="mt-4 space-y-3">
        <div className="grid gap-3 sm:grid-cols-3">
          <Field label={t('settings.costs.cpu')}>
            <Input mono type="number" min={0} step="any" value={form.cpu} onChange={(e) => setForm((f) => ({ ...f, cpu: e.target.value }))} placeholder="0.04" />
          </Field>
          <Field label={t('settings.costs.memory')}>
            <Input mono type="number" min={0} step="any" value={form.mem} onChange={(e) => setForm((f) => ({ ...f, mem: e.target.value }))} placeholder="0.005" />
          </Field>
          <Field label={t('settings.costs.currency')}>
            <Input mono value={form.currency} maxLength={8} onChange={(e) => setForm((f) => ({ ...f, currency: e.target.value }))} placeholder="EUR" />
          </Field>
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

/** The host of a URL, "" when it is not one: passkeys are bound to it. */
function hostOf(u: string): string {
  try {
    return new URL(u.trim()).hostname
  } catch {
    return ''
  }
}
