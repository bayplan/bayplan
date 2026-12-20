import { api } from '../lib/api'
import type { ConnTestResult } from './conntest'

export interface ServerSettings {
  publicURL: string
  /** Agent image written into the onboarding manifest; empty = the default one. */
  agentImage?: string
  /** CA (PEM) the agents trust on top of the system ones; empty = none or the built-in one. */
  agentCACert?: string
}

/**
 * OIDC configuration as the backend returns it: the client secret NEVER
 * travels, only whether it is set. To change it, `clientSecret` is sent with
 * the new value; omitting it keeps the current one.
 */
export interface OIDCSettings {
  enabled: boolean
  displayName: string
  issuer: string
  clientId: string
  clientSecretSet: boolean
  scopes: string
  groupsClaim: string
  usernameClaim: string
  /** If the issuer is Microsoft's, the backend can resolve groups via Graph. */
  graphGroupsFallback: boolean
  /** Redirect URI computed by the backend, to copy into the provider. */
  redirectURI: string
}

export interface OIDCSettingsPayload extends Omit<OIDCSettings, 'clientSecretSet' | 'redirectURI'> {
  clientSecret?: string
}

/**
 * LDAP directory login. The bind password never comes back, only whether it
 * is set; send `bindPassword` to change it, omit it to keep the stored one.
 */
export interface LDAPSettings {
  enabled: boolean
  displayName: string
  url: string
  startTLS: boolean
  caCert: string
  insecureSkipVerify: boolean
  allowPlaintext: boolean
  bindDN: string
  bindPasswordSet: boolean
  userBaseDN: string
  userFilter: string
  usernameAttr: string
  displayNameAttr: string
  emailAttr: string
  uidAttr: string
  /** Attribute with the user's photo ('' reads none). */
  photoAttr: string
  groupMode: 'memberOf' | 'search'
  groupBaseDN: string
  groupFilter: string
  nestedGroups: boolean
  /** Enabled and loaded correctly; lastError says why not. */
  active: boolean
  lastError?: string
}

export interface LDAPSettingsPayload extends Omit<LDAPSettings, 'bindPasswordSet' | 'active' | 'lastError'> {
  bindPassword?: string
}

/** Outgoing mail server for the email notification channels. The password never comes back. */
export interface SMTPSettings {
  host: string
  port: number
  username: string
  passwordSet: boolean
  from: string
  startTLS: boolean
  insecureSkipVerify: boolean
}

export interface SMTPSettingsPayload extends Omit<SMTPSettings, 'passwordSet'> {
  /** Empty = keep the current one. */
  password?: string
}

/** Unit prices for the per-namespace cost estimate (0 = not configured). */
export interface CostSettings {
  cpuCoreHour: number
  memoryGiBHour: number
  currency: string
}

/**
 * Which Flux namespaces are the team's own GitOps and which the platform's,
 * and how to name them. In a cluster override an absent list or name
 * inherits the global one.
 */
export interface GitOpsScope {
  ownNamespaces?: string[] | null
  platformNamespaces?: string[] | null
  ownName?: string
  platformName?: string
  /** Who may force a write on what Flux applies (backend k8s.Override*). */
  override?: FluxOverridePolicy
}

/**
 * admins: cluster admins after a confirmation; admins-not-platform: the same,
 * except for what the platform applies (the default); nobody: not even an admin.
 */
export type FluxOverridePolicy = 'admins' | 'admins-not-platform' | 'nobody'

export interface GitOpsSettings extends GitOpsScope {
  /** Overrides keyed by cluster id. */
  clusters?: Record<string, GitOpsScope>
}

