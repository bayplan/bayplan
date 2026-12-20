import { useState, type FormEvent } from 'react'
import { Navigate, useLocation, useParams } from 'react-router-dom'
import { useTranslation } from 'react-i18next'
import { useQuery } from '@tanstack/react-query'
import { KeyRound, Lock, SlidersHorizontal, Ticket, User as UserIcon } from 'lucide-react'
import { Alert, Avatar, Badge, Button, Card, Field, Input, PageHeader, SectionNav, Select, type SectionNavGroup } from '../components/ui'
import { ApiTokensCard } from '../components/ApiTokensCard'
import { ChangePasswordForm } from '../components/account/ChangePasswordForm'
import { AvatarCropper } from '../components/account/AvatarCropper'
import { AuthenticatorAppCard, PasskeysCard, RecoveryCodesCard, SecurityCard, TwoStepSummaryCard } from '../components/mfa/SecurityCards'
import { useFactorActions } from '../components/mfa/useFactorActions'
import { useAuth, type CurrentUser } from '../hooks/useAuth'
import { usePreferences, ROWS_PER_PAGE_OPTIONS } from '../hooks/usePreferences'
import type { Density, Theme } from '../lib/theme'
import type { LandingPage } from '../hooks/usePreferences'
import { LANGUAGE_NAMES, SUPPORTED_LANGUAGES } from '../i18n'
import { apiErrorText } from '../lib/errors'
import { getAuthStatus } from '../api/auth'

type Section = 'profile' | 'preferences' | 'security' | 'tokens'
const SECTIONS: Section[] = ['profile', 'preferences', 'security', 'tokens']

/**
 * My account: one section at a time with a side menu, like Settings, each
 * with its own URL (/account/security can be linked from Settings or a
 * notice). It replaces the old single Profile page, where data, preferences,
 * two-step verification and API tokens were stacked.
 */
export function Account() {
  const { t } = useTranslation()
  const { user } = useAuth()
  const { section } = useParams()
  if (!user) return null
  if (!SECTIONS.includes(section as Section)) return <Navigate to="/account/profile" replace />
  const active = section as Section

  const security = user.source === 'oidc' ? undefined : user.mfaRequired && !user.mfaEnabled ? ('warn' as const) : undefined
  const groups: SectionNavGroup<Section>[] = [
    {
      items: [
        { id: 'profile', label: t('account.nav.profile'), icon: <UserIcon />, to: '/account/profile' },
        { id: 'preferences', label: t('account.nav.preferences'), icon: <SlidersHorizontal />, to: '/account/preferences' },
        { id: 'security', label: t('account.nav.security'), icon: <Lock />, to: '/account/security', status: security, statusLabel: security ? t('account.securityAttention') : undefined },
        { id: 'tokens', label: t('account.nav.tokens'), icon: <Ticket />, to: '/account/tokens' },
      ],
    },
  ]

  return (
    <div>
      <PageHeader title={t('account.title')} breadcrumb={[{ label: t('nav.dashboard'), to: '/' }, { label: t('account.title') }, { label: t(`account.nav.${active}`) }]} />
      <IdentityHeader user={user} />
      <SectionNav groups={groups} active={active} label={t('account.title')}>
        {active === 'profile' && (
          <div className="space-y-4">
            <PhotoCard user={user} />
            <ProfileSection user={user} />
          </div>
        )}
        {active === 'preferences' && <PreferencesSection />}
        {active === 'security' && <SecuritySection user={user} />}
        {active === 'tokens' && <ApiTokensCard />}
      </SectionNav>
    </div>
  )
}

/** Who is signed in: initial, name, username, where the account comes from and the role. */
function IdentityHeader({ user }: { user: CurrentUser }) {
  const { t } = useTranslation()
  const name = user.displayName || user.username
  return (
    <div className="mb-6 flex items-center gap-4">
      <Avatar src={user.avatar} name={name} size="md" />
      <div className="min-w-0">
        <p className="truncate text-base font-semibold">{name}</p>
        <p className="mt-0.5 flex flex-wrap items-center gap-1.5 text-xs text-fg-muted">
          <span className="font-mono">{user.username}</span>
          <span aria-hidden="true">·</span>
          <span>{user.source === 'local' ? t('userMenu.sourceLocal') : user.source === 'ldap' ? t('userMenu.sourceLdap') : t('userMenu.sourceSso')}</span>
          <Badge tone={user.role === 'admin' ? 'success' : 'neutral'}>{user.role ? t(`userMenu.role.${user.role}`) : t('userMenu.role.perCluster')}</Badge>
        </p>
      </div>
    </div>
  )
}

