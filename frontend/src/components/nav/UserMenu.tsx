import { useEffect, useRef, useState } from 'react'
import { createPortal } from 'react-dom'
import { useTranslation } from 'react-i18next'
import { useQuery } from '@tanstack/react-query'
import {
  Archive,
  Bell,
  BookOpen,
  ChevronDown,
  Cloud,
  Container,
  KeyRound,
  Keyboard,
  LogOut,
  PackageSearch,
  Plug,
  Puzzle,
  ScrollText,
  Server,
  Settings as SettingsIcon,
  Ticket,
  User as UserIcon,
  Users,
} from 'lucide-react'
import { useAuth } from '../../hooks/useAuth'
import { getSettings } from '../../api/settings'
import { Avatar, Badge, Menu, MenuContent, MenuItem, MenuLabel, MenuSeparator, MenuSub, MenuSubContent, MenuSubTrigger, MenuTrigger, Modal } from '../ui'

/**
 * Session menu, always in the top bar. Besides the account (profile, API
 * tokens, password) and the logout, it is the admin's way into the
 * administration from anywhere: inside a cluster the sidebar shows that
 * cluster's menu, and reaching Settings or Users meant going back to "All
 * clusters" first. The sidebar keeps the same entries on purpose: one is the
 * fleet navigation, this one the shortcut.
 */
export function UserMenu() {
  const { t } = useTranslation()
  const { user, logout } = useAuth()
  const [shortcutsOpen, setShortcutsOpen] = useState(false)
  const narrow = useNarrowScreen()
  // Opening the dialog from the menu: Radix would move focus back to the
  // trigger as the menu closes, behind the dialog's overlay. That return is
  // skipped and done by hand when the dialog closes instead.
  const openingDialog = useRef(false)
  const triggerRef = useRef<HTMLButtonElement>(null)
  const isAdmin = user?.role === 'admin'
  // The server version only travels with the settings (admin): asked for
  // when the menu is first rendered for an admin, then cached.
  // Its own key, not ['settings']: the Settings page seeds its forms once from
  // that cache, and an old copy kept warm here would be saved over newer values.
  const version = useQuery({
    queryKey: ['server-version'],
    queryFn: () => getSettings().then((s) => s.serverVersion),
    enabled: isAdmin,
    staleTime: 5 * 60_000,
  })

  if (!user) return null

  // A user without a global role works through per-cluster assignments.
  const roleLabel = user.role ? t(`userMenu.role.${user.role}`) : t('userMenu.role.perCluster')

  return (
    <>
      <Menu>
        <MenuTrigger asChild>
          <button
            ref={triggerRef}
            type="button"
            className="flex items-center gap-2 rounded-md px-2 py-1.5 text-sm text-topbar-text hover:bg-topbar-surface data-[state=open]:bg-topbar-surface"
          >
            <Avatar src={user.avatar} name={user.displayName || user.username} size="xs" className="bg-topbar-surface text-topbar-text" />
            <span className="hidden max-w-32 truncate sm:inline">{user.displayName || user.username}</span>
            <ChevronDown className="h-3.5 w-3.5 shrink-0 opacity-70" aria-hidden="true" />
          </button>
        </MenuTrigger>
        <MenuContent
          className="min-w-64"
          onCloseAutoFocus={(e) => {
            if (openingDialog.current) {
              openingDialog.current = false
              e.preventDefault()
            }
          }}
        >
          <div className="flex items-center gap-3 px-3 pt-2 pb-1.5">
            <Avatar src={user.avatar} name={user.displayName || user.username} size="sm" />
            <div className="min-w-0">
            <p className="truncate text-sm font-medium">{user.displayName || user.username}</p>
            <p className="mt-1 flex flex-wrap items-center gap-1.5">
              <Badge>{roleLabel}</Badge>
              <span className="text-xs text-fg-muted">{user.source === 'local' ? t('userMenu.sourceLocal') : user.source === 'ldap' ? t('userMenu.sourceLdap') : t('userMenu.sourceSso')}</span>
            </p>
            </div>
          </div>
          <MenuSeparator />

          <MenuLabel>{t('userMenu.account')}</MenuLabel>
          <MenuItem to="/account/profile">
            <UserIcon aria-hidden="true" />
            {t('account.nav.profile')}
          </MenuItem>
          {/* Password, passkeys, authenticator app and recovery codes. The dot
              flags a second factor the admin requires and the user lacks. */}
          <MenuItem to="/account/security">
            <KeyRound aria-hidden="true" />
            {t('account.nav.security')}
            {user.mfaRequired && !user.mfaEnabled && <span className="ml-auto h-2 w-2 rounded-full bg-warning" aria-label={t('account.securityAttention')} />}
          </MenuItem>
          <MenuItem to="/account/tokens">
            <Ticket aria-hidden="true" />
            {t('tokens.title')}
          </MenuItem>

          {isAdmin && (
            <>
              <MenuSeparator />
              <MenuLabel>{t('nav.sectionAdmin')}</MenuLabel>
              <MenuItem to="/admin/settings">
                <SettingsIcon aria-hidden="true" />
                {t('nav.settings')}
              </MenuItem>
              <MenuItem to="/admin/clusters">
                <Server aria-hidden="true" />
                {t('nav.clusters')}
              </MenuItem>
              <MenuItem to="/admin/users">
                <Users aria-hidden="true" />
                {t('access.title')}
              </MenuItem>
              {/* A submenu opens to the side; on a phone there is no room on
                  either side of the right-aligned menu, so the integrations
                  are a plain group there. */}
              {narrow ? (
                <>
                  <MenuLabel>{t('nav.sectionIntegrations')}</MenuLabel>
                  <MenuItem to="/admin/helm-repos">
                    <PackageSearch aria-hidden="true" />
                    {t('helm.reposTitle')}
                  </MenuItem>
                  <MenuItem to="/admin/cloud-credentials">
                    <Cloud aria-hidden="true" />
                    {t('cloud.title')}
                  </MenuItem>
                  <MenuItem to="/admin/registries">
                    <Container aria-hidden="true" />
                    {t('registries.title')}
                  </MenuItem>
                  <MenuItem to="/admin/backup-targets">
                    <Archive aria-hidden="true" />
                    {t('backups.targetsTitle')}
                  </MenuItem>
                  <MenuItem to="/admin/notifications">
                    <Bell aria-hidden="true" />
                    {t('notify.title')}
                  </MenuItem>
                  <MenuItem to="/admin/extensions">
                    <Puzzle aria-hidden="true" />
                    {t('extensions.navTitle')}
                  </MenuItem>
                </>
              ) : (
                <MenuSub>
                  <MenuSubTrigger>
                    <Plug aria-hidden="true" />
                    {t('nav.sectionIntegrations')}
                  </MenuSubTrigger>
                  <MenuSubContent className="min-w-52">
                    <MenuItem to="/admin/helm-repos">
                      <PackageSearch aria-hidden="true" />
                      {t('helm.reposTitle')}
                    </MenuItem>
                    <MenuItem to="/admin/cloud-credentials">
                      <Cloud aria-hidden="true" />
                      {t('cloud.title')}
                    </MenuItem>
                    <MenuItem to="/admin/registries">
                      <Container aria-hidden="true" />
                      {t('registries.title')}
                    </MenuItem>
                    <MenuItem to="/admin/backup-targets">
                      <Archive aria-hidden="true" />
                      {t('backups.targetsTitle')}
                    </MenuItem>
                    <MenuItem to="/admin/notifications">
                      <Bell aria-hidden="true" />
                      {t('notify.title')}
                    </MenuItem>
                    <MenuItem to="/admin/extensions">
                      <Puzzle aria-hidden="true" />
                      {t('extensions.navTitle')}
                    </MenuItem>
                  </MenuSubContent>
                </MenuSub>
              )}
              <MenuItem to="/admin/audit">
                <ScrollText aria-hidden="true" />
                {t('audit.title')}
              </MenuItem>
            </>
          )}

          <MenuSeparator />
          <MenuLabel>{t('userMenu.help')}</MenuLabel>
          <MenuItem to="/api-docs">
            <BookOpen aria-hidden="true" />
            {t('apiDocs.title')}
          </MenuItem>
          <MenuItem
            onSelect={() => {
              openingDialog.current = true
              setShortcutsOpen(true)
            }}
          >
            <Keyboard aria-hidden="true" />
            {t('userMenu.shortcuts')}
          </MenuItem>

          <MenuSeparator />
          <MenuItem onSelect={() => void logout()}>
            <LogOut aria-hidden="true" />
            {t('nav.logout')}
          </MenuItem>
          {isAdmin && version.data && (
            <p className="px-3 pt-1 pb-1.5 text-[11px] text-fg-subtle">Bayplan {version.data}</p>
          )}
        </MenuContent>
      </Menu>
      {/* Portalled to <body>: inside the header (its own stacking context) the
          modal's z-index only counted there, and the mobile nav drawer,
          above the header, covered it. */}
      {shortcutsOpen &&
        createPortal(
          <ShortcutsDialog
            onClose={() => {
              setShortcutsOpen(false)
              triggerRef.current?.focus()
            }}
          />,
          document.body,
        )}
    </>
  )
}

