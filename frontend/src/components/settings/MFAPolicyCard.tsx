import { useState } from 'react'
import { useTranslation } from 'react-i18next'
import { Link } from 'react-router-dom'
import { useMutation, useQuery } from '@tanstack/react-query'
import { ArrowRight, KeyRound, Smartphone } from 'lucide-react'
import * as settingsApi from '../../api/settings'
import * as usersApi from '../../api/users'
import { Alert, Card, Switch } from '../ui'
import { apiErrorText } from '../../lib/errors'

/**
 * Two-step verification for password users (local and LDAP): whether it is
 * required, how many have it, which methods exist, and a way to the admin's
 * own setup. SSO users are left out: their provider owns their MFA.
 */
export function MFAPolicyCard({ initial, publicURL, onSaved }: { initial: settingsApi.MFAPolicy; publicURL: string; onSaved: () => void }) {
  const { t } = useTranslation()
  const [require, setRequire] = useState(initial.require)
  const [error, setError] = useState<string | null>(null)
  const usersQuery = useQuery({ queryKey: ['users'], queryFn: usersApi.listUsers })
  const passwordUsers = (usersQuery.data ?? []).filter((u) => u.source !== 'oidc' && !u.disabled)
  const withMFA = passwordUsers.filter((u) => u.mfaEnabled).length
  const passkeysNeedURL = !publicURL.trim().startsWith('https://')

  const mutation = useMutation({
    mutationFn: settingsApi.updateMFAPolicy,
    onSuccess: (p) => {
      setRequire(p.require)
      setError(null)
      onSaved()
    },
    onError: (err) => {
      setRequire(initial.require)
      setError(apiErrorText(err, t('settings.saveError')))
    },
  })

  return (
    <div className="space-y-4">
      <Card className="p-5">
        <h2 className="text-base font-semibold">{t('settings.mfa.title')}</h2>
        <p className="mt-1 text-sm text-fg-muted">{t('settings.mfa.hint')}</p>

        {usersQuery.data && (
          <div className="mt-4 flex items-center justify-between gap-3 rounded-md bg-neutral-soft px-4 py-3">
            <div>
              <p className="text-sm font-medium">{t('settings.mfa.summary', { count: withMFA, total: passwordUsers.length })}</p>
              <div className="mt-2 h-1.5 w-48 overflow-hidden rounded-full bg-border">
                <div className="h-full bg-success" style={{ width: `${passwordUsers.length ? (withMFA / passwordUsers.length) * 100 : 0}%` }} />
              </div>
            </div>
            <Link to="/admin/users" className="shrink-0 text-xs text-link hover:underline">
              {t('settings.mfa.seeUsers')}
            </Link>
          </div>
        )}

        <div className="mt-4">
          <Switch
            label={t('settings.mfa.require')}
            hint={t('settings.mfa.requireHint')}
            checked={require}
            disabled={mutation.isPending}
            onCheckedChange={(on) => {
              setRequire(on)
              mutation.mutate({ require: on })
            }}
          />
        </div>
        {error && (
          <Alert tone="danger" className="mt-3">
            {error}
          </Alert>
        )}
      </Card>

      <Card className="p-5">
        <h3 className="text-base font-semibold">{t('settings.mfa.methodsTitle')}</h3>
        <ul className="mt-3 space-y-3 text-sm">
          <li className="flex gap-3">
            <KeyRound className="mt-0.5 h-4 w-4 shrink-0 text-fg-muted" aria-hidden="true" />
            <span>
              <span className="font-medium">{t('mfa.passkeysTitle')}</span>
              <span className="block text-xs text-fg-muted">{t('settings.mfa.passkeysMethod')}</span>
              {passkeysNeedURL && (
                <span className="mt-1 block text-xs text-warning">
                  {t('settings.mfa.passkeysNeedURL')}{' '}
                  <Link to="/admin/settings" className="underline">
                    {t('settings.nav.general')}
                  </Link>
                </span>
              )}
            </span>
          </li>
          <li className="flex gap-3">
            <Smartphone className="mt-0.5 h-4 w-4 shrink-0 text-fg-muted" aria-hidden="true" />
            <span>
              <span className="font-medium">{t('mfa.appTitle')}</span>
              <span className="block text-xs text-fg-muted">{t('settings.mfa.appMethod')}</span>
            </span>
          </li>
        </ul>
        <p className="mt-3 text-xs text-fg-muted">{t('settings.mfa.recoveryNote')}</p>
      </Card>

      <Link to="/account/security" className="flex items-center justify-between gap-3 rounded-lg border border-border bg-surface px-5 py-4 text-sm hover:bg-surface-hover">
        <span>
          <span className="font-medium">{t('settings.mfa.ownTitle')}</span>
          <span className="block text-xs text-fg-muted">{t('settings.mfa.ownHint')}</span>
        </span>
        <ArrowRight className="h-4 w-4 shrink-0 text-fg-muted" aria-hidden="true" />
      </Link>
    </div>
  )
}
