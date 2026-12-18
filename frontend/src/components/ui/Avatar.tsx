import { useState } from 'react'
import { cn } from '../../lib/cn'

const SIZES = {
  xs: 'h-6 w-6 text-xs',
  sm: 'h-8 w-8 text-sm',
  md: 'h-12 w-12 text-lg',
  lg: 'h-24 w-24 text-3xl',
}

interface AvatarProps {
  /** Photo URL; empty shows the initial. */
  src?: string
  /** Name the initial and the alt text come from. */
  name: string
  size?: keyof typeof SIZES
  className?: string
}

/**
 * A user's photo, or their initial when there is none or it fails to load
 * (an identity provider URL that expired, for instance). Provider photos are
 * loaded with no referrer, so the provider does not learn Bayplan's URLs.
 */
export function Avatar({ src, name, size = 'sm', className }: AvatarProps) {
  const [failed, setFailed] = useState<string | null>(null)
  const show = src && failed !== src
  return (
    <span aria-hidden={!show} className={cn('inline-flex shrink-0 items-center justify-center overflow-hidden rounded-full bg-primary-soft font-semibold uppercase text-fg', SIZES[size], className)}>
      {show ? (
        <img src={src} alt={name} referrerPolicy="no-referrer" decoding="async" loading="lazy" className="h-full w-full object-cover" onError={() => setFailed(src)} />
      ) : (
        name.slice(0, 1)
      )}
    </span>
  )
}
