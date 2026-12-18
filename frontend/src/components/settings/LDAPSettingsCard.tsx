import { useEffect, useState, type FormEvent } from 'react'
import { useTranslation } from 'react-i18next'
import { useMutation } from '@tanstack/react-query'
import * as settingsApi from '../../api/settings'
import { Alert, Button, Card, Checkbox, Field, Input, Select, Textarea } from '../ui'
import { apiErrorText } from '../../lib/errors'
import { useConnectionTest } from '../ConnectionTest'

type Preset = 'custom' | 'ad' | 'openldap' | 'freeipa'

// What each directory calls things. A preset only fills the form: the saved
// configuration is always the explicit filters and attributes, so the backend
// has no per-vendor mode.
const PRESETS: Record<Exclude<Preset, 'custom'>, Partial<settingsApi.LDAPSettingsPayload>> = {
  ad: {
    displayName: 'Active Directory',
    userFilter: '(&(objectCategory=person)(objectClass=user)(sAMAccountName={username}))',
    usernameAttr: 'sAMAccountName',
    displayNameAttr: 'displayName',
    emailAttr: 'mail',
    uidAttr: 'objectGUID',
    photoAttr: 'thumbnailPhoto',
    groupMode: 'memberOf',
  },
  openldap: {
    displayName: 'LDAP',
    userFilter: '(&(objectClass=inetOrgPerson)(uid={username}))',
    usernameAttr: 'uid',
    displayNameAttr: 'cn',
    emailAttr: 'mail',
    uidAttr: 'entryUUID',
    photoAttr: 'jpegPhoto',
    groupMode: 'memberOf',
    nestedGroups: false,
  },
  freeipa: {
    displayName: 'FreeIPA',
    userFilter: '(&(objectClass=person)(uid={username}))',
    usernameAttr: 'uid',
    displayNameAttr: 'cn',
    emailAttr: 'mail',
    uidAttr: 'ipaUniqueID',
    photoAttr: 'jpegPhoto',
    groupMode: 'memberOf',
    nestedGroups: false,
  },
}

interface Props {
  initial: settingsApi.LDAPSettings
  onSaved: () => void
}

/**
 * LDAP directory login. Directory users sign in with the same form as local
 * ones; their groups grant roles through "SSO groups" with the LDAP source.
 */
