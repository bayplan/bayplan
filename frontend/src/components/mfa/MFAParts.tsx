import { useTranslation } from 'react-i18next'
import { Check, Copy, Download } from 'lucide-react'
import type { MFAEnrollment } from '../../api/auth'
import { Alert, Button, Field, Input } from '../ui'
import { useCopy } from '../../hooks/useCopy'

/** QR code plus the key to type by hand, for adding Bayplan to an authenticator app. */
export function EnrollmentQR({ enrollment }: { enrollment: MFAEnrollment }) {
  const { t } = useTranslation()
  const { copy, copied } = useCopy()
  // Stacked, not side by side: the login card and the dialogs are narrow,
  // and a QR next to the text squeezed the key into a reflowing column.
  // The copy button only swaps its icon, so nothing moves when it is used.
  return (
    <div className="space-y-3 text-sm">
      <p>{t('mfa.scanHint')}</p>
      <img src={enrollment.qr} alt={t('mfa.qrAlt')} className="mx-auto h-44 w-44 rounded-md border border-border bg-white p-1 [image-rendering:pixelated]" />
      <div className="flex items-center justify-between gap-2">
        <p className="text-xs text-fg-muted">{t('mfa.manualHint')}</p>
        <Button type="button" size="sm" variant="ghost" className="w-8 shrink-0 px-0" onClick={() => void copy(enrollment.secret)} aria-label={copied ? t('common.copied') : t('common.copy')} title={copied ? t('common.copied') : t('common.copy')}>
          {copied ? <Check className="h-3.5 w-3.5 text-success" aria-hidden="true" /> : <Copy className="h-3.5 w-3.5" aria-hidden="true" />}
        </Button>
      </div>
      {/* Full width so the 32-character key stays on one line. */}
      <code className="block rounded-md bg-neutral-soft px-2 py-1.5 text-center font-mono text-xs break-all">{enrollment.secret.replace(/(.{4})/g, '$1 ').trim()}</code>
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
      <ul className="grid grid-cols-2 justify-items-center gap-x-4 gap-y-1 rounded-md bg-neutral-soft px-3 py-3 font-mono text-sm">
        {codes.map((c) => (
          <li key={c}>{c}</li>
        ))}
      </ul>
      <div className="flex gap-2">
        {/* The label stays the same so the buttons do not shift; the icon says it worked. */}
        <Button type="button" size="sm" onClick={() => void copy(text)} aria-label={copied ? t('common.copied') : t('common.copy')}>
          {copied ? <Check className="h-3.5 w-3.5 text-success" aria-hidden="true" /> : <Copy className="h-3.5 w-3.5" aria-hidden="true" />}
          {t('common.copy')}
        </Button>
        <Button type="button" size="sm" onClick={download}>
          <Download className="h-3.5 w-3.5" aria-hidden="true" />
          {t('mfa.download')}
        </Button>
      </div>
    </div>
  )
}
