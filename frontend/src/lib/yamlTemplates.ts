// Starting points for "New resource". Keyed by the plural kind the resource
// tabs use, so the editor can open with the template of the tab it was
// launched from. They are minimal on purpose: enough to pass a server-side
// dry-run once the names are filled in, not a catalogue of every field.

export interface YamlTemplate {
  /** Plural kind, as in the tab path (configmaps, httproutes…). */
  id: string
  /** Kubernetes kind shown in the selector; never translated. */
  kind: string
  /** Cluster-scoped kinds get no metadata.namespace. */
  clusterScoped?: boolean
  /** A Gateway API type: offered only where the cluster serves it. */
  gatewayAPI?: boolean
  body: string
}

// `__NS__` marks where metadata.namespace goes: replaced by the namespace in
// view, or dropped when there is none (the backend then applies the default).
const TEMPLATES: YamlTemplate[] = [
  {
    id: 'configmaps',
    kind: 'ConfigMap',
    body: `apiVersion: v1
kind: ConfigMap
metadata:
  name: example
__NS__data:
  key: value
`,
  },
  {
    id: 'secrets',
    kind: 'Secret',
    body: `apiVersion: v1
kind: Secret
metadata:
  name: example
__NS__type: Opaque
stringData:
  key: value
`,
  },
  {
    id: 'deployments',
    kind: 'Deployment',
    body: `apiVersion: apps/v1
kind: Deployment
metadata:
  name: example
__NS__spec:
  replicas: 1
  selector:
    matchLabels:
      app: example
  template:
    metadata:
      labels:
        app: example
    spec:
      containers:
        - name: app
          image: nginx:1.29
          ports:
            - containerPort: 80
          resources:
            requests:
              cpu: 50m
              memory: 64Mi
            limits:
              memory: 128Mi
`,
  },
  {
    id: 'statefulsets',
    kind: 'StatefulSet',
    body: `apiVersion: apps/v1
kind: StatefulSet
metadata:
  name: example
__NS__spec:
  serviceName: example
  replicas: 1
  selector:
    matchLabels:
      app: example
  template:
    metadata:
      labels:
        app: example
    spec:
      containers:
        - name: app
          image: nginx:1.29
          volumeMounts:
            - name: data
              mountPath: /data
  volumeClaimTemplates:
    - metadata:
        name: data
      spec:
        accessModes: [ReadWriteOnce]
        resources:
          requests:
            storage: 1Gi
`,
  },
  {
    id: 'daemonsets',
    kind: 'DaemonSet',
    body: `apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: example
__NS__spec:
  selector:
    matchLabels:
      app: example
  template:
    metadata:
      labels:
        app: example
    spec:
      containers:
        - name: app
          image: busybox:1.37
          command: [sleep, infinity]
`,
  },
  {
    id: 'pods',
    kind: 'Pod',
    body: `apiVersion: v1
kind: Pod
metadata:
  name: example
__NS__spec:
  containers:
    - name: app
      image: busybox:1.37
      command: [sleep, "3600"]
`,
  },
  {
    id: 'services',
    kind: 'Service',
    body: `apiVersion: v1
kind: Service
metadata:
  name: example
__NS__spec:
  selector:
    app: example
  ports:
    - name: http
      port: 80
      targetPort: 80
`,
  },
  {
    id: 'ingresses',
    kind: 'Ingress',
    body: `apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: example
__NS__spec:
  rules:
    - host: example.local
      http:
        paths:
          - path: /
            pathType: Prefix
            backend:
              service:
                name: example
                port:
                  number: 80
`,
  },
  {
    id: 'gatewayclasses',
    kind: 'GatewayClass',
    gatewayAPI: true,
    clusterScoped: true,
    body: `apiVersion: gateway.networking.k8s.io/v1
kind: GatewayClass
metadata:
  name: example
spec:
  controllerName: example.com/gateway-controller
`,
  },
  {
    id: 'gateways',
    kind: 'Gateway',
    gatewayAPI: true,
    body: `apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: example
__NS__spec:
  gatewayClassName: example
  listeners:
    - name: http
      protocol: HTTP
      port: 80
      allowedRoutes:
        namespaces:
          from: Same
`,
  },
  {
    id: 'httproutes',
    kind: 'HTTPRoute',
    gatewayAPI: true,
    body: `apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: example
__NS__spec:
  parentRefs:
    - name: example
  hostnames:
    - example.local
  rules:
    - matches:
        - path:
            type: PathPrefix
            value: /
      backendRefs:
        - name: example
          port: 80
`,
  },
  {
    id: 'grpcroutes',
    kind: 'GRPCRoute',
    gatewayAPI: true,
    body: `apiVersion: gateway.networking.k8s.io/v1
kind: GRPCRoute
metadata:
  name: example
__NS__spec:
  parentRefs:
    - name: example
  rules:
    - matches:
        - method:
            service: example.v1.Example
      backendRefs:
        - name: example
          port: 50051
`,
  },
  {
    id: 'networkpolicies',
    kind: 'NetworkPolicy',
    body: `apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: example
__NS__spec:
  podSelector:
    matchLabels:
      app: example
  policyTypes: [Ingress]
  ingress:
    - from:
        - podSelector: {}
      ports:
        - port: 80
`,
  },
  {
    id: 'persistentvolumeclaims',
    kind: 'PersistentVolumeClaim',
    body: `apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: example
__NS__spec:
  accessModes: [ReadWriteOnce]
  resources:
    requests:
      storage: 1Gi
`,
  },
  {
    id: 'jobs',
    kind: 'Job',
    body: `apiVersion: batch/v1
kind: Job
metadata:
  name: example
__NS__spec:
  backoffLimit: 2
  template:
    spec:
      restartPolicy: Never
      containers:
        - name: job
          image: busybox:1.37
          command: [echo, hello]
`,
  },
  {
    id: 'cronjobs',
    kind: 'CronJob',
    body: `apiVersion: batch/v1
kind: CronJob
metadata:
  name: example
__NS__spec:
  schedule: "0 3 * * *"
  concurrencyPolicy: Forbid
  jobTemplate:
    spec:
      template:
        spec:
          restartPolicy: Never
          containers:
            - name: job
              image: busybox:1.37
              command: [echo, hello]
`,
  },
  {
    id: 'horizontalpodautoscalers',
    kind: 'HorizontalPodAutoscaler',
    body: `apiVersion: autoscaling/v2
kind: HorizontalPodAutoscaler
metadata:
  name: example
__NS__spec:
  scaleTargetRef:
    apiVersion: apps/v1
    kind: Deployment
    name: example
  minReplicas: 1
  maxReplicas: 5
  metrics:
    - type: Resource
      resource:
        name: cpu
        target:
          type: Utilization
          averageUtilization: 80
`,
  },
  {
    id: 'serviceaccounts',
    kind: 'ServiceAccount',
    body: `apiVersion: v1
kind: ServiceAccount
metadata:
  name: example
__NS__`,
  },
  {
    id: 'resourcequotas',
    kind: 'ResourceQuota',
    body: `apiVersion: v1
kind: ResourceQuota
metadata:
  name: example
__NS__spec:
  hard:
    requests.cpu: "4"
    requests.memory: 8Gi
    limits.memory: 16Gi
    pods: "50"
`,
  },
  {
    id: 'limitranges',
    kind: 'LimitRange',
    body: `apiVersion: v1
kind: LimitRange
metadata:
  name: example
__NS__spec:
  limits:
    - type: Container
      defaultRequest:
        cpu: 50m
        memory: 64Mi
      default:
        memory: 256Mi
`,
  },
  {
    id: 'namespaces',
    kind: 'Namespace',
    clusterScoped: true,
    body: `apiVersion: v1
kind: Namespace
metadata:
  name: example
`,
  },
]

