package k8s

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"

	"github.com/bayplan/bayplan/internal/rbac"
)

// Flux (fluxcd.io) is the deployment engine of the clusters where it runs: its
// kustomize-controller and helm-controller reconcile what is in Git every few
// minutes with server-side apply, so a change made by hand from the panel to an
// object they own is silently reverted at the next reconciliation. These labels
// are how both controllers mark what they applied; they are the contract this
// file reads, not a heuristic.
const (
	FluxKustomizeNameLabel      = "kustomize.toolkit.fluxcd.io/name"
	FluxKustomizeNamespaceLabel = "kustomize.toolkit.fluxcd.io/namespace"
	FluxHelmNameLabel           = "helm.toolkit.fluxcd.io/name"
	FluxHelmNamespaceLabel      = "helm.toolkit.fluxcd.io/namespace"
)

// GitOpsOwner is the Flux object that applies a resource: the Kustomization
// or the HelmRelease whose reconciliation would revert a manual change.
type GitOpsOwner struct {
	Kind      string `json:"kind"` // Kustomization | HelmRelease
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

func (o GitOpsOwner) String() string {
	return o.Kind + " " + o.Namespace + "/" + o.Name
}

// FluxOwner returns who manages an object according to its labels, or nil if
// Flux does not. Both labels of a pair are required: a half pair is someone
// else's label, not Flux's. The HelmRelease pair wins over the Kustomization
// one because helm-controller is the one that applies the object (a chart may
// copy arbitrary labels from its values, never the other way round). Pure.
func FluxOwner(labels map[string]string) *GitOpsOwner {
	if name, ns := labels[FluxHelmNameLabel], labels[FluxHelmNamespaceLabel]; name != "" && ns != "" {
		return &GitOpsOwner{Kind: "HelmRelease", Namespace: ns, Name: name}
	}
	if name, ns := labels[FluxKustomizeNameLabel], labels[FluxKustomizeNamespaceLabel]; name != "" && ns != "" {
		return &GitOpsOwner{Kind: "Kustomization", Namespace: ns, Name: name}
	}
	return nil
}

// ErrFluxManaged is wrapped by FluxManagedError so callers can test with
// errors.Is without caring about the details.
var ErrFluxManaged = errors.New("managed by Flux")

// FluxManagedError refuses a write to an object Flux reconciles. Object is
// "kind/name" (or "Helm release name"); CanOverride says whether the caller
// could repeat the request with the explicit override (cluster admins only).
type FluxManagedError struct {
	Object      string
	Origin      Origin
	CanOverride bool
}

func (e *FluxManagedError) Error() string {
	subject := "this object"
	if e.Object != "" {
		subject = e.Object
	}
	o := e.Origin
	owner := "Flux"
	if o.Owner != nil {
		owner = fmt.Sprintf("Flux %s %s/%s", o.Owner.Kind, o.Owner.Namespace, o.Owner.Name)
	}
	if o.Via != "" {
		// Inherited (a pod of a Flux Deployment): Flux does not revert the
		// change, it lasts until the object is recreated. The place to change
		// is the owner.
		var who, where string
		switch o.Category {
		case OriginGitOps:
			who, where = orDefault(o.Name, "GitOps"), "change "+o.Via+" in "+orDefault(o.Repo, "Git")
		case OriginPlatform:
			who, where = "the "+orDefault(o.Name, "platform"), o.Via+" belongs to the platform"
		default:
			who, where = "Flux", "change "+o.Via+" in Git"
		}
		return fmt.Sprintf("%s is managed by %s through %s (%s); %s: a change made here only lasts until the object is recreated", subject, who, o.Via, owner, where)
	}
	switch o.Category {
	case OriginGitOps:
		where := "Git"
		if o.Repo != "" {
			where = o.Repo
		}
		name := o.Name
		if name == "" {
			name = "GitOps"
		}
		return fmt.Sprintf("%s is managed by %s (%s); change it in %s, otherwise it will be reverted at the next reconciliation", subject, name, owner, where)
	case OriginPlatform:
		name := o.Name
		if name == "" {
			name = "the platform"
		} else {
			name = "the " + name
		}
		return fmt.Sprintf("%s is managed by %s (%s); a change made here will be reverted at the next reconciliation", subject, name, owner)
	default:
		return fmt.Sprintf("%s is managed by %s; change it in Git, otherwise it will be reverted at the next reconciliation", subject, owner)
	}
}

func (e *FluxManagedError) Unwrap() error { return ErrFluxManaged }

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// FluxVerdict is what the guard decides for one write.
type FluxVerdict int

const (
	// FluxAllow: Flux does not manage the object, the write goes ahead.
	FluxAllow FluxVerdict = iota
	// FluxOverride: Flux manages it, and a cluster admin asked explicitly to
	// write anyway; it goes ahead and is audited as flux.override.
	FluxOverride
	// FluxRefuse: Flux manages it and there is no valid override.
	FluxRefuse
)

// FluxGuardVerdict is the single rule of the guard, pure (flux_test.go): an
// object Flux does not revert (no Flux origin, an unconfirmed label, or an
// origin inherited from its owner) is always allowed; one Flux reverts, the
// team's GitOps or the platform's alike, is refused unless the role on the
// cluster is admin AND the override was requested. An editor asking for the
// override is still refused: the flag is a confirmation, not a permission.
// The role must be the one already capped for read-only tokens
// (RoleFromContext), so a capped token can never override.
func FluxGuardVerdict(origin *Origin, role rbac.Role, overrideRequested bool) FluxVerdict {
	return FluxDecision(origin.Guarded(), role, overrideRequested)
}

// FluxDecision is the verdict once the caller has decided whether Flux would
// revert (or drift) the write: Guarded for scale/rollback/delete,
// GuardedForEdit for a YAML apply. Pure.
func FluxDecision(managed bool, role rbac.Role, overrideRequested bool) FluxVerdict {
	switch {
	case !managed:
		return FluxAllow
	case overrideRequested && role.IsAdmin():
		return FluxOverride
	default:
		return FluxRefuse
	}
}

// FluxOwnerFromManifest scans a rendered multi-document manifest (a Helm
// release's) for the first object carrying a Flux owner pair. helm-controller
// adds its labels to every object it renders through a post-renderer, so one
// is enough to tell the release is Flux's. Cheap on purpose: most releases do
// not mention Flux at all and are not decoded. Pure.
func FluxOwnerFromManifest(manifest string) *GitOpsOwner {
	if !strings.Contains(manifest, "toolkit.fluxcd.io/") {
		return nil
	}
	// Not ParseManifests: a release easily has more than maxApplyDocs objects,
	// and a document this cannot decode is skipped rather than failing the
	// whole scan (the rest may still carry the labels).
	dec := utilyaml.NewYAMLOrJSONDecoder(strings.NewReader(manifest), 4096)
	for {
		var obj map[string]any
		err := dec.Decode(&obj)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return nil // the decoder cannot resync after a syntax error
		}
		u := unstructured.Unstructured{Object: obj}
		if owner := FluxOwner(u.GetLabels()); owner != nil {
			return owner
		}
	}
}
