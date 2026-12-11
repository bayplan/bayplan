/**
 * Result of every "Test connection" route (backend api/conntest.go): a failure
 * of the remote service comes as ok=false with its message, not as an HTTP
 * error; an HTTP 400 means the form itself is invalid.
 */
export interface ConnTestResult {
  ok: boolean
  latencyMs: number
  message?: string
  error?: string
  detail?: Record<string, unknown>
}
