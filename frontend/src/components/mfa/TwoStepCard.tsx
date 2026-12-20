import { useEffect, useState, type FormEvent } from 'react'
import { useTranslation } from 'react-i18next'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { KeyRound, Pencil, ShieldCheck, Smartphone, Trash2 } from 'lucide-react'
import * as authApi from '../../api/auth'
import { useAuth } from '../../hooks/useAuth'
import { apiErrorText } from '../../lib/errors'
import { createPasskey, defaultPasskeyName, getPasskey, passkeyErrorKey, passkeysSupported } from '../../lib/webauthn'
import { Alert, Badge, Button, Card, Field, Input, Modal } from '../ui'
import { CodeField, EnrollmentQR, RecoveryCodes } from './MFAParts'

type Proof = authApi.FactorProof | undefined

type Dialog =
  // Confirm the current second factor before a change (step-up).
  | { kind: 'proof'; title: string; run: (proof: Proof) => Promise<void> }
  | { kind: 'setup'; enrollment: authApi.MFAEnrollment }
  | { kind: 'codes'; codes: string[] }
  | { kind: 'rename'; id: number }

/**
 * Profile card for the second factor: passkeys (preferred: a fingerprint or
 * a security key instead of a code), the authenticator app, and the recovery
 * codes. Every change needs a fresh proof of a factor the user already has.
 */
