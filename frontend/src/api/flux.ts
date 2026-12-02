import { api } from '../lib/api'

/**
 * The Flux object that applies a resource (labels kustomize.toolkit.fluxcd.io/*
 * or helm.toolkit.fluxcd.io/*). A manual change to that resource is reverted
 * at the next reconciliation, so it is changed in Git.
 */
export interface GitOpsOwner {
  kind: 'Kustomization' | 'HelmRelease'
  namespace: string
  name: string
}

/** Who applies an object; see backend k8s/origin.go. */
export type OriginCategory = 'gitops' | 'platform' | 'flux' | 'helm' | 'bayplan-gitops' | 'manual'

export interface Origin {
  category: OriginCategory
  /** Engine name for gitops/platform, from the settings ("Team GitOps", "platform"). */
  name?: string
  owner?: GitOpsOwner
  /** Flux labels the owner's inventory does not list: probably copied by hand. Not managed. */
  unconfirmed?: boolean
  /** Inherited from this top-level owner ("Deployment/web"). */
  via?: string
  revision?: string
  path?: string
  source?: string
  repo?: string
  repoURL?: string
  /** Helm outside Flux: "namespace/name" of the release. */
  release?: string
  gitopsSource?: string
  /** The cluster's override policy lets nobody force a write on it, not even an admin. */
  locked?: boolean
}

export type FluxResourceKind = 'kustomizations' | 'gitrepositories' | 'ocirepositories' | 'helmrepositories' | 'helmreleases'

export interface FluxResource {
  kind: string
  resource: FluxResourceKind
  namespace: string
  name: string
  /** Status of the Ready condition: True | False | Unknown. */
  ready: string
  reason?: string
  message?: string
  suspended: boolean
  lastAppliedRevision?: string
  lastAttemptedRevision?: string
  /** Sources: revision of the artifact they serve. */
  revision?: string
  /** Kind/namespace/name of the sourceRef. */
  source?: string
  url?: string
  path?: string
  chart?: string
  interval?: string
  lastHandledReconcileAt?: string
  origin?: Origin
  createdAt: string
}

export interface FluxKindStatus {
  synced: boolean
  error?: string
}

export interface FluxOverview {
  installed: boolean
  kinds: Partial<Record<FluxResourceKind, FluxKindStatus>>
  kustomizations: FluxResource[]
  sources: FluxResource[]
  helmReleases: FluxResource[]
}

export function getFlux(clusterId: number) {
  return api.get<FluxOverview>(`/clusters/${clusterId}/flux`).then((r) => r.data)
}

export function reconcileFlux(clusterId: number, r: Pick<FluxResource, 'resource' | 'namespace' | 'name'>) {
  return api.post(`/clusters/${clusterId}/flux/${r.resource}/${r.namespace}/${r.name}/reconcile`)
}

export function suspendFlux(clusterId: number, r: Pick<FluxResource, 'resource' | 'namespace' | 'name'>, suspend: boolean) {
  return api.post(`/clusters/${clusterId}/flux/${r.resource}/${r.namespace}/${r.name}/suspend`, { suspend })
}

export interface FluxController {
  name: string
  image: string
  ready: number
  desired: number
}

/** GET /flux/install: what runs, and what this Bayplan installs. */
export interface FluxInstallState {
  installed: boolean
  /** The release Bayplan installed; empty when Flux was installed by other means. */
  version?: string
  /** Flux manages itself from git: Bayplan neither upgrades nor removes it. */
  bootstrapped: boolean
  controllers: FluxController[]
  bundled: string
  components: string[]
  upgradeAvailable: boolean
}

export interface FluxUninstallResult {
  controllers: number
  customResources: number
  crds: number
}

export function getFluxInstall(clusterId: number) {
  return api.get<FluxInstallState>(`/clusters/${clusterId}/flux/install`).then((r) => r.data)
}

/** Installs, or upgrades a Flux that Bayplan installed, as the acting cluster admin. */
export function installFlux(clusterId: number) {
  return api.post<{ version: string }>(`/clusters/${clusterId}/flux/install`).then((r) => r.data)
}

/** Like `flux uninstall`: what Flux deployed stays in the cluster. */
export function uninstallFlux(clusterId: number) {
  return api.delete<FluxUninstallResult>(`/clusters/${clusterId}/flux/install`).then((r) => r.data)
}

export function fluxManifestUrl(clusterId: number) {
  return `/api/clusters/${clusterId}/flux/install/manifest`
}

/** Body of the 409 the backend answers to a write on a Flux-managed object. */
export interface FluxRefusal {
  /** The backend's text, in English: the UI builds its own from the fields below. */
  error: string
  code: 'flux_managed'
  canOverride: boolean
  origin: Origin
  /** The refused targets ("Deployment/podinfo", "Helm release web"…). */
  objects?: { object: string; namespace?: string; origin: Origin }[]
}

/** The Flux refusal inside an axios error, or undefined for any other error. */
export function fluxRefusal(err: unknown): FluxRefusal | undefined {
  const res = (err as { response?: { status?: number; data?: unknown } } | undefined)?.response
  const data = res?.data as Partial<FluxRefusal> | undefined
  if (res?.status === 409 && data && data.code === 'flux_managed' && data.origin) return data as FluxRefusal
  return undefined
}

/** Query parameters of a write: the admin override travels as ?fluxOverride=true. */
export function overrideParams(fluxOverride?: boolean) {
  return fluxOverride ? { fluxOverride: true } : undefined
}
