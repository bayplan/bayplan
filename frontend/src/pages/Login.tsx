import { useEffect, useState, type FormEvent } from 'react'
import { useTranslation } from 'react-i18next'
import { useLocation, useNavigate, useSearchParams } from 'react-router-dom'
import { useAuth } from '../hooks/useAuth'
import { getAuthStatus, goToSsoLogin, isMFAChallenge, type MFAEnrollment } from '../api/auth'
import type { CurrentUser } from '../hooks/useAuth'
import { CodeField, EnrollmentQR, RecoveryCodes } from '../components/mfa/MFAParts'
import { LanguageToggle } from '../components/LanguageToggle'
import { ThemeToggle } from '../components/ThemeToggle'
import { Brand } from '../components/Brand'
import { safeReturnPath } from '../lib/url'
import { Alert, Button, Field, Input, cardClassName } from '../components/ui'
import { apiErrorText, httpStatus } from '../lib/errors'

// Mapping of the failure reasons the backend appends as
// /login?error=<reason> after a failed Entra ID callback, to the corresponding
// i18n key.
const SSO_ERROR_KEYS: Record<string, string> = {
  sso_failed: 'login.errorSso',
  no_role_mapped: 'login.errorNoRole',
  account_disabled: 'login.errorDisabled',
  username_conflict: 'login.errorUsernameConflict',
  invalid_username: 'login.errorInvalidUsername',
}

// An LDAP login refused after a good password (403) carries the same reason
// codes as the SSO redirect; a 503 means the directory did not answer.
function loginErrorKey(err: unknown): string {
  const status = httpStatus(err)
  const reason = apiErrorText(err, '')
  if (status === 503 && reason === 'directory_unavailable') return 'login.errorDirectory'
  if (status === 403 && Object.hasOwn(SSO_ERROR_KEYS, reason)) return SSO_ERROR_KEYS[reason]
  return 'login.error'
}

