import { api } from '../lib/api'
import type { ConnTestResult } from './conntest'
import type { ApplyResult } from './resources'

export type CommitStatusProvider = 'github' | 'gitlab' | 'gitea' | 'bitbucket'

export type SyncMode = 'auto' | 'manual'
export type RefType = 'branch' | 'tag' | 'commit'

/** What a sync would do now: found with a server-side dry run, nothing applied. */
export interface DriftState {
  checkedAt: string
  /** Head of the branch at the check; differs from lastCommit when there are commits not applied. */
  commit?: string
  outOfSync: boolean
  /** Objects a sync would create (missing) or change (changes lists the fields). */
  objects?: ApplyResult[]
  /** Objects a sync would prune. */
  prune?: { kind: string; namespace?: string; name: string }[]
  invalidFiles?: { path: string; error: string }[]
  /** The check itself failed (clone, render, dry run). */
  error?: string
}

export interface GitSource {
  id: number
  clusterId: number
  name: string
  repoUrl: string
  /** Branch name, tag name or full commit hash, depending on refType. */
  branch: string
  /** branch follows its head; tag and commit pin the content. */
  refType: RefType
  path: string
  namespace?: string
  username?: string
  hasToken: boolean
  authType: 'https' | 'ssh'
  hasHostKey: boolean
  prune: boolean
  kustomize: boolean
  /** Applies with the admins group (CRDs, cluster-wide objects); admin-only. */
  applyAsAdmin: boolean
  /** Reports each sync's result on the commit in the git host; absent = off. */
  commitStatus?: CommitStatusProvider
  /** Why the last commit status report failed (usually a read-only token). */
  commitStatusError?: string
  /** auto applies at every interval and webhook; manual only checks for drift then. */
  syncMode: SyncMode
  /** Last comparison of the cluster with the branch; absent = unknown. */
  drift?: DriftState
  intervalSeconds: number
  enabled: boolean
  lastSyncAt?: string
  lastCommit?: string
  lastStatus: 'pending' | 'synced' | 'error'
  lastError?: string
  lastApplied?: ApplyResult[]
  lastPruned?: { kind: string; namespace?: string; name: string }[]
  createdBy?: string
  createdAt: string
}

export interface CreateGitSourcePayload {
  name: string
  repoUrl: string
  branch?: string
  path?: string
  namespace?: string
  username?: string
  token?: string
  intervalSeconds?: number
  authType?: 'https' | 'ssh'
  sshKnownHosts?: string
  prune?: boolean
  kustomize?: boolean
  applyAsAdmin?: boolean
  /** '' turns it off. HTTPS with a token only. */
  commitStatus?: CommitStatusProvider | ''
  syncMode?: SyncMode
  refType?: RefType
}

/**
 * Editing keeps the id (webhook URL, token and prune label). The name is not
 * editable; an empty token or sshKnownHosts keeps the stored value.
 */
export type UpdateGitSourcePayload = Omit<CreateGitSourcePayload, 'name'> & { clearToken?: boolean }

/** The webhook token is only returned when it is generated: afterwards only its hash exists. */
export interface CreatedGitSource extends GitSource {
  webhookToken: string
  webhookPath: string
}

export interface SyncResult {
  commit: string
  applied: ApplyResult[]
  pruned?: { kind: string; namespace?: string; name: string }[]
  invalidFiles?: { path: string; error: string }[]
  /** Not deleted although gone from the repo: untracked (a copy, or applied before tracking), disabled by annotation, or a protected kind. */
  pruneSkipped?: { ref: { kind: string; namespace?: string; name: string }; reason: PruneSkipReason }[]
  skipped: boolean
}

/** Why an object gone from the repo was not pruned. */
export type PruneSkipReason = 'notInventoried' | 'untracked' | 'disabled' | 'protected'

type ObjectRef = { kind: string; namespace?: string; name: string }

/** One sync of a source's history. */
export interface SyncRecord {
  id: number
  trigger: 'schedule' | 'webhook' | 'manual' | 'pending'
  startedAt: string
  finishedAt: string
  commit?: string
  status: 'synced' | 'error'
  error?: string
  applied?: ApplyResult[]
  pruned?: ObjectRef[]
  pruneSkipped?: { ref: ObjectRef; reason: PruneSkipReason }[]
  invalidFiles?: { path: string; error: string }[]
}

export function listSyncs(clusterId: number, id: number) {
  return api.get<SyncRecord[]>(`/clusters/${clusterId}/gitops/${id}/syncs`).then((r) => r.data)
}

export function listGitSources(clusterId: number) {
  return api.get<GitSource[]>(`/clusters/${clusterId}/gitops`).then((r) => r.data)
}

export function createGitSource(clusterId: number, payload: CreateGitSourcePayload) {
  return api.post<CreatedGitSource>(`/clusters/${clusterId}/gitops`, payload).then((r) => r.data)
}

export function updateGitSource(clusterId: number, id: number, payload: UpdateGitSourcePayload) {
  return api.put<GitSource>(`/clusters/${clusterId}/gitops/${id}`, payload).then((r) => r.data)
}

/** Replaces the webhook token; the old one stops working at once. */
export function rotateWebhookToken(clusterId: number, id: number) {
  return api.post<CreatedGitSource>(`/clusters/${clusterId}/gitops/${id}/webhook-token`).then((r) => r.data)
}

/**
 * Lists the repo's refs with the form's credential and checks the ref; nothing
 * is cloned nor applied. With id (the source being edited) a blank credential
 * or known_hosts means the stored one, only for the same repository.
 */
export function testGitSource(clusterId: number, payload: CreateGitSourcePayload & { id?: number }) {
  return api.post<ConnTestResult>(`/clusters/${clusterId}/gitops/test`, payload, { timeout: 50_000 }).then((r) => r.data)
}

export function setGitSourceEnabled(clusterId: number, id: number, enabled: boolean) {
  return api.patch<GitSource>(`/clusters/${clusterId}/gitops/${id}`, { enabled }).then((r) => r.data)
}

/** Compares the cluster with the branch without applying anything; 409 while a sync or check runs. */
export function checkGitSource(clusterId: number, id: number) {
  return api.post<DriftState>(`/clusters/${clusterId}/gitops/${id}/check`).then((r) => r.data)
}

export function syncGitSource(clusterId: number, id: number) {
  return api.post<SyncResult>(`/clusters/${clusterId}/gitops/${id}/sync`).then((r) => r.data)
}

/** What deleting the source with its resources would delete (in order) and keep. */
export interface DeletePlan {
  delete: ObjectRef[]
  keep?: { ref: ObjectRef; reason: PruneSkipReason }[]
}

export interface DeleteResult {
  deleted: ObjectRef[]
  kept?: { ref: ObjectRef; reason: PruneSkipReason }[]
  /** Some deletes failed: the source was kept so the delete can be repeated. */
  failed?: { ref: ObjectRef; error: string }[]
}

export function getDeletePlan(clusterId: number, id: number) {
  return api.get<DeletePlan>(`/clusters/${clusterId}/gitops/${id}/resources`).then((r) => r.data)
}

/** With deleteResources, first deletes what the source applied (prune rules); a 502 carries the DeleteResult with the failures. */
export function deleteGitSource(clusterId: number, id: number, deleteResources = false) {
  return api.delete<DeleteResult | ''>(`/clusters/${clusterId}/gitops/${id}`, { params: deleteResources ? { resources: 'delete' } : undefined }).then((r) => r.data)
}
