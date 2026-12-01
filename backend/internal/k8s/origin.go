package k8s

import (
	"net/url"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Where every object comes from. Knowing whether Flux applies it is what the
// write guard needs; knowing WHICH engine applies it (our own GitOps repo, the
// platform's Flux, a bare Helm install, the panel's lightweight GitOps or
// nobody) is what an operator needs to know where to change it, and the base
// of the "what is left to migrate" report.

// Origin categories, in order of precedence.
const (
	// OriginGitOps: applied by a Flux Kustomization/HelmRelease living in one
	// of the namespaces configured as the team's own GitOps (team-gitops).
	OriginGitOps = "gitops"
	// OriginPlatform: applied by Flux from a namespace configured as the
	// platform's (what a platform team or a distribution installs).
	OriginPlatform = "platform"
	// OriginFlux: applied by Flux from a namespace in neither list.
	OriginFlux = "flux"
	// OriginHelm: installed by Helm outside Flux (app.kubernetes.io/managed-by:
	// Helm with no Flux label): Bayplan itself, charts a distribution installs.
	OriginHelm = "helm"
	// OriginBayplan: applied by the panel's own lightweight GitOps.
	OriginBayplan = "bayplan-gitops"
	// OriginManual: none of the above (created by hand, or by the cluster).
	OriginManual = "manual"
)

const (
	labelManagedBy        = "app.kubernetes.io/managed-by"
	annotationHelmRelease = "meta.helm.sh/release-name"
	annotationHelmRelNS   = "meta.helm.sh/release-namespace"
	labelBayplanGitOps    = "bayplan.io/gitops-source"
)

// OriginConfig says which Flux namespaces count as the team's own GitOps and
// which as the platform's, and how to name them in messages. It comes from the
// "gitops" settings section, globally or per cluster (main.go wires it).
type OriginConfig struct {
	OwnNamespaces      []string
	PlatformNamespaces []string
	OwnName            string
	PlatformName       string
	// Override: who may force a write on what Flux applies (OverrideAdmins,
	// OverrideAdminsNotPlatform, OverrideNobody).
	Override string
}

// Override policies: who may force a write on an object Flux applies.
const (
	// OverrideAdmins: cluster admins, after an explicit confirmation.
	OverrideAdmins = "admins"
	// OverrideAdminsNotPlatform: like OverrideAdmins, except for what the
	// platform applies: nobody forces that from the panel. The
	// default.
	OverrideAdminsNotPlatform = "admins-not-platform"
	// OverrideNobody: nobody, not even an admin; the change goes through Git
	// (or the Flux object is suspended from the Flux view first).
	OverrideNobody = "nobody"
)

// ValidOverride says whether s is one of the override policies.
func ValidOverride(s string) bool {
	return s == OverrideAdmins || s == OverrideAdminsNotPlatform || s == OverrideNobody
}

// locked says whether the policy forbids anyone to force a write on an object
// of this category.
func (c OriginConfig) locked(category string) bool {
	switch c.Override {
	case OverrideNobody:
		return true
	case OverrideAdmins:
		return false
	default: // OverrideAdminsNotPlatform and unset
		return category == OriginPlatform
	}
}

// DefaultOriginConfig is used when nothing is configured: no namespace is
// the team's own GitOps nor the platform's, so everything Flux applies is
// plain "flux" (guarded all the same); the names only show once those
// namespaces are configured.
func DefaultOriginConfig() OriginConfig {
	return OriginConfig{
		OwnNamespaces:      []string{},
		PlatformNamespaces: []string{},
		OwnName:            "Team GitOps",
		PlatformName:       "platform",
		Override:           OverrideAdminsNotPlatform,
	}
}

// MergeOriginConfig fills what a configuration leaves unset (nil lists, empty
// names, an unknown override policy) with the defaults. An explicitly empty
// list stays empty: "no namespace is the platform's" is a valid answer. Pure.
func MergeOriginConfig(own, platform []string, ownName, platformName, override string) OriginConfig {
	c := DefaultOriginConfig()
	if own != nil {
		c.OwnNamespaces = own
	}
	if platform != nil {
		c.PlatformNamespaces = platform
	}
	if ownName != "" {
		c.OwnName = ownName
	}
	if platformName != "" {
		c.PlatformName = platformName
	}
	if ValidOverride(override) {
		c.Override = override
	}
	return c
}

func (c OriginConfig) category(fluxNamespace string) string {
	for _, ns := range c.OwnNamespaces {
		if ns == fluxNamespace {
			return OriginGitOps
		}
	}
	for _, ns := range c.PlatformNamespaces {
		if ns == fluxNamespace {
			return OriginPlatform
		}
	}
	return OriginFlux
}

// Origin is what the API returns for every object (field `origin`).
type Origin struct {
	Category string `json:"category"`
	// Name of the engine for gitops/platform, from the configuration ("Team
	// GitOps", "platform"); the UI translates the other categories.
	Name string `json:"name,omitempty"`
	// Owner: the Flux Kustomization or HelmRelease that applies it.
	Owner *GitOpsOwner `json:"owner,omitempty"`
	// Unconfirmed: it carries a Flux label pair but that Kustomization's
	// inventory does not list it (or the owner does not exist). Labels can be
	// copied by hand; the inventory cannot. Not treated as managed.
	Unconfirmed bool `json:"unconfirmed,omitempty"`
	// Via: the top-level object it inherits the origin from through
	// ownerReferences ("Deployment/web" for a pod). The guard never applies
	// to an inherited origin: deleting a pod or a ReplicaSet is fine.
	Via string `json:"via,omitempty"`
	// From the owning Kustomization: applied revision, path in the repo and
	// source; Repo is the repository's name and RepoURL a link to the path at
	// that revision when the host is a known one.
	Revision string `json:"revision,omitempty"`
	Path     string `json:"path,omitempty"`
	Source   string `json:"source,omitempty"`
	Repo     string `json:"repo,omitempty"`
	RepoURL  string `json:"repoURL,omitempty"`
	// Release: "namespace/name" of the Helm release (helm category).
	Release string `json:"release,omitempty"`
	// GitOpsSource: id of the panel's GitOps source (bayplan-gitops).
	GitOpsSource string `json:"gitopsSource,omitempty"`
	// Locked: the cluster's override policy lets nobody force a write on it,
	// not even an admin (see OriginConfig.Override). Only meaningful for a
	// Flux origin.
	Locked bool `json:"locked,omitempty"`
}

// IsFlux says whether Flux applies the object (any of its three categories).
func (o *Origin) IsFlux() bool {
	return o != nil && (o.Category == OriginGitOps || o.Category == OriginPlatform || o.Category == OriginFlux)
}

// Guarded: a write to this object would be reverted by Flux. Not for an
// unconfirmed label nor for an origin inherited from an owner: scale,
// rollback and delete act on the top-level object, and deleting a pod is a
// normal operation (its controller recreates it from Git's template).
func (o *Origin) Guarded() bool {
	return o.IsFlux() && !o.Unconfirmed && o.Via == ""
}

// GuardedForEdit: editing this object's YAML would drift it from Git, either
// reverted by Flux (its own origin) or kept on that one pod or Job until its
// controller recreates it (an inherited origin: Flux does not see it and the
// ReplicaSet only counts pods). Both are refused like the other writes; only
// an unconfirmed label is not.
func (o *Origin) GuardedForEdit() bool {
	return o.IsFlux() && !o.Unconfirmed
}

// kustomizationInfo is what the index keeps of a Kustomization.
type kustomizationInfo struct {
	inventory map[string]bool
	revision  string
	path      string
	source    string
	repoURL   string // spec.url of its GitRepository, when known
}

// OriginIndex is a snapshot of what classification needs from Flux. Known*
// is false when the panel cannot read that Flux type (not installed yet, no
// RBAC, not synced): then a label cannot be confirmed and is trusted, so the
// guard fails safe.
type OriginIndex struct {
	Config              OriginConfig
	KustomizationsKnown bool
	HelmReleasesKnown   bool
	kustomizations      map[string]*kustomizationInfo // ns/name
	helmReleases        map[string]bool               // ns/name
}

// NewOriginIndex builds the index from the Flux objects (pure: the caller
// passes what the informers hold, tests pass literals). sources maps
// "GitRepository/ns/name" to its spec.url.
func NewOriginIndex(cfg OriginConfig, kustomizations []*unstructured.Unstructured, ksKnown bool, helmReleases []*unstructured.Unstructured, hrKnown bool, sources map[string]string) *OriginIndex {
	idx := &OriginIndex{Config: cfg, KustomizationsKnown: ksKnown, HelmReleasesKnown: hrKnown,
		kustomizations: map[string]*kustomizationInfo{}, helmReleases: map[string]bool{}}
	k, _ := fluxKindFor("kustomizations")
	for _, u := range kustomizations {
		r := SummarizeFlux(k, u)
		info := &kustomizationInfo{inventory: map[string]bool{}, revision: r.LastAppliedRevision, path: r.Path, source: r.Source, repoURL: sources[r.Source]}
		entries, _, _ := unstructured.NestedSlice(u.Object, "status", "inventory", "entries")
		for _, e := range entries {
			if em, ok := e.(map[string]any); ok {
				if id, ok := em["id"].(string); ok {
					info.inventory[id] = true
				}
			}
		}
		idx.kustomizations[u.GetNamespace()+"/"+u.GetName()] = info
	}
	for _, u := range helmReleases {
		idx.helmReleases[u.GetNamespace()+"/"+u.GetName()] = true
	}
	return idx
}

// InventoryID is how a Kustomization's inventory names an object:
// "<namespace>_<name>_<group>_<Kind>" (empty namespace for cluster-scoped
// objects, empty group for the core API), exactly as cli-utils'
// ObjMetadata.String() writes it, which escapes ':' in the name as "__"
// (RBAC names like "system:metrics-server"). Without the escaping such an
// object would never match, be marked unconfirmed and slip past the guard.
func InventoryID(namespace, name, group, kind string) string {
	return namespace + "_" + strings.ReplaceAll(name, ":", "__") + "_" + group + "_" + kind
}

// Classify returns the origin of an object from its own labels and
// annotations. group/kind identify its type for the inventory. Pure.
func (idx *OriginIndex) Classify(obj metav1.Object, group, kind string) *Origin {
	labels, ann := obj.GetLabels(), obj.GetAnnotations()
	if owner := FluxOwner(labels); owner != nil {
		return idx.FluxOrigin(owner, InventoryID(obj.GetNamespace(), obj.GetName(), group, kind))
	}
	if labels[labelManagedBy] == "Helm" {
		o := &Origin{Category: OriginHelm}
		if rel := ann[annotationHelmRelease]; rel != "" {
			ns := ann[annotationHelmRelNS]
			if ns == "" {
				ns = obj.GetNamespace()
			}
			o.Release = ns + "/" + rel
		}
		return o
	}
	if src := labels[labelBayplanGitOps]; src != "" {
		return &Origin{Category: OriginBayplan, GitOpsSource: src}
	}
	return &Origin{Category: OriginManual}
}

// FluxOrigin is the origin of something a Flux object applies: the category
// from the owner's namespace, confirmed against the Kustomization's inventory
// (inventoryID, ignored for a HelmRelease) or the HelmRelease's existence.
func (idx *OriginIndex) FluxOrigin(owner *GitOpsOwner, inventoryID string) *Origin {
	cfg := idx.Config
	o := &Origin{Category: cfg.category(owner.Namespace), Owner: owner}
	key := owner.Namespace + "/" + owner.Name
	switch owner.Kind {
	case "Kustomization":
		if idx.KustomizationsKnown {
			info := idx.kustomizations[key]
			if info == nil || !info.inventory[inventoryID] {
				o.Unconfirmed = true
			}
			if info != nil {
				o.Revision, o.Path, o.Source = info.revision, info.path, info.source
				o.Repo = repoName(info.repoURL)
				o.RepoURL = browseURL(info.repoURL, info.revision, info.path)
			}
		}
	case "HelmRelease":
		// helm-controller keeps no inventory in that form: the label plus the
		// HelmRelease existing is the confirmation.
		if idx.HelmReleasesKnown && !idx.helmReleases[key] {
			o.Unconfirmed = true
		}
	}
	switch o.Category {
	case OriginGitOps:
		o.Name = cfg.OwnName
	case OriginPlatform:
		o.Name = cfg.PlatformName
	}
	o.Locked = cfg.locked(o.Category)
	return o
}

// Inherit combines an object's own origin with its top-level owner's: pods
// and ReplicaSets carry no Flux labels, their Deployment does. Its own Flux
// labels win (a bare Pod in Git); otherwise a known owner origin wins over
// what the object says of itself, because charts commonly copy
// app.kubernetes.io/managed-by: Helm into the pod template even when
// helm-controller is the one installing them. Pure.
func Inherit(own, top *Origin, topKind, topName string) *Origin {
	if own.IsFlux() || top == nil || top.Category == OriginManual {
		return own
	}
	inherited := *top
	inherited.Via = topKind + "/" + topName
	return &inherited
}

// repoName is the last path segment of a repository URL without ".git"
// ("app-manifests"), for the message "change it in <repo>".
func repoName(repoURL string) string {
	if repoURL == "" {
		return ""
	}
	p := strings.TrimSuffix(strings.TrimRight(repoURL, "/"), ".git")
	if i := strings.LastIndexAny(p, "/:"); i >= 0 {
		p = p[i+1:]
	}
	return p
}

// browseURL links to the path at the applied commit on the git hosts whose
// URL layout is known (Bitbucket, GitHub, GitLab); "" elsewhere. Flux writes
// revisions as "<ref>@sha1:<commit>". The credentials of the repository URL
// are never carried over. Pure.
func browseURL(repoURL, revision, path string) string {
	if repoURL == "" {
		return ""
	}
	var host, repoPath string
	if strings.HasPrefix(repoURL, "git@") { // scp-like: git@host:owner/repo.git
		rest := strings.TrimPrefix(repoURL, "git@")
		i := strings.Index(rest, ":")
		if i < 0 {
			return ""
		}
		host, repoPath = rest[:i], rest[i+1:]
	} else {
		u, err := url.Parse(repoURL)
		if err != nil || u.Host == "" {
			return ""
		}
		host, repoPath = u.Hostname(), strings.TrimPrefix(u.Path, "/")
	}
	repoPath = strings.TrimSuffix(strings.TrimSuffix(repoPath, "/"), ".git")
	ref := revision
	if i := strings.LastIndex(revision, ":"); i >= 0 {
		ref = revision[i+1:] // the commit
	} else if i := strings.Index(revision, "@"); i >= 0 {
		ref = revision[:i] // a bare "<ref>@..." without a digest
	}
	if ref == "" {
		ref = "HEAD"
	}
	p := strings.TrimPrefix(strings.TrimPrefix(path, "./"), "/")
	base := "https://" + host + "/" + repoPath
	switch {
	case host == "bitbucket.org":
		return base + "/src/" + ref + "/" + p
	case host == "github.com":
		return base + "/tree/" + ref + "/" + p
	case strings.Contains(host, "gitlab"):
		return base + "/-/tree/" + ref + "/" + p
	}
	return ""
}
