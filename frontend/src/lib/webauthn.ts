// Browser side of passkeys (WebAuthn). The server sends the options as JSON
// with binary fields in base64url (challenge, user id, credential ids); the
// browser API wants ArrayBuffers and returns them, so this converts both
// ways. No library: the conversion is a few lines, and the modern
// PublicKeyCredential.parse*FromJSON is used when the browser has it.

type Json = Record<string, unknown>

function b64urlToBuffer(s: string): ArrayBuffer {
  const pad = '='.repeat((4 - (s.length % 4)) % 4)
  const bin = atob((s + pad).replace(/-/g, '+').replace(/_/g, '/'))
  const out = new Uint8Array(bin.length)
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i)
  return out.buffer
}

function bufferToB64url(buf: ArrayBuffer | ArrayBufferView): string {
  const bytes = buf instanceof ArrayBuffer ? new Uint8Array(buf) : new Uint8Array(buf.buffer, buf.byteOffset, buf.byteLength)
  let bin = ''
  for (const b of bytes) bin += String.fromCharCode(b)
  return btoa(bin).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '')
}

function withIds(list: unknown): PublicKeyCredentialDescriptor[] | undefined {
  if (!Array.isArray(list)) return undefined
  return list.map((d: Json) => ({ ...(d as object), id: b64urlToBuffer(d.id as string) }) as PublicKeyCredentialDescriptor)
}

/** Passkeys work in this browser (and the page is a secure context). */
export function passkeysSupported(): boolean {
  return typeof window !== 'undefined' && window.isSecureContext && typeof window.PublicKeyCredential !== 'undefined'
}

/** The server's assertion options ({publicKey: {...}}) as the browser wants them. */
function requestOptions(options: Json): PublicKeyCredentialRequestOptions {
  const pk = (options.publicKey ?? options) as Json
  const PKC = window.PublicKeyCredential as unknown as { parseRequestOptionsFromJSON?: (j: Json) => PublicKeyCredentialRequestOptions }
  if (PKC.parseRequestOptionsFromJSON) return PKC.parseRequestOptionsFromJSON(pk)
  return { ...(pk as object), challenge: b64urlToBuffer(pk.challenge as string), allowCredentials: withIds(pk.allowCredentials) } as PublicKeyCredentialRequestOptions
}

function creationOptions(options: Json): PublicKeyCredentialCreationOptions {
  const pk = (options.publicKey ?? options) as Json
  const PKC = window.PublicKeyCredential as unknown as { parseCreationOptionsFromJSON?: (j: Json) => PublicKeyCredentialCreationOptions }
  if (PKC.parseCreationOptionsFromJSON) return PKC.parseCreationOptionsFromJSON(pk)
  const user = pk.user as Json
  return {
    ...(pk as object),
    challenge: b64urlToBuffer(pk.challenge as string),
    user: { ...(user as object), id: b64urlToBuffer(user.id as string) },
    excludeCredentials: withIds(pk.excludeCredentials),
  } as PublicKeyCredentialCreationOptions
}

/** The browser's answer as the JSON the server parses. */
function credentialJSON(cred: PublicKeyCredential): Json {
  const toJSON = (cred as unknown as { toJSON?: () => unknown }).toJSON
  if (typeof toJSON === 'function') return toJSON.call(cred) as Json
  const r = cred.response as AuthenticatorAttestationResponse & AuthenticatorAssertionResponse
  const response: Json = { clientDataJSON: bufferToB64url(r.clientDataJSON) }
  if ('attestationObject' in r && r.attestationObject) {
    response.attestationObject = bufferToB64url(r.attestationObject)
    if (typeof r.getTransports === 'function') response.transports = r.getTransports()
  } else {
    response.authenticatorData = bufferToB64url(r.authenticatorData)
    response.signature = bufferToB64url(r.signature)
    if (r.userHandle) response.userHandle = bufferToB64url(r.userHandle)
  }
  return {
    id: cred.id,
    rawId: bufferToB64url(cred.rawId),
    type: cred.type,
    authenticatorAttachment: cred.authenticatorAttachment ?? undefined,
    clientExtensionResults: cred.getClientExtensionResults(),
    response,
  }
}

/** Asks the browser for a passkey signature (fingerprint, face, PIN or security key). */
export async function getPasskey(options: Json): Promise<Json> {
  const cred = (await navigator.credentials.get({ publicKey: requestOptions(options) })) as PublicKeyCredential | null
  if (!cred) throw new DOMException('no credential', 'NotAllowedError')
  return credentialJSON(cred)
}

/** Asks the browser to create a passkey for this site. */
export async function createPasskey(options: Json): Promise<Json> {
  const cred = (await navigator.credentials.create({ publicKey: creationOptions(options) })) as PublicKeyCredential | null
  if (!cred) throw new DOMException('no credential', 'NotAllowedError')
  return credentialJSON(cred)
}

/**
 * i18n key for a failed ceremony: the user closed the dialog or it timed out
 * (NotAllowedError), the authenticator already holds a passkey for this
 * account (InvalidStateError), or the page's domain does not match
 * (SecurityError).
 */
export function passkeyErrorKey(err: unknown): string {
  const name = err instanceof DOMException ? err.name : ''
  if (name === 'NotAllowedError' || name === 'AbortError') return 'mfa.passkeyCancelled'
  if (name === 'InvalidStateError') return 'mfa.passkeyExists'
  if (name === 'SecurityError') return 'mfa.passkeyDomain'
  return 'mfa.passkeyFailed'
}

/** A default name for a new passkey, from the platform. */
export function defaultPasskeyName(): string {
  const ua = navigator.userAgent
  if (/iPhone|iPad/.test(ua)) return 'iPhone'
  if (/Android/.test(ua)) return 'Android'
  if (/Mac OS X/.test(ua)) return 'Mac'
  if (/Windows/.test(ua)) return 'Windows'
  if (/Linux/.test(ua)) return 'Linux'
  return 'Passkey'
}
