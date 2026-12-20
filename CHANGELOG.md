# Changelog

All published versions are listed here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and versioning follows
[SemVer](https://semver.org/).

## [Unreleased]

### Upgrading

- Usernames are now compared ignoring case: a new local user, or a first directory/SSO sign-in,
  whose name differs from an existing user's only in case is refused. Existing pairs keep
  working, and the server logs them at startup so one can be renamed or removed.
- Changing the LDAP unique ID attribute re-keys the directory users already signed in, which needs
  the directory to be reachable when the setting is saved.
- Migration `0043` adds profile photos (`user_avatars`), `0044` records when an OIDC or LDAP
  user's identity was last confirmed, `0045` keeps second-factor secrets out of the database
  audit trail, and `0046` records spent two-step challenges so a restart does not make them
  usable again, `0047` indexes usernames ignoring case, and `0048` adds second-factor
  changes made with direct SQL to the database audit trail.
- API tokens of LDAP users follow the directory (checked every 15 minutes: a removed or disabled
  account stops them and group roles are re-synced). API tokens of OIDC users need an interactive
  sign-in within the last 30 days.
- Migrations `0040`, `0041` and `0042` run on start (`0042`: passkey credentials). Passkeys
  need **Settings → General → Public URL** set, over HTTPS.
- Migrations `0040` and `0041` details: users gain the `ldap` source and group mappings a
  `provider` column (existing mappings become `oidc`); users gain the TOTP columns and a
  `totp_recovery_codes` table.
- Clusters with the Gateway API: reapply `deploy/rbac/serviceaccount.yaml` in direct clusters, and
  the agent manifest once in agent clusters (an older agent rejects the new rules before updating
  itself). Without it the Gateway API tabs answer 503 with the reason; nothing else changes.

### Added

- LDAP directory login (Active Directory, OpenLDAP, FreeIPA) in the same login form, configured
  under Settings → Authentication with presets and "Test connection". Search-then-bind over LDAPS or
  StartTLS, roles from directory groups through group mappings (by group DN), nested Active
  Directory groups. Local accounts always take precedence.
- Two-step verification (TOTP) for local and LDAP users, with single-use recovery codes: turned on
  from My account → Security, or required for everyone under Settings → Authentication. Admins can reset it per
  user, and `bayplan reset-mfa <user>` recovers a locked-out admin.
- Passkeys (WebAuthn) as the preferred second factor: after the password, a fingerprint, face,
  Windows Hello or security key instead of a code. Several per user, managed from the profile;
  phishing-resistant. When two-step verification is required, users choose a passkey or the app.
- Gateway API (standard channel, v1): GatewayClasses, Gateways, HTTPRoutes and GRPCRoutes tabs on
  clusters that serve the CRDs, with YAML, tags, delete and backups like any other kind. The
  topology draws Gateway → route → Service, and "needs attention" (and therefore notifications)
  reports a Gateway that is not accepted or programmed, a route its Gateway refused and one whose
  backends do not resolve (a missing Service, another namespace without ReferenceGrant). The MCP
  tools and "Explain" cover them too. Editors may write routes; Gateways and GatewayClasses are
  for admins.
- HTTPRoute form: create and edit routes without YAML (Gateway and listener, hostnames, matches by
  path, method, header and query parameter, Service backends with weights for a canary), with a
  dry-run "Check". Filters, timeouts and anything else the form does not show are kept.
- Profile photos: upload one from My account → Profile (cropped and re-encoded by the server),
  or get it from the LDAP directory (`thumbnailPhoto`/`jpegPhoto`) or the OIDC `picture` claim.
  Shown in the user menu, My account and Users and access; admins can take down an uploaded one.

### Changed

- My account replaces the Profile page: Profile, Preferences, Security (password, passkeys,
  authenticator app and recovery codes, each in its own card) and API tokens, each with its own URL
  (`/account/...`). Old `/profile` links redirect.
- Settings groups its sections (General, Authentication, Integrations), with sign-in split into
  Single sign-on (OIDC), Directory (LDAP) and Two-step verification. The last shows how many users
  have it on and links to your own setup.
- Users and group mappings are now two tabs of **Users and access**; the separate "SSO groups"
  menu entry is gone.
- Group mappings have a source (OIDC or LDAP): a group name from one source no longer grants
  roles to the other.
- LDAP users can be deleted from Users and access, which resolves a `username_conflict` after the
  directory entry is re-created. A disabled LDAP user is kept (deleting them would let their next
  sign-in create them again).

  directory entry is re-created.
- The YAML editor (viewing or editing a resource, and creating a new one) opens as a wide
  centered window (85% of the height, growing with the screen) instead of a side panel and keeps
  the fullscreen toggle. A new resource starts from a template for the tab's kind (Deployment,
  Service, HTTPRoute, Gateway…), with a selector to switch templates.
