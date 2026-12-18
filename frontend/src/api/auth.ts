import { api } from '../lib/api'
import type { CurrentUser } from '../hooks/useAuth'

export interface AuthStatus {
  setupPending: boolean
  ssoEnabled: boolean
  /** Name of the SSO button, configured in Settings (e.g. "Microsoft Entra ID"). */
  ssoDisplayName?: string
  /** LDAP directory login is active: directory users sign in with the same form. */
  ldapEnabled?: boolean
  ldapDisplayName?: string
}

export function getAuthStatus() {
  return api.get<AuthStatus>('/auth/status').then((r) => r.data)
}

// Full-page navigation (not an axios call): the OIDC Authorization Code flow
// requires a top-level browser redirect to the identity provider, not an XHR
// request.
export function goToSsoLogin() {
  window.location.href = '/api/auth/oidc/login'
}

/** What an authenticator app needs: QR (PNG data URL), the otpauth URI and the key to type by hand. */
export interface MFAEnrollment {
  secret: string
  otpauth: string
  qr: string
}

/**
 * A correct password with two-step verification due: no session yet, the
 * code goes to verifyMFA. "enroll" when the policy requires it and the user
 * has not set it up.
 */
export type MFAChallenge = { mfa: 'verify' } | { mfa: 'enroll'; enrollment: MFAEnrollment }

export type LoginResult = CurrentUser | MFAChallenge

export function isMFAChallenge(r: LoginResult): r is MFAChallenge {
  return 'mfa' in r
}

export function login(username: string, password: string) {
  return api.post<LoginResult>('/auth/login', { username, password }).then((r) => r.data)
}

/** Second step of the sign-in. After an enrollment, the recovery codes come once with the user. */
export function verifyMFA(code: string) {
  return api.post<CurrentUser & { recoveryCodes?: string[] }>('/auth/mfa/verify', { code }).then((r) => r.data)
}

export function setupMFA() {
  return api.post<MFAEnrollment>('/auth/mfa/setup').then((r) => r.data)
}

export function enableMFA(code: string) {
  return api.post<{ recoveryCodes: string[] }>('/auth/mfa/enable', { code }).then((r) => r.data)
}

export function disableMFA(code: string) {
  return api.post('/auth/mfa/disable', { code })
}

export function regenerateRecoveryCodes(code: string) {
  return api.post<{ recoveryCodes: string[] }>('/auth/mfa/recovery-codes', { code }).then((r) => r.data)
}

export function logout() {
  return api.post('/auth/logout')
}

export function me() {
  return api.get<CurrentUser>('/auth/me').then((r) => r.data)
}

export function completeSetup(token: string, newPassword: string) {
  return api.post<CurrentUser>('/auth/setup', { token, newPassword }).then((r) => r.data)
}

export function changePassword(currentPassword: string, newPassword: string) {
  return api
    .post<CurrentUser>('/auth/change-password', { currentPassword, newPassword })
    .then((r) => r.data)
}

/**
 * Profile data. Only for local users: the backend returns 409 for Entra ID
 * ones, whose name and email are sent by the IdP on every login.
 */
export function updateProfile(payload: { displayName?: string; email?: string }) {
  return api.patch<CurrentUser>('/auth/profile', payload).then((r) => r.data)
}

/** PARTIAL merge: only what changes is sent. */
export function updatePreferences(patch: Record<string, unknown>) {
  return api.patch<Record<string, unknown>>('/auth/preferences', patch).then((r) => r.data)
}
