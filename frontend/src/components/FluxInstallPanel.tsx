import { useState } from 'react'
import { useTranslation } from 'react-i18next'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Download, Trash2, Workflow } from 'lucide-react'
import * as fluxApi from '../api/flux'
import { Alert, Badge, Button, Card, Input, Modal } from './ui'
import { apiErrorText } from '../lib/errors'

// While Flux starts or goes away the state changes every few seconds.
const POLL_INTERVAL_MS = 5000

/**
 * Installing, upgrading and removing Flux, for cluster admins. Bayplan installs
 * the official release it ships (source, kustomize, helm and notification
 * controllers) with the admin's identity, so the cluster's RBAC decides; when it
 * refuses, the manifest can be downloaded and applied with kubectl. A Flux
 * installed by other means is only shown, and a bootstrapped one (managing
 * itself from git) is left to its repository.
 */
export function FluxInstallPanel({ clusterId, isAdmin, compact }: { clusterId: number; isAdmin: boolean; compact?: boolean }) {
  const { t } = useTranslation()
  const queryClient = useQueryClient()
  const [modal, setModal] = useState<'install' | 'upgrade' | 'uninstall' | null>(null)
  const state = useQuery({
    queryKey: ['flux-install', clusterId],
    queryFn: () => fluxApi.getFluxInstall(clusterId),
    refetchInterval: POLL_INTERVAL_MS,
  })
  const st = state.data
  const refresh = () => {
    void queryClient.invalidateQueries({ queryKey: ['flux-install', clusterId] })
    void queryClient.invalidateQueries({ queryKey: ['flux', clusterId] })
    void queryClient.invalidateQueries({ queryKey: ['clusters'] })
  }
  if (!st) return null

  if (!st.installed) {
    return (
      <Card className="p-5">
        <div className="flex flex-col items-center gap-2 text-center">
          <Workflow className="h-8 w-8 text-fg-muted" aria-hidden="true" />
          <p className="font-medium">{t('flux.notInstalled')}</p>
          <p className="max-w-xl text-sm text-fg-muted">{isAdmin ? t('fluxInstall.installHint', { version: st.bundled }) : t('flux.notInstalledHint')}</p>
          {isAdmin && (
            <Button variant="primary" className="mt-2" onClick={() => setModal('install')}>
              {t('fluxInstall.install', { version: st.bundled })}
            </Button>
          )}
        </div>
        {modal && <InstallModal clusterId={clusterId} state={st} mode="install" onClose={() => setModal(null)} onDone={refresh} />}
      </Card>
    )
  }

  const starting = st.controllers.some((c) => c.ready < c.desired)
  return (
    <Card className={compact ? 'px-4 py-3' : 'p-4'}>
      <div className="flex flex-wrap items-center gap-x-3 gap-y-2 text-sm">
        <span className="font-medium">{st.version ? t('fluxInstall.installedVersion', { version: st.version }) : t('fluxInstall.installedOther')}</span>
        {st.bootstrapped && <Badge tone="neutral">{t('fluxInstall.bootstrapped')}</Badge>}
        {starting && <Badge tone="warning">{t('fluxInstall.starting')}</Badge>}
        <span className="flex flex-wrap gap-1">
          {st.controllers.map((c) => (
            <span key={c.name} title={c.image}>
              <Badge tone={c.ready >= c.desired ? 'success' : 'warning'}>
                {c.name} {c.ready}/{c.desired}
              </Badge>
            </span>
          ))}
        </span>
        {st.newer && <Badge tone="neutral">{t('fluxInstall.newer', { version: st.bundled })}</Badge>}
        {/* Only the Flux Bayplan installed (it carries its version): one
            installed by other means is shown, not removed from here. */}
        {isAdmin && !st.bootstrapped && st.version && !st.newer && (
          <span className="ml-auto flex gap-2">
            {st.upgradeAvailable && (
              <Button size="sm" variant="primary" onClick={() => setModal('upgrade')}>
                {t('fluxInstall.upgrade', { version: st.bundled })}
              </Button>
            )}
            <Button size="sm" variant="ghost" onClick={() => setModal('uninstall')}>
              <Trash2 className="h-3.5 w-3.5" aria-hidden="true" />
              {t('fluxInstall.uninstall')}
            </Button>
          </span>
        )}
      </div>
      {st.bootstrapped && <p className="mt-1 text-xs text-fg-muted">{t('fluxInstall.bootstrappedHint')}</p>}
      {!st.bootstrapped && !st.version && <p className="mt-1 text-xs text-fg-muted">{t('fluxInstall.otherHint')}</p>}
      {modal === 'upgrade' && <InstallModal clusterId={clusterId} state={st} mode="upgrade" onClose={() => setModal(null)} onDone={refresh} />}
      {modal === 'uninstall' && <UninstallModal clusterId={clusterId} onClose={() => setModal(null)} onDone={refresh} />}
    </Card>
  )
}

