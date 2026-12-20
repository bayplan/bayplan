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
export type MFAMethod = 'passkey' | 'totp'

/** WebAuthn options as the server sends them ({publicKey: {...}}), for lib/webauthn. */
export type PasskeyOptions = Record<string, unknown>

export type MFAChallenge =
  /** passkeyUnavailable: the user has passkeys but this address cannot offer them (public URL). */
  | { mfa: 'verify'; methods: MFAMethod[]; passkey?: PasskeyOptions; passkeyUnavailable?: boolean }
  | { mfa: 'enroll'; methods: MFAMethod[]; enrollment: MFAEnrollment; passkeyCreation?: PasskeyOptions }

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

/** Second step with a passkey: the browser's answer to the login's options. */
export function verifyPasskey(credential: Record<string, unknown>) {
  return api.post<CurrentUser & { recoveryCodes?: string[] }>('/auth/mfa/passkey', { credential }).then((r) => r.data)
}

/** Enrollment at sign-in with a passkey (policy). */
export function enrollPasskey(name: string, credential: Record<string, unknown>) {
  return api.post<CurrentUser & { recoveryCodes?: string[] }>('/auth/mfa/passkey/enroll', { name, credential }).then((r) => r.data)
}

/**
 * Proof of the current second factor before changing factors: a code (app or
 * recovery) or a passkey assertion answering stepUp().
 */
export type FactorProof = { code: string } | { assertion: Record<string, unknown> } | { password: string }

export function stepUp() {
  return api.post<{ methods: MFAMethod[]; passkey: PasskeyOptions | null }>('/auth/mfa/stepup').then((r) => r.data)
}

export interface PasskeyInfo {
  id: number
  name: string
  createdAt: string
  lastUsedAt?: string
  /** Kept in a cloud keychain (iCloud, Google…) and usable from the user's other devices. */
  synced: boolean
}

export function listPasskeys() {
  return api.get<PasskeyInfo[]>('/auth/mfa/passkeys').then((r) => r.data)
}

export function beginPasskey(proof?: FactorProof) {
  return api.post<PasskeyOptions>('/auth/mfa/passkeys/begin', proof ?? {}).then((r) => r.data)
}

export function finishPasskey(name: string, credential: Record<string, unknown>) {
  return api.post<{ recoveryCodes: string[] | null }>('/auth/mfa/passkeys/finish', { name, credential }).then((r) => r.data)
}

export function renamePasskey(id: number, name: string) {
  return api.patch(`/auth/mfa/passkeys/${id}`, { name })
}

export function deletePasskey(id: number, proof: FactorProof) {
  return api.post(`/auth/mfa/passkeys/${id}/delete`, proof)
}

/** The photo goes as a multipart file; the server crops, scales and re-encodes it. */
export function uploadAvatar(image: Blob) {
  const form = new FormData()
  form.append('file', image, 'avatar')
  return api.put<CurrentUser>('/auth/avatar', form).then((r) => r.data)
}

export function removeAvatar() {
  return api.delete<CurrentUser>('/auth/avatar').then((r) => r.data)
}

export function setupMFA(proof?: FactorProof) {
  return api.post<MFAEnrollment>('/auth/mfa/setup', proof ?? {}).then((r) => r.data)
}

export function enableMFA(code: string) {
  return api.post<{ recoveryCodes: string[] | null }>('/auth/mfa/enable', { code }).then((r) => r.data)
}

export function disableMFA(proof: FactorProof) {
  return api.post('/auth/mfa/disable', proof)
}

export function regenerateRecoveryCodes(proof: FactorProof) {
  return api.post<{ recoveryCodes: string[] }>('/auth/mfa/recovery-codes', proof).then((r) => r.data)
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
