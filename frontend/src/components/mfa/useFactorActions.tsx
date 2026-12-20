import { useEffect, useState, type FormEvent, type ReactNode } from 'react'
import { useTranslation } from 'react-i18next'
import { useQueryClient } from '@tanstack/react-query'
import { KeyRound } from 'lucide-react'
import * as authApi from '../../api/auth'
import { useAuth } from '../../hooks/useAuth'
import { apiErrorText } from '../../lib/errors'
import { getPasskey, passkeyErrorKey, passkeysSupported } from '../../lib/webauthn'
import { Alert, Button, Field, Input, Modal } from '../ui'
import { CodeField, EnrollmentQR, RecoveryCodes } from './MFAParts'

export type Proof = authApi.FactorProof | undefined

type Dialog =
  // Confirm the current second factor before a change (step-up).
  | { kind: 'proof'; title: string; run: (proof: Proof) => Promise<void> }
  // No factor yet: the account password before adding the first one.
  | { kind: 'password'; title: string; run: (proof: Proof) => Promise<void> }
  | { kind: 'setup'; enrollment: authApi.MFAEnrollment }
  | { kind: 'codes'; codes: string[] }
  | { kind: 'rename'; id: number }

export interface FactorActions {
  /** Runs a change, asking first for a proof: the current factor (passkey or code), or the password when there is none yet. */
  withProof: (title: string, run: (proof: Proof) => Promise<void>) => Promise<void>
  showSetup: (enrollment: authApi.MFAEnrollment) => void
  showCodes: (codes: string[] | null | undefined) => void
  rename: (id: number, current: string) => void
  close: () => void
  /** Re-reads the user and the passkey list after a change. */
  changed: () => Promise<void>
  errorText: (err: unknown) => string
  busy: boolean
  /** An error of an action that ran without a dialog. */
  error: string | null
  /** The dialogs; render once in the page. */
  dialog: ReactNode
}

/**
 * The dialogs the security cards share: proving the current factor
 * (step-up), the authenticator app QR, the recovery codes and renaming a
 * passkey. One instance per page, passed to the cards.
 */
