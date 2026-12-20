import type { ReactNode } from 'react'
import { useTranslation } from 'react-i18next'
import { useQuery } from '@tanstack/react-query'
import { KeyRound, LifeBuoy, Pencil, ShieldCheck, Smartphone, Trash2 } from 'lucide-react'
import * as authApi from '../../api/auth'
import { useAuth } from '../../hooks/useAuth'
import { createPasskey, defaultPasskeyName, passkeysSupported } from '../../lib/webauthn'
import { Alert, Badge, Button, Card } from '../ui'
import type { FactorActions, Proof } from './useFactorActions'

/** Card layout of the security section: icon, title and status on one line, then body. */
export function SecurityCard({ icon, title, status, action, children }: { icon: ReactNode; title: string; status?: ReactNode; action?: ReactNode; children?: ReactNode }) {
  return (
    <Card className="p-5">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <h2 className="flex items-center gap-2 text-base font-semibold [&_svg]:h-4 [&_svg]:w-4">
          {icon}
          {title}
          {status}
        </h2>
        {action}
      </div>
      {children && <div className="mt-2">{children}</div>}
    </Card>
  )
}

const on = (t: (k: string) => string, enabled: boolean) => <Badge tone={enabled ? 'success' : 'neutral'}>{enabled ? t('mfa.on') : t('mfa.off')}</Badge>

/** Overall state of the second factor, and whether the admin requires it. */
export function TwoStepSummaryCard() {
  const { t } = useTranslation()
  const { user } = useAuth()
  if (!user) return null
  return (
    <SecurityCard icon={<ShieldCheck />} title={t('mfa.title')} status={on(t, !!user.mfaEnabled)}>
      <p className="text-sm text-fg-muted">{user.mfaEnabled ? t('mfa.onHint') : user.mfaRequired ? t('mfa.requiredHint') : t('mfa.offHint')}</p>
      {user.mfaRequired && <p className="mt-2 text-xs text-fg-muted">{t('account.requiredByAdmin')}</p>}
    </SecurityCard>
  )
}

export function PasskeysCard({ actions }: { actions: FactorActions }) {
  const { t } = useTranslation()
  const { user } = useAuth()
  const query = useQuery({ queryKey: ['passkeys'], queryFn: authApi.listPasskeys })
  const passkeys = query.data ?? []
  if (!user) return null
  const methods = user.mfaMethods ?? []
  const supported = passkeysSupported()
  // Bound to the public URL's host: opened by another address they cannot work.
  // The whole origin, like the server checks it: the same host on another
  // port or scheme is another address.
  const wrongAddress = user.passkeyOrigin
    ? window.location.origin.toLowerCase() !== user.passkeyOrigin.toLowerCase()
    : !!user.passkeyRpId && window.location.hostname.toLowerCase() !== user.passkeyRpId.toLowerCase()
  const lastFactor = (user.mfaRequired ?? false) && !methods.includes('totp') && passkeys.length <= 1
  const fmt = (iso?: string) => (iso ? new Date(iso).toLocaleDateString() : '—')

  async function add(proof: Proof) {
    const options = await authApi.beginPasskey(proof)
    const credential = await createPasskey(options)
    const { recoveryCodes } = await authApi.finishPasskey(defaultPasskeyName(), credential)
    await actions.changed()
    actions.showCodes(recoveryCodes)
  }

  return (
    <SecurityCard
      icon={<KeyRound />}
      title={t('mfa.passkeysTitle')}
      status={passkeys.length > 0 && <Badge tone="success">{passkeys.length}</Badge>}
      action={
        <Button size="sm" variant={passkeys.length ? 'secondary' : 'primary'} disabled={actions.busy || !supported || !user.passkeysAvailable || wrongAddress} onClick={() => void actions.withProof(t('mfa.passkeyAdd'), add)}>
          {t('mfa.passkeyAdd')}
        </Button>
      }
    >
      <p className="text-sm text-fg-muted">{t('mfa.passkeysHint')}</p>
      {!supported && <p className="mt-2 text-xs text-warning">{t('mfa.passkeysUnsupported')}</p>}
      {supported && !user.passkeysAvailable && <p className="mt-2 text-xs text-warning">{t('mfa.passkeysUnavailable')}</p>}
      {supported && user.passkeysAvailable && wrongAddress && <p className="mt-2 text-xs text-warning">{t('mfa.passkeysWrongAddress', { host: user.passkeyRpId })}</p>}
      {passkeys.length > 0 && (
        <ul className="mt-3 divide-y divide-border rounded-md border border-border">
          {passkeys.map((p) => (
            <li key={p.id} className="flex items-center justify-between gap-3 px-3 py-2 text-sm">
              <div className="min-w-0">
                <span className="font-medium">{p.name}</span>
                {p.synced && (
                  <Badge tone="neutral" className="ml-2">
                    {t('mfa.passkeySynced')}
                  </Badge>
                )}
                <p className="text-xs text-fg-muted">{t('mfa.passkeyDates', { created: fmt(p.createdAt), used: fmt(p.lastUsedAt) })}</p>
              </div>
              <div className="flex shrink-0 gap-1">
                <Button size="sm" variant="ghost" aria-label={t('mfa.passkeyRename')} title={t('mfa.passkeyRename')} onClick={() => actions.rename(p.id, p.name)}>
                  <Pencil className="h-3.5 w-3.5" aria-hidden="true" />
                </Button>
                <Button
                  size="sm"
                  variant="ghost"
                  aria-label={t('mfa.passkeyDelete')}
                  title={lastFactor ? t('mfa.errorRequired') : t('mfa.passkeyDelete')}
                  disabled={lastFactor}
                  onClick={() =>
                    void actions.withProof(t('mfa.passkeyDeleteTitle', { name: p.name }), async (proof) => {
                      if (!proof) return
                      await authApi.deletePasskey(p.id, proof)
                      await actions.changed()
                      actions.close()
                    })
                  }
                >
                  <Trash2 className="h-3.5 w-3.5" aria-hidden="true" />
                </Button>
              </div>
            </li>
          ))}
        </ul>
      )}
    </SecurityCard>
  )
}

