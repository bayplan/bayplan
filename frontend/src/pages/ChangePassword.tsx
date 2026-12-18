import { useTranslation } from 'react-i18next'
import { useLocation, useNavigate } from 'react-router-dom'
import { useAuth } from '../hooks/useAuth'
import { Card, PageHeader } from '../components/ui'
import { ChangePasswordForm } from '../components/account/ChangePasswordForm'
import { safeReturnPath } from '../lib/url'

/**
 * The forced password change (first sign-in with a temporary password):
 * ProtectedRoute keeps the user here until it is done. A voluntary change
 * lives in My account → Security.
 */
export function ChangePassword() {
  const { t } = useTranslation()
  const { user } = useAuth()
  const navigate = useNavigate()
  const location = useLocation()

  return (
    <div>
      <PageHeader
        title={t('changePassword.title')}
        breadcrumb={[{ label: t('nav.dashboard'), to: '/' }, { label: t('changePassword.title') }]}
        description={user?.mustChangePassword ? <span className="text-warning">{t('changePassword.forced')}</span> : undefined}
      />
      <Card className="max-w-lg p-6">
        <ChangePasswordForm
          submitClassName="w-full"
          // Back to the deep link that was interrupted by the forced change, if any.
          onDone={() => navigate(safeReturnPath(location.state) ?? '/', { replace: true })}
        />
      </Card>
    </div>
  )
}
