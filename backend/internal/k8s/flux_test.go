package k8s

import (
	"errors"
	"strings"
	"testing"

	"github.com/bayplan/bayplan/internal/rbac"
)

func TestFluxOwner(t *testing.T) {
	cases := []struct {
		name   string
		labels map[string]string
		want   *GitOpsOwner
	}{
		{"no labels", nil, nil},
		{"unrelated labels", map[string]string{"app": "web"}, nil},
		{"kustomization", map[string]string{FluxKustomizeNameLabel: "pro-web", FluxKustomizeNamespaceLabel: "team-gitops"},
			&GitOpsOwner{Kind: "Kustomization", Namespace: "team-gitops", Name: "pro-web"}},
		{"helmrelease", map[string]string{FluxHelmNameLabel: "ingress", FluxHelmNamespaceLabel: "infra"},
			&GitOpsOwner{Kind: "HelmRelease", Namespace: "infra", Name: "ingress"}},
		// Half a pair is someone else's label, not Flux's.
		{"name without namespace", map[string]string{FluxKustomizeNameLabel: "x"}, nil},
		{"namespace without name", map[string]string{FluxHelmNamespaceLabel: "x"}, nil},
		{"empty values", map[string]string{FluxKustomizeNameLabel: "", FluxKustomizeNamespaceLabel: ""}, nil},
		// helm-controller is the one that applies the object.
		{"both pairs: HelmRelease wins", map[string]string{
			FluxKustomizeNameLabel: "platform", FluxKustomizeNamespaceLabel: "team-gitops",
			FluxHelmNameLabel: "app", FluxHelmNamespaceLabel: "apps",
		}, &GitOpsOwner{Kind: "HelmRelease", Namespace: "apps", Name: "app"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := FluxOwner(c.labels)
			if (got == nil) != (c.want == nil) || (got != nil && *got != *c.want) {
				t.Fatalf("FluxOwner = %+v, want %+v", got, c.want)
			}
		})
	}
}

func TestFluxGuardVerdict(t *testing.T) {
	owner := &GitOpsOwner{Kind: "Kustomization", Namespace: "team-gitops", Name: "platform"}
	gitops := &Origin{Category: OriginGitOps, Owner: owner}
	platform := &Origin{Category: OriginPlatform, Owner: &GitOpsOwner{Kind: "HelmRelease", Namespace: "platform-system", Name: "traefik"}}
	cases := []struct {
		name     string
		origin   *Origin
		role     rbac.Role
		override bool
		want     FluxVerdict
	}{
		{"no origin", nil, rbac.RoleEditor, false, FluxAllow},
		{"manual", &Origin{Category: OriginManual}, rbac.RoleEditor, false, FluxAllow},
		{"helm outside flux", &Origin{Category: OriginHelm}, rbac.RoleEditor, false, FluxAllow},
		{"bayplan gitops", &Origin{Category: OriginBayplan}, rbac.RoleEditor, false, FluxAllow},
		{"gitops, editor", gitops, rbac.RoleEditor, false, FluxRefuse},
		{"platform, editor", platform, rbac.RoleEditor, false, FluxRefuse},
		{"other flux, editor", &Origin{Category: OriginFlux, Owner: owner}, rbac.RoleEditor, false, FluxRefuse},
		// Flux would not revert these: not guarded.
		{"label not in inventory", &Origin{Category: OriginGitOps, Owner: owner, Unconfirmed: true}, rbac.RoleEditor, false, FluxAllow},
		{"inherited (a pod)", &Origin{Category: OriginGitOps, Owner: owner, Via: "Deployment/web"}, rbac.RoleEditor, false, FluxAllow},
		// The flag is a confirmation, not a permission.
		{"editor asking to override", gitops, rbac.RoleEditor, true, FluxRefuse},
		{"readonly asking to override", gitops, rbac.RoleReadonly, true, FluxRefuse},
		{"admin without override", gitops, rbac.RoleAdmin, false, FluxRefuse},
		{"admin with override", gitops, rbac.RoleAdmin, true, FluxOverride},
		{"platform, admin with override", platform, rbac.RoleAdmin, true, FluxOverride},
		{"no role", gitops, rbac.Role(""), true, FluxRefuse},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := FluxGuardVerdict(c.origin, c.role, c.override); got != c.want {
				t.Fatalf("verdict = %v, want %v", got, c.want)
			}
		})
	}
}

func TestFluxManagedErrorMessage(t *testing.T) {
	ks := &GitOpsOwner{Kind: "Kustomization", Namespace: "team-gitops", Name: "pro-web"}
	err := error(&FluxManagedError{Object: "deployment/web", Origin: Origin{Category: OriginGitOps, Name: "Team GitOps", Owner: ks, Repo: "app-manifests"}})
	want := "deployment/web is managed by Team GitOps (Flux Kustomization team-gitops/pro-web); change it in app-manifests, otherwise it will be reverted at the next reconciliation"
	if err.Error() != want {
		t.Fatalf("gitops message:\n got %q\nwant %q", err.Error(), want)
	}
	if !errors.Is(err, ErrFluxManaged) {
		t.Fatal("errors.Is(err, ErrFluxManaged) = false")
	}
	plat := &FluxManagedError{Object: "deployment/traefik", Origin: Origin{Category: OriginPlatform, Name: "platform", Owner: &GitOpsOwner{Kind: "HelmRelease", Namespace: "platform-system", Name: "traefik"}}}
	if got := plat.Error(); got != "deployment/traefik is managed by the platform (Flux HelmRelease platform-system/traefik); a change made here will be reverted at the next reconciliation" {
		t.Fatalf("platform message: %q", got)
	}
	// Without a known repository the gitops message falls back to Git.
	if got := (&FluxManagedError{Origin: Origin{Category: OriginGitOps, Owner: ks}}).Error(); !strings.HasPrefix(got, "this object is managed by GitOps (Flux Kustomization team-gitops/pro-web); change it in Git,") {
		t.Fatalf("without repo: %q", got)
	}
	if got := (&FluxManagedError{Origin: Origin{Category: OriginFlux, Owner: ks}}).Error(); !strings.Contains(got, "managed by Flux Kustomization team-gitops/pro-web; change it in Git") {
		t.Fatalf("other flux: %q", got)
	}
}

