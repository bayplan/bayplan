import { useId, useState, type FormEvent } from 'react'
import { useTranslation } from 'react-i18next'
import { useQuery, useMutation, useQueryClient } from '@tanstack/react-query'
import { Eye, ImageOff, KeyRound, Plus, Power, ShieldOff, Trash2, X } from 'lucide-react'
import * as usersApi from '../api/users'
import * as clustersApi from '../api/clusters'
import { useAuth } from '../hooks/useAuth'
import { Alert, Avatar, Badge, Button, DataTable, Field, Input, MenuItem, Modal, PageHeader, RowActions, Select, Toolbar, useConfirm, type DataTableColumn } from '../components/ui'
import { useTableState } from '../hooks/useTableState'
import { roleTone } from '../lib/status'
import { useUrlState } from '../hooks/useUrlState'
import { SearchInput } from '../components/SearchInput'
import { apiErrorText } from '../lib/errors'
import { UserAccessPanel } from '../components/UserAccessPanel'
import { AccessTabs } from '../components/AccessTabs'

export function UserAdmin() {
  const { t } = useTranslation()
  const confirm = useConfirm()
  const queryClient = useQueryClient()
  const { user: currentUser } = useAuth()

  const usersQuery = useQuery({ queryKey: ['users'], queryFn: usersApi.listUsers })
  const [tableState, setTableState] = useTableState({ sortKey: 'username' })
  const clustersQuery = useQuery({ queryKey: ['clusters'], queryFn: clustersApi.listClusters })

  const [detailOf, setDetailOf] = useState<usersApi.UserWithRoles | null>(null)
  // The search lives in the URL like the rest of the application's filters.
  const [filters, setFilters] = useUrlState(['q'] as const)
  const [selectedUserId, setSelectedUserId] = useState<number | ''>('')
  const [role, setRole] = useState<usersApi.Role>('readonly')
  const [scopeType, setScopeType] = useState<'global' | 'cluster'>('global')
  const [scopeRef, setScopeRef] = useState('')
  const [error, setError] = useState<string | null>(null)
  // Create user and grant role live in modals opened from the header (grant
  // also from the row menu): as a fixed side column they took 40% of the
  // width even when unused. Each modal shows its own error, the page-level
  // alert would be hidden behind the overlay.
  const [creating, setCreating] = useState(false)
  const [granting, setGranting] = useState(false)
  const [grantError, setGrantError] = useState<string | null>(null)
  const createFormId = useId()
  const grantFormId = useId()

  const [newUsername, setNewUsername] = useState('')
  const [newPassword, setNewPassword] = useState('')
  const [createError, setCreateError] = useState<string | null>(null)

  const createMutation = useMutation({
    mutationFn: usersApi.createUser,
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['users'] })
      setNewUsername('')
      setNewPassword('')
      setCreateError(null)
      setCreating(false)
    },
    onError: (err) => setCreateError(apiErrorText(err, t('userAdmin.createError'))),
  })

  function handleCreateSubmit(e: FormEvent) {
    e.preventDefault()
    setCreateError(null)
    createMutation.mutate({ username: newUsername, password: newPassword })
  }

  const grantMutation = useMutation({
    mutationFn: ({ userId, payload }: { userId: number; payload: usersApi.GrantRolePayload }) =>
      usersApi.grantRole(userId, payload),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['users'] })
      setGrantError(null)
      setGranting(false)
    },
    onError: (err) => setGrantError(apiErrorText(err, t('userAdmin.error'))),
  })

  const revokeMutation = useMutation({
    mutationFn: ({ userId, assignmentId }: { userId: number; assignmentId: number }) =>
      usersApi.revokeRole(userId, assignmentId),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['users'] })
      setError(null)
    },
    onError: (err) => setError(apiErrorText(err, t('userAdmin.error'))),
  })

  const deleteMutation = useMutation({
    mutationFn: (userId: number) => usersApi.deleteUser(userId),
    onSuccess: (_data, userId) => {
      queryClient.invalidateQueries({ queryKey: ['users'] })
      setError(null)
      // The grant-role form keeps the selected id in state: if it pointed at
      // the deleted user, "Grant" would fail against an id that no longer
      // exists.
      setSelectedUserId((prev) => (prev === userId ? '' : prev))
    },
    onError: (err) => setError(apiErrorText(err, t('userAdmin.actionError'))),
  })

  const removeAvatarMutation = useMutation({
    mutationFn: (userId: number) => usersApi.removeUserAvatar(userId),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['users'] })
      setError(null)
    },
    onError: (err) => setError(apiErrorText(err, t('userAdmin.actionError'))),
  })

  const resetMFAMutation = useMutation({
    mutationFn: (userId: number) => usersApi.resetUserMFA(userId),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['users'] })
      setError(null)
    },
    onError: (err) => setError(apiErrorText(err, t('userAdmin.actionError'))),
  })

  const disableMutation = useMutation({
    mutationFn: ({ userId, disabled }: { userId: number; disabled: boolean }) =>
      usersApi.setUserDisabled(userId, disabled),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['users'] })
      setError(null)
    },
    onError: (err) => setError(apiErrorText(err, t('userAdmin.actionError'))),
  })

  function openGrant(userId: number | '') {
    setSelectedUserId(userId)
    setGrantError(null)
    setGranting(true)
  }

  function handleSubmit(e: FormEvent) {
    e.preventDefault()
    setGrantError(null)
    if (!selectedUserId) return
    grantMutation.mutate({
      userId: selectedUserId,
      payload: { role, scopeType, scopeRef: scopeType === 'cluster' ? scopeRef : undefined },
    })
  }

  // Client-side filtering: the user list of an internal panel fits entirely in
  // memory, there is nothing to gain by paginating it on the server. It also searches
  // by source so the SSO users can be isolated at a glance.
  const search = filters.q.trim().toLowerCase()
  const filteredUsers = (usersQuery.data ?? []).filter(
    (u) => !search || u.username.toLowerCase().includes(search) || u.source.toLowerCase().includes(search),
  )

  const columns: DataTableColumn<usersApi.UserWithRoles>[] = [
    {
      key: 'username',
      header: t('userAdmin.username'),
      cellClassName: 'font-medium align-top',
      sortValue: (u) => u.username,
      primary: true,
      // The detail (effective permissions, which is what one really wants to know
      // about a user and cannot be deduced from the loose "Roles" assignments) is
      // opened from the row menu, like the rest of the actions.
      render: (u) => (
        <span className="inline-flex items-center gap-2">
          <Avatar src={u.avatar} name={u.username} size="xs" />
          {u.username}
          {u.disabled && <span className="ml-1 text-xs font-normal text-danger">({t('userAdmin.disabled')})</span>}
          {u.mfaEnabled && (
            <Badge tone="success" className="ml-1.5 align-middle">
              {t('userAdmin.mfaBadge')}
              {u.mfaMethods?.length ? ` · ${u.mfaMethods.map((m) => (m === 'passkey' ? t('mfa.methodPasskey') : t('mfa.methodApp'))).join(' + ')}` : ''}
            </Badge>
          )}
        </span>
      ),
    },
    {
      key: 'source',
      header: t('userAdmin.source'),
      cellClassName: 'text-fg-muted align-top',
      render: (u) => u.source,
      sortValue: (u) => u.source,
    },
    {
      key: 'roles',
      header: t('userAdmin.roles'),
      cellClassName: 'align-top',
      primary: true,
      render: (u) =>
        u.roles.length === 0 ? (
          <span className="text-fg-muted">{t('userAdmin.noRoles')}</span>
        ) : (
          <div className="flex flex-wrap gap-1">
            {u.roles.map((ra) => (
              <Badge key={ra.id} tone={roleTone(ra.role)} className="pr-1">
                {ra.role}
                {ra.scopeType !== 'global' && ` · ${ra.clusterName ?? ra.scopeRef}`}
                {/* Revoking a permission is destructive and until now it was done with
                    a single click and without asking, next to actions that did
                    confirm. */}
                <button
                  type="button"
                  onClick={async () => {
                    const alcance = ra.scopeType === 'global' ? t('userAdmin.scopeGlobal') : (ra.clusterName ?? ra.scopeRef ?? '')
                    if (!(await confirm({ title: t('userAdmin.confirmRevoke', { role: ra.role, scope: alcance, username: u.username }), danger: true, confirmLabel: t('userAdmin.revoke') }))) return
                    revokeMutation.mutate({ userId: u.id, assignmentId: ra.id })
                  }}
                  title={t('userAdmin.revoke')}
                  className="ml-0.5 rounded-full hover:bg-black/10"
                >
                  <X className="h-3 w-3" aria-hidden="true" />
                </button>
              </Badge>
            ))}
          </div>
        ),
    },
  ]

  return (
    <div>
      <PageHeader
        title={t('access.title')}
        breadcrumb={[{ label: t('nav.dashboard'), to: '/' }, { label: t('nav.sectionAdmin') }, { label: t('access.title') }]}
        actions={
          <>
            <Button size="sm" onClick={() => openGrant('')}>
              <KeyRound className="h-3.5 w-3.5" aria-hidden="true" />
              {t('userAdmin.grantTitle')}
            </Button>
            <Button
              variant="primary"
              size="sm"
              onClick={() => {
                // A new form must not open with the last failed attempt's error.
                createMutation.reset()
                setCreating(true)
              }}
            >
              <Plus className="h-3.5 w-3.5" aria-hidden="true" />
              {t('userAdmin.createTitle')}
            </Button>
          </>
        }
      />
      <AccessTabs active="users" />
      {error && (
        <Alert tone="danger" className="mb-4">
          {error}
        </Alert>
      )}
      <div className="min-w-0">
        <Toolbar>
          <SearchInput
            value={filters.q}
            onChange={(v) => setFilters({ q: v })}
            placeholder={t('userAdmin.searchPlaceholder')}
          />
          {search && (
            <Button variant="ghost" size="sm" onClick={() => setFilters({ q: '' })}>
              {t('common.clearFilters')}
            </Button>
          )}
        </Toolbar>
        <DataTable
          columns={columns}
          data={filteredUsers}
          rowKey={(u) => String(u.id)}
          isLoading={usersQuery.isPending}
          error={usersQuery.isError ? apiErrorText(usersQuery.error, t('common.error')) : undefined}
          filtered={search !== ''}
          state={tableState}
          onStateChange={setTableState}
          actions={(u) => {
            // Actions on oneself are hidden because the backend rejects them
            // with 409 (self-lockout): there is no point offering them. Ids are
            // compared, not names, since /api/auth/me exposes the id.
            const esUnoMismo = currentUser?.id === u.id
            return (
              <RowActions>
                <MenuItem onSelect={() => setDetailOf(u)}>
                  <Eye className="h-4 w-4" aria-hidden="true" />
                  {t('userAdmin.access.title')}
                </MenuItem>
                <MenuItem onSelect={() => openGrant(u.id)}>
                  <KeyRound className="h-4 w-4" aria-hidden="true" />
                  {t('userAdmin.grantTitle')}
                </MenuItem>
                {!esUnoMismo && (
                  <MenuItem disabled={disableMutation.isPending} onSelect={() => disableMutation.mutate({ userId: u.id, disabled: !u.disabled })}>
                    <Power className="h-4 w-4" aria-hidden="true" />
                    {u.disabled ? t('userAdmin.enable') : t('userAdmin.disable')}
                  </MenuItem>
                )}
                {!!u.avatar && (
                  <MenuItem
                    disabled={removeAvatarMutation.isPending}
                    onSelect={async () => {
                      if (!(await confirm({ title: t('userAdmin.removePhoto'), description: t('userAdmin.removePhotoConfirm', { username: u.username }), danger: true, confirmLabel: t('userAdmin.removePhoto') }))) return
                      removeAvatarMutation.mutate(u.id)
                    }}
                  >
                    <ImageOff className="h-4 w-4" aria-hidden="true" />
                    {t('userAdmin.removePhoto')}
                  </MenuItem>
                )}
                {u.mfaEnabled && !esUnoMismo && (
                  <MenuItem
                    disabled={resetMFAMutation.isPending}
                    onSelect={async () => {
                      if (!(await confirm({ title: t('userAdmin.mfaReset'), description: t('userAdmin.mfaResetConfirm', { username: u.username }), danger: true, confirmLabel: t('userAdmin.mfaReset') }))) return
                      resetMFAMutation.mutate(u.id)
                    }}
                  >
                    <ShieldOff className="h-4 w-4" aria-hidden="true" />
                    {t('userAdmin.mfaReset')}
                  </MenuItem>
                )}
                {/* A disabled LDAP user is kept: deleting them would let their next
                    directory sign-in create them again, enabled. */}
                {!esUnoMismo && u.source !== 'oidc' && !(u.source === 'ldap' && u.disabled) && (
                  <MenuItem
                    danger
                    disabled={deleteMutation.isPending}
                    onSelect={async () => {
                      if (!(await confirm({ title: t('userAdmin.delete'), description: u.source === 'ldap' ? t('userAdmin.confirmDeleteLdap', { username: u.username }) : t('userAdmin.confirmDelete', { username: u.username }), danger: true, confirmLabel: t('userAdmin.delete') }))) return
                      deleteMutation.mutate(u.id)
                    }}
                  >
                    <Trash2 className="h-4 w-4" aria-hidden="true" />
                    {t('userAdmin.delete')}
                  </MenuItem>
                )}
              </RowActions>
            )
          }}
        />
      </div>
      {creating && (
        <Modal
          variant="center"
          onClose={() => setCreating(false)}
          size="md"
          title={t('userAdmin.createTitle')}
          footer={
            <>
              <Button variant="secondary" onClick={() => setCreating(false)} disabled={createMutation.isPending}>
                {t('clusterAdmin.cancel')}
              </Button>
              <Button type="submit" form={createFormId} variant="primary" disabled={createMutation.isPending}>
                {t('userAdmin.createSubmit')}
              </Button>
            </>
          }
        >
          <form id={createFormId} className="space-y-4" onSubmit={handleCreateSubmit}>
            {createError && <Alert tone="danger">{createError}</Alert>}
            <Field label={t('userAdmin.newUsername')}>
              <Input
                value={newUsername}
                onChange={(e) => setNewUsername(e.target.value)}
                required
                autoComplete="off"
              />
            </Field>
            <Field label={t('userAdmin.newPassword')}>
              <Input
                type="password"
                value={newPassword}
                onChange={(e) => setNewPassword(e.target.value)}
                required
                minLength={12}
                autoComplete="new-password"
              />
            </Field>
          </form>
        </Modal>
      )}
      {granting && (
        <Modal
          variant="center"
          onClose={() => setGranting(false)}
          size="md"
          title={t('userAdmin.grantTitle')}
          footer={
            <>
              <Button variant="secondary" onClick={() => setGranting(false)} disabled={grantMutation.isPending}>
                {t('clusterAdmin.cancel')}
              </Button>
              <Button type="submit" form={grantFormId} variant="primary" disabled={grantMutation.isPending}>
                {t('userAdmin.grantSubmit')}
              </Button>
            </>
          }
        >
          <form id={grantFormId} className="space-y-4" onSubmit={handleSubmit}>
            {grantError && <Alert tone="danger">{grantError}</Alert>}
            <Field label={t('userAdmin.user')}>
              <Select
                value={selectedUserId}
                onChange={(e) => setSelectedUserId(e.target.value ? Number(e.target.value) : '')}
                required
              >
                <option value="">—</option>
                {usersQuery.data?.map((u) => (
                  <option key={u.id} value={u.id}>
                    {u.username}
                  </option>
                ))}
              </Select>
            </Field>
            <Field label={t('userAdmin.role')}>
              <Select value={role} onChange={(e) => setRole(e.target.value as usersApi.Role)}>
                {usersApi.ROLES.map((r) => (
                  <option key={r} value={r}>
                    {r} — {t(`userAdmin.roleHint.${r}`)}
                  </option>
                ))}
              </Select>
            </Field>
            <Field label={t('userAdmin.scope')}>
              <Select value={scopeType} onChange={(e) => setScopeType(e.target.value as 'global' | 'cluster')}>
                <option value="global">{t('userAdmin.scopeGlobal')}</option>
                <option value="cluster">{t('userAdmin.scopeCluster')}</option>
              </Select>
            </Field>
            {scopeType === 'cluster' && (
              <Field label={t('cluster.title')}>
                <Select value={scopeRef} onChange={(e) => setScopeRef(e.target.value)} required>
                  <option value="">—</option>
                  {clustersQuery.data?.map((c) => (
                    <option key={c.id} value={c.id}>
                      {c.displayName}
                    </option>
                  ))}
                </Select>
              </Field>
            )}
          </form>
        </Modal>
      )}

      {detailOf && <UserAccessPanel user={detailOf} onClose={() => setDetailOf(null)} />}
    </div>
  )
}
