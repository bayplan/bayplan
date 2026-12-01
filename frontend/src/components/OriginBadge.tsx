import { Link } from 'react-router-dom'
import { useTranslation } from 'react-i18next'
import { GitBranch, Package, TriangleAlert } from 'lucide-react'
import type { Origin } from '../api/flux'
import { isFlux, originLabel, originTone, ownerText } from '../lib/origin'
import { Badge, Tooltip } from './ui'

interface OriginBadgeProps {
  origin: Origin
  clusterId: number
  /** In a table cell: the category only, the details in the tooltip. */
  compact?: boolean
}

/** Where to look at what applies it: the Flux view, the Helm releases or the panel's GitOps. */
function originHref(o: Origin, clusterId: number): string | undefined {
  if (isFlux(o)) return `/clusters/${clusterId}/flux?q=${encodeURIComponent(o.owner?.name ?? '')}`
  if (o.category === 'helm' && o.release) return `/clusters/${clusterId}/helm?q=${encodeURIComponent(o.release.split('/')[1] ?? '')}`
  if (o.category === 'bayplan-gitops') return `/clusters/${clusterId}/gitops`
  return undefined
}

/**
 * The origin of an object: our GitOps, the platform's Flux, Helm outside Flux,
 * the panel's own GitOps. Nothing for manual objects in tables (most of a
 * cluster would carry the same grey badge); the detail page says it in words.
 */
export function OriginBadge({ origin, clusterId, compact }: OriginBadgeProps) {
  const { t } = useTranslation()
  if (origin.category === 'manual') return null
  const label = originLabel(origin, t)
  const lines = [
    // One text per category: our GitOps is changed in our repository, the
    // platform's is not ours to change at all.
    origin.unconfirmed
      ? t('origin.unconfirmedHint', { owner: ownerText(origin) })
      : t(`origin.hint.${origin.category}`, { owner: ownerText(origin), name: origin.name ?? '', repo: origin.repo || 'Git', release: origin.release ?? '' }),
    origin.via ? t('origin.via', { via: origin.via }) : '',
  ].filter(Boolean)
  const Icon = origin.unconfirmed ? TriangleAlert : origin.category === 'helm' ? Package : GitBranch
  const badge = (
    <Badge tone={originTone(origin)}>
      <Icon className="h-3 w-3" aria-hidden="true" />
      {compact || !origin.owner ? label : `${label} · ${ownerText(origin)}`}
    </Badge>
  )
  const href = originHref(origin, clusterId)
  const hint = lines.join(' ')
  return (
    <Tooltip content={hint}>
      {href ? (
        <Link to={href} aria-label={`${label}: ${hint}`} className="inline-flex shrink-0 rounded-full focus-visible:outline-offset-2">
          {badge}
        </Link>
      ) : (
        <span tabIndex={0} aria-label={`${label}: ${hint}`} className="inline-flex shrink-0 rounded-full">
          {badge}
        </span>
      )}
    </Tooltip>
  )
}
