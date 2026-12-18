import { useState, type FormEvent } from 'react'
import { useTranslation } from 'react-i18next'
import { useAuth } from '../../hooks/useAuth'
import { apiErrorText } from '../../lib/errors'
import { Alert, Button, Field, Input } from '../ui'

/**
 * Current, new and repeated password. Used by the forced change screen
 * (/change-password) and by the Security section of My account.
 */
export function ChangePasswordForm({ onDone, submitClassName }: { onDone?: () => void; submitClassName?: string }) {
  const { t } = useTranslation()
  const { changePassword } = useAuth()
  const [currentPassword, setCurrentPassword] = useState('')
  const [newPassword, setNewPassword] = useState('')
  const [confirm, setConfirm] = useState('')
  const [error, setError] = useState<string | null>(null)
  const [done, setDone] = useState(false)
  const [submitting, setSubmitting] = useState(false)

  async function handleSubmit(e: FormEvent) {
    e.preventDefault()
    setError(null)
    setDone(false)
    if (newPassword !== confirm) {
      setError(t('changePassword.mismatch'))
      return
    }
    setSubmitting(true)
    try {
      await changePassword(currentPassword, newPassword)
      setCurrentPassword('')
      setNewPassword('')
      setConfirm('')
      setDone(true)
      onDone?.()
    } catch (err) {
      setError(apiErrorText(err, t('changePassword.error')))
    } finally {
      setSubmitting(false)
    }
  }

  return (
    <form className="space-y-4" onSubmit={handleSubmit}>
      <Field label={t('changePassword.current')}>
        <Input type="password" value={currentPassword} onChange={(e) => setCurrentPassword(e.target.value)} required autoComplete="current-password" />
      </Field>
      <Field label={t('changePassword.new')}>
        <Input type="password" value={newPassword} onChange={(e) => setNewPassword(e.target.value)} required minLength={12} autoComplete="new-password" />
      </Field>
      <Field label={t('changePassword.confirm')}>
        <Input type="password" value={confirm} onChange={(e) => setConfirm(e.target.value)} required minLength={12} autoComplete="new-password" />
      </Field>
      {error && <Alert tone="danger">{error}</Alert>}
      {done && <Alert tone="success">{t('account.passwordChanged')}</Alert>}
      <Button type="submit" variant="primary" disabled={submitting} className={submitClassName}>
        {t('changePassword.submit')}
      </Button>
    </form>
  )
}
