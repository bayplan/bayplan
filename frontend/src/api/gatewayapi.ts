import { api } from '../lib/api'
import { overrideParams, type Origin } from './flux'
import type { ApplyResult } from './resources'

/** A parentRef. group/kind empty = a Gateway. */
export interface HTTPRouteParent {
  group?: string
  kind?: string
  /** Empty = the route's namespace. */
  namespace?: string
  name: string
  /** One listener of the Gateway; empty = all that accept the route. */
  sectionName?: string
  port?: number
}

export type PathMatchType = 'PathPrefix' | 'Exact' | 'RegularExpression'
export type ValueMatchType = 'Exact' | 'RegularExpression'

export interface HTTPValueMatch {
  type?: ValueMatchType
  name: string
  value: string
}

export interface HTTPRouteMatch {
  pathType?: PathMatchType
  pathValue?: string
  method?: string
  headers?: HTTPValueMatch[]
  queryParams?: HTTPValueMatch[]
}

/** A backendRef. group/kind empty = a Service; another kind is kept as it is. */
export interface HTTPRouteBackend {
  group?: string
  kind?: string
  namespace?: string
  name: string
  port?: number
  /** Absent = the API's default (1); 0 drains it without removing it. */
  weight?: number
  /** Read-only: the backend has filters the form keeps. */
  hasFilters?: boolean
}

export interface HTTPRouteRule {
  matches: HTTPRouteMatch[]
  backends: HTTPRouteBackend[]
  /** Index of the rule of the existing route it edits; -1 for a new one. */
  source: number
  /** Read-only: fields of that rule the form keeps without showing them (filters, timeouts…). */
  kept?: string[]
}

export interface HTTPRouteSpec {
  namespace: string
  name: string
  parents: HTTPRouteParent[]
  hostnames: string[]
  rules: HTTPRouteRule[]
  /** Version the form was opened on; an edit on another one is refused (409). */
  resourceVersion?: string
}

export function getHTTPRouteForm(clusterId: number, namespace: string, name: string) {
  return api.get<{ spec: HTTPRouteSpec; origin?: Origin }>(`/clusters/${clusterId}/httproutes/${namespace}/${name}/form`).then((r) => r.data)
}

export function applyHTTPRouteForm(clusterId: number, spec: HTTPRouteSpec, opts: { create: boolean; dryRun: boolean; fluxOverride?: boolean }) {
  return api
    .post<{ applied: ApplyResult[]; dryRun: boolean }>(
      `/clusters/${clusterId}/httproutes/form`,
      { spec, create: opts.create, dryRun: opts.dryRun },
      { params: overrideParams(opts.fluxOverride) },
    )
    .then((r) => r.data)
}

/** Listener name of a Gateway summary line ("name PROTOCOL:port host"). */
export function listenerName(line: string): string {
  return line.split(' ')[0] ?? ''
}

/** Port numbers of a Service summary ("80/TCP"). */
export function servicePorts(ports: string[]): number[] {
  return ports.map((p) => Number(p.split('/')[0])).filter((n) => Number.isInteger(n) && n > 0)
}

/** Share of each backend in a rule, in whole percent (the API's default weight is 1). */
export function weightShares(backends: HTTPRouteBackend[]): number[] {
  const weights = backends.map((b) => b.weight ?? 1)
  const total = weights.reduce((a, b) => a + b, 0)
  return weights.map((w) => (total > 0 ? Math.round((w * 100) / total) : 0))
}
