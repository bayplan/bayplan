import { useState } from 'react'
import { useTranslation } from 'react-i18next'
import { useMutation } from '@tanstack/react-query'
import * as settingsApi from '../../api/settings'
import { Alert, Card, Switch } from '../ui'
import { apiErrorText } from '../../lib/errors'

/** Whether password users (local and LDAP) must use two-step verification. */
export function MFAPolicyCard({ initial, onSaved }: { initial: settingsApi.MFAPolicy; onSaved: () => void }) {
  const { t } = useTranslation()
  const [require, setRequire] = useState(initial.require)
  const [error, setError] = useState<string | null>(null)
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
    <Card className="p-5">
      <h2 className="text-sm font-semibold">{t('settings.mfa.title')}</h2>
      <p className="mt-1 text-xs text-fg-muted">{t('settings.mfa.hint')}</p>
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
  )
}
