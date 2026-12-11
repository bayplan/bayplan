import { api } from '../lib/api'

/** A Bayplan tag: `key` (plain, value '') or `key=value`. Kept in the panel, not on the objects. */
export interface Tag {
  key: string
  value: string
}

/** An object of a cluster's cache with its tags. namespace '' = cluster-scoped. */
export interface ObjectTags {
  clusterId: number
  kind: string
  namespace: string
  name: string
  tags: Tag[]
  /** The sweeper did not find it in the cache; its tags go after a grace period. */
  missingSince?: string
}

export interface TagSearchResult {
  clusters: { id: number; name: string; tags: Tag[] }[]
  objects: (Omit<ObjectTags, 'missingSince'> & { clusterName: string; missing: boolean })[]
  truncated: boolean
}

/** before: the set the editor started from; the server answers 409 if it changed meanwhile. */
export function setClusterTags(clusterId: number, tags: Tag[], before?: Tag[]) {
  return api.put<{ tags: Tag[] }>(`/clusters/${clusterId}/tags`, { tags, before }).then((r) => r.data.tags)
}

/** Tagged objects of a cluster, optionally of one kind (API plural, e.g. deployments). */
export function listObjectTags(clusterId: number, kind?: string) {
  return api.get<ObjectTags[]>(`/clusters/${clusterId}/object-tags`, { params: kind ? { kind } : undefined }).then((r) => r.data)
}

export function setObjectTags(clusterId: number, kind: string, namespace: string, name: string, tags: Tag[], before?: Tag[]) {
  const ns = namespace || '-'
  return api
    .put<{ tags: Tag[] }>(`/clusters/${clusterId}/resources/${kind}/${encodeURIComponent(ns)}/${encodeURIComponent(name)}/tags`, { tags, before })
    .then((r) => r.data.tags)
}

/** kind: an API plural, 'cluster' for clusters only, or undefined for everything. */
export function searchTags(selector: string, kind?: string) {
  return api.get<TagSearchResult>('/tags/search', { params: { selector, ...(kind ? { kind } : {}) } }).then((r) => r.data)
}

/** Keys in use on the visible clusters and their objects, with their values. */
export function listTagKeys() {
  return api.get<Record<string, string[]>>('/tags/keys').then((r) => r.data)
}
