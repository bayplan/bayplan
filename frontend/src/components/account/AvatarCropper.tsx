import { useEffect, useRef, useState, type KeyboardEvent, type PointerEvent } from 'react'
import { useTranslation } from 'react-i18next'
import { ZoomIn, ZoomOut } from 'lucide-react'
import { Button, Modal } from '../ui'

const VIEW = 280 // on-screen crop square, px
const OUT = 512 // side of the image sent to the server
const MAX_ZOOM = 4

interface Props {
  file: File
  onCancel: () => void
  /** The browser could not decode the file (a corrupt image). */
  onUnreadable: () => void
  onDone: (image: Blob) => void
  busy?: boolean
}

/**
 * Lets the user frame their photo: drag to move it, zoom with the slider,
 * the wheel or the keyboard. The circle shows how it will look; what is sent
 * is the square around it, at 512 px. No library: the image is positioned
 * with a transform and the crop is drawn on a canvas at the end.
 */
export function AvatarCropper({ file, onCancel, onUnreadable, onDone, busy }: Props) {
  const { t } = useTranslation()
  // Created and revoked by the same effect: a URL made in a state
  // initializer would be revoked by StrictMode's extra cleanup while the
  // image is still loading it.
  const [url, setUrl] = useState<string | undefined>(undefined)
  const [natural, setNatural] = useState<{ w: number; h: number } | null>(null)
  const [zoom, setZoom] = useState(1) // 1 = the image just covers the square
  const [pos, setPos] = useState({ x: 0, y: 0 }) // image top-left in the square, px
  const drag = useRef<{ x: number; y: number; px: number; py: number } | null>(null)
  const imgRef = useRef<HTMLImageElement>(null)

  useEffect(() => {
    const u = URL.createObjectURL(file)
    setUrl(u)
    return () => URL.revokeObjectURL(u)
  }, [file])

  const base = natural ? VIEW / Math.min(natural.w, natural.h) : 1 // scale that covers the square
  const scale = base * zoom
  const width = natural ? natural.w * scale : VIEW
  const height = natural ? natural.h * scale : VIEW

  // The image always covers the whole square: no empty corners in the photo.
  const clamp = (p: { x: number; y: number }, w = width, h = height) => ({
    x: Math.min(0, Math.max(VIEW - w, p.x)),
    y: Math.min(0, Math.max(VIEW - h, p.y)),
  })

  function onLoad() {
    const img = imgRef.current
    if (!img) return
    const n = { w: img.naturalWidth, h: img.naturalHeight }
    const s = VIEW / Math.min(n.w, n.h)
    setNatural(n)
    setPos({ x: (VIEW - n.w * s) / 2, y: (VIEW - n.h * s) / 2 })
  }

  // Zooms keeping the centre of the square on the same point of the photo.
  function setZoomAround(next: number) {
    if (!natural) return
    const z = Math.min(MAX_ZOOM, Math.max(1, next))
    const ratio = z / zoom
    const c = VIEW / 2
    const w = natural.w * base * z
    const h = natural.h * base * z
    setPos(clamp({ x: c - (c - pos.x) * ratio, y: c - (c - pos.y) * ratio }, w, h))
    setZoom(z)
  }

  function onPointerDown(e: PointerEvent<HTMLDivElement>) {
    e.currentTarget.setPointerCapture(e.pointerId)
    drag.current = { x: e.clientX, y: e.clientY, px: pos.x, py: pos.y }
  }
  function onPointerMove(e: PointerEvent<HTMLDivElement>) {
    const d = drag.current
    if (!d) return
    setPos(clamp({ x: d.px + e.clientX - d.x, y: d.py + e.clientY - d.y }))
  }
  function onKeyDown(e: KeyboardEvent<HTMLDivElement>) {
    const step = e.shiftKey ? 20 : 5
    const moves: Record<string, [number, number]> = { ArrowLeft: [step, 0], ArrowRight: [-step, 0], ArrowUp: [0, step], ArrowDown: [0, -step] }
    if (moves[e.key]) {
      e.preventDefault()
      setPos(clamp({ x: pos.x + moves[e.key][0], y: pos.y + moves[e.key][1] }))
    } else if (e.key === '+' || e.key === '=') setZoomAround(zoom + 0.1)
    else if (e.key === '-') setZoomAround(zoom - 0.1)
  }

  function save() {
    const img = imgRef.current
    if (!img || !natural) return
    const side = VIEW / scale // in source pixels
    const canvas = document.createElement('canvas')
    const out = Math.min(OUT, Math.round(side)) || OUT
    canvas.width = canvas.height = out
    canvas.getContext('2d')!.drawImage(img, -pos.x / scale, -pos.y / scale, side, side, 0, 0, out, out)
    canvas.toBlob((b) => b && onDone(b), 'image/png')
  }

  return (
    <Modal
      variant="center"
      size="sm"
      title={t('account.photoCropTitle')}
      onClose={onCancel}
      footer={
        <>
          <Button variant="secondary" onClick={onCancel} disabled={busy}>
            {t('clusterAdmin.cancel')}
          </Button>
          <Button variant="primary" onClick={save} disabled={busy || !natural}>
            {t('account.photoCropSave')}
          </Button>
        </>
      }
    >
      <div className="flex flex-col items-center gap-4">
        <div
          role="application"
          aria-label={t('account.photoCropHint')}
          tabIndex={0}
          className="relative cursor-grab touch-none overflow-hidden rounded-md bg-neutral-soft outline-none select-none focus-visible:ring-2 focus-visible:ring-primary active:cursor-grabbing"
          style={{ width: VIEW, height: VIEW }}
          onPointerDown={onPointerDown}
          onPointerMove={onPointerMove}
          onPointerUp={() => (drag.current = null)}
          onPointerCancel={() => (drag.current = null)}
          onWheel={(e) => setZoomAround(zoom - e.deltaY * 0.002)}
          onKeyDown={onKeyDown}
        >
          <img
            ref={imgRef}
            src={url}
            alt=""
            draggable={false}
            onLoad={onLoad}
            onError={onUnreadable}
            className="pointer-events-none absolute top-0 left-0 max-w-none origin-top-left"
            style={{ width, height, transform: `translate(${pos.x}px, ${pos.y}px)` }}
          />
          {/* Dim outside the circle: how the photo will look in the app. */}
          <div className="pointer-events-none absolute inset-0 rounded-full shadow-[0_0_0_9999px_rgba(0,0,0,0.45)] ring-2 ring-white/80" />
        </div>
        <div className="flex w-full max-w-[280px] items-center gap-2">
          <ZoomOut className="h-4 w-4 shrink-0 text-fg-muted" aria-hidden="true" />
          <input
            type="range"
            min={1}
            max={MAX_ZOOM}
            step={0.01}
            value={zoom}
            onChange={(e) => setZoomAround(Number(e.target.value))}
            aria-label={t('account.photoZoom')}
            className="w-full accent-primary"
          />
          <ZoomIn className="h-4 w-4 shrink-0 text-fg-muted" aria-hidden="true" />
        </div>
        <p className="text-center text-xs text-fg-muted">{t('account.photoCropHint')}</p>
      </div>
    </Modal>
  )
}