function PhotoCard({ user }: { user: CurrentUser }) {
  const { t } = useTranslation()
  const { setAvatar } = useAuth()
  const [error, setError] = useState<string | null>(null)
  const [busy, setBusy] = useState(false)
  // The picked file waits in the cropper until the user frames it.
  const [picked, setPicked] = useState<File | null>(null)
  const name = user.displayName || user.username

  async function run(image: Blob | null) {
    setError(null)
    setBusy(true)
    try {
      await setAvatar(image)
    } catch (err) {
      const reason = apiErrorText(err, '')
      setError(reason === 'photo_too_large' ? t('account.photoTooLarge') : reason === 'photo_unsupported' ? t('account.photoUnsupported') : apiErrorText(err, t('common.error')))
    } finally {
      setBusy(false)
    }
  }

  function pick(file: File | undefined) {
    if (!file) return
    if (!/^image\/(png|jpeg|webp|gif)$/.test(file.type)) {
      setError(t('account.photoUnsupported'))
      return
    }
    setError(null)
    setPicked(file)
  }

  return (
    <Card className="p-5">
      <h2 className="text-base font-semibold">{t('account.photoTitle')}</h2>
      <div className="mt-4 flex flex-wrap items-center gap-5">
        <Avatar src={user.avatar} name={name} size="lg" />
        <div className="space-y-2">
          <div className="flex flex-wrap gap-2">
            <label className={`inline-flex h-8 cursor-pointer items-center rounded-md bg-primary px-3 text-xs font-medium text-primary-contrast hover:bg-primary-hover ${busy ? 'pointer-events-none opacity-60' : ''}`}>
              {user.avatarSource === 'upload' ? t('account.photoChange') : t('account.photoUpload')}
              {/* value reset so picking the same file again reopens the cropper */}
              <input
                type="file"
                accept="image/png,image/jpeg,image/webp,image/gif"
                className="sr-only"
                onChange={(e) => {
                  pick(e.target.files?.[0])
                  e.target.value = ''
                }}
              />
            </label>
            {user.avatarSource === 'upload' && (
              <Button size="sm" variant="ghost" disabled={busy} onClick={() => void run(null)}>
                {t('account.photoRemove')}
              </Button>
            )}
          </div>
          <p className="text-xs text-fg-muted">
            {user.avatarSource === 'directory' ? (user.source === 'oidc' ? t('account.photoFromIdp') : t('account.photoFromDirectory')) : t('account.photoHint')}
          </p>
        </div>
      </div>
      {error && (
        <Alert tone="danger" className="mt-3">
          {error}
        </Alert>
      )}
      {picked && (
        <AvatarCropper
          file={picked}
          busy={busy}
          onCancel={() => setPicked(null)}
          onUnreadable={() => {
            setPicked(null)
            setError(t('account.photoUnsupported'))
          }}
          onDone={(image) => {
            void run(image).then(() => setPicked(null))
          }}
        />
      )}
    </Card>
  )
}

function ProfileSection({ user }: { user: CurrentUser }) {
  const { t } = useTranslation()
  const { updateProfile } = useAuth()
  const [displayName, setDisplayName] = useState(user.displayName ?? '')
  const [email, setEmail] = useState(user.email ?? '')
  const [error, setError] = useState<string | null>(null)
  const [saved, setSaved] = useState(false)
  const isLocal = user.source === 'local'

  async function handleSubmit(e: FormEvent) {
    e.preventDefault()
    setError(null)
    setSaved(false)
    try {
      await updateProfile({ displayName, email })
      setSaved(true)
    } catch (err) {
      setError(apiErrorText(err, t('profile.saveError')))
    }
  }

  return (
    <Card className="p-5">
      <h2 className="text-base font-semibold">{t('profile.dataTitle')}</h2>
      {/* An SSO or directory user's data comes from their identity source on
          every sign-in: editing it here would be overwritten at the next one. */}
      {!isLocal && <p className="mt-3 rounded-md bg-neutral-soft px-3 py-2 text-xs text-fg-muted">{t('profile.ssoManaged')}</p>}
      <form onSubmit={handleSubmit} className="mt-4 space-y-3">
        <Field label={t('profile.displayName')}>
          <Input value={displayName} onChange={(e) => setDisplayName(e.target.value)} disabled={!isLocal} maxLength={200} />
        </Field>
        <Field label={t('profile.email')}>
          <Input type="email" value={email} onChange={(e) => setEmail(e.target.value)} disabled={!isLocal} maxLength={200} />
        </Field>
        {error && <Alert tone="danger">{error}</Alert>}
        {saved && <Alert tone="success">{t('profile.saved')}</Alert>}
        {isLocal && (
          <Button type="submit" variant="primary">
            {t('profile.save')}
          </Button>
        )}
      </form>
    </Card>
  )
}

