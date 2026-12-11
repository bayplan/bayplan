import { useId, useState, type FormEvent } from 'react'
import { useTranslation } from 'react-i18next'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Pencil, Plus, Trash2 } from 'lucide-react'
import * as registriesApi from '../api/registries'
import { Alert, Badge, Button, Checkbox, DataTable, Field, Input, MenuItem, Modal, PageHeader, RowActions, Toolbar, useConfirm, type DataTableColumn } from '../components/ui'
import { SearchInput } from '../components/SearchInput'
import { useTableState } from '../hooks/useTableState'
import { useUrlState } from '../hooks/useUrlState'
import { apiErrorText } from '../lib/errors'
import { useConnectionTest } from '../components/ConnectionTest'

interface RegistryForm {
  name: string
  server: string
  username: string
  password: string
  email: string
  insecureSkipTLS: boolean
}
const EMPTY: RegistryForm = { name: '', server: '', username: '', password: '', email: '', insecureSkipTLS: false }

function toPayload(f: RegistryForm, editing: boolean): registriesApi.RegistryPayload {
  const out: registriesApi.RegistryPayload = { server: f.server.trim(), username: f.username.trim(), email: f.email.trim(), insecureSkipTLS: f.insecureSkipTLS }
  if (!editing) out.name = f.name.trim()
  if (f.password) out.password = f.password
  return out
}

function RegistryFields({ form, setForm, editing }: { form: RegistryForm; setForm: (fn: (f: RegistryForm) => RegistryForm) => void; editing: boolean }) {
  const { t } = useTranslation()
  const set = <K extends keyof RegistryForm>(k: K, v: RegistryForm[K]) => setForm((f) => ({ ...f, [k]: v }))
  return (
    <>
      <Field label={t('cluster.columns.name')} hint={t('registries.nameHint')}>
        <Input mono value={form.name} onChange={(e) => set('name', e.target.value)} required disabled={editing} pattern="[a-z0-9]([a-z0-9-]{0,40}[a-z0-9])?" placeholder="ghcr-corp" />
      </Field>
      <Field label={t('registries.server')}>
        <Input mono value={form.server} onChange={(e) => set('server', e.target.value)} required placeholder="ghcr.io · docker.io · harbor.example.com" />
      </Field>
      <div className="grid grid-cols-2 gap-3">
        <Field label={t('login.username')}>
          <Input value={form.username} onChange={(e) => set('username', e.target.value)} required autoComplete="off" />
        </Field>
        <Field label={t('registries.password')}>
          <Input type="password" value={form.password} onChange={(e) => set('password', e.target.value)} required={!editing} autoComplete="new-password" placeholder={editing ? t('clusterAdmin.keepCredential') : ''} />
        </Field>
      </div>
      <Field label={t('registries.email')}>
        <Input type="email" value={form.email} onChange={(e) => set('email', e.target.value)} />
      </Field>
      <Checkbox label={t('registries.insecure')} checked={form.insecureSkipTLS} onChange={(e) => set('insecureSkipTLS', e.target.checked)} />
    </>
  )
}

/**
 * Image registries (platform, global admin). Creating one checks the
 * credential against the registry (Distribution API) before saving it; the
 * distribution to namespaces is done from each cluster (Registries tab).
 */
