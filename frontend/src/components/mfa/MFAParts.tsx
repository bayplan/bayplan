import { useTranslation } from 'react-i18next'
import { Copy, Download } from 'lucide-react'
import type { MFAEnrollment } from '../../api/auth'
import { Alert, Button, Field, Input } from '../ui'
import { useCopy } from '../../hooks/useCopy'

/** QR code plus the key to type by hand, for adding Bayplan to an authenticator app. */
export function EnrollmentQR({ enrollment }: { enrollment: MFAEnrollment }) {
  const { t } = useTranslation()
  const { copy, copied } = useCopy()
  return (
    <div className="flex flex-col items-center gap-3 sm:flex-row sm:items-start">
      <img src={enrollment.qr} alt={t('mfa.qrAlt')} className="h-44 w-44 shrink-0 rounded-md border border-border bg-white p-1 [image-rendering:pixelated]" />
      <div className="min-w-0 space-y-2 text-sm">
        <p>{t('mfa.scanHint')}</p>
        <p className="text-xs text-fg-muted">{t('mfa.manualHint')}</p>
        <div className="flex min-w-0 items-center gap-2">
          <code className="min-w-0 flex-1 break-all rounded-md bg-neutral-soft px-2 py-1.5 font-mono text-xs">{enrollment.secret.replace(/(.{4})/g, '$1 ').trim()}</code>
          <Button type="button" size="sm" variant="ghost" onClick={() => void copy(enrollment.secret)} aria-label={t('common.copy')} title={t('common.copy')}>
            <Copy className="h-3.5 w-3.5" aria-hidden="true" />
            {copied ? t('common.copied') : null}
          </Button>
        </div>
      </div>
    </div>
  )
}

/** The six-digit code field (or a recovery code when allowRecovery). */
export function CodeField({ value, onChange, allowRecovery, autoFocus }: { value: string; onChange: (v: string) => void; allowRecovery?: boolean; autoFocus?: boolean }) {
  const { t } = useTranslation()
  return (
    <Field label={allowRecovery ? t('mfa.codeOrRecovery') : t('mfa.code')} hint={allowRecovery ? t('mfa.codeOrRecoveryHint') : undefined}>
      <Input
        mono
        value={value}
        onChange={(e) => onChange(e.target.value)}
        // one-time-code lets phones offer the code from an SMS or the keychain.
        autoComplete="one-time-code"
        inputMode={allowRecovery ? 'text' : 'numeric'}
        maxLength={allowRecovery ? 20 : 7}
        placeholder={allowRecovery ? '123456' : '123 456'}
        autoFocus={autoFocus}
        required
      />
    </Field>
  )
}

/** Recovery codes, shown once: copy or download before leaving. */
export function RecoveryCodes({ codes }: { codes: string[] }) {
  const { t } = useTranslation()
  const { copy, copied } = useCopy()
  const text = codes.join('\n')
  function download() {
    const url = URL.createObjectURL(new Blob([`Bayplan recovery codes\n\n${text}\n`], { type: 'text/plain' }))
    const a = document.createElement('a')
    a.href = url
    a.download = 'bayplan-recovery-codes.txt'
    a.click()
    URL.revokeObjectURL(url)
  }
  return (
    <div className="space-y-3">
      <Alert tone="warning">{t('mfa.recoveryWarning')}</Alert>
      <ul className="grid grid-cols-2 gap-x-6 gap-y-1 rounded-md bg-neutral-soft px-4 py-3 font-mono text-sm">
        {codes.map((c) => (
          <li key={c}>{c}</li>
        ))}
      </ul>
      <div className="flex gap-2">
        <Button type="button" size="sm" onClick={() => void copy(text)}>
          <Copy className="h-3.5 w-3.5" aria-hidden="true" />
          {copied ? t('common.copied') : t('common.copy')}
        </Button>
        <Button type="button" size="sm" onClick={download}>
          <Download className="h-3.5 w-3.5" aria-hidden="true" />
          {t('mfa.download')}
        </Button>
      </div>
    </div>
  )
}
