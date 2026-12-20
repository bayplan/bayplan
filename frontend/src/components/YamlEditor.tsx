import { useEffect, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Check, Copy, Maximize2, Minimize2, Pencil, Play, RotateCcw } from 'lucide-react'
import * as resources from '../api/resources'
import { Alert, Badge, Button, Modal, Select, useConfirm } from './ui'
import { CodeEditor } from './CodeEditor'
import { apiErrorText } from '../lib/errors'
import { useCopy } from '../hooks/useCopy'
import { useFluxOverride } from '../hooks/useFluxOverride'
import { renderTemplate, templateIdFor, templatesFor } from '../lib/yamlTemplates'
import { listClusters, type ClusterStatus } from '../api/clusters'

interface YamlEditorProps {
  clusterId: number
  /** Without `kind`/`name` it is a new resource: empty editor with a template. */
  kind?: resources.YamlKind
  namespace?: string
  name?: string
  /** Default namespace for objects without one (the one selected in the topbar). */
  defaultNamespace?: string
  /**
   * New resource only: the tab it was opened from (plural kind), which picks
   * the starting template. Tabs without one of their own get a ConfigMap.
   */
  templateKind?: string
  /** Whether the user can apply (editor or admin role on the cluster). */
  canWrite: boolean
  onClose: () => void
  /** After a successful real apply, to invalidate listings. */
  onApplied?: (result: resources.ApplyResponse) => void
  /**
   * No overlay: the editor lives inside the page (YAML tab of the detail),
   * with its toolbar and its validate/apply footer. `onClose` is ignored.
   */
  inline?: boolean
}

/**
 * View and edit YAML. The save flow is deliberately two-step, like
 * `kubectl apply --dry-run=server` before the apply: the API server validates
 * schema, admission webhooks and RBAC without persisting anything, and the
 * user sees which objects would be created or changed before confirming.
 * Apply is only enabled after a clean dry-run of the CURRENT text; any
 * keystroke invalidates it.
 *
 * The editor is CodeMirror (components/CodeEditor.tsx), not Monaco:
 * highlighting, line numbers and folding for a fraction of the weight.
 */
