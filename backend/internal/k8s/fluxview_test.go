package k8s

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"
)

func TestPickFluxGVRs(t *testing.T) {
	// Discovery order: each group's preferred version first.
	gvs := []DiscoveredGroupVersion{
		{GroupVersion: "kustomize.toolkit.fluxcd.io/v1", Resources: []string{"kustomizations"}},
		{GroupVersion: "kustomize.toolkit.fluxcd.io/v1beta2", Resources: []string{"kustomizations"}},
		// An older Flux: OCIRepository only in v1beta2.
		{GroupVersion: "source.toolkit.fluxcd.io/v1", Resources: []string{"gitrepositories", "helmrepositories", "helmcharts", "buckets"}},
		{GroupVersion: "source.toolkit.fluxcd.io/v1beta2", Resources: []string{"gitrepositories", "ocirepositories", "helmrepositories"}},
		{GroupVersion: "apps/v1", Resources: []string{"deployments"}},
	}
	got := pickFluxGVRs(gvs)
	want := map[string]schema.GroupVersionResource{
		"kustomizations":   {Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Resource: "kustomizations"},
		"gitrepositories":  {Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "gitrepositories"},
		"helmrepositories": {Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "helmrepositories"},
		"ocirepositories":  {Group: "source.toolkit.fluxcd.io", Version: "v1beta2", Resource: "ocirepositories"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}
	if _, ok := got["helmreleases"]; ok {
		t.Error("helmreleases picked without helm-controller")
	}
	if len(pickFluxGVRs([]DiscoveredGroupVersion{{GroupVersion: "apps/v1", Resources: []string{"deployments"}}})) != 0 {
		t.Error("a cluster without Flux must yield nothing")
	}
}

func mustUnstructured(t *testing.T, doc string) *unstructured.Unstructured {
	t.Helper()
	raw, err := yaml.YAMLToJSON([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatal(err)
	}
	return &unstructured.Unstructured{Object: obj}
}

func TestSummarizeFluxKustomization(t *testing.T) {
	k, _ := fluxKindFor("kustomizations")
	u := mustUnstructured(t, `
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata:
  name: pro-web
  namespace: team-gitops
  labels:
    kustomize.toolkit.fluxcd.io/name: platform
    kustomize.toolkit.fluxcd.io/namespace: team-gitops
spec:
  interval: 10m
  path: ./apps/web/pro
  suspend: true
  sourceRef:
    kind: GitRepository
    name: app-manifests
status:
  lastAppliedRevision: master@sha1:aaa
  lastAttemptedRevision: master@sha1:bbb
  lastHandledReconcileAt: "2026-11-25T10:00:00Z"
  conditions:
  - type: Reconciling
    status: "True"
  - type: Ready
    status: "False"
    reason: BuildFailed
    message: kustomize build failed
`)
	r := SummarizeFlux(k, u)
	if r.Kind != "Kustomization" || r.Resource != "kustomizations" || r.Namespace != "team-gitops" || r.Name != "pro-web" {
		t.Fatalf("identity: %+v", r)
	}
	if r.Ready != "False" || r.Reason != "BuildFailed" || r.Message != "kustomize build failed" {
		t.Errorf("ready: %+v", r)
	}
	if !r.Suspended || r.Interval != "10m" || r.Path != "./apps/web/pro" {
		t.Errorf("spec: %+v", r)
	}
	// sourceRef without namespace is in the object's own namespace.
	if r.Source != "GitRepository/team-gitops/app-manifests" {
		t.Errorf("source = %q", r.Source)
	}
	if r.LastAppliedRevision != "master@sha1:aaa" || r.LastAttemptedRevision != "master@sha1:bbb" || r.LastHandledReconcileAt == "" {
		t.Errorf("revisions: %+v", r)
	}
}

func TestSummarizeFluxSourceAndUnknownReady(t *testing.T) {
	k, _ := fluxKindFor("gitrepositories")
	u := mustUnstructured(t, `
apiVersion: source.toolkit.fluxcd.io/v1
kind: GitRepository
metadata: {name: repo, namespace: flux-system}
spec: {url: "ssh://git@bitbucket.org/x/y.git", interval: 1m}
status:
  artifact: {revision: "master@sha1:ccc"}
`)
	r := SummarizeFlux(k, u)
	// No Ready condition yet: Unknown, never an implicit True.
	if r.Ready != "Unknown" || r.URL != "ssh://git@bitbucket.org/x/y.git" || r.Revision != "master@sha1:ccc" || r.Suspended {
		t.Fatalf("source: %+v", r)
	}
}

func TestSummarizeFluxHelmRelease(t *testing.T) {
	k, _ := fluxKindFor("helmreleases")
	v2 := mustUnstructured(t, `
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata: {name: web, namespace: apps}
spec:
  chart:
    spec:
      chart: web-app
      version: "1.2.x"
      sourceRef: {kind: HelmRepository, name: charts, namespace: flux-system}
status:
  lastAttemptedRevision: 1.2.4
  history:
  - {name: web, namespace: apps, chartVersion: 1.2.3, version: 4}
  conditions:
  - {type: Ready, status: "True", reason: UpgradeSucceeded, message: ok}
`)
	r := SummarizeFlux(k, v2)
	if r.Chart != "web-app@1.2.x" || r.Source != "HelmRepository/flux-system/charts" || r.LastAppliedRevision != "1.2.3" || r.LastAttemptedRevision != "1.2.4" || r.Ready != "True" {
		t.Fatalf("v2: %+v", r)
	}
	chartRef := mustUnstructured(t, `
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata: {name: web, namespace: apps}
spec:
  chartRef: {kind: OCIRepository, name: web-chart}
`)
	if r := SummarizeFlux(k, chartRef); r.Source != "OCIRepository/apps/web-chart" || r.Chart != "" {
		t.Fatalf("chartRef before the first release: %+v", r)
	}
	// After a release, the chart name comes from the history (the spec has none).
	installed := mustUnstructured(t, `
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata: {name: bayplan, namespace: team-gitops}
spec:
  chartRef: {kind: OCIRepository, name: bayplan-chart}
status:
  history:
  - {name: bayplan, namespace: bayplan, chartName: bayplan, chartVersion: 0.1.0-202611271030, appVersion: 0.1.0-202611271030, version: 4}
`)
	if r := SummarizeFlux(k, installed); r.Chart != "bayplan" || r.Source != "OCIRepository/team-gitops/bayplan-chart" || r.LastAppliedRevision != "0.1.0-202611271030" {
		t.Fatalf("chartRef after a release: %+v", r)
	}
}

func TestHelmReleaseTarget(t *testing.T) {
	cases := []struct {
		name, doc, ns, rel string
	}{
		{"history wins", `
metadata: {name: web, namespace: apps}
spec: {releaseName: ignored}
status: {history: [{name: real, namespace: target}]}`, "target", "real"},
		{"defaults", `
metadata: {name: web, namespace: apps}`, "apps", "web"},
		{"target namespace prefixes the name", `
metadata: {name: web, namespace: flux-system}
spec: {targetNamespace: prod}`, "prod", "prod-web"},
		{"explicit release name", `
metadata: {name: web, namespace: flux-system}
spec: {targetNamespace: prod, releaseName: web}`, "prod", "web"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ns, rel := HelmReleaseTarget(mustUnstructured(t, c.doc))
			if ns != c.ns || rel != c.rel {
				t.Fatalf("got %s/%s, want %s/%s", ns, rel, c.ns, c.rel)
			}
		})
	}
}

func TestFluxPatches(t *testing.T) {
	now := time.Date(2026, 11, 25, 10, 0, 0, 123, time.FixedZone("CET", 3600))
	var p map[string]any
	if err := json.Unmarshal(FluxReconcilePatch(now), &p); err != nil {
		t.Fatal(err)
	}
	ann := p["metadata"].(map[string]any)["annotations"].(map[string]any)
	if ann["reconcile.fluxcd.io/requestedAt"] != "2026-11-25T09:00:00.000000123Z" {
		t.Fatalf("reconcile patch: %v", p)
	}
	if _, ok := p["spec"]; ok {
		t.Fatal("reconcile must not touch spec")
	}

	p = nil
	_ = json.Unmarshal(FluxSuspendPatch(true, now), &p)
	if p["spec"].(map[string]any)["suspend"] != true || p["metadata"] != nil {
		t.Fatalf("suspend patch: %v", p)
	}
	p = nil
	_ = json.Unmarshal(FluxSuspendPatch(false, now), &p)
	if p["spec"].(map[string]any)["suspend"] != false || p["metadata"] == nil {
		t.Fatalf("resume patch must also request a reconcile: %v", p)
	}
}

func TestRedactURLCredentials(t *testing.T) {
	cases := map[string]string{
		"https://user:tok3n@bitbucket.org/x/y.git":          "https://***@bitbucket.org/x/y.git",
		"https://tok3n@github.com/x/y":                      "https://***@github.com/x/y",
		"ssh://git@bitbucket.org/x/y.git":                   "ssh://git@bitbucket.org/x/y.git",
		"oci://registry.example.com/charts":                 "oci://registry.example.com/charts",
		"failed to checkout: https://u:p@h/r.git not found": "failed to checkout: https://***@h/r.git not found",
		"": "",
	}
	for in, want := range cases {
		if got := redactURLCredentials(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
	k, _ := fluxKindFor("gitrepositories")
	u := mustUnstructured(t, `
metadata: {name: r, namespace: n}
spec: {url: "https://user:secret@h/r.git"}
status: {conditions: [{type: Ready, status: "False", message: "auth failed for https://user:secret@h/r.git"}]}`)
	if r := SummarizeFlux(k, u); strings.Contains(r.URL+r.Message, "secret") {
		t.Fatalf("credentials leaked: %+v", r)
	}
}

// A failing Flux object is a problem; healthy, reconciling (Unknown) and
// suspended ones are not.
func TestFluxIssue(t *testing.T) {
	k, _ := fluxKindFor("kustomizations")
	mk := func(ready string, suspend bool) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
			"metadata": map[string]any{"name": "apps", "namespace": "flux-system"},
			"spec":     map[string]any{"suspend": suspend},
			"status": map[string]any{"conditions": []any{map[string]any{
				"type": "Ready", "status": ready, "reason": "BuildFailed", "message": "kustomize build failed",
				"lastTransitionTime": "2026-12-01T10:00:00Z",
			}}},
		}}
		return u
	}
	is := FluxIssue(k, mk("False", false))
	if is == nil || is.Reason != ReasonFluxNotReady || is.Kind != "Kustomization" || is.Namespace != "flux-system" ||
		is.Detail != "BuildFailed: kustomize build failed" || !is.Since.Equal(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("issue: %+v", is)
	}
	for _, c := range []struct {
		ready   string
		suspend bool
	}{{"True", false}, {"Unknown", false}, {"False", true}} {
		if FluxIssue(k, mk(c.ready, c.suspend)) != nil {
			t.Fatalf("ready=%s suspend=%v must not be an issue", c.ready, c.suspend)
		}
	}
}
