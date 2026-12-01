import { useCallback } from 'react'
import { useTranslation } from 'react-i18next'
import { useConfirm } from '../components/ui'
import { fluxRefusal } from '../api/flux'
import { fluxRefusalText } from '../lib/origin'

/**
 * Runs a write that Flux may revert. It is first sent WITHOUT the override:
 * the backend decides whether the object is Flux's (the UI does not guess
 * from a possibly stale listing). If the answer is the 409 `flux_managed` and
 * the user is an admin on the cluster (`canOverride`), it asks for an explicit
 * confirmation and repeats the call with `fluxOverride`. Otherwise, or if the
 * user cancels, it throws an Error with the refusal in the user's language
 * (apiErrorText shows its message): the backend's text is English.
 */
export function useFluxOverride() {
  const { t } = useTranslation()
  const confirm = useConfirm()
  return useCallback(
    async <T>(run: (fluxOverride: boolean) => Promise<T>): Promise<T> => {
      try {
        return await run(false)
      } catch (err) {
        const refusal = fluxRefusal(err)
        if (!refusal) throw err
        const reason = fluxRefusalText(refusal, t)
        if (!refusal.canOverride) throw new Error(reason)
        const ok = await confirm({
          title: t('flux.override.title'),
          description: t('flux.override.description', { reason }),
          confirmLabel: t('flux.override.confirm'),
          danger: true,
        })
        if (!ok) throw new Error(reason)
        return run(true)
      }
    },
    [confirm, t],
  )
}