- Dependencies: Alpine 3.25.1 in the server and agent images, AWS SDK, go-git 5.19.5,
  `golang.org/x/crypto` 0.62.0 and the frontend packages (Vite 8.4.4, radix-ui 1.9, lucide,
  TanStack Query, React Router, i18next).

### Security

- The Go `net/http`/`mime`/IDNA fixes of December (CVE-2026-97044, -97047, -97048, -97049, -97050,
  -97053) are in Bayplan's own binaries (Go 1.27.5, `x/net` 0.65). The bundled kubectl v1.37.4 and
  Trivy v0.77.0 are upstream builds not yet rebuilt with them: they are accepted until 2027-01-31
  in `.trivyignore.yaml` and will be bumped as soon as kubectl v1.37.5 and a new Trivy release ship.

## [0.3.0] - 2026-12-11

### Upgrading

- Two database migrations run on start: `0038` (tags) and `0039`, which records each
  configuration backup run's target (existing runs take their schedule's current target).
- A stored secret is no longer kept when its destination changes: editing the URL, server,
  issuer or endpoint of a notification channel, the SMTP settings, OIDC, a backup target or an
  image registry (or turning TLS verification off) needs the secret typed again.
- All-in-one installs: after a restore with rotated keys, `/data/encryption-key` holds
  `<ID>:<key>` lines; a single `V1` key keeps the old one-line format.
- Behind an egress proxy, set `HTTPS_PROXY`/`NO_PROXY` with the chart's new `extraEnv`.

### Added

- Tags: `key` or `key=value` tags on clusters (global admin) and on the objects of each cluster
  (editor), kept in Bayplan rather than on the objects. Filter by tag in the cluster list and in
  every resource list, and search across clusters in the new Tag search page (also from Ctrl+K:
  type `#` or `tag:` for tag mode, with the tags in use as suggestions).
  API routes under `/api/tags` and `/api/clusters/{id}/…/tags`; read-only MCP tools `find_by_tag`
  and `list_tags`. Tags of objects deleted outside Bayplan are removed after 7 days.
  Pods are not tagged themselves: they show, and can be filtered by, the tags of their workload.
- Chart: `extraEnv` adds environment variables to the server (air-gapped Trivy databases, an
  egress proxy).
- "Test connection" in every form that connects to an external service: SMTP and OIDC (Settings),
  notification channels, S3 backup targets, image registries, cloud credentials, Helm repos and
  GitOps sources. It tests the typed values before saving (a blank secret reuses the stored one,
  only against the saved destination), has no side effects (no bucket created, nothing cloned or
  applied) and every run is audited as `<integration>.test`. OIDC also checks the client secret.

### Changed

- Dependencies: Alpine 3.25.0 in every image (server, agent, bundled Postgres `18.7-alpine3.25`),
  Node 24.24.0 build stage, kubectl v1.37.4, Helm SDK 3.22.2, Kubernetes client 0.37.4, AWS SDK,
  go-oidc 3.22.0, go-git 5.19.4, oras-go 2.7.1, i18next 27 / react-i18next 18, React Flow 13 and the other
  frontend packages; govulncheck 1.11.0 in CI.
- User menu: account (profile, API tokens, password), the administration pages for admins
  (settings, clusters, users, SSO groups, audit, and integrations in a submenu), help (API docs,
  keyboard shortcuts) and the server version. The administration is now reachable from inside a
  cluster without going back to the cluster list.