export function TwoStepCard() {
  const { t } = useTranslation()
  const queryClient = useQueryClient()
  const { user, refresh } = useAuth()
  const [dialog, setDialog] = useState<Dialog | null>(null)
  const [code, setCode] = useState('')
  const [name, setName] = useState('')
  const [error, setError] = useState<string | null>(null)
  const [busy, setBusy] = useState(false)
  const [stepUpOptions, setStepUpOptions] = useState<authApi.PasskeyOptions | null>(null)

  const passkeysQuery = useQuery({ queryKey: ['passkeys'], queryFn: authApi.listPasskeys, enabled: !!user && user.source !== 'oidc' })
  const passkeys = passkeysQuery.data ?? []

  const methods = user?.mfaMethods ?? []
  const hasTOTP = methods.includes('totp')
  const hasPasskey = methods.includes('passkey')
  const supported = passkeysSupported()
  const canAddPasskey = supported && !!user?.passkeysAvailable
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

  if (!user || user.source === 'oidc') return null

  function open(d: Dialog | null) {
    setCode('')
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
    return apiErrorText(err, t('common.error'))
  }

  async function changed() {
    await refresh()
    await queryClient.invalidateQueries({ queryKey: ['passkeys'] })
  }

  // Runs a change, asking first for a proof when the user has a factor.
  async function withProof(title: string, run: (proof: Proof) => Promise<void>) {
    setError(null)
    if (!user?.mfaEnabled) {
      setBusy(true)
      try {
        await run(undefined)
      } catch (err) {
        setError(errorText(err))
      } finally {
        setBusy(false)
      }
      return
    }
    open({ kind: 'proof', title, run })
  }

  async function prove(proof: authApi.FactorProof) {
    if (dialog?.kind !== 'proof') return
    const run = dialog.run
    setBusy(true)
    setError(null)
    try {
      await run(proof)
    } catch (err) {
      setCode('')
      setError(errorText(err))
    } finally {
      setBusy(false)
    }
  }

  async function proveWithPasskey() {
    if (!stepUpOptions) return
    try {
      await prove({ assertion: await getPasskey(stepUpOptions) })
    } catch (err) {
      setError(errorText(err))
    }
  }

  async function addPasskey(proof: Proof) {
    const options = await authApi.beginPasskey(proof)
    const credential = await createPasskey(options)
    const { recoveryCodes } = await authApi.finishPasskey(defaultPasskeyName(), credential)
    await changed()
    open(recoveryCodes?.length ? { kind: 'codes', codes: recoveryCodes } : null)
  }

  async function startApp(proof: Proof) {
    open({ kind: 'setup', enrollment: await authApi.setupMFA(proof) })
  }

  async function submitDialog(e: FormEvent) {
    e.preventDefault()
    if (!dialog) return
    if (dialog.kind === 'proof') return prove({ code })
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

  const fmt = (iso?: string) => (iso ? new Date(iso).toLocaleDateString() : '—')
  // The policy keeps the last factor: its delete/turn-off is not offered.
  const required = user.mfaRequired ?? false
  const lastPasskey = required && !hasTOTP && passkeys.length <= 1
  const lastApp = required && !hasPasskey

  return (
    <Card className="p-5" id="two-step">
      <div className="flex items-baseline justify-between gap-2">
        <h2 className="flex items-center gap-2 text-sm font-semibold">
          <ShieldCheck className="h-4 w-4" aria-hidden="true" />
          {t('mfa.title')}
        </h2>
        <Badge tone={user.mfaEnabled ? 'success' : 'neutral'}>{user.mfaEnabled ? t('mfa.on') : t('mfa.off')}</Badge>
      </div>
      <p className="mt-2 text-sm text-fg-muted">{user.mfaEnabled ? t('mfa.onHint') : required ? t('mfa.requiredHint') : t('mfa.offHint')}</p>

      {error && !dialog && (
        <Alert tone="danger" className="mt-3">
          {error}
        </Alert>
      )}

      <section className="mt-5">
        <div className="flex items-center justify-between gap-2">
          <h3 className="flex items-center gap-2 text-sm font-medium">
            <KeyRound className="h-4 w-4" aria-hidden="true" />
            {t('mfa.passkeysTitle')}
          </h3>
          <Button size="sm" variant={passkeys.length ? 'secondary' : 'primary'} disabled={busy || !canAddPasskey} onClick={() => void withProof(t('mfa.passkeyAdd'), addPasskey)}>
            {t('mfa.passkeyAdd')}
          </Button>
        </div>
        <p className="mt-1 text-xs text-fg-muted">{t('mfa.passkeysHint')}</p>
        {!supported && <p className="mt-2 text-xs text-warning">{t('mfa.passkeysUnsupported')}</p>}
        {supported && !user.passkeysAvailable && <p className="mt-2 text-xs text-warning">{t('mfa.passkeysUnavailable')}</p>}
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
                  <Button
                    size="sm"
                    variant="ghost"
                    aria-label={t('mfa.passkeyRename')}
                    title={t('mfa.passkeyRename')}
                    onClick={() => {
                      setName(p.name)
                      open({ kind: 'rename', id: p.id })
                    }}
                  >
                    <Pencil className="h-3.5 w-3.5" aria-hidden="true" />
                  </Button>
                  <Button
                    size="sm"
                    variant="ghost"
                    aria-label={t('mfa.passkeyDelete')}
                    title={lastPasskey ? t('mfa.errorRequired') : t('mfa.passkeyDelete')}
                    disabled={lastPasskey}
                    onClick={() =>
                      void withProof(t('mfa.passkeyDeleteTitle', { name: p.name }), async (proof) => {
                        if (!proof) return
                        await authApi.deletePasskey(p.id, proof)
                        await changed()
                        open(null)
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
      </section>

      <section className="mt-5 border-t border-border pt-4">
        <div className="flex items-center justify-between gap-2">
          <h3 className="flex items-center gap-2 text-sm font-medium">
            <Smartphone className="h-4 w-4" aria-hidden="true" />
            {t('mfa.appTitle')}
          </h3>
          <Badge tone={hasTOTP ? 'success' : 'neutral'}>{hasTOTP ? t('mfa.on') : t('mfa.off')}</Badge>
        </div>
        <p className="mt-1 text-xs text-fg-muted">{t('mfa.appHint')}</p>
        <div className="mt-3 flex flex-wrap gap-2">
          {!hasTOTP && (
            <Button size="sm" disabled={busy} onClick={() => void withProof(t('mfa.setupTitle'), startApp)}>
              {t('mfa.enable')}
            </Button>
          )}
          {hasTOTP && !lastApp && (
            <Button
              size="sm"
              variant="ghost"
              onClick={() =>
                void withProof(t('mfa.disableTitle'), async (proof) => {
                  if (!proof) return
                  await authApi.disableMFA(proof)
                  await changed()
                  open(null)
                })
              }
            >
              {t('mfa.disable')}
            </Button>
          )}
        </div>
      </section>

      {user.mfaEnabled && (
        <section className="mt-5 border-t border-border pt-4">
          <Button
            size="sm"
            onClick={() =>
              void withProof(t('mfa.regenerateTitle'), async (proof) => {
                if (!proof) return
                const { recoveryCodes } = await authApi.regenerateRecoveryCodes(proof)
                open({ kind: 'codes', codes: recoveryCodes })
              })
            }
          >
            {t('mfa.regenerate')}
          </Button>
        </section>
      )}

      {dialog && (
        <Modal
          variant="center"
          size="md"
          title={dialog.kind === 'proof' ? dialog.title : dialog.kind === 'setup' ? t('mfa.setupTitle') : dialog.kind === 'rename' ? t('mfa.passkeyRename') : t('mfa.codesTitle')}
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
                <Button type="submit" form="mfa-dialog" variant="primary" disabled={busy || (dialog.kind === 'rename' ? !name.trim() : !code.trim())}>
                  {dialog.kind === 'setup' ? t('mfa.activate') : dialog.kind === 'rename' ? t('settings.save') : t('mfa.confirm')}
                </Button>
              </>
            )
          }
        >
          {dialog.kind === 'codes' ? (
            <RecoveryCodes codes={dialog.codes} />
          ) : (
            <form id="mfa-dialog" onSubmit={submitDialog} className="space-y-4">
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
              {dialog.kind === 'rename' ? (
                <Field label={t('mfa.passkeyName')}>
                  <Input value={name} onChange={(e) => setName(e.target.value)} maxLength={60} autoFocus required />
                </Field>
              ) : (
                <CodeField value={code} onChange={setCode} allowRecovery={dialog.kind === 'proof'} autoFocus={!stepUpOptions} />
              )}
              {error && <Alert tone="danger">{error}</Alert>}
            </form>
          )}
        </Modal>
      )}
    </Card>
  )
}