export function useFactorActions(): FactorActions {
  const { t } = useTranslation()
  const queryClient = useQueryClient()
  const { user, refresh } = useAuth()
  const [dialog, setDialog] = useState<Dialog | null>(null)
  const [code, setCode] = useState('')
  const [password, setPassword] = useState('')
  const [name, setName] = useState('')
  const [error, setError] = useState<string | null>(null)
  const [busy, setBusy] = useState(false)
  const [stepUpOptions, setStepUpOptions] = useState<authApi.PasskeyOptions | null>(null)
  const hasPasskey = (user?.mfaMethods ?? []).includes('passkey')
  const supported = passkeysSupported()
  const dialogKind = dialog?.kind

  // A proof dialog asks the server for passkey options as soon as it opens.
  useEffect(() => {
    if (dialogKind !== 'proof' || !hasPasskey || !supported) return
    let live = true
    authApi
      .stepUp()
      .then((r) => live && setStepUpOptions(r.passkey))
      .catch(() => live && setStepUpOptions(null))
    return () => {
      live = false
      setStepUpOptions(null)
    }
  }, [dialogKind, hasPasskey, supported])

  function open(d: Dialog | null) {
    setCode('')
    setPassword('')
    setError(null)
    setDialog(d)
  }

  function errorText(err: unknown) {
    if (err instanceof DOMException) return t(passkeyErrorKey(err))
    const reason = apiErrorText(err, '')
    if (reason === 'invalid_code') return t('mfa.errorInvalid')
    if (reason === 'invalid_passkey') return t('mfa.passkeyInvalid')
    if (reason === 'mfa_required') return t('mfa.errorRequired')
    if (reason === 'passkeys_unavailable') return t('mfa.passkeysUnavailable')
    if (reason === 'passkeys_wrong_address') return t('mfa.passkeysWrongAddress', { host: user?.passkeyRpId ?? '' })
    if (reason === 'invalid_password') return t('mfa.passwordInvalid')
    if (reason === 'password_required') return t('mfa.passwordRequired')
    if (reason === 'recovery_not_for_enroll') return t('mfa.recoveryNotForEnroll')
    if (reason === 'mfa_busy') return t('mfa.errorBusy')
    return apiErrorText(err, t('common.error'))
  }

  async function changed() {
    await refresh()
    await queryClient.invalidateQueries({ queryKey: ['passkeys'] })
  }

  async function withProof(title: string, run: (proof: Proof) => Promise<void>) {
    setError(null)
    open(user?.mfaEnabled ? { kind: 'proof', title, run } : { kind: 'password', title, run })
  }

  // A passkey proof spends its challenge (the server clears it, right or
  // wrong): after a failure a fresh one is fetched, so "Use passkey" can be
  // tried again without closing the dialog.
  function refreshStepUp() {
    authApi
      .stepUp()
      .then((r) => setStepUpOptions(r.passkey))
      .catch(() => setStepUpOptions(null))
  }

  async function prove(proof: authApi.FactorProof) {
    if (dialog?.kind !== 'proof' && dialog?.kind !== 'password') return
    const run = dialog.run
    setBusy(true)
    setError(null)
    try {
      await run(proof)
    } catch (err) {
      setCode('')
      setPassword('')
      // The page thought the user had a factor, the server says there is
      // none (reset by an admin, removed in another tab): read the user
      // again and ask for the password instead.
      if (dialog.kind === 'proof' && apiErrorText(err, '') === 'password_required') {
        await refresh()
        open({ kind: 'password', title: dialog.title, run })
        setError(t('mfa.passwordRequired'))
        return
      }
      // And the other way round: a factor was added meanwhile.
      if (dialog.kind === 'password' && apiErrorText(err, '') === 'factor_required') {
        await refresh()
        open({ kind: 'proof', title: dialog.title, run })
        setError(t('mfa.factorRequired'))
        return
      }
      setError(errorText(err))
      if ('assertion' in proof) refreshStepUp()
    } finally {
      setBusy(false)
    }
  }

  async function proveWithPasskey() {
    if (!stepUpOptions) return
    try {
      await prove({ assertion: await getPasskey(stepUpOptions) })
    } catch (err) {
      // The browser dialog was cancelled or failed: the challenge was not
      // spent, the same options can be used again.
      setError(errorText(err))
    }
  }

  async function submit(e: FormEvent) {
    e.preventDefault()
    if (!dialog) return
    if (dialog.kind === 'proof') return prove({ code })
    if (dialog.kind === 'password') return prove({ password })
    setBusy(true)
    setError(null)
    try {
      if (dialog.kind === 'setup') {
        const { recoveryCodes } = await authApi.enableMFA(code)
        await changed()
        open(recoveryCodes?.length ? { kind: 'codes', codes: recoveryCodes } : null)
      } else if (dialog.kind === 'rename') {
        await authApi.renamePasskey(dialog.id, name)
        await changed()
        open(null)
      }
    } catch (err) {
      setCode('')
      setError(errorText(err))
    } finally {
      setBusy(false)
    }
  }

  const node = dialog && (
    <Modal
      variant="center"
      size="md"
      title={dialog.kind === 'proof' || dialog.kind === 'password' ? dialog.title : dialog.kind === 'setup' ? t('mfa.setupTitle') : dialog.kind === 'rename' ? t('mfa.passkeyRename') : t('mfa.codesTitle')}
      onClose={() => open(null)}
      footer={
        dialog.kind === 'codes' ? (
          <Button variant="primary" onClick={() => open(null)}>
            {t('mfa.codesDone')}
          </Button>
        ) : (
          <>
            <Button variant="secondary" onClick={() => open(null)} disabled={busy}>
              {t('clusterAdmin.cancel')}
            </Button>
            <Button type="submit" form="mfa-dialog" variant="primary" disabled={busy || (dialog.kind === 'rename' ? !name.trim() : dialog.kind === 'password' ? !password : !code.trim())}>
              {dialog.kind === 'setup' ? t('mfa.activate') : dialog.kind === 'rename' ? t('settings.save') : t('mfa.confirm')}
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
          {dialog.kind === 'proof' && (
            <>
              <p className="text-sm text-fg-muted">{t('mfa.confirmWithCode')}</p>
              {stepUpOptions && (
                <Button type="button" variant="primary" className="w-full" disabled={busy} onClick={() => void proveWithPasskey()}>
                  <KeyRound className="h-4 w-4" aria-hidden="true" />
                  {t('mfa.passkeyUse')}
                </Button>
              )}
            </>
          )}
          {dialog.kind === 'password' && <p className="text-sm text-fg-muted">{t('mfa.confirmWithPassword')}</p>}
          {dialog.kind === 'rename' ? (
            <Field label={t('mfa.passkeyName')}>
              <Input value={name} onChange={(e) => setName(e.target.value)} maxLength={60} autoFocus required />
            </Field>
          ) : dialog.kind === 'password' ? (
            <Field label={t('mfa.currentPassword')}>
              <Input type="password" autoComplete="current-password" value={password} onChange={(e) => setPassword(e.target.value)} autoFocus required />
            </Field>
          ) : (
            <CodeField value={code} onChange={setCode} allowRecovery={dialog.kind === 'proof'} autoFocus={!stepUpOptions} />
          )}
          {error && <Alert tone="danger">{error}</Alert>}
        </form>
      )}
    </Modal>
  )

  return {
    withProof,
    showSetup: (enrollment) => open({ kind: 'setup', enrollment }),
    showCodes: (codes) => open(codes?.length ? { kind: 'codes', codes } : null),
    rename: (id, current) => {
      setName(current)
      open({ kind: 'rename', id })
    },
    close: () => open(null),
    changed,
    errorText,
    busy,
    error: dialog ? null : error,
    dialog: node,
  }
}