export function LDAPSettingsCard({ initial, onSaved }: Props) {
  const { t } = useTranslation()
  const [form, setForm] = useState<settingsApi.LDAPSettingsPayload>(toPayload(initial))
  const [bindPassword, setBindPassword] = useState('')
  const [testUser, setTestUser] = useState('')
  const [error, setError] = useState<string | null>(null)
  const [saved, setSaved] = useState(false)

  useEffect(() => {
    setForm(toPayload(initial))
    setBindPassword('')
  }, [initial])

  const payload = () => ({ ...form, ...(bindPassword ? { bindPassword } : {}) })

  const mutation = useMutation({
    mutationFn: settingsApi.updateLDAP,
    onSuccess: () => {
      setError(null)
      setSaved(true)
      setBindPassword('')
      onSaved()
    },
    onError: (err) => {
      setSaved(false)
      setError(apiErrorText(err, t('settings.saveError')))
    },
  })

  const test = useConnectionTest(
    () => settingsApi.testLDAP(payload(), testUser),
    JSON.stringify([form, bindPassword, testUser]),
    !form.url || !form.userBaseDN,
  )

  function set<K extends keyof settingsApi.LDAPSettingsPayload>(key: K, value: settingsApi.LDAPSettingsPayload[K]) {
    setForm((f) => ({ ...f, [key]: value }))
  }

  function handleSubmit(e: FormEvent) {
    e.preventDefault()
    setSaved(false)
    mutation.mutate(payload())
  }

  const plain = form.url.startsWith('ldap://') && !form.startTLS

  return (
    <Card className="p-5">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h2 className="text-base font-semibold">{t('settings.ldap.title')}</h2>
          <p className="mt-1 text-sm text-fg-muted">{t('settings.ldap.hint')}</p>
        </div>
        <label className="flex items-center text-sm text-fg-muted">
          {t('settings.oidc.preset')}
          <Select
            defaultValue="custom"
            onChange={(e) => {
              const p = e.target.value as Preset
              if (p !== 'custom') setForm((f) => ({ ...f, ...PRESETS[p] }))
            }}
            className="ml-2 h-8 w-auto text-sm"
          >
            <option value="custom">{t('settings.oidc.presetGeneric')}</option>
            <option value="ad">Active Directory</option>
            <option value="openldap">OpenLDAP</option>
            <option value="freeipa">FreeIPA</option>
          </Select>
        </label>
      </div>

      {initial.enabled && !initial.active && initial.lastError && (
        <Alert tone="danger" className="mt-4">
          {t('settings.ldap.inactive', { error: initial.lastError })}
        </Alert>
      )}

      <form onSubmit={handleSubmit} className="mt-4 grid min-w-0 gap-3 md:grid-cols-2 [&>*]:min-w-0">
        <Checkbox label={t('settings.ldap.enabled')} hint={t('settings.ldap.enabledHint')} checked={form.enabled} onChange={(e) => set('enabled', e.target.checked)} className="md:col-span-2" />

        <Field label={t('settings.ldap.displayName')} hint={t('settings.ldap.displayNameHint')}>
          <Input value={form.displayName} onChange={(e) => set('displayName', e.target.value)} maxLength={60} placeholder="Active Directory" />
        </Field>
        <Field label={t('settings.ldap.url')}>
          <Input mono value={form.url} onChange={(e) => set('url', e.target.value)} required={form.enabled} placeholder="ldaps://dc1.example.com" />
        </Field>
        <Checkbox label={t('settings.ldap.startTLS')} checked={form.startTLS} onChange={(e) => set('startTLS', e.target.checked)} className="md:col-span-2" />

        <Field label={t('settings.ldap.bindDN')} hint={t('settings.ldap.bindDNHint')}>
          <Input mono value={form.bindDN} onChange={(e) => set('bindDN', e.target.value)} placeholder="cn=bayplan,ou=services,dc=example,dc=com" />
        </Field>
        <Field label={t('settings.ldap.bindPassword')}>
          <Input
            mono
            type="password"
            value={bindPassword}
            onChange={(e) => setBindPassword(e.target.value)}
            autoComplete="new-password"
            placeholder={initial.bindPasswordSet ? t('settings.oidc.secretKept') : ''}
          />
        </Field>
        <Field label={t('settings.ldap.userBaseDN')}>
          <Input mono value={form.userBaseDN} onChange={(e) => set('userBaseDN', e.target.value)} required={form.enabled} placeholder="ou=people,dc=example,dc=com" />
        </Field>
        <Field label={t('settings.ldap.userFilter')} hint={t('settings.ldap.userFilterHint')}>
          <Input mono value={form.userFilter} onChange={(e) => set('userFilter', e.target.value)} />
        </Field>

        <details className="md:col-span-2">
          <summary className="cursor-pointer text-sm text-fg-muted">{t('settings.ldap.advanced')}</summary>
          <div className="mt-3 grid min-w-0 gap-3 md:grid-cols-2 [&>*]:min-w-0">
            <Field label={t('settings.ldap.usernameAttr')}>
              <Input mono value={form.usernameAttr} onChange={(e) => set('usernameAttr', e.target.value)} />
            </Field>
            <Field label={t('settings.ldap.uidAttr')} hint={t('settings.ldap.uidAttrHint')}>
              <Input mono value={form.uidAttr} onChange={(e) => set('uidAttr', e.target.value)} />
            </Field>
            <Field label={t('settings.ldap.displayNameAttr')}>
              <Input mono value={form.displayNameAttr} onChange={(e) => set('displayNameAttr', e.target.value)} />
            </Field>
            <Field label={t('settings.ldap.emailAttr')}>
              <Input mono value={form.emailAttr} onChange={(e) => set('emailAttr', e.target.value)} />
            </Field>
            <Field label={t('settings.ldap.photoAttr')} hint={t('settings.ldap.photoAttrHint')}>
              <Input mono value={form.photoAttr} onChange={(e) => set('photoAttr', e.target.value)} placeholder="thumbnailPhoto" />
            </Field>
            <Field label={t('settings.ldap.groupMode')}>
              <Select value={form.groupMode} onChange={(e) => set('groupMode', e.target.value as settingsApi.LDAPSettings['groupMode'])}>
                <option value="memberOf">{t('settings.ldap.groupModeMemberOf')}</option>
                <option value="search">{t('settings.ldap.groupModeSearch')}</option>
              </Select>
            </Field>
            <Field label={t('settings.ldap.groupBaseDN')} hint={t('settings.ldap.groupBaseDNHint')}>
              <Input mono value={form.groupBaseDN} onChange={(e) => set('groupBaseDN', e.target.value)} placeholder="ou=groups,dc=example,dc=com" />
            </Field>
            {form.groupMode === 'search' && (
              <Field label={t('settings.ldap.groupFilter')} hint={t('settings.ldap.groupFilterHint')} className="md:col-span-2">
                <Input mono value={form.groupFilter} onChange={(e) => set('groupFilter', e.target.value)} />
              </Field>
            )}
            <Checkbox
              label={t('settings.ldap.nestedGroups')}
              hint={t('settings.ldap.nestedGroupsHint')}
              checked={form.nestedGroups}
              onChange={(e) => set('nestedGroups', e.target.checked)}
              className="md:col-span-2"
            />
            <Field label={t('settings.ldap.caCert')} hint={t('settings.ldap.caCertHint')} className="md:col-span-2">
              <Textarea mono rows={4} value={form.caCert} onChange={(e) => set('caCert', e.target.value)} placeholder="-----BEGIN CERTIFICATE-----" />
            </Field>
            <Checkbox label={t('settings.ldap.insecure')} checked={form.insecureSkipVerify} onChange={(e) => set('insecureSkipVerify', e.target.checked)} className="md:col-span-2" />
            <Checkbox
              label={t('settings.ldap.allowPlaintext')}
              hint={t('settings.ldap.allowPlaintextHint')}
              checked={form.allowPlaintext}
              onChange={(e) => set('allowPlaintext', e.target.checked)}
              className="md:col-span-2"
            />
          </div>
        </details>

        {(form.insecureSkipVerify || (plain && form.allowPlaintext)) && (
          <Alert tone="warning" className="md:col-span-2">
            {t('settings.ldap.insecureWarning')}
          </Alert>
        )}

        <Field label={t('settings.ldap.testUser')} hint={t('settings.ldap.testUserHint')} className="md:col-span-2">
          <Input value={testUser} onChange={(e) => setTestUser(e.target.value)} autoComplete="off" />
        </Field>

        {error && (
          <Alert tone="danger" className="md:col-span-2">
            {error}
          </Alert>
        )}
        {saved && (
          <Alert tone="success" className="md:col-span-2">
            {t('settings.saved')}
          </Alert>
        )}
        {test.result && <div className="md:col-span-2 break-words">{test.result}</div>}

        <div className="flex flex-wrap gap-2 md:col-span-2">
          <Button type="submit" variant="primary" disabled={mutation.isPending}>
            {mutation.isPending ? t('settings.ldap.validating') : t('settings.save')}
          </Button>
          {test.button}
        </div>
      </form>
    </Card>
  )
}

function toPayload(s: settingsApi.LDAPSettings): settingsApi.LDAPSettingsPayload {
  return {
    enabled: s.enabled,
    displayName: s.displayName,
    url: s.url,
    startTLS: s.startTLS,
    caCert: s.caCert ?? '',
    insecureSkipVerify: s.insecureSkipVerify,
    allowPlaintext: s.allowPlaintext,
    bindDN: s.bindDN,
    userBaseDN: s.userBaseDN,
    userFilter: s.userFilter,
    usernameAttr: s.usernameAttr,
    displayNameAttr: s.displayNameAttr,
    emailAttr: s.emailAttr,
    uidAttr: s.uidAttr,
    photoAttr: s.photoAttr ?? '',
    groupMode: s.groupMode,
    groupBaseDN: s.groupBaseDN,
    groupFilter: s.groupFilter,
    nestedGroups: s.nestedGroups,
  }
}