- Admin and integration pages (users, SSO groups, clusters, Helm repos, cloud credentials, image
  registries, backup targets, notifications, extensions) and the per-cluster GitOps sources,
  registries and backups: the fixed "add" form in a side column is replaced by a "+ Add" button in
  the header that opens it in a centered window; tables get the full width and edit forms are
  centered too. Users get a "Grant role" action per row.
- "Add cluster" on the dashboard opens the add window right there (form, then the agent or cloud
  step) instead of sending the admin to the cluster list first.

### Fixed

- Saving the AI, identity provider or SMTP settings after `bayplan reencrypt` ran with the server
  up no longer writes the secrets back under the old key: every settings save re-encrypts them
  with the active key, so the old key can be removed safely.
- All-in-one restore keeps the key ids: `/data/encryption-key` now stores `<ID>:<key>` lines when
  the restored instance's keys are not just V1, and later starts load them with their ids. Before,
  a restore with `ENCRYPTION_KEY_ACTIVE_ID=v2` started as V1 and could not decrypt anything. Bare
  key files keep working as V1.
- Backups and restores of Bayplan's own database pass the TLS and connection parameters of
  `DATABASE_URL` (`sslrootcert`, `sslcert`, `sslkey`, `sslcrl`, `connect_timeout`,
  `application_name`, `options`…) to `pg_dump`/`pg_restore`, which used to get only host, port,
  user, database, password and `sslmode`.
- Configuration backups remember the target each run was uploaded to: changing a schedule's
  target no longer leaves its earlier runs impossible to download or restore, and retention also
  prunes the archives left in an earlier target or folder.
- Escape on a confirmation opened from a dialog cancels only the confirmation, not the dialog too.
- YAML editor: the "applied" success message is shown after an apply, and a dry-run result is
  tied to the text that was validated, not to edits typed while it was running.
- Scale: the replicas typed for a Deployment no longer show up in a StatefulSet with the same
  name, are dropped after scaling, cancelling or switching tabs, and an emptied input no longer
  means 0 replicas.
- Logs: a followed stream keeps the last 5000 messages (also while the tab is in the background)
  and appends them in batches, so a long session no longer slows the page down or runs it out of
  memory.
- Logs and terminal: switching container or shell no longer shows the new session as
  disconnected when the previous one finishes closing.
- Audit: actions that keep running after the tab is closed (Flux install, GitOps sync, restore)
  no longer lose their audit entry; the audit CSV export marks a file cut short by a read error
  and audits it as a failure.
- Notifications: one channel that cannot be decrypted no longer silences every other channel,
  and a failure loading the channels no longer marks the alert as sent; editing a rule with a
  cluster that does not exist answers 400 instead of 500.
- Needs attention: pods that stop being ready and StatefulSet/DaemonSet rollouts count their
  grace (and the notification minimum duration) from when the problem began, not from the
  object's creation, so a rollout of an old object no longer fires at once.
- Logs: a multi-byte character split between two reads, or invalid bytes in the output, no
  longer cut the live log stream; a pod terminal no longer leaves a goroutine blocked after the
  session ends.
- Backups: a restore keeps applying if the tab is closed; "run now" answers 409 only when a
  backup is already running; creating or editing a target or schedule, and binding or syncing a
  registry, no longer crash when the row disappears meanwhile.
- Clusters: a user with two roles on the same cluster no longer sees it twice in the list.
- Role assignments and group mappings store the cluster id canonically ("07" granted nothing).
- User preferences have a cap on the size of the whole stored document.
- YAML apply rejects documents with only `metadata.generateName` with a clear message.
- Flux: deleting an object while Flux is being removed no longer crashes the request.
- AI Explain: a workload's pods and events are found by owner, so "api" no longer picks the pods
  of "api-gateway".
- Costs: the billable amount takes max(requests, used) per pod, as documented, instead of on
  the namespace totals.
- Chart: the Let's Encrypt Issuer without `ingress.className` rendered an empty HTTP-01 solver,
  which cert-manager rejects.
- Releases: the chart is published only after the images; the images reuse the scan's package
  date; the weekly scan no longer reports "clean" when an image could not be scanned, nor stops
  before writing the report when a version lookup fails.
- A cluster backup no longer includes the protected namespace's Namespace object, which made a
  full restore fail.

### Security

- Behind an egress proxy, outbound integrations still refuse cloud metadata addresses: the target
  host is resolved and checked before the request is handed to the proxy.
