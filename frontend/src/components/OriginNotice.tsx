import { useTranslation } from 'react-i18next'
import type { Origin } from '../api/flux'
import { isFlux, isGuarded, originLabel, ownerText, shortRevision } from '../lib/origin'
import { Alert, DescriptionList, type DescriptionItem } from './ui'
import { safeHttpUrl } from '../lib/url'

/**
 * What the detail page says about an object's origin: where to change it and
 * why a change made here would not last. One message per case (our GitOps,
 * the platform, an unconfirmed label, an inherited origin), plus the facts:
 * owner, applied revision, path in the repository.
 */
export function OriginNotice({ origin, isAdmin }: { origin: Origin; isAdmin: boolean }) {
  const { t } = useTranslation()
  if (!isFlux(origin)) return null
  const owner = ownerText(origin)
  let text: string
  if (origin.unconfirmed) {
    text = t('flux.detail.unconfirmed', { owner })
  } else if (origin.via) {
    text = t('flux.detail.inherited', { via: origin.via, name: originLabel(origin, t) })
    if (origin.locked && isAdmin) text = `${text} ${t('flux.detail.lockedShort')}`
  } else {
    const base = t(`flux.detail.${origin.category}`, { owner, name: origin.name ?? '', repo: origin.repo || 'Git' })
    const who = origin.locked ? 'locked' : isAdmin ? 'admin' : 'editor'
    text = `${base} ${isGuarded(origin) ? t(`flux.detail.${who}`) : ''}`.trim()
  }
  const link = safeHttpUrl(origin.repoURL)
  const items: DescriptionItem[] = [
    { label: t('origin.owner'), value: owner, mono: true },
    ...(origin.revision ? [{ label: t('flux.revision'), value: shortRevision(origin.revision), mono: true }] : []),
    ...(origin.path
      ? [
          {
            label: t('origin.path'),
            value: link ? (
              <a href={link} target="_blank" rel="noreferrer noopener" className="text-link hover:underline">
                {origin.repo ? `${origin.repo}:${origin.path}` : origin.path}
              </a>
            ) : (
              origin.path
            ),
            mono: true,
          },
        ]
      : []),
  ]
  return (
    <Alert tone={origin.unconfirmed ? 'warning' : 'info'} className="mb-3">
      <p>{text}</p>
      {!origin.unconfirmed && (
        <div className="mt-2">
          <DescriptionList items={items} columns={3} />
        </div>
      )}
    </Alert>
  )
}
