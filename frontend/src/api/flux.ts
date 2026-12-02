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
  /** Kustomization: deleting it deletes what it applied. */
  prune?: boolean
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
  /** A newer Bayplan installed a newer release: this one leaves it alone. */
  newer: boolean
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

export type FluxFormKind = 'GitRepository' | 'OCIRepository' | 'HelmRepository' | 'Kustomization' | 'HelmRelease'

/** A Flux object as the form edits it (backend k8s.FluxObjectSpec). */
export interface FluxObjectSpec {
  kind: FluxFormKind
  namespace: string
  name: string
  interval: string
  url?: string
  /** GitRepository: branch | tag | semver | commit. OCIRepository: tag | semver | digest. */
  refType?: string
  ref?: string
  secretName?: string
  /** HelmRepository: default | oci. */
  repoType?: string
  sourceKind?: string
  sourceName?: string
  sourceNamespace?: string
  targetNamespace?: string
  path?: string
  prune?: boolean
  wait?: boolean
  chart?: string
  version?: string
  releaseName?: string
  values?: string
}

export interface FluxCredentials {
  username: string
  password: string
}

export const FLUX_RESOURCE_OF: Record<FluxFormKind, FluxResourceKind> = {
  GitRepository: 'gitrepositories',
  OCIRepository: 'ocirepositories',
  HelmRepository: 'helmrepositories',
  Kustomization: 'kustomizations',
  HelmRelease: 'helmreleases',
}

export function getFluxObjectSpec(clusterId: number, r: Pick<FluxResource, 'resource' | 'namespace' | 'name'>) {
  return api.get<{ spec: FluxObjectSpec; origin?: Origin }>(`/clusters/${clusterId}/flux/${r.resource}/${r.namespace}/${r.name}/spec`).then((res) => res.data)
}

/** Requires the admin's identity to be cluster-admin in the cluster (403 otherwise). */
export function createFluxObject(clusterId: number, spec: FluxObjectSpec, credentials?: FluxCredentials) {
  return api.post(`/clusters/${clusterId}/flux/objects`, { spec, credentials })
}

export function updateFluxObject(clusterId: number, spec: FluxObjectSpec, credentials?: FluxCredentials, fluxOverride?: boolean) {
  return api.put(`/clusters/${clusterId}/flux/${FLUX_RESOURCE_OF[spec.kind]}/${spec.namespace}/${spec.name}`, { spec, credentials }, { params: overrideParams(fluxOverride) })
}

/** keep: suspend first, so Flux neither prunes nor uninstalls what it deployed. */
export function deleteFluxObject(clusterId: number, r: Pick<FluxResource, 'resource' | 'namespace' | 'name'>, opts: { keep: boolean; deleteSecret: boolean; fluxOverride?: boolean }) {
  return api.delete(`/clusters/${clusterId}/flux/${r.resource}/${r.namespace}/${r.name}`, {
    params: { keep: opts.keep || undefined, deleteSecret: opts.deleteSecret || undefined, ...overrideParams(opts.fluxOverride) },
  })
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
