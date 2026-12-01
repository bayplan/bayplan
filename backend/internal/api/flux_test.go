package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bayplan/bayplan/internal/k8s"
	"github.com/bayplan/bayplan/internal/rbac"
	"github.com/bayplan/bayplan/internal/settings"
)

type auditCall struct {
	action string
	err    error
	detail map[string]any
}

func TestDecideFluxGuard(t *testing.T) {
	managed := []k8s.FluxManagedObject{{Object: "deployment/web", Namespace: "pro-web",
		Origin: k8s.Origin{Category: k8s.OriginGitOps, Name: "Team GitOps", Repo: "app-manifests",
			Owner: &k8s.GitOpsOwner{Kind: "Kustomization", Namespace: "team-gitops", Name: "pro-web"}}}}

	run := func(role rbac.Role, override bool, m []k8s.FluxManagedObject) (*httptest.ResponseRecorder, []auditCall, bool, bool) {
		rec := httptest.NewRecorder()
		var calls []auditCall
		log := func(action string, err error, detail map[string]any) {
			calls = append(calls, auditCall{action, err, detail})
		}
		ov, ok := decideFluxGuard(rec, role, override, log, "deployment.scale", m)
		return rec, calls, ov, ok
	}

	t.Run("not managed: nothing written, nothing audited", func(t *testing.T) {
		rec, calls, ov, ok := run(rbac.RoleEditor, false, nil)
		if !ok || ov || len(calls) != 0 || rec.Body.Len() != 0 {
			t.Fatalf("ok=%v ov=%v calls=%v body=%q", ok, ov, calls, rec.Body.String())
		}
	})

	t.Run("editor: 409 with the owner, audited as the action", func(t *testing.T) {
		rec, calls, _, ok := run(rbac.RoleEditor, true, managed)
		if ok || rec.Code != http.StatusConflict {
			t.Fatalf("ok=%v code=%d", ok, rec.Code)
		}
		var body fluxRefusal
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body.Code != "flux_managed" || body.CanOverride || body.Origin.Owner == nil || body.Origin.Owner.Name != "pro-web" {
			t.Fatalf("body: %+v", body)
		}
		want := "deployment/web is managed by Team GitOps (Flux Kustomization team-gitops/pro-web); change it in app-manifests, otherwise it will be reverted at the next reconciliation"
		if body.Error != want {
			t.Fatalf("error = %q", body.Error)
		}
		if len(calls) != 1 || calls[0].action != "deployment.scale" || !errors.Is(calls[0].err, k8s.ErrFluxManaged) || calls[0].detail["reason"] != "flux_managed" {
			t.Fatalf("audit: %+v", calls)
		}
	})

	t.Run("admin without the flag: 409 that offers the override", func(t *testing.T) {
		rec, _, _, ok := run(rbac.RoleAdmin, false, managed)
		var body fluxRefusal
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if ok || rec.Code != http.StatusConflict || !body.CanOverride {
			t.Fatalf("ok=%v code=%d body=%+v", ok, rec.Code, body)
		}
	})

	t.Run("locked by the policy: admin refused even with the flag, no override offered", func(t *testing.T) {
		locked := append([]k8s.FluxManagedObject{}, managed...)
		locked = append(locked, k8s.FluxManagedObject{Object: "deployment/platform-web", Namespace: "platform-system",
			Origin: k8s.Origin{Category: k8s.OriginPlatform, Name: "platform", Locked: true}})
		rec, calls, ov, ok := run(rbac.RoleAdmin, true, locked)
		var body fluxRefusal
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if ok || ov || rec.Code != http.StatusConflict || body.CanOverride || body.Origin.Category != k8s.OriginPlatform {
			t.Fatalf("ok=%v ov=%v code=%d body=%+v", ok, ov, rec.Code, body)
		}
		if len(calls) != 1 || calls[0].action != "deployment.scale" || calls[0].detail["reason"] != "flux_managed" {
			t.Fatalf("audit: %+v", calls)
		}
	})

	t.Run("admin with the flag: goes ahead, audited as flux.override", func(t *testing.T) {
		rec, calls, ov, ok := run(rbac.RoleAdmin, true, managed)
		if !ok || !ov || rec.Body.Len() != 0 {
			t.Fatalf("ok=%v ov=%v body=%q", ok, ov, rec.Body.String())
		}
		if len(calls) != 1 || calls[0].action != "flux.override" || calls[0].err != nil || calls[0].detail["action"] != "deployment.scale" {
			t.Fatalf("audit: %+v", calls)
		}
	})
}