function InstallModal({ clusterId, state, mode, onClose, onDone }: { clusterId: number; state: fluxApi.FluxInstallState; mode: 'install' | 'upgrade'; onClose: () => void; onDone: () => void }) {
  const { t } = useTranslation()
  const [done, setDone] = useState(false)
  const mutation = useMutation({
    mutationFn: () => fluxApi.installFlux(clusterId),
    onSuccess: () => {
      setDone(true)
      onDone()
    },
  })
  return (
    <Modal
      onClose={onClose}
      variant="center"
      size="lg"
      title={mode === 'install' ? t('fluxInstall.installTitle', { version: state.bundled }) : t('fluxInstall.upgradeTitle', { from: state.version, version: state.bundled })}
      footer={
        <>
          <a href={fluxApi.fluxManifestUrl(clusterId)} download className="mr-auto inline-flex items-center gap-1 self-center text-sm text-link hover:underline">
            <Download className="h-3.5 w-3.5" aria-hidden="true" />
            {t('fluxInstall.download')}
          </a>
          <Button onClick={onClose}>{t('common.close')}</Button>
          {!done && (
            <Button variant="primary" disabled={mutation.isPending} onClick={() => mutation.mutate()}>
              {mutation.isPending ? t('yaml.applying') : mode === 'install' ? t('fluxInstall.installButton') : t('fluxInstall.upgradeButton')}
            </Button>
          )}
        </>
      }
    >
      <div className="space-y-3 text-sm">
        <p className="text-fg-muted">{t('fluxInstall.installIntro')}</p>
        <ul className="flex flex-wrap gap-1">
          {state.components.map((c) => (
            <li key={c}>
              <Badge tone="neutral">{c}</Badge>
            </li>
          ))}
        </ul>
        <p className="text-xs text-fg-muted">{t('fluxInstall.installNote')}</p>
        {done && <Alert tone="success">{t('fluxInstall.installed', { version: state.bundled })}</Alert>}
        {mutation.isError && (
          <Alert tone="danger" title={apiErrorText(mutation.error, t('fluxInstall.error'))}>
            {t('fluxInstall.fallback')}
          </Alert>
        )}
      </div>
    </Modal>
  )
}

function UninstallModal({ clusterId, onClose, onDone }: { clusterId: number; onClose: () => void; onDone: () => void }) {
  const { t } = useTranslation()
  const [confirmText, setConfirmText] = useState('')
  const mutation = useMutation({
    mutationFn: () => fluxApi.uninstallFlux(clusterId),
    onSuccess: onDone,
  })
  const res = mutation.data
  return (
    <Modal
      onClose={onClose}
      variant="center"
      size="lg"
      title={t('fluxInstall.uninstallTitle')}
      footer={
        <>
          <Button onClick={onClose}>{t('common.close')}</Button>
          {!res && (
            <Button variant="danger" disabled={mutation.isPending || confirmText !== 'flux-system'} onClick={() => mutation.mutate()}>
              {mutation.isPending ? t('fluxInstall.uninstalling') : t('fluxInstall.uninstall')}
            </Button>
          )}
        </>
      }
    >
      <div className="space-y-3 text-sm">
        <p>{t('fluxInstall.uninstallIntro')}</p>
        <ul className="list-disc space-y-1 pl-5 text-fg-muted">
          <li>{t('fluxInstall.uninstallKeeps')}</li>
          <li>{t('fluxInstall.uninstallRemoves')}</li>
          <li>{t('fluxInstall.uninstallNamespace')}</li>
        </ul>
        {!res && (
          <label className="block">
            <span className="text-xs text-fg-muted">{t('fluxInstall.uninstallConfirm')}</span>
            <Input
              mono
              className="mt-1"
              value={confirmText}
              onChange={(e) => setConfirmText(e.target.value)}
              placeholder="flux-system"
              aria-label={t('fluxInstall.uninstallConfirm')}
            />
          </label>
        )}
        {res && <Alert tone="success">{t('fluxInstall.uninstalled', { controllers: res.controllers, objects: res.customResources, crds: res.crds })}</Alert>}
        {mutation.isError && <Alert tone="danger">{apiErrorText(mutation.error, t('fluxInstall.error'))}</Alert>}
      </div>
    </Modal>
  )
}