export function ImageRegistries() {
  const { t } = useTranslation()
  const confirm = useConfirm()
  const queryClient = useQueryClient()
  const invalidate = () => void queryClient.invalidateQueries({ queryKey: ['registries'] })
  const query = useQuery({ queryKey: ['registries'], queryFn: registriesApi.listRegistries })
  const [tableState, setTableState] = useTableState({ sortKey: 'name' })
  const [filters, setFilters] = useUrlState(['q'] as const)
  const [form, setForm] = useState<RegistryForm>(EMPTY)
  const [error, setError] = useState<string | null>(null)
  const [notice, setNotice] = useState<string | null>(null)
  const [editTarget, setEditTarget] = useState<registriesApi.ImageRegistry | null>(null)
  // The create form lives in a modal opened from the header, like the edit
  // one: as a fixed side column it took 40% of the width even when unused.
  const [creating, setCreating] = useState(false)
  const [createError, setCreateError] = useState<string | null>(null)
  const createFormId = useId()
  const createTest = useConnectionTest(() => registriesApi.testRegistry(toPayload(form, false)), JSON.stringify(form), !form.server)

  const createMutation = useMutation({
    mutationFn: registriesApi.createRegistry,
    onSuccess: () => {
      invalidate()
      setForm(EMPTY)
      setCreateError(null)
      setCreating(false)
    },
    onError: (err) => setCreateError(apiErrorText(err, t('registries.error'))),
  })
  const deleteMutation = useMutation({
    mutationFn: registriesApi.deleteRegistry,
    onSuccess: (res) => {
      invalidate()
      setNotice(t('registries.deleted', { removed: res.secretsRemoved, failed: res.secretsFailed }))
    },
    onError: (err) => setError(apiErrorText(err, t('registries.error'))),
  })

  const search = filters.q.trim().toLowerCase()
  const registries = (query.data ?? []).filter(
    (r) => !search || r.name.toLowerCase().includes(search) || r.server.toLowerCase().includes(search) || r.username.toLowerCase().includes(search),
  )

  const columns: DataTableColumn<registriesApi.ImageRegistry>[] = [
    {
      key: 'name',
      header: t('cluster.columns.name'),
      render: (r) => (
        <div className="min-w-0">
          <div className="font-medium">{r.name}</div>
          <div className="truncate font-mono text-xs text-fg-muted">{r.secretName}</div>
        </div>
      ),
      sortValue: (r) => r.name,
      primary: true,
    },
    {
      key: 'server',
      header: t('registries.server'),
      cellClassName: 'max-w-0 w-full font-mono text-xs',
      render: (r) => (
        <span className="flex flex-wrap items-center gap-1">
          <span className="min-w-0 max-w-full truncate" title={r.server}>
            {r.server}
          </span>
          <span className="text-fg-muted">({r.username})</span>
          {r.insecureSkipTLS && <Badge tone="warning">{t('clusterAdmin.insecureBadge')}</Badge>}
        </span>
      ),
      sortValue: (r) => r.server,
      primary: true,
    },
    { key: 'bindings', header: t('registries.bindings'), render: (r) => r.bindingCount, sortValue: (r) => r.bindingCount },
  ]

  return (
    <div>
      <PageHeader
        title={t('registries.title')}
        description={t('registries.description')}
        breadcrumb={[{ label: t('nav.dashboard'), to: '/' }, { label: t('nav.sectionAdmin') }, { label: t('registries.title') }]}
        actions={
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
            {t('registries.add')}
          </Button>
        }
      />
      {error && (
        <Alert tone="danger" className="mb-4">
          {error}
        </Alert>
      )}
      {notice && (
        <Alert tone="success" className="mb-4">
          {notice}
        </Alert>
      )}
      <div className="min-w-0">
        <Toolbar>
          <SearchInput value={filters.q} onChange={(v) => setFilters({ q: v })} />
          {search && (
            <Button variant="ghost" size="sm" onClick={() => setFilters({ q: '' })}>
              {t('common.clearFilters')}
            </Button>
          )}
        </Toolbar>
        <DataTable
          columns={columns}
          data={registries}
          rowKey={(r) => String(r.id)}
          isLoading={query.isPending}
          error={query.isError ? apiErrorText(query.error, t('common.error')) : undefined}
          filtered={search !== ''}
          emptyMessage={t('registries.empty')}
          state={tableState}
          onStateChange={setTableState}
          actions={(r) => (
            <RowActions>
              <MenuItem onSelect={() => setEditTarget(r)}>
                <Pencil className="h-4 w-4" aria-hidden="true" />
                {t('clusterAdmin.edit')}
              </MenuItem>
              <MenuItem
                danger
                onSelect={async () => {
                  if (!(await confirm({ title: t('registries.confirmDelete', { name: r.name, count: r.bindingCount }), danger: true, confirmLabel: t('clusterAdmin.delete') }))) return
                  deleteMutation.mutate(r.id)
                }}
              >
                <Trash2 className="h-4 w-4" aria-hidden="true" />
                {t('clusterAdmin.delete')}
              </MenuItem>
            </RowActions>
          )}
        />
      </div>
      {creating && (
        <Modal
          variant="center"
          onClose={() => setCreating(false)}
          size="md"
          title={t('registries.add')}
          description={t('registries.addHint')}
          footer={
            <>
              {createTest.button}
              <Button variant="secondary" onClick={() => setCreating(false)} disabled={createMutation.isPending}>
                {t('clusterAdmin.cancel')}
              </Button>
              <Button type="submit" form={createFormId} variant="primary" disabled={createMutation.isPending}>
                {createMutation.isPending ? t('registries.validating') : t('registries.add')}
              </Button>
            </>
          }
        >
          <form
            id={createFormId}
            onSubmit={(e: FormEvent) => {
              e.preventDefault()
              setCreateError(null)
              setNotice(null)
              createMutation.mutate(toPayload(form, false))
            }}
            className="space-y-3"
          >
            {createError && <Alert tone="danger">{createError}</Alert>}
            <RegistryFields form={form} setForm={setForm} editing={false} />
            {createTest.result}
          </form>
        </Modal>
      )}
      {editTarget && (
        <EditRegistryModal
          registry={editTarget}
          onClose={() => setEditTarget(null)}
          onSaved={() => {
            invalidate()
            setEditTarget(null)
          }}
        />
      )}
    </div>
  )
}

function EditRegistryModal({ registry, onClose, onSaved }: { registry: registriesApi.ImageRegistry; onClose: () => void; onSaved: () => void }) {
  const { t } = useTranslation()
  const formId = useId()
  const [form, setForm] = useState<RegistryForm>({ ...EMPTY, name: registry.name, server: registry.server, username: registry.username, email: registry.email ?? '', insecureSkipTLS: registry.insecureSkipTLS })
  const [error, setError] = useState<string | null>(null)
  const test = useConnectionTest(() => registriesApi.testRegistry(toPayload(form, true), registry.id), JSON.stringify(form), !form.server)
  const mutation = useMutation({
    mutationFn: (payload: registriesApi.RegistryPayload) => registriesApi.updateRegistry(registry.id, payload),
    onSuccess: onSaved,
    onError: (err) => setError(apiErrorText(err, t('registries.error'))),
  })
  return (
    <Modal
      variant="center"
      onClose={onClose}
      size="md"
      title={t('clusterAdmin.editTitle', { name: registry.name })}
      footer={
        <>
          {test.button}
          <Button variant="secondary" onClick={onClose} disabled={mutation.isPending}>
            {t('clusterAdmin.cancel')}
          </Button>
          <Button type="submit" form={formId} variant="primary" disabled={mutation.isPending}>
            {mutation.isPending ? t('registries.validating') : t('clusterAdmin.save')}
          </Button>
        </>
      }
    >
      <form
        id={formId}
        onSubmit={(e: FormEvent) => {
          e.preventDefault()
          setError(null)
          mutation.mutate(toPayload(form, true))
        }}
        className="space-y-3"
      >
        <RegistryFields form={form} setForm={setForm} editing />
        <p className="text-xs text-fg-muted">{t('registries.rotateHint', { count: registry.bindingCount })}</p>
        {error && <Alert tone="danger">{error}</Alert>}
        {test.result}
      </form>
    </Modal>
  )
}
