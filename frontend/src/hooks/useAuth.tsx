import { createContext, useContext, useEffect, useRef, useState, type ReactNode } from 'react'
import { useQueryClient } from '@tanstack/react-query'
import * as authApi from '../api/auth'

export interface CurrentUser {
  id: number
  username: string
  displayName?: string
  email?: string
  /** 'local', 'oidc' or 'ldap': OIDC and LDAP users cannot edit their profile here. */
  source: string
  role: 'admin' | 'editor' | 'readonly' | ''
  mustChangePassword: boolean
  /** Two-step verification is on for this user. */
  mfaEnabled?: boolean
  /** The policy requires it: the profile does not offer turning it off. */
  mfaRequired?: boolean
  /** Factors set up: 'passkey', 'totp'. */
  mfaMethods?: authApi.MFAMethod[]
  /** The server can bind passkeys to a domain (public URL set, or localhost). */
  passkeysAvailable?: boolean
  /** The host passkeys are bound to; another address cannot use them. */
  passkeyRpId?: string
  /** The address (scheme, host, port) passkeys work at. */
  passkeyOrigin?: string
  /** Unused recovery codes (0 without two-step verification). */
  recoveryCodesLeft?: number
  /** Photo URL ('' shows the initial) and where it came from. */
  avatar?: string
  /** 'directory' is the identity source's photo: LDAP, or the OIDC picture the server fetched. */
  avatarSource?: '' | 'upload' | 'directory'
  /** Uninterpreted preferences document; usePreferences normalizes it. */
  preferences?: Record<string, unknown>
}

interface AuthContextValue {
  user: CurrentUser | null
  loading: boolean
  /** Returns the user so the caller can act according to their preferences. */
  login: (username: string, password: string) => Promise<authApi.LoginResult>
  /** Second step of a sign-in; returns the user and, after an enrollment, the recovery codes. */
  verifyMFA: (code: string) => Promise<CurrentUser & { recoveryCodes?: string[] }>
  /** Second step with a passkey, or enrollment with one when name is given. */
  verifyPasskey: (credential: Record<string, unknown>, enrollName?: string) => Promise<CurrentUser & { recoveryCodes?: string[] }>
  /** Re-reads the user (e.g. after turning two-step verification on or off). */
  refresh: () => Promise<void>
  logout: () => Promise<void>
  setup: (token: string, newPassword: string) => Promise<void>
  changePassword: (currentPassword: string, newPassword: string) => Promise<void>
  updateProfile: (payload: { displayName?: string; email?: string }) => Promise<void>
  /** Uploads a profile photo (a File or a cropped Blob), or removes it with null. */
  setAvatar: (image: Blob | null) => Promise<void>
}

const AuthContext = createContext<AuthContextValue | null>(null)

export function AuthProvider({ children }: { children: ReactNode }) {
  const [user, setUser] = useState<CurrentUser | null>(null)
  const [loading, setLoading] = useState(true)
  const queryClient = useQueryClient()
  // Whether a user was ever set in this tab: going from one to none (logout,
  // a /me that no longer resolves) has to drop the TanStack Query cache, or
  // the next person to log in on the same tab is served the previous one's
  // cached data (Secret YAML, users and roles…) until each query refetches.
  const hadUser = useRef(false)

  useEffect(() => {
    if (user) hadUser.current = true
    else if (hadUser.current) {
      hadUser.current = false
      queryClient.clear()
    }
  }, [user, queryClient])

  useEffect(() => {
    authApi
      .me()
      .then(setUser)
      .catch(() => setUser(null))
      .finally(() => setLoading(false))
  }, [])

  async function login(username: string, password: string) {
    const result = await authApi.login(username, password)
    // With a second step due there is no session yet: the user is set by verifyMFA.
    if (!authApi.isMFAChallenge(result)) setUser(result)
    return result
  }

  async function verifyMFA(code: string) {
    return signedIn(await authApi.verifyMFA(code))
  }

  async function verifyPasskey(credential: Record<string, unknown>, enrollName?: string) {
    return signedIn(enrollName === undefined ? await authApi.verifyPasskey(credential) : await authApi.enrollPasskey(enrollName, credential))
  }

  function signedIn(logged: CurrentUser & { recoveryCodes?: string[] }) {
    // Recovery codes are shown once by the login page; they do not belong in the user.
    const { recoveryCodes: _codes, ...current } = logged
    setUser(current)
    return logged
  }

  async function refresh() {
    setUser(await authApi.me())
  }

  async function logout() {
    // The local session is dropped even if the request fails (network, an
    // already-expired session): the user asked to leave, and leaving the UI
    // logged in with a dead cookie helps nobody.
    try {
      await authApi.logout()
    } catch {
      // ignored on purpose, see above
    } finally {
      setUser(null)
      queryClient.clear()
    }
  }

  async function setup(token: string, newPassword: string) {
    setUser(await authApi.completeSetup(token, newPassword))
  }

  async function changePassword(currentPassword: string, newPassword: string) {
    setUser(await authApi.changePassword(currentPassword, newPassword))
  }

  async function updateProfile(payload: { displayName?: string; email?: string }) {
    setUser(await authApi.updateProfile(payload))
  }

  async function setAvatar(image: Blob | null) {
    setUser(image ? await authApi.uploadAvatar(image) : await authApi.removeAvatar())
  }

  return (
    <AuthContext.Provider value={{ user, loading, login, verifyMFA, verifyPasskey, refresh, logout, setup, changePassword, updateProfile, setAvatar }}>
      {children}
    </AuthContext.Provider>
  )
}

export function useAuth(): AuthContextValue {
  const ctx = useContext(AuthContext)
  if (!ctx) throw new Error('useAuth must be used inside <AuthProvider>')

  return ctx
}