export const YAML_TEMPLATES: readonly YamlTemplate[] = TEMPLATES

/** The templates a cluster can take: Gateway API ones only where it serves that type. */
export function templatesFor(serves: (id: string) => boolean): readonly YamlTemplate[] {
  return TEMPLATES.filter((tpl) => !tpl.gatewayAPI || serves(tpl.id))
}

const DEFAULT_TEMPLATE = 'configmaps'

/** The template for a tab's kind, or the ConfigMap one for tabs without their own. */
export function templateIdFor(kind: string | undefined): string {
  return TEMPLATES.some((tpl) => tpl.id === kind) ? kind! : DEFAULT_TEMPLATE
}

/** Renders a template, with the namespace in view when there is one. */
export function renderTemplate(id: string, namespace?: string): string {
  const tpl = TEMPLATES.find((t) => t.id === id) ?? TEMPLATES[0]
  // Only a valid namespace name goes into the YAML: the namespace in view
  // comes from the URL, and anything else (a line break, a "---") would
  // write a manifest the user did not.
  const ns = !tpl.clusterScoped && namespace && DNS_LABEL.test(namespace) ? `  namespace: ${namespace}\n` : ''
  return tpl.body.replace('__NS__', ns)
}

/** A Kubernetes namespace name (RFC 1123 label). */
const DNS_LABEL = /^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$/