export interface AllSettings {
  server: ServerSettings
  oidc?: OIDCSettings
  ldap?: LDAPSettings
  /** Two-step verification policy for password users (local and LDAP). */
  mfa: MFAPolicy
  smtp: SMTPSettings
  costs: CostSettings
  ai: AISettings
  /** Global scope with the defaults filled in; overrides as stored. */
  gitops: GitOpsSettings
  /** Version of the server binary ("dev" outside a tagged build). */
  serverVersion: string
  /** Agent image used if agentImage is left empty: the one of the same version. */
  defaultAgentImage: string
  /** How the binary serves HTTPS itself: '' (it does not), 'self-signed', 'files' or 'acme'. */
  tlsMode: string
  /** The server already hands the agents the CA of its certificate (built-in self-signed HTTPS or the chart's cert-manager CA). */
  agentCAAuto: boolean
}

export function getSettings() {
  return api.get<AllSettings>('/settings').then((r) => r.data)
}

export function updateServer(payload: ServerSettings) {
  return api.put<ServerSettings>('/settings/server', payload).then((r) => r.data)
}

export interface MFAPolicy {
  require: boolean
}

export function updateMFAPolicy(payload: MFAPolicy) {
  return api.put<MFAPolicy>('/settings/auth.mfa', payload).then((r) => r.data)
}

export function updateLDAP(payload: LDAPSettingsPayload) {
  // Up to the server's worst case: the connection check (15 s) plus, when
  // the unique ID attribute changes, re-keying the directory users (60 s).
  return api.put<LDAPSettings>('/settings/auth.ldap', payload, { timeout: 90_000 }).then((r) => r.data)
}

/** Service account bind and, with testUser, that user's DN and groups (nothing is saved). */
export function testLDAP(payload: LDAPSettingsPayload, testUser: string) {
  return api.post<ConnTestResult>('/settings/ldap/test', { ...payload, testUser }, { timeout: 30_000 }).then((r) => r.data)
}

export function updateOIDC(payload: OIDCSettingsPayload) {
  return api.put<OIDCSettings>('/settings/auth.oidc', payload).then((r) => r.data)
}

/** Sends a test email with the form's SMTP settings (blank password = stored one); empty `to` = your own email. */
export function testSMTP(payload: SMTPSettingsPayload, to: string) {
  return api.post<ConnTestResult>('/settings/smtp/test', { ...payload, to }, { timeout: 30_000 }).then((r) => r.data)
}

/** Discovery plus a check of the client id/secret against the token endpoint (blank secret = stored one). */
export function testOIDC(payload: OIDCSettingsPayload) {
  return api.post<ConnTestResult>('/settings/oidc/test', payload, { timeout: 25_000 }).then((r) => r.data)
}

export function updateSMTP(payload: SMTPSettingsPayload) {
  return api.put<SMTPSettings>('/settings/smtp', payload).then((r) => r.data)
}

export function updateGitOps(payload: GitOpsSettings) {
  return api.put<GitOpsSettings>('/settings/gitops', payload).then((r) => r.data)
}

export function updateCosts(payload: CostSettings) {
  return api.put<CostSettings>('/settings/costs', payload).then((r) => r.data)
}

export type AIProvider = 'openai' | 'anthropic' | 'gemini'

/** LLM behind "Explain". The key never comes back: only whether one is stored. */
export interface AISettings {
  enabled: boolean
  provider: AIProvider | ''
  /** OpenAI-compatible servers only; empty = api.openai.com. */
  baseURL: string
  model: string
  apiKeySet: boolean
  minRole: 'readonly' | 'editor' | 'admin'
  dailyLimitPerUser: number
}

export interface AISettingsPayload extends Omit<AISettings, 'apiKeySet'> {
  /** Empty = keep the current one. */
  apiKey?: string
  clearAPIKey?: boolean
}

export function updateAI(payload: AISettingsPayload) {
  return api.put<AISettings>('/settings/ai', payload).then((r) => r.data)
}

export interface AITestResult {
  ok: boolean
  latencyMs?: number
  reply?: string
  error?: string
}

/** Sends a one-line prompt with the SAVED configuration. A provider failure comes back as 422 with its message. */
export function testAI() {
  return api
    .post<AITestResult>('/settings/ai/test', {}, { validateStatus: (s) => s === 200 || s === 422 })
    .then((r) => r.data)
}