func TestFluxOverrideRequested(t *testing.T) {
	for q, want := range map[string]bool{"": false, "?fluxOverride=true": true, "?fluxOverride=1": false, "?fluxOverride=false": false} {
		r := httptest.NewRequest(http.MethodPost, "/api/clusters/1/apply"+q, nil)
		if got := fluxOverrideRequested(r); got != want {
			t.Errorf("%q: got %v", q, got)
		}
	}
}

func TestManagedOne(t *testing.T) {
	owner := &k8s.GitOpsOwner{Kind: "Kustomization", Namespace: "team-gitops", Name: "k"}
	if managedOne("pod/p", "ns", &k8s.Origin{Category: k8s.OriginGitOps, Owner: owner, Via: "Deployment/d"}) != nil {
		t.Fatal("an inherited origin (a pod) must not be guarded")
	}
	if managedOne("x/y", "ns", &k8s.Origin{Category: k8s.OriginGitOps, Owner: owner, Unconfirmed: true}) != nil {
		t.Fatal("a label not in the inventory must not be guarded")
	}
	if managedOne("x/y", "ns", nil) != nil || managedOne("x/y", "ns", &k8s.Origin{Category: k8s.OriginHelm}) != nil {
		t.Fatal("non-Flux origins must not be guarded")
	}
	if len(managedOne("x/y", "ns", &k8s.Origin{Category: k8s.OriginPlatform, Owner: owner})) != 1 {
		t.Fatal("platform objects are guarded")
	}
}

func TestNormalizeGitOps(t *testing.T) {
	g := settings.GitOps{GitOpsScope: settings.GitOpsScope{OwnNamespaces: []string{" team-gitops ", "team-gitops", ""}, PlatformNamespaces: []string{"platform-system"}},
		Clusters: map[string]settings.GitOpsScope{"3": {PlatformNamespaces: []string{"platform-flux"}}}}
	if err := normalizeGitOps(&g); err != nil {
		t.Fatal(err)
	}
	if len(g.OwnNamespaces) != 1 || g.OwnNamespaces[0] != "team-gitops" {
		t.Fatalf("trim/dedupe: %v", g.OwnNamespaces)
	}
	for name, bad := range map[string]settings.GitOps{
		"bad namespace": {GitOpsScope: settings.GitOpsScope{OwnNamespaces: []string{"Not_A_NS"}}},
		"in both lists": {GitOpsScope: settings.GitOpsScope{OwnNamespaces: []string{"x"}, PlatformNamespaces: []string{"x"}}},
		"bad cluster":   {Clusters: map[string]settings.GitOpsScope{"prod": {}}},
		"bad override":  {Clusters: map[string]settings.GitOpsScope{"3": {Override: "everyone"}}},
	} {
		if err := normalizeGitOps(&bad); err == nil {
			t.Errorf("%s should be rejected", name)
		}
	}
	eff := g.Effective(3)
	if eff.OwnNamespaces[0] != "team-gitops" || eff.PlatformNamespaces[0] != "platform-flux" {
		t.Fatalf("effective for cluster 3: %+v", eff)
	}
	if g.Effective(4).PlatformNamespaces[0] != "platform-system" {
		t.Fatal("a cluster without override uses the global scope")
	}
	// The override policy: per cluster over the global one.
	p := settings.GitOps{GitOpsScope: settings.GitOpsScope{Override: k8s.OverrideAdmins},
		Clusters: map[string]settings.GitOpsScope{"7": {Override: " nobody "}}}
	if err := normalizeGitOps(&p); err != nil {
		t.Fatal(err)
	}
	if p.Effective(7).Override != k8s.OverrideNobody || p.Effective(8).Override != k8s.OverrideAdmins {
		t.Fatalf("override: %+v / %+v", p.Effective(7), p.Effective(8))
	}
	// A cluster's explicitly empty list is "none", not "inherit" (nil).
	e := settings.GitOps{GitOpsScope: settings.GitOpsScope{PlatformNamespaces: []string{"platform-system"}},
		Clusters: map[string]settings.GitOpsScope{"5": {PlatformNamespaces: []string{}}, "6": {}}}
	if got := e.Effective(5).PlatformNamespaces; got == nil || len(got) != 0 {
		t.Fatalf("empty override should stay empty, got %v", got)
	}
	if got := e.Effective(6).PlatformNamespaces; len(got) != 1 {
		t.Fatalf("nil override should inherit, got %v", got)
	}
}