func TestFluxOwnerFromManifest(t *testing.T) {
	plain := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: a\n"
	if got := FluxOwnerFromManifest(plain); got != nil {
		t.Fatalf("plain manifest: %+v", got)
	}
	managed := plain + "---\n# Source: chart/templates/svc.yaml\napiVersion: v1\nkind: Service\nmetadata:\n  name: b\n  labels:\n    helm.toolkit.fluxcd.io/name: web\n    helm.toolkit.fluxcd.io/namespace: apps\n"
	got := FluxOwnerFromManifest(managed)
	if got == nil || *got != (GitOpsOwner{Kind: "HelmRelease", Namespace: "apps", Name: "web"}) {
		t.Fatalf("managed manifest: %+v", got)
	}
	// The mention alone (e.g. in an annotation or a comment) is not ownership.
	mention := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: a\n  annotations:\n    note: see helm.toolkit.fluxcd.io/name\n"
	if got := FluxOwnerFromManifest(mention); got != nil {
		t.Fatalf("mention: %+v", got)
	}
	// More documents than an apply accepts: a release is not bounded by it.
	var b strings.Builder
	for i := 0; i < maxApplyDocs+5; i++ {
		b.WriteString("---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: c\n")
	}
	b.WriteString("---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: last\n  labels:\n    kustomize.toolkit.fluxcd.io/name: apps\n    kustomize.toolkit.fluxcd.io/namespace: flux-system\n")
	if got := FluxOwnerFromManifest(b.String()); got == nil || got.Kind != "Kustomization" {
		t.Fatalf("long manifest: %+v", got)
	}
	if got := FluxOwnerFromManifest("toolkit.fluxcd.io/: [unclosed"); got != nil {
		t.Fatalf("broken manifest: %+v", got)
	}
}

func TestApplyNamespace(t *testing.T) {
	if applyNamespace("a", "b") != "a" || applyNamespace("", "b") != "b" || applyNamespace("", "") != "default" {
		t.Fatal("applyNamespace does not follow kubectl's rule")
	}
}

func TestGuardedForEdit(t *testing.T) {
	owner := &GitOpsOwner{Kind: "Kustomization", Namespace: "team-gitops", Name: "pro-web"}
	pod := &Origin{Category: OriginGitOps, Owner: owner, Via: "Deployment/podinfo"}
	// Deleting a pod is fine, editing its YAML is not.
	if pod.Guarded() || !pod.GuardedForEdit() {
		t.Fatalf("inherited: guarded=%v forEdit=%v", pod.Guarded(), pod.GuardedForEdit())
	}
	if (&Origin{Category: OriginGitOps, Owner: owner, Via: "Deployment/x", Unconfirmed: true}).GuardedForEdit() {
		t.Fatal("an unconfirmed label is never guarded")
	}
	if (&Origin{Category: OriginHelm, Via: "Deployment/x"}).GuardedForEdit() || (*Origin)(nil).GuardedForEdit() {
		t.Fatal("non-Flux origins are never guarded")
	}
	if FluxDecision(true, rbac.RoleEditor, true) != FluxRefuse || FluxDecision(true, rbac.RoleAdmin, true) != FluxOverride || FluxDecision(false, rbac.RoleEditor, false) != FluxAllow {
		t.Fatal("FluxDecision")
	}
}

func TestFluxManagedErrorInherited(t *testing.T) {
	ks := &GitOpsOwner{Kind: "Kustomization", Namespace: "team-gitops", Name: "pro-web"}
	got := (&FluxManagedError{Object: "Pod/podinfo-abc", Origin: Origin{Category: OriginGitOps, Name: "Team GitOps", Owner: ks, Repo: "app-manifests", Via: "Deployment/podinfo"}}).Error()
	want := "Pod/podinfo-abc is managed by Team GitOps through Deployment/podinfo (Flux Kustomization team-gitops/pro-web); change Deployment/podinfo in app-manifests: a change made here only lasts until the object is recreated"
	if got != want {
		t.Fatalf("gitops:\n got %q\nwant %q", got, want)
	}
	plat := (&FluxManagedError{Object: "Pod/p", Origin: Origin{Category: OriginPlatform, Name: "platform", Owner: ks, Via: "Deployment/x"}}).Error()
	if !strings.Contains(plat, "managed by the platform through Deployment/x") || !strings.Contains(plat, "Deployment/x belongs to the platform") {
		t.Fatalf("platform: %q", plat)
	}
}