- Saving a notification channel, the SMTP settings, OIDC or a backup target with a blank secret no
  longer moves the stored secret to a new URL, server, issuer or endpoint (the connection tests
  already refused it); type the secret again.
- Go 1.27.5 (GO-2026-7052, HTTP/2) and `golang.org/x/net` 0.64.0 (GO-2026-7051, IDNA); Trivy 0.77.0
  in the image (CVE-2026-116591 in its zstd dependency).
- Helm install, upgrade, rollback and uninstall refuse the protected namespace (the panel's own,
  or the agent's), like every other write; so do the credentials Secret of a Flux form and a
  manifest without `metadata.namespace` when the panel runs in `default`.
- The in-panel assistant no longer names to the AI provider clusters where the AI is not allowed,
  and a padded kind (`"secrets "`) no longer gets past its refusal to read Secrets and ConfigMaps.
- HTTP metrics: unknown request methods share one `OTHER` label instead of creating a new series
  per value, from unauthenticated requests.
- `/readyz` no longer returns the database driver's error text (user, database, host).
- Changing the password fails visibly when other sessions and API tokens could not be revoked.
- Docker hosts: pulling an image without a tag pulls `latest`, not every tag of the repository.
- Helm chart downloads (install, upgrade, chart view) and every OCI Helm request now refuse cloud
  metadata addresses and have timeouts, like the index fetch already did; a literal metadata
  address in a repository URL is rejected on save.
- OCI Helm repositories no longer share a login per host: each uses only its own credentials, so a
  repository without credentials on the same host no longer reuses another one's account, and
  nothing is left behind when a repository is deleted.
- Editing an image registry: changing the server or turning TLS verification off now requires
  typing the password again, instead of sending the stored one to the new host and its pull
  Secrets.

### Removed

- The Trivy exceptions for kubectl: v1.37.4 is built with fixed dependencies.

## [0.2.0] - 2026-12-02

### Upgrading

- Clusters with Flux: reapply `deploy/rbac/serviceaccount.yaml` in direct clusters, and the agent
  manifest once in agent clusters (an older agent rejects the new Flux rules before updating
  itself). See "Clusters with Flux" in `deploy/README.md`.
- GitOps prune: objects removed from a repository before upgrading are no longer pruned (they lack
  the tracking annotation) and must be deleted by hand. Namespaces, PVCs and PVs are only pruned
  with `bayplan.io/prune: enabled`.
- Image tags: `0.2` follows the 0.2.x patches; `0.1` stays on 0.1.4.

### Added

- Notifications for GitOps: a Bayplan GitOps source whose sync fails (`GitOpsSyncFailed`, kind
  `GitOpsSource`) and a failing Flux Kustomization, HelmRelease or source (`FluxNotReady`) can be
  notified with the usual rules, cooldown and "resolved". Failing Flux objects also show in
  "needs attention".
- GitOps webhooks ignore pushes to other branches and tags instead of cloning for nothing.
- GitOps commit status: a source can show each sync's result next to the commit in GitHub,
  GitLab, Gitea/Forgejo or Bitbucket Cloud, using its HTTPS token, under the context
  `bayplan/cluster-<id>/<source>` (stable across cluster renames).
- GitOps drift: "Check for changes" compares the cluster with the branch without applying
  anything (server-side dry run) and lists what a sync would create, change (with the fields) or
  prune; sources show "Out of sync". The sync history shows which fields each sync changed.
- GitOps manual sync mode: the interval and the webhook only check for drift, and the source
  applies when someone presses sync.
- GitOps sources can follow a tag or a commit instead of a branch: every sync applies the same
  content, and rolling back is pointing at the previous tag or commit.
- Flux forms: create, edit and delete GitRepositories, OCIRepositories, HelmRepositories,
  Kustomizations and HelmReleases from the Flux view, with credentials stored as a Secret.
  Deleting a Kustomization or HelmRelease can keep what it deployed. Writing Flux objects requires
  the admin's identity to be cluster-admin in the cluster, since Flux applies them as
  cluster-admin.
- Install Flux from the Flux view (cluster admins): the official Flux v2.7.5 release with the
  source, kustomize, helm and notification controllers, applied with the admin's identity after
  checking the cluster allows it (otherwise the manifest can be downloaded). A Flux installed by
  Bayplan can be upgraded when a newer Bayplan ships a newer release, and uninstalled the way
  `flux uninstall` does, keeping what Flux deployed. A bootstrapped Flux is left to its repository.
- Deleting a GitOps source can also delete what it applied, with the prune rules (never objects
  marked `bayplan.io/prune: disabled`, nor Namespaces, PVCs or PVs unless marked `enabled`); the
  confirmation lists what will be deleted and kept.
- GitOps sync history: the last 100 syncs of each source with trigger, commit, status, error and
  what each one applied, pruned, kept out of the prune (with the reason) or could not parse, in
  the source's detail and at `GET /api/clusters/{id}/gitops/{sid}/syncs`.
- GitOps prune keeps a server-side inventory of what each source applied: an object is only
  pruned if the source applied it, so labels and annotations forged in the cluster are not
  enough to get it deleted. Existing sources build it from their last successful sync.
- GitOps: a manual sync requested while another runs says it is queued instead of doing nothing
  visible.
- Flux-aware panel: every object shows its origin (Flux with its Kustomization or HelmRelease,
  revision and path; Helm; Bayplan's GitOps; manual), confirmed with the Kustomization's inventory
  and inherited by pods and ReplicaSets. What Flux would revert (YAML apply, scale, rollback,
  delete, Helm upgrade/rollback/uninstall, quotas, backup restores) is refused for editors with a
  clear message; a cluster admin can force it with an explicit confirmation, audited as
  `flux.override`, under a configurable policy (Settings → Object origin).
- Flux view per cluster (when its CRDs exist): Kustomizations, sources and HelmReleases with
  status and revisions, with "reconcile now" and suspend/resume for admins.
- Bayplan's own GitOps refuses to apply objects Flux manages, and warns when the cluster runs Flux.
- GitOps: edit a source in place (repository, branch, path, namespace, interval, credential,
  Kustomize and prune) keeping its webhook URL, token and managed objects. Editing a source
  with prune, or enabling it, requires cluster admin.
- GitOps: generate a new webhook token for a source (the old one stops working at once).
- GitOps: "Apply as admin" option per source (cluster admins only), so a source can install CRDs
  and other cluster-wide objects where the cluster's RBAC allows it to admins.
- GitOps prune: an object can be kept out of the prune with the annotation
  `bayplan.io/prune: disabled`.

### Changed

- GitOps prune only deletes objects whose `bayplan.io/gitops-tracking` annotation matches their
  own identity: a copy of a managed object (same label, other namespace or name) is no longer
  deleted. Objects applied by an earlier version get the annotation on their next sync; those
  already removed from the repo before upgrading are no longer pruned and must be deleted by hand.
- GitOps prune no longer deletes Namespaces, PersistentVolumeClaims or PersistentVolumes unless
  they carry `bayplan.io/prune: enabled`.

### Security

- Images: the Alpine packages layer is refreshed at least daily in the builds, which brings
  openssl 3.5.10-r0 (CVE-2026-107494).
- YAML editor: only a cluster admin can set the `bayplan.io/gitops-source` label or the
  `bayplan.io/gitops-tracking` annotation; an editor could otherwise mark someone else's object
  for deletion by a prune source.

### Fixed

- Notifications: a cluster that is disconnected, or not synced yet right after a restart, no
  longer sends "resolved" for its known problems and re-fires them a minute later.
- GitOps: a YAML file that looks like a manifest but does not parse is no longer skipped
  silently. The rest is applied, the sync fails listing the broken files and prune is skipped,
  so a typo can no longer delete that file's objects from the cluster.
- GitOps: a webhook that arrives while a sync is running is no longer lost; the running sync
  repeats once at the end.
- GitOps: a manual sync is no longer cancelled halfway when the browser tab is closed.
- YAML editor and GitOps: manifests are applied in dependency order (Namespaces, CRDs, RBAC and
  configuration before workloads, custom resources last) whatever the order of the files, so a
  Deployment listed before its Namespace no longer fails on every sync.
- YAML editor and GitOps: a custom resource can be applied in the same batch as its CRD; the
  apply waits for the CRD to be served, and a dry run reports it as pending the CRD.
- GitOps: a paused source no longer syncs when its webhook fires, nor runs a sync that was queued
  before it was paused.
- GitOps: if deleting a source fails, the source keeps its schedule instead of stopping until the
  next restart.
- Settings: a section saved while it was being read for the first time is no longer replaced by
  the old value (or ignored) until a restart.
- GitOps sources page: the table no longer loses its interval and actions columns next to the
  "Add source" form on screens narrower than about 1600px.

## [0.1.4] - 2026-12-01

### Security

- Server image: Alpine packages upgraded at build time, which brings libxml2 2.13.9-r5
  (CVE-2026-11979, CVE-2026-86138, CVE-2026-86139, CVE-2026-86140, CVE-2026-86142,
  CVE-2026-86143).
- Agent image: Alpine packages upgraded at build time, which brings openssl 3.5.9-r2
  (CVE-2026-124709).
- Bundled kubectl v1.37.3.

### Changed

- Backend and agent: Go dependencies updated (client-go 0.37.3, goose 3.30.2, AWS SDK).
- Frontend: npm dependencies updated (vite 8.4, react-router-dom 7.18.7, TanStack Query,
  lucide-react and others).
- PostgreSQL 18.7 (chart, Compose and Quadlet). CI: cosign-installer 4.1.4.

## [0.1.3] - 2026-11-20

### Security

- Backend and agent: golang.org/x/net 0.62.0 (CVE-2026-78661) and Go dependencies updated
  (go-jose 4.1.9, pgx 5.13, goose 3.30, x/crypto 0.59, AWS SDK).
- Frontend: npm dependencies updated (axios 1.21.1, vite 8.3.8 and others).
- Images: Go 1.27.4 build stage (security fixes in net/http, the compiler and the linker),
  Trivy 0.76.2 (drops the CVE-2026-116587 exception), Node 24.22.3 build stage and Alpine 3.24.4.
- Image scan: the exceptions for the bundled kubectl v1.37.2 (latest release, built upstream
  with x/net 0.57 and x/text 0.40) are reduced to the three CVEs that still apply and extended
  until 2026-12-31.

## [0.1.2] - 2026-11-05

### Security

- Frontend: follow-redirects 1.16.2 (GHSA-mrwp-f3q8-3g9p).
- Backend: Go dependencies updated (Kubernetes client 0.37.2, AWS SDK); govulncheck reports no
  reachable vulnerabilities.
- Images: Node 24.22.2 build stage and kubectl v1.37.2 for the web shell.

## [0.1.1] - 2026-10-29

### Fixed

- Closing the AI assistant panel no longer leaves the page blank.

### Security

- Image scan: temporary exception (until 2026-11-30) for CVE-2026-116587 in the
  bundled Trivy binary, pending an upstream release with go-jose v4.1.6.

## [0.1.0] - 2026-10-26

### Added

- First public release: multi-cluster Kubernetes management with direct, agent, cloud
  (EKS/AKS/GKE) and local-cluster connectors; per-cluster RBAC with three roles; local login and
  OIDC SSO; Helm, lightweight GitOps, namespace quotas, image registries, Trivy scanning,
  configuration backups to S3, notifications, web kubectl shell, API tokens and OpenAPI,
  estimated cost per namespace, UI extensions and Docker environments.
- Apache 2.0 license, third-party notices, security policy and contributing guide.
- Images for linux/amd64 and linux/arm64, signed with cosign (keyless) with SBOM and provenance
  attestations; the chart is signed too. `latest` only moves with releases; `main` follows the
  branch.
- Single-container install (`docker run -v bayplan-data:/data ghcr.io/bayplan/bayplan`): without
  `DATABASE_URL` the server runs the PostgreSQL shipped in the image, generates its encryption key
  and serves HTTPS on 8443.
- HTTPS served by the binary: own certificate files, Let's Encrypt (ACME) or a private CA whose
  certificate goes into the agent manifests, so agents verify the server.
- Chart: ingress certificates from cert-manager (`ingress.tls.source`: letsEncrypt or
  selfSigned), generated initial admin password (`bootstrapPassword`), `imageRegistry` for
  private registries.
- Backups of Bayplan's own database: scheduled to S3, downloadable, and `bayplan backup|restore`.
- Air-gapped installs: image list with every release and `deploy/airgap/mirror.sh`.
- Classic Helm repository (`helm repo add bayplan https://bayplan.github.io/bayplan`) and both
  images mirrored to Docker Hub (`docker.io/bayplan/bayplan`, `docker.io/bayplan/bayplan-agent`).
- Topology view per cluster: Ingress → Service → workload → pods → volumes, live, with zoom, pan,
  minimap and the dependency path of any object.
- AI, all optional and off until an admin configures a provider (OpenAI-compatible including
  self-hosted models, Anthropic or Gemini): "Explain" on failing objects and a read-only assistant
  panel, both with the user's permissions, redaction of env values and secrets, a minimum role, a
  daily limit per person and audit; and an MCP server (`/api/mcp`) to use Bayplan from Claude Code,
  Codex or Cursor with a personal token.
- Settings organized by section; the light theme by default.

### Security

- Dependencies at their patched versions (`golang.org/x/net`, `golang.org/x/crypto`,
  `react-router`, `follow-redirects`, k8s.io 0.37.1, Helm 3.22.1, pgx 5.11), Go 1.27.3 for the
  binaries, Node 24 LTS for the frontend build, Alpine 3.24.3, kubectl 1.37.1 and Trivy 0.76.1 in the
  image, base images and the bundled Postgres pinned to exact versions (18.6 in Compose, Quadlet
  and the chart, as in all-in-one; see "PostgreSQL 16 → 18" in `deploy/README.md`); CI actions on
  their current majors (Node 24 runtime).
- CI blocks publishing images with fixable HIGH/CRITICAL vulnerabilities, runs govulncheck,
  npm audit and gitleaks, and checks that the third-party notices are current; a weekly scan of
  the published images opens a `security` issue.
- The technical ServiceAccount's ClusterRole is read-only (plus `impersonate`): every write goes
  through an impersonated `bayplan:*` group.
- Chart: the bundled Postgres runs non-root with dropped capabilities and resource limits, and an
  opt-in `networkPolicy` restricts who reaches the server and the database. `trustedProxies` is
  empty by default (trusting every private range let anyone on the LAN write the audited IP): set
  it to the ingress controller's pod CIDR; the server logs a warning and NOTES.txt reminds it
  while it is missing.
- ValidatingAdmissionPolicies (`deploy/rbac/admission-policy.yaml`, Kubernetes 1.30+), included in
  the agent manifest and the chart; in **direct** clusters apply them next to the RBAC. They only
  match the panel's `bayplan:*` groups:
  - no workload may run as the panel's own ServiceAccounts nor get a token for them (the panel
    refuses it too before writing, also on older clusters);
  - nothing may be written in the agent's namespace;
  - in scoped mode the admin group can only create metrics-server's RBAC and APIService, so a panel
    admin cannot leave themselves access outside the panel. As a consequence, Helm charts that
    bring their own cluster RBAC cannot be installed from the panel in scoped mode (use your own
    credentials or cluster-admin mode).
- On agent clusters the agent's namespace is protected like the panel's own: no reads of its
  Secrets, writes, exec or logs through the panel.
- Login: rate limited per IP and per account, the per-account limit only counting failures; a
  browser that already logged in as that user carries a device cookie (sealed, bound to the
  current password, with its own failure limit), so failures by others cannot lock the owner out.
  Login and setup only accept JSON (login CSRF). Changing the password or the profile requires a
  browser session, not an API token.
- Secret values stay masked below admin everywhere: masking also drops the annotations that carry a
  copy of the object (`kubectl.kubernetes.io/last-applied-configuration` and similar), Helm release
  values and dry-run output, and the environment of Docker containers. Lists any user can reach no
  longer show registry usernames, S3 access key ids or endpoints.
- GitOps and Helm repository URLs with credentials inside (`https://user:token@…`) are refused: the
  credentials go in their own encrypted fields.
- Outbound calls (webhooks, git, registries, AI providers) refuse every cloud metadata endpoint,
  including AWS IMDS over IPv6, and the AI client follows no redirects. Deleting or disabling an
  agent cluster closes its tunnel at once. The working directories in `/tmp` must be private to
  the server's user.
