import { useState, type FormEvent } from 'react'
import { useTranslation } from 'react-i18next'
import { ShieldCheck } from 'lucide-react'
import * as authApi from '../../api/auth'
import { useAuth } from '../../hooks/useAuth'
import { apiErrorText } from '../../lib/errors'
import { Alert, Badge, Button, Card, Modal } from '../ui'
import { CodeField, EnrollmentQR, RecoveryCodes } from './MFAParts'

type Dialog = { kind: 'setup'; enrollment: authApi.MFAEnrollment } | { kind: 'disable' } | { kind: 'regenerate' } | { kind: 'codes'; codes: string[] }

/** Profile card: turn two-step verification on or off and renew the recovery codes. */
export function TwoStepCard() {
  const { t } = useTranslation()
  const { user, refresh } = useAuth()
  const [dialog, setDialog] = useState<Dialog | null>(null)
  const [code, setCode] = useState('')
  const [error, setError] = useState<string | null>(null)
  const [busy, setBusy] = useState(false)

  if (!user || user.source === 'oidc') return null

  function open(d: Dialog) {
    setCode('')
    setError(null)
    setDialog(d)
  }

  function codeError(err: unknown) {
    const reason = apiErrorText(err, '')
    if (reason === 'invalid_code') return t('mfa.errorInvalid')
    if (reason === 'mfa_required') return t('mfa.errorRequired')
    return apiErrorText(err, t('common.error'))
  }

  async function start() {
    setBusy(true)
    try {
      open({ kind: 'setup', enrollment: await authApi.setupMFA() })
    } catch (err) {
      setError(apiErrorText(err, t('common.error')))
    } finally {
      setBusy(false)
    }
  }

  async function submit(e: FormEvent) {
    e.preventDefault()
    if (!dialog) return
    setBusy(true)
    setError(null)
    try {
      if (dialog.kind === 'setup') {
        const { recoveryCodes } = await authApi.enableMFA(code)
        await refresh()
        open({ kind: 'codes', codes: recoveryCodes })
      } else if (dialog.kind === 'regenerate') {
        const { recoveryCodes } = await authApi.regenerateRecoveryCodes(code)
        open({ kind: 'codes', codes: recoveryCodes })
      } else if (dialog.kind === 'disable') {
        await authApi.disableMFA(code)
        await refresh()
        setDialog(null)
      }
    } catch (err) {
      setCode('')
      setError(codeError(err))
    } finally {
      setBusy(false)
    }
  }

  const title =
    dialog?.kind === 'setup'
      ? t('mfa.setupTitle')
      : dialog?.kind === 'disable'
        ? t('mfa.disableTitle')
        : dialog?.kind === 'regenerate'
          ? t('mfa.regenerateTitle')
          : t('mfa.codesTitle')

  return (
    <Card className="p-5" id="two-step">
      <div className="flex items-baseline justify-between gap-2">
        <h2 className="flex items-center gap-2 text-sm font-semibold">
          <ShieldCheck className="h-4 w-4" aria-hidden="true" />
          {t('mfa.title')}
        </h2>
        <Badge tone={user.mfaEnabled ? 'success' : 'neutral'}>{user.mfaEnabled ? t('mfa.on') : t('mfa.off')}</Badge>
      </div>
      <p className="mt-2 text-sm text-fg-muted">{user.mfaEnabled ? t('mfa.onHint') : user.mfaRequired ? t('mfa.requiredHint') : t('mfa.offHint')}</p>

      {error && !dialog && (
        <Alert tone="danger" className="mt-3">
          {error}
        </Alert>
      )}

      <div className="mt-4 flex flex-wrap gap-2">
        {!user.mfaEnabled && (
          <Button variant="primary" size="sm" onClick={() => void start()} disabled={busy}>
            {t('mfa.enable')}
          </Button>
        )}
        {user.mfaEnabled && (
          <>
            <Button size="sm" onClick={() => open({ kind: 'regenerate' })}>
              {t('mfa.regenerate')}
            </Button>
            {!user.mfaRequired && (
              <Button size="sm" variant="ghost" onClick={() => open({ kind: 'disable' })}>
                {t('mfa.disable')}
              </Button>
            )}
          </>
        )}
      </div>

      {dialog && (
        <Modal
          variant="center"
          size="md"
          title={title}
          onClose={() => setDialog(null)}
          footer={
            dialog.kind === 'codes' ? (
              <Button variant="primary" onClick={() => setDialog(null)}>
                {t('mfa.codesDone')}
              </Button>
            ) : (
              <>
                <Button variant="secondary" onClick={() => setDialog(null)} disabled={busy}>
                  {t('clusterAdmin.cancel')}
                </Button>
                <Button type="submit" form="mfa-dialog" variant={dialog.kind === 'disable' ? 'danger' : 'primary'} disabled={busy || !code.trim()}>
                  {dialog.kind === 'setup' ? t('mfa.enrollSubmit') : dialog.kind === 'disable' ? t('mfa.disable') : t('mfa.regenerate')}
                </Button>
              </>
            )
          }
        >
          {dialog.kind === 'codes' ? (
            <RecoveryCodes codes={dialog.codes} />
          ) : (
            <form id="mfa-dialog" onSubmit={submit} className="space-y-4">
              {dialog.kind === 'setup' && <EnrollmentQR enrollment={dialog.enrollment} />}
              {dialog.kind !== 'setup' && <p className="text-sm text-fg-muted">{t('mfa.confirmWithCode')}</p>}
              <CodeField value={code} onChange={setCode} allowRecovery={dialog.kind !== 'setup'} autoFocus />
              {error && <Alert tone="danger">{error}</Alert>}
            </form>
          )}
        </Modal>
      )}
    </Card>
  )
}
