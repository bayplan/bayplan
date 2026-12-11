import { useEffect, useRef, type ReactNode } from 'react'
import { useTranslation } from 'react-i18next'
import { useMutation } from '@tanstack/react-query'
import { PlugZap } from 'lucide-react'
import type { ConnTestResult } from '../api/conntest'
import { apiErrorText } from '../lib/errors'
import { Alert, Button } from './ui'

/**
 * "Test connection" for any form that talks to an external service. It tests
 * the values being edited, not only what is saved (the backend falls back to
 * the stored secret when the field is blank), so a typo shows up before saving.
 *
 * Returns the button and the result separately because forms put them in
 * different places (footer vs. body). `formKey` is any serialisation of the
 * form: when it changes the previous result is cleared, so a green "OK" never
 * sits next to values that were not the ones tested.
 */
export function useConnectionTest(run: () => Promise<ConnTestResult>, formKey: string, disabled = false): { button: ReactNode; result: ReactNode } {
  const { t } = useTranslation()
  const mutation = useMutation({ mutationFn: run })
  const { reset } = mutation

  useEffect(() => {
    reset()
  }, [formKey, reset])

  // The button sits in the modal footer and the result inside a form that may
  // be scrolled: bring it into view when a new one arrives (only then, not on
  // every render, or a polling parent would keep moving the scroll).
  const resultRef = useRef<HTMLDivElement>(null)
  useEffect(() => {
    if (mutation.data || mutation.error) resultRef.current?.scrollIntoView({ block: 'nearest', behavior: 'smooth' })
  }, [mutation.data, mutation.error])

  const button = (
    <Button type="button" onClick={() => mutation.mutate()} loading={mutation.isPending} disabled={disabled}>
      <PlugZap aria-hidden="true" />
      {mutation.isPending ? t('connTest.testing') : t('connTest.test')}
    </Button>
  )

  let result: ReactNode = null
  if (mutation.data?.ok) {
    result = (
      <Alert tone="success" title={t('connTest.ok', { ms: mutation.data.latencyMs })}>
        {mutation.data.message}
      </Alert>
    )
  } else if (mutation.data) {
    result = (
      <Alert tone="danger" title={t('connTest.failed')}>
        <span className="break-words">{mutation.data.error}</span>
      </Alert>
    )
  } else if (mutation.isError) {
    // 400: the form is not valid yet (same validation as saving).
    result = <Alert tone="warning">{apiErrorText(mutation.error, t('connTest.failed'))}</Alert>
  }
  if (result) result = <div ref={resultRef}>{result}</div>
  return { button, result }
}
