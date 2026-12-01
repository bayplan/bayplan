import type { BadgeTone } from '../components/ui'
import type { Origin } from '../api/flux'

const FLUX_CATEGORIES: ReadonlySet<string> = new Set(['gitops', 'platform', 'flux'])

/** Flux applies it (any of its three categories), confirmed or not. */
export function isFlux(o: Origin | undefined): boolean {
  return o !== undefined && FLUX_CATEGORIES.has(o.category)
}

/**
 * A write Flux would revert: the backend refuses it to editors (409) and asks
 * admins for an explicit override. Same rule as k8s.Origin.Guarded: not for a
 * label the inventory does not confirm, nor for an origin inherited from the
 * owner (a pod). The backend decides; this only hides buttons that would fail.
 */
export function isGuarded(o: Origin | undefined): boolean {
  return isFlux(o) && !o?.unconfirmed && !o?.via
}

/**
 * Editing the YAML would drift it from Git: like isGuarded, but also for an
 * origin inherited from the owner (a pod of a Flux Deployment keeps the
 * change until it is recreated). Same rule as k8s.Origin.GuardedForEdit.
 */
export function isEditGuarded(o: Origin | undefined): boolean {
  return isFlux(o) && !o?.unconfirmed
}

/**
 * Whether this user may force a write Flux would revert: cluster admins,
 * unless the cluster's override policy locks the object for everyone
 * (origin.locked). The backend decides; this only hides what would fail.
 */
export function canForce(o: Origin | undefined, isAdmin: boolean): boolean {
  return isAdmin && !o?.locked
}

/** "Kustomization team-gitops/pro-web", or "Flux" without an owner. */
export function ownerText(o: Origin | undefined): string {
  return o?.owner ? `${o.owner.kind} ${o.owner.namespace}/${o.owner.name}` : 'Flux'
}

/**
 * Badge tone by origin: our GitOps is the good path (green), the platform's
 * neutral, Helm outside Flux and the panel's own GitOps amber (the backlog to
 * migrate), and a label the inventory does not confirm amber too: it says
 * something that is not true. Literal tones, see ui/StatusDot.
 */
export function originTone(o: Origin): BadgeTone {
  if (o.unconfirmed) return 'warning'
  switch (o.category) {
    case 'gitops':
      return 'success'
    case 'platform':
    case 'flux':
      return 'neutral'
    case 'helm':
    case 'bayplan-gitops':
      return 'warning'
    default:
      return 'neutral'
  }
}

/**
 * The 409 of the Flux guard in the user's language. The backend's `error` is
 * English (all its messages are); the structured origin is enough to say the
 * same, per category, like the detail page does.
 */
export function fluxRefusalText(r: { origin: Origin; objects?: { object: string }[] }, t: (k: string, opts?: Record<string, unknown>) => string): string {
  const o = r.origin
  const object = r.objects?.[0]?.object ?? t('flux.refusal.thisObject')
  const opts = { object, owner: ownerText(o), name: originLabel(o, t), repo: o.repo || 'Git', via: o.via ?? '' }
  const text = o.via ? t('flux.refusal.inherited', opts) : t(`flux.refusal.${o.category}`, opts)
  return o.locked ? `${text} ${t('flux.refusal.locked')}` : text
}

/** Short name of the origin: the configured engine name or the category's. */
export function originLabel(o: Origin, t: (k: string, opts?: Record<string, unknown>) => string): string {
  if (o.unconfirmed) return t('origin.unconfirmed')
  if ((o.category === 'gitops' || o.category === 'platform') && o.name) return o.name
  return t(`origin.category.${o.category}`)
}

/** A Flux revision ("main@sha1:<40 hex>") with the commit shortened. */
export function shortRevision(rev?: string): string {
  if (!rev) return '—'
  return rev.replace(/(sha1|sha256):([0-9a-f]{12})[0-9a-f]+/, '$1:$2')
}
