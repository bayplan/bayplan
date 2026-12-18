import { useTranslation } from 'react-i18next'
import { useNavigate } from 'react-router-dom'
import { Tabs } from './ui'

/**
 * Users and access: the users and the group → role mappings are two tabs of
 * one admin page, so the sidebar has one entry for "who gets in and with
 * what role" instead of two loose ones.
 */
export function AccessTabs({ active }: { active: 'users' | 'groups' }) {
  const { t } = useTranslation()
  const navigate = useNavigate()
  return (
    <div className="mb-4">
      <Tabs
        items={[
          { key: 'users', label: t('access.tabs.users') },
          { key: 'groups', label: t('access.tabs.groups') },
        ]}
        active={active}
        onChange={(k) => navigate(k === 'users' ? '/admin/users' : '/admin/users/groups')}
      />
    </div>
  )
}