export function YamlEditor({ clusterId, kind, namespace, name, defaultNamespace, templateKind, canWrite, onClose, onApplied, inline }: YamlEditorProps) {
  const clustersQuery = useQuery({ queryKey: ['clusters'], queryFn: listClusters })
  const { t } = useTranslation()
  const queryClient = useQueryClient()
  const isNew = !kind || !name
  const confirm = useConfirm()
  const [editing, setEditing] = useState(isNew)
  const templateNamespace = defaultNamespace ?? namespace
  const [templateId, setTemplateId] = useState(() => templateIdFor(templateKind))
  const [text, setText] = useState(() => (isNew ? renderTemplate(templateId, templateNamespace) : ''))
  // The template text as last put in the editor: "edited" is judged against
  // it, not a fresh render (the namespace in view may have changed since).
  const [rendered, setRendered] = useState(text)
  const { copy, copied } = useCopy()
  // The whole viewport: a node's YAML or a Deployment with many annotations
  // still wraps its long lines at the default size.
  const [fullscreen, setFullscreen] = useState(false)
  const [preview, setPreview] = useState<resources.ApplyResponse | null>(null)
  const [previewFor, setPreviewFor] = useState<string>('')
  const [error, setError] = useState<string | null>(null)
  const [applied, setApplied] = useState<resources.ApplyResponse | null>(null)
  // Objects Flux manages: the backend refuses the dry-run with 409, and an
  // admin may confirm the override for THIS text (dry-run and its apply). Any
  // edit afterwards may target other objects, so it asks again.
  const withFluxOverride = useFluxOverride()
  const [overrideConfirmedFor, setOverrideConfirmedFor] = useState<string | null>(null)
  // The text travels as the mutation's variables: onSuccess must tie the
  // result to what was SENT, not to whatever the editor holds when the
  // response arrives (the user may have kept typing meanwhile).
  const applyText = (sent: string, dryRun: boolean) => {
    return withFluxOverride((o) => {
      if (o) setOverrideConfirmedFor(sent)
      return resources.applyYAML(clusterId, sent, defaultNamespace ?? namespace ?? '', dryRun, o || overrideConfirmedFor === sent)
    })
  }

  const query = useQuery({
    queryKey: ['resource-yaml', clusterId, kind, namespace, name],
    queryFn: () => resources.getResourceYAML(clusterId, kind!, namespace ?? '', name!),
    enabled: !isNew,
  })

  // The editor text starts from the server's YAML; it is reloaded if the
  // displayed resource changes, not while editing.
  useEffect(() => {
    if (!isNew && query.data !== undefined && !editing) setText(query.data)
  }, [query.data, isNew, editing])

  const dryRunMutation = useMutation({
    mutationFn: (sent: string) => applyText(sent, true),
    onSuccess: (res, sent) => {
      setPreview(res)
      setPreviewFor(sent)
      setError(null)
    },
    onError: (err) => {
      setPreview(null)
      setError(apiErrorText(err, t('yaml.applyError')))
    },
  })

  const applyMutation = useMutation({
    mutationFn: (sent: string) => applyText(sent, false),
    onSuccess: (res) => {
      setApplied(res)
      setPreview(null)
      setError(null)
      setEditing(false)
      void queryClient.invalidateQueries({ queryKey: ['resource-yaml', clusterId] })
      onApplied?.(res)
    },
    onError: (err) => setError(apiErrorText(err, t('yaml.applyError'))),
  })

  const handleCopy = () => copy(text)

  // Switching templates replaces the text: ask first if it was edited, a
  // half-written manifest is easy to lose with a stray pick.
  async function pickTemplate(id: string) {
    if (id === templateId) return
    const edited = text !== rendered
    if (edited && !(await confirm({ title: t('yaml.templateReplace'), description: t('yaml.templateReplaceHint'), confirmLabel: t('yaml.templateReplaceConfirm') }))) return
    setTemplateId(id)
    const next = renderTemplate(id, templateNamespace)
    setText(next)
    setRendered(next)
    setPreview(null)
    setError(null)
    setApplied(null)
  }

  function reset() {
    setText(query.data ?? '')
    setPreview(null)
    setError(null)
    setEditing(false)
  }

  const dirty = isNew || text !== (query.data ?? '')
  const previewValid = preview !== null && previewFor === text

  const messages = (error || (previewValid && preview) || applied) && (
    <div className="w-full space-y-2">
      {error && <Alert tone="danger">{error}</Alert>}
      {previewValid && preview && (
        <div className="rounded-md bg-neutral-soft px-3 py-2 text-xs">
          <p className="font-medium">{t('yaml.dryRunOk')}</p>
          <ul className="mt-1 space-y-0.5">
            {preview.applied.map((a) => (
              <li key={`${a.kind}/${a.namespace}/${a.name}`} className="flex items-center gap-2 font-mono">
                <Badge tone={a.operation === 'created' ? 'success' : 'warning'}>{t(`yaml.op.${a.operation}`)}</Badge>
                {a.kind} {a.namespace ? `${a.namespace}/` : ''}
                {a.name}
              </li>
            ))}
          </ul>
        </div>
      )}
      {applied && <Alert tone="success">{t('yaml.applied', { count: applied.applied.length })}</Alert>}
    </div>
  )

  // A successful apply leaves edit mode, so the footer also renders outside
  // it while there is an "applied" result: otherwise the success message was
  // never seen.
  const footer =
    canWrite && editing ? (
      <>
        {messages}
        {!isNew && (
          <Button variant="ghost" size="sm" onClick={reset} disabled={!dirty && !editing}>
            <RotateCcw className="h-3.5 w-3.5" aria-hidden="true" />
            {t('yaml.discard')}
          </Button>
        )}
        <Button size="sm" onClick={() => dryRunMutation.mutate(text)} disabled={!dirty || dryRunMutation.isPending || !text.trim()}>
          {dryRunMutation.isPending ? t('yaml.validating') : t('yaml.dryRun')}
        </Button>
        <Button
          size="sm"
          variant="primary"
          onClick={() => applyMutation.mutate(text)}
          disabled={!previewValid || applyMutation.isPending}
          title={previewValid ? undefined : t('yaml.dryRunFirst')}
        >
          <Play className="h-3.5 w-3.5" aria-hidden="true" />
          {applyMutation.isPending ? t('yaml.applying') : t('yaml.apply')}
        </Button>
      </>
    ) : canWrite && applied ? (
      messages
    ) : undefined

  // Gateway API templates only where the cluster serves the type (older
  // servers do not report the list: then whenever the API is there).
  const clusterEntry = clustersQuery.data?.find((c) => c.id === clusterId)
  const clusterStatus = clusterEntry?.status as
    | (ClusterStatus & { gatewayAPI?: boolean; gatewayKinds?: string[] })
    | undefined
  // The template in the editor is always among the options: before the
  // cluster list loads the selector would otherwise show another one.
  // Gateways and GatewayClasses are infrastructure: the impersonated editor
  // role may not write them (deploy/rbac), so only admins of this cluster
  // are offered their templates.
  const adminOnly = (id: string) => ADMIN_ONLY_TEMPLATES.has(id)
  // Opened from the Gateways or GatewayClasses tab by someone who is not an
  // admin of this cluster: start from the default template instead of one
  // they cannot apply (only while the text is still the untouched template).
  const notAdmin = clusterEntry !== undefined && clusterEntry.role !== 'admin'
  useEffect(() => {
    if (isNew && notAdmin && adminOnly(templateId) && text === rendered) {
      const id = templateIdFor(undefined)
      const next = renderTemplate(id, templateNamespace)
      setTemplateId(id)
      setText(next)
      setRendered(next)
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [notAdmin, templateId])
  const templates = templatesFor(
    (id) =>
      id === templateId ||
      ((!adminOnly(id) || clusterEntry?.role === 'admin') && !!clusterStatus?.gatewayAPI && (!clusterStatus.gatewayKinds || clusterStatus.gatewayKinds.includes(id))),
  ).filter((tpl) => tpl.id === templateId || !adminOnly(tpl.id) || clusterEntry?.role === 'admin')

  const toolbar = (
      <div className="flex shrink-0 items-center justify-end gap-1 border-b border-border px-4 py-2">
        {isNew && editing && (
          <label className="mr-auto flex items-center gap-2 text-xs text-fg-muted">
            {t('yaml.template')}
            <Select value={templateId} onChange={(e) => void pickTemplate(e.target.value)} className="h-8 w-56 text-sm">
              {templates.map((tpl) => (
                <option key={tpl.id} value={tpl.id}>
                  {tpl.kind}
                </option>
              ))}
            </Select>
          </label>
        )}
        {!inline && (
        <Button
          variant="ghost"
          size="sm"
          onClick={() => setFullscreen((f) => !f)}
          title={fullscreen ? t('terminal.exitFullscreen') : t('terminal.fullscreen')}
          aria-label={fullscreen ? t('terminal.exitFullscreen') : t('terminal.fullscreen')}
          aria-pressed={fullscreen}
        >
          {fullscreen ? <Minimize2 aria-hidden="true" /> : <Maximize2 aria-hidden="true" />}
        </Button>
        )}
        <Button variant="ghost" size="sm" onClick={() => void handleCopy()} disabled={!text} title={t('common.copy')} aria-label={t('common.copy')}>
          {copied ? <Check className="text-success" aria-hidden="true" /> : <Copy aria-hidden="true" />}
        </Button>
        {canWrite && !editing && !isNew && (
          <Button
            size="sm"
            onClick={() => {
              setApplied(null)
              setEditing(true)
            }}
          >
            <Pencil className="h-3.5 w-3.5" aria-hidden="true" />
            {t('yaml.edit')}
          </Button>
        )}
      </div>
  )

  const body = (
    <>

      {!isNew && query.isLoading && <p className="p-4 text-sm text-fg-muted">{t('common.loading')}</p>}
      {!isNew && query.isError && (
        <Alert tone="danger" className="m-4">
          {t('yaml.error')}
        </Alert>
      )}
      {(isNew || query.data !== undefined) &&
        (editing ? (
          <CodeEditor
            value={text}
            onChange={(v) => {
              setText(v)
              setApplied(null)
            }}
          />
        ) : (
          <CodeEditor value={text} onChange={() => {}} readOnly />
        ))}
    </>
  )

  if (inline) {
    return (
      <div className="flex min-h-96 min-w-0 flex-1 flex-col overflow-hidden rounded-md border border-border bg-surface">
        {toolbar}
        {body}
        {footer && <div className="flex shrink-0 flex-wrap justify-end gap-2 border-t border-border px-4 py-3">{footer}</div>}
      </div>
    )
  }

  return (
    <Modal
      onClose={onClose}
      title={isNew ? t('yaml.newResource') : <span className="font-mono">{name}</span>}
      description={`${namespace ? `${namespace} · ` : ''}${editing ? t('yaml.editing') : t('yaml.title')}`}
      // The editor takes all the available height: no body padding or scroll,
      // CodeMirror itself handles scrolling.

      bodyClassName="flex flex-col overflow-hidden p-0"
      variant="center"
      size="editor"
      className={fullscreen ? 'h-full max-w-none' : undefined}
      footer={footer}
    >
      {toolbar}
      {body}
    </Modal>
  )
}

/** Templates of kinds the impersonated editor role cannot write (deploy/rbac: everything else it can). */
const ADMIN_ONLY_TEMPLATES = new Set(['gateways', 'gatewayclasses'])