function ShortcutsDialog({ onClose }: { onClose: () => void }) {
  const { t } = useTranslation()
  // Ctrl/Cmd+K opens the search (Layout's listener): this dialog closes so the
  // palette is not left hidden behind its overlay.
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === 'k') onClose()
    }
    document.addEventListener('keydown', onKey)
    return () => document.removeEventListener('keydown', onKey)
  }, [onClose])
  const isMac = typeof navigator !== 'undefined' && /Mac|iPhone|iPad/.test(navigator.platform)
  const mod = isMac ? '⌘' : 'Ctrl'
  const rows: [string[], string][] = [
    [[mod, 'K'], t('userMenu.shortcutPalette')],
    [['#'], t('userMenu.shortcutTags')],
    [['↑', '↓', '↵'], t('userMenu.shortcutNavigate')],
    [['Esc'], t('userMenu.shortcutClose')],
  ]
  return (
    <Modal onClose={onClose} variant="center" size="sm" title={t('userMenu.shortcuts')}>
      <dl className="space-y-2.5 text-sm">
        {rows.map(([keys, label]) => (
          <div key={label} className="flex items-center justify-between gap-4">
            <dt className="text-fg-muted">{label}</dt>
            <dd className="flex shrink-0 gap-1">
              {keys.map((k) => (
                <kbd key={k} className="rounded border border-border bg-surface-raised px-1.5 py-0.5 font-mono text-xs text-fg">
                  {k}
                </kbd>
              ))}
            </dd>
          </div>
        ))}
      </dl>
    </Modal>
  )
}

// Below Tailwind's sm breakpoint, following resizes and rotations.
function useNarrowScreen(): boolean {
  const query = '(max-width: 639px)'
  const [narrow, setNarrow] = useState(() => typeof window !== 'undefined' && window.matchMedia(query).matches)
  useEffect(() => {
    const media = window.matchMedia(query)
    const onChange = () => setNarrow(media.matches)
    media.addEventListener('change', onChange)
    return () => media.removeEventListener('change', onChange)
  }, [])
  return narrow
}