export function Login() {
  const { t } = useTranslation()
  const { login, verifyMFA } = useAuth()
  const navigate = useNavigate()
  const location = useLocation()
  const [searchParams] = useSearchParams()

  const [username, setUsername] = useState('')
  const [password, setPassword] = useState('')
  const [error, setError] = useState<string | null>(null)
  const [submitting, setSubmitting] = useState(false)
  const [ssoEnabled, setSsoEnabled] = useState(false)
  const [ssoName, setSsoName] = useState('')
  const [ldapEnabled, setLdapEnabled] = useState(false)
  const [ldapName, setLdapName] = useState('')
  // Second step: 'verify' asks for a code, 'enroll' sets up the app first
  // (policy), 'codes' shows the recovery codes of a fresh enrollment.
  const [step, setStep] = useState<'password' | 'verify' | 'enroll' | 'codes'>('password')
  const [enrollment, setEnrollment] = useState<MFAEnrollment | null>(null)
  const [code, setCode] = useState('')
  const [recoveryCodes, setRecoveryCodes] = useState<string[]>([])
  const [signedIn, setSignedIn] = useState<CurrentUser | null>(null)

  useEffect(() => {
    // First boot: until the admin has completed /setup with the
    // one-time token, there is no valid local password to
    // log in with (see plan: an initial password is never generated/logged,
    // only a setup token).
    getAuthStatus()
      .then((status) => {
        if (status.setupPending) navigate('/setup', { replace: true })
        setSsoEnabled(status.ssoEnabled)
        setSsoName(status.ssoDisplayName ?? '')
        setLdapEnabled(status.ldapEnabled ?? false)
        setLdapName(status.ldapDisplayName ?? '')
      })
      .catch(() => {})
  }, [navigate])

  useEffect(() => {
    const ssoError = searchParams.get('error')
    // hasOwn and not a plain lookup: `?error=constructor` would return a
    // function from Object.prototype instead of falling back.
    if (ssoError) setError(Object.hasOwn(SSO_ERROR_KEYS, ssoError) ? SSO_ERROR_KEYS[ssoError] : 'login.errorSso')
  }, [searchParams])

  // Initial view according to the user's preference (landing page). It is read from the login response and not from the
  // preferences context, which in this render still has the previous values.
  // A deep link that sent here wins over the landing page. With a forced
  // password change ProtectedRoute bounces to /change-password and passes
  // it along again.
  function enter(user: CurrentUser | null) {
    const back = safeReturnPath(location.state)
    navigate(back ?? (user?.preferences?.landingPage === 'fleet' ? '/fleet/attention' : '/'), { replace: true })
  }

  async function handleSubmit(e: FormEvent) {
    e.preventDefault()
    setError(null)
    setSubmitting(true)
    try {
      const result = await login(username, password)
      if (isMFAChallenge(result)) {
        setCode('')
        setPassword('')
        setEnrollment(result.mfa === 'enroll' ? result.enrollment : null)
        setStep(result.mfa)
        return
      }
      enter(result)
    } catch (err) {
      setError(loginErrorKey(err))
    } finally {
      setSubmitting(false)
    }
  }

  async function handleCode(e: FormEvent) {
    e.preventDefault()
    setError(null)
    setSubmitting(true)
    try {
      const result = await verifyMFA(code)
      if (result.recoveryCodes?.length) {
        setSignedIn(result)
        setRecoveryCodes(result.recoveryCodes)
        setStep('codes')
        return
      }
      enter(result)
    } catch (err) {
      setCode('')
      const reason = apiErrorText(err, '')
      if (reason === 'mfa_expired') {
        // The challenge lapsed (5 minutes) or was reset: back to the password.
        setStep('password')
        setError('mfa.errorExpired')
      } else if (httpStatus(err) === 403 && Object.hasOwn(SSO_ERROR_KEYS, reason)) {
        setStep('password')
        setError(SSO_ERROR_KEYS[reason])
      } else {
        setError(httpStatus(err) === 429 ? 'mfa.errorTooMany' : 'mfa.errorInvalid')
      }
    } finally {
      setSubmitting(false)
    }
  }

  return (
    <div className="flex min-h-full flex-col items-center justify-center gap-8 bg-sidebar px-4 py-8">
      <div className="absolute right-4 top-4 flex gap-2">
        <LanguageToggle />
        <ThemeToggle />
      </div>

      {/* Prism-style split card: brand panel on the left, form on the
          right. On narrow screens the brand panel collapses into a
          compact header. */}
      <div className={`grid w-full max-w-3xl overflow-hidden md:grid-cols-2 ${cardClassName}`}>
        <div className="flex flex-col justify-center gap-3 bg-topbar p-8 text-topbar-text">
          <Brand size="md" tone="inherit" />
          <p className="text-sm text-topbar-muted">{t('login.subtitle')}</p>
        </div>

        <div className="p-8">
          {step === 'password' && (
            <>
            <h1 className="text-xl font-semibold text-fg">{t('login.title')}</h1>

            <form className="mt-6 space-y-4" onSubmit={handleSubmit}>
              <Field
                label={t('login.username')}
                hint={ldapEnabled ? t('login.ldapHint', { directory: ldapName || t('login.ldapDefaultName') }) : undefined}
              >
                <Input
                  id="username"
                  name="username"
                  autoComplete="username"
                  value={username}
                  onChange={(e) => setUsername(e.target.value)}
                  required
                />
              </Field>
              <Field label={t('login.password')}>
                <Input
                  id="password"
                  name="password"
                  type="password"
                  autoComplete="current-password"
                  value={password}
                  onChange={(e) => setPassword(e.target.value)}
                  required
                />
              </Field>

              {error && <Alert tone="danger">{t(error)}</Alert>}

              <Button type="submit" variant="primary" disabled={submitting} className="w-full">
                {t('login.submit')}
              </Button>
            </form>

            <div className="my-4 flex items-center gap-2 text-xs text-fg-muted">
              <div className="h-px flex-1 bg-border" />
              {t('login.or')}
              <div className="h-px flex-1 bg-border" />
            </div>

            <Button
              type="button"
              variant="secondary"
              disabled={!ssoEnabled}
              title={ssoEnabled ? undefined : t('login.ssoComingSoon')}
              onClick={() => goToSsoLogin()}
              className="w-full"
            >
              {t('login.sso', { provider: ssoName || 'SSO' })}
            </Button>
            </>
          )}

          {(step === 'verify' || step === 'enroll') && (
            <>
              <h1 className="text-xl font-semibold text-fg">{step === 'enroll' ? t('mfa.enrollTitle') : t('mfa.verifyTitle')}</h1>
              <p className="mt-1 text-sm text-fg-muted">{step === 'enroll' ? t('mfa.enrollHint') : t('mfa.verifyHint')}</p>
              <form className="mt-6 space-y-4" onSubmit={handleCode}>
                {step === 'enroll' && enrollment && <EnrollmentQR enrollment={enrollment} />}
                <CodeField value={code} onChange={setCode} allowRecovery={step === 'verify'} autoFocus />
                {error && <Alert tone="danger">{t(error)}</Alert>}
                <Button type="submit" variant="primary" disabled={submitting} className="w-full">
                  {step === 'enroll' ? t('mfa.enrollSubmit') : t('mfa.verifySubmit')}
                </Button>
                <Button
                  type="button"
                  variant="ghost"
                  className="w-full"
                  onClick={() => {
                    setStep('password')
                    setError(null)
                  }}
                >
                  {t('mfa.back')}
                </Button>
              </form>
            </>
          )}

          {step === 'codes' && (
            <>
              <h1 className="text-xl font-semibold text-fg">{t('mfa.codesTitle')}</h1>
              <div className="mt-4 space-y-4">
                <RecoveryCodes codes={recoveryCodes} />
                <Button type="button" variant="primary" className="w-full" onClick={() => enter(signedIn)}>
                  {t('mfa.codesContinue')}
                </Button>
              </div>
            </>
          )}
        </div>
      </div>
    </div>
  )
}