export function AuthenticatorAppCard({ actions }: { actions: FactorActions }) {
  const { t } = useTranslation()
  const { user } = useAuth()
  if (!user) return null
  const methods = user.mfaMethods ?? []
  const hasTOTP = methods.includes('totp')
  const lastFactor = (user.mfaRequired ?? false) && !methods.includes('passkey')
  return (
    <SecurityCard
      icon={<Smartphone />}
      title={t('mfa.appTitle')}
      status={on(t, hasTOTP)}
      action={
        !hasTOTP ? (
          <Button size="sm" disabled={actions.busy} onClick={() => void actions.withProof(t('mfa.setupTitle'), async (proof) => actions.showSetup(await authApi.setupMFA(proof)))}>
            {t('mfa.enable')}
          </Button>
        ) : (
          !lastFactor && (
            <Button
              size="sm"
              variant="ghost"
              onClick={() =>
                void actions.withProof(t('mfa.disableTitle'), async (proof) => {
                  if (!proof) return
                  await authApi.disableMFA(proof)
                  await actions.changed()
                  actions.close()
                })
              }
            >
              {t('mfa.disable')}
            </Button>
          )
        )
      }
    >
      <p className="text-sm text-fg-muted">{t('mfa.appHint')}</p>
    </SecurityCard>
  )
}

export function RecoveryCodesCard({ actions }: { actions: FactorActions }) {
  const { t } = useTranslation()
  const { user } = useAuth()
  if (!user?.mfaEnabled) return null
  const left = user.recoveryCodesLeft ?? 0
  return (
    <SecurityCard
      icon={<LifeBuoy />}
      title={t('account.recoveryTitle')}
      status={<Badge tone={left <= 3 ? 'warning' : 'neutral'}>{t('account.recoveryLeft', { count: left })}</Badge>}
      action={
        <Button
          size="sm"
          onClick={() =>
            void actions.withProof(t('mfa.regenerateTitle'), async (proof) => {
              if (!proof) return
              const { recoveryCodes } = await authApi.regenerateRecoveryCodes(proof)
              await actions.changed()
              actions.showCodes(recoveryCodes)
            })
          }
        >
          {t('mfa.regenerate')}
        </Button>
      }
    >
      <p className="text-sm text-fg-muted">{t('account.recoveryHint')}</p>
      {left <= 3 && (
        <Alert tone="warning" className="mt-3">
          {t('account.recoveryLow')}
        </Alert>
      )}
    </SecurityCard>
  )
}