function PreferencesSection() {
  const { t } = useTranslation()
  const { preferences, update, saving } = usePreferences()
  return (
    <Card className="p-5">
      <div className="flex items-baseline justify-between gap-2">
        <h2 className="text-base font-semibold">{t('profile.preferencesTitle')}</h2>
        {/* Saved on change: interface settings with an immediate, visible effect. */}
        <span className="text-xs text-fg-muted">{saving ? t('profile.saving') : t('profile.autoSaved')}</span>
      </div>
      <div className="mt-4 grid gap-3 sm:grid-cols-2">
        <Field label={t('profile.theme')}>
          <Select value={preferences.theme} onChange={(e) => void update({ theme: e.target.value as Theme })}>
            <option value="light">{t('theme.light')}</option>
            <option value="dark">{t('theme.dark')}</option>
            <option value="system">{t('theme.system')}</option>
          </Select>
        </Field>
        <Field label={t('profile.language')}>
          <Select value={preferences.language} onChange={(e) => void update({ language: e.target.value })}>
            {SUPPORTED_LANGUAGES.map((lng) => (
              <option key={lng} value={lng}>
                {LANGUAGE_NAMES[lng]}
              </option>
            ))}
          </Select>
        </Field>
        <Field label={t('profile.density')}>
          <Select value={preferences.density} onChange={(e) => void update({ density: e.target.value as Density })}>
            <option value="comfortable">{t('profile.densityComfortable')}</option>
            <option value="compact">{t('profile.densityCompact')}</option>
          </Select>
        </Field>
        <Field label={t('profile.rowsPerPage')}>
          <Select value={preferences.rowsPerPage} onChange={(e) => void update({ rowsPerPage: Number(e.target.value) })}>
            {ROWS_PER_PAGE_OPTIONS.map((n) => (
              <option key={n} value={n}>
                {n}
              </option>
            ))}
          </Select>
        </Field>
        <Field label={t('profile.landingPage')}>
          <Select value={preferences.landingPage} onChange={(e) => void update({ landingPage: e.target.value as LandingPage })}>
            <option value="dashboard">{t('nav.dashboard')}</option>
            <option value="fleet">{t('fleet.title')}</option>
          </Select>
        </Field>
      </div>
      <p className="mt-4 text-xs text-fg-muted">{t('profile.preferencesHint')}</p>
    </Card>
  )
}

function SecuritySection({ user }: { user: CurrentUser }) {
  const { t } = useTranslation()
  const actions = useFactorActions()
  const status = useQuery({ queryKey: ['auth-status'], queryFn: getAuthStatus, enabled: user.source === 'oidc' })

  if (user.source === 'oidc') {
    return (
      <SecurityCard icon={<Lock />} title={t('account.nav.security')}>
        <p className="text-sm text-fg-muted">{t('account.oidcManaged', { provider: status.data?.ssoDisplayName || 'SSO' })}</p>
      </SecurityCard>
    )
  }

  return (
    <div className="space-y-4">
      <SecurityCard icon={<KeyRound />} title={t('changePassword.title')}>
        {user.source === 'local' ? (
          <div className="mt-2 max-w-md">
            <ChangePasswordForm />
          </div>
        ) : (
          <p className="text-sm text-fg-muted">{t('account.ldapPassword')}</p>
        )}
      </SecurityCard>
      <TwoStepSummaryCard />
      {actions.error && <Alert tone="danger">{actions.error}</Alert>}
      <PasskeysCard actions={actions} />
      <AuthenticatorAppCard actions={actions} />
      <RecoveryCodesCard actions={actions} />
      {actions.dialog}
    </div>
  )
}

/**
 * The old /profile URL and its anchors (#api-tokens from the user menu of
 * older versions, #two-step) land on the matching section.
 */
export function ProfileRedirect() {
  const { hash } = useLocation()
  const to = hash === '#api-tokens' ? '/account/tokens' : hash === '#two-step' ? '/account/security' : '/account/profile'
  return <Navigate to={to} replace />
}
