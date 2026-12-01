package k8s

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	appsv1listers "k8s.io/client-go/listers/apps/v1"
	batchv1listers "k8s.io/client-go/listers/batch/v1"
	"k8s.io/client-go/tools/cache"
)

// The fixtures mirror a real layout: web applied by the team-gitops
// Kustomization from app-manifests, a platform's Kustomizations and
// HelmReleases, Bayplan installed by plain Helm, and coredns / a hand-made
// nginx with no origin at all.

func fluxLabels(prefix, ns, name string) map[string]string {
	return map[string]string{prefix + ".toolkit.fluxcd.io/name": name, prefix + ".toolkit.fluxcd.io/namespace": ns}
}

// teamLayout configures a team GitOps namespace and a platform one, like a
// cluster where a platform team runs its own Flux next to the apps' one.
func teamLayout() OriginConfig {
	c := DefaultOriginConfig()
	c.OwnNamespaces = []string{"team-gitops"}
	c.PlatformNamespaces = []string{"platform-system", "platform-flux"}
	return c
}

// With nothing configured, everything Flux applies is plain "flux": still
// guarded, with no team or platform name.
func TestDefaultOriginConfigIsGeneric(t *testing.T) {
	c := DefaultOriginConfig()
	if len(c.OwnNamespaces) != 0 || len(c.PlatformNamespaces) != 0 || c.Override != OverrideAdminsNotPlatform {
		t.Fatalf("defaults must not assume any layout: %+v", c)
	}
	if got := c.category("team-gitops"); got != OriginFlux {
		t.Fatalf("an unconfigured namespace must be plain flux, got %q", got)
	}
}

func testIndex(t *testing.T, cfg OriginConfig) *OriginIndex {
	t.Helper()
	ks := mustUnstructured(t, `
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata: {name: pro-web, namespace: team-gitops}
spec:
  path: ./apps/web/pro
  sourceRef: {kind: GitRepository, name: app-manifests}
status:
  lastAppliedRevision: master@sha1:0123456789abcdef0123456789abcdef01234567
  inventory:
    entries:
    - {id: pro-web_web_apps_Deployment, v: v1}
    - {id: pro-web_web__Service, v: v1}
    - {id: _pro-web__Namespace, v: v1}
`)
	platformKs := mustUnstructured(t, `
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata: {name: platform-apps, namespace: platform-system}
status:
  inventory:
    entries:
    - {id: platform-system_platform-apps_apps_Deployment, v: v1}
`)
	hr := mustUnstructured(t, `
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata: {name: traefik, namespace: platform-system}
`)
	sources := map[string]string{"GitRepository/team-gitops/app-manifests": "ssh://git@bitbucket.org/example-org/app-manifests.git"}
	return NewOriginIndex(cfg, []*unstructured.Unstructured{ks, platformKs}, true, []*unstructured.Unstructured{hr}, true, sources)
}

func objMeta(ns, name string, labels, ann map[string]string) *metav1.ObjectMeta {
	return &metav1.ObjectMeta{Namespace: ns, Name: name, Labels: labels, Annotations: ann}
}

func TestClassifyCategories(t *testing.T) {
	idx := testIndex(t, teamLayout())

	demo := idx.Classify(objMeta("pro-web", "web", fluxLabels("kustomize", "team-gitops", "pro-web"), nil), "apps", "Deployment")
	if demo.Category != OriginGitOps || demo.Name != "Team GitOps" || demo.Unconfirmed || !demo.Guarded() {
		t.Fatalf("web: %+v", demo)
	}
	if demo.Repo != "app-manifests" || demo.Path != "./apps/web/pro" || demo.Source != "GitRepository/team-gitops/app-manifests" {
		t.Fatalf("web details: %+v", demo)
	}
	if demo.RepoURL != "https://bitbucket.org/example-org/app-manifests/src/0123456789abcdef0123456789abcdef01234567/apps/web/pro" {
		t.Fatalf("repo link: %q", demo.RepoURL)
	}
	// Cluster-scoped and core-group objects: their inventory ids have empty parts.
	if o := idx.Classify(objMeta("", "pro-web", fluxLabels("kustomize", "team-gitops", "pro-web"), nil), "", "Namespace"); o.Unconfirmed {
		t.Fatalf("namespace should be in the inventory: %+v", o)
	}
	if o := idx.Classify(objMeta("pro-web", "web", fluxLabels("kustomize", "team-gitops", "pro-web"), nil), "", "Service"); o.Unconfirmed {
		t.Fatalf("service should be in the inventory: %+v", o)
	}

	kom := idx.Classify(objMeta("platform-system", "platform-apps", fluxLabels("kustomize", "platform-system", "platform-apps"), nil), "apps", "Deployment")
	if kom.Category != OriginPlatform || kom.Name != "platform" || !kom.Guarded() {
		t.Fatalf("platform-system kustomization: %+v", kom)
	}
	traefik := idx.Classify(objMeta("platform-system", "traefik", fluxLabels("helm", "platform-system", "traefik"), map[string]string{"meta.helm.sh/release-name": "traefik"}), "apps", "Deployment")
	if traefik.Category != OriginPlatform || traefik.Unconfirmed || !traefik.Guarded() {
		t.Fatalf("platform-system helmrelease: %+v", traefik)
	}

	bayplan := idx.Classify(objMeta("bayplan", "bayplan", map[string]string{"app.kubernetes.io/managed-by": "Helm"},
		map[string]string{"meta.helm.sh/release-name": "bayplan", "meta.helm.sh/release-namespace": "bayplan"}), "apps", "Deployment")
	if bayplan.Category != OriginHelm || bayplan.Release != "bayplan/bayplan" || bayplan.Guarded() {
		t.Fatalf("bayplan: %+v", bayplan)
	}
	lite := idx.Classify(objMeta("apps", "web", map[string]string{"bayplan.io/gitops-source": "7"}, nil), "apps", "Deployment")
	if lite.Category != OriginBayplan || lite.GitOpsSource != "7" || lite.Guarded() {
		t.Fatalf("bayplan gitops: %+v", lite)
	}
	for _, name := range []string{"coredns", "nginx-app-1"} {
		if o := idx.Classify(objMeta("apps-pro", name, map[string]string{"app": name}, nil), "apps", "Deployment"); o.Category != OriginManual || o.Guarded() {
			t.Fatalf("%s: %+v", name, o)
		}
	}
}

// Labels can be copied by hand, the inventory cannot.
func TestClassifyUnconfirmed(t *testing.T) {
	idx := testIndex(t, teamLayout())
	copied := idx.Classify(objMeta("apps-pro", "nginx-app-1", fluxLabels("kustomize", "team-gitops", "pro-web"), nil), "apps", "Deployment")
	if copied.Category != OriginGitOps || !copied.Unconfirmed || copied.Guarded() {
		t.Fatalf("copied label: %+v", copied)
	}
	ghost := idx.Classify(objMeta("x", "y", fluxLabels("kustomize", "team-gitops", "does-not-exist"), nil), "apps", "Deployment")
	if !ghost.Unconfirmed {
		t.Fatalf("unknown kustomization: %+v", ghost)
	}
	noHR := idx.Classify(objMeta("x", "y", fluxLabels("helm", "platform-system", "gone"), nil), "apps", "Deployment")
	if !noHR.Unconfirmed {
		t.Fatalf("missing helmrelease: %+v", noHR)
	}
	// Without access to the Flux objects nothing can be confirmed: the label
	// is trusted so the guard fails safe.
	blind := NewOriginIndex(teamLayout(), nil, false, nil, false, nil)
	if o := blind.Classify(objMeta("apps-pro", "nginx-app-1", fluxLabels("kustomize", "team-gitops", "pro-web"), nil), "apps", "Deployment"); o.Unconfirmed || !o.Guarded() {
		t.Fatalf("blind index: %+v", o)
	}
}

func TestOriginConfigIsNotHardcoded(t *testing.T) {
	cfg := MergeOriginConfig([]string{"apps-gitops"}, []string{"infra-flux"}, "Apps GitOps", "", "")
	idx := NewOriginIndex(cfg, nil, false, nil, false, nil)
	if o := idx.Classify(objMeta("a", "b", fluxLabels("kustomize", "apps-gitops", "k"), nil), "apps", "Deployment"); o.Category != OriginGitOps || o.Name != "Apps GitOps" {
		t.Fatalf("own: %+v", o)
	}
	if o := idx.Classify(objMeta("a", "b", fluxLabels("kustomize", "infra-flux", "k"), nil), "apps", "Deployment"); o.Category != OriginPlatform || o.Name != "platform" {
		t.Fatalf("platform: %+v", o)
	}
	// A Flux namespace in neither list is plain flux, still guarded.
	if o := idx.Classify(objMeta("a", "b", fluxLabels("kustomize", "team-gitops", "k"), nil), "apps", "Deployment"); o.Category != OriginFlux || !o.Guarded() {
		t.Fatalf("other: %+v", o)
	}
	// An explicitly empty list stays empty; nil takes the default (also empty).
	if c := MergeOriginConfig([]string{}, nil, "", "", "bogus"); len(c.OwnNamespaces) != 0 || len(c.PlatformNamespaces) != 0 || c.Override != OverrideAdminsNotPlatform {
		t.Fatalf("merge: %+v", c)
	}
	if c := MergeOriginConfig(nil, []string{"infra-flux"}, "", "", ""); len(c.PlatformNamespaces) != 1 {
		t.Fatalf("merge keeps a configured list: %+v", c)
	}
}

func TestInherit(t *testing.T) {
	deploy := &Origin{Category: OriginGitOps, Owner: &GitOpsOwner{Kind: "Kustomization", Namespace: "team-gitops", Name: "pro-web"}}
	// The pod of web has no labels of its own.
	got := Inherit(&Origin{Category: OriginManual}, deploy, "Deployment", "web")
	if got.Category != OriginGitOps || got.Via != "Deployment/web" || got.Guarded() {
		t.Fatalf("pod: %+v", got)
	}
	if deploy.Via != "" {
		t.Fatal("Inherit must not modify the owner's origin")
	}
	// A chart copies managed-by: Helm into the pod template; the Deployment's
	// HelmRelease is still the better answer.
	platform := &Origin{Category: OriginPlatform}
	if got := Inherit(&Origin{Category: OriginHelm}, platform, "Deployment", "traefik"); got.Category != OriginPlatform || got.Via == "" {
		t.Fatalf("helm-labeled pod: %+v", got)
	}
	// Own Flux labels win (a bare Pod in Git).
	own := &Origin{Category: OriginFlux}
	if got := Inherit(own, deploy, "Deployment", "x"); got != own {
		t.Fatalf("own flux: %+v", got)
	}
	// An owner with no origin adds nothing.
	if got := Inherit(&Origin{Category: OriginHelm}, &Origin{Category: OriginManual}, "Deployment", "x"); got.Category != OriginHelm || got.Via != "" {
		t.Fatalf("manual owner: %+v", got)
	}
}

// pod -> ReplicaSet -> Deployment and Job -> CronJob through the listers.
func TestTopController(t *testing.T) {
	ctrl := true
	ref := func(kind, name string) []metav1.OwnerReference {
		return []metav1.OwnerReference{{Kind: kind, Name: name, Controller: &ctrl}}
	}
	conn := newTestConn(t,
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "pro-web", Name: "web", Labels: fluxLabels("kustomize", "team-gitops", "pro-web")}},
		&appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Namespace: "pro-web", Name: "web-7d9f", OwnerReferences: ref("Deployment", "web")}},
		&batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "nightly", Labels: map[string]string{"app.kubernetes.io/managed-by": "Helm"}}},
		&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "nightly-123", OwnerReferences: ref("CronJob", "nightly")}},
	)
	idx := testIndex(t, teamLayout())
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "pro-web", Name: "web-7d9f-abcde", OwnerReferences: ref("ReplicaSet", "web-7d9f")}}
	if o := conn.originOf(idx, pod, "", "Pod"); o.Category != OriginGitOps || o.Via != "Deployment/web" || o.Guarded() {
		t.Fatalf("pod: %+v", o)
	}
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "nightly-123", OwnerReferences: ref("CronJob", "nightly")}}
	if o := conn.originOf(idx, job, "batch", "Job"); o.Category != OriginHelm || o.Via != "CronJob/nightly" {
		t.Fatalf("job: %+v", o)
	}
	orphan := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "x", Name: "p", OwnerReferences: ref("ReplicaSet", "gone")}}
	if o := conn.originOf(idx, orphan, "", "Pod"); o.Category != OriginManual {
		t.Fatalf("orphan: %+v", o)
	}
}

// newTestConn is a clusterConn whose listers read from in-memory indexers.
func newTestConn(t *testing.T, objs ...any) *clusterConn {
	t.Helper()
	newIdx := func() cache.Indexer {
		return cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	}
	deps, rss, sts, dss, jobs, cjs := newIdx(), newIdx(), newIdx(), newIdx(), newIdx(), newIdx()
	for _, o := range objs {
		var target cache.Indexer
		switch o.(type) {
		case *appsv1.Deployment:
			target = deps
		case *appsv1.ReplicaSet:
			target = rss
		case *appsv1.StatefulSet:
			target = sts
		case *appsv1.DaemonSet:
			target = dss
		case *batchv1.Job:
			target = jobs
		case *batchv1.CronJob:
			target = cjs
		default:
			t.Fatalf("unsupported %T", o)
		}
		if err := target.Add(o); err != nil {
			t.Fatal(err)
		}
	}
	return &clusterConn{
		deploymentLister:  appsv1listers.NewDeploymentLister(deps),
		replicaSetLister:  appsv1listers.NewReplicaSetLister(rss),
		statefulSetLister: appsv1listers.NewStatefulSetLister(sts),
		daemonSetLister:   appsv1listers.NewDaemonSetLister(dss),
		opt:               &optionalListers{jobs: batchv1listers.NewJobLister(jobs), cronJobs: batchv1listers.NewCronJobLister(cjs)},
	}
}

func TestBrowseURL(t *testing.T) {
	rev := "main@sha1:abc123"
	cases := map[string]string{
		"https://github.com/org/repo.git":             "https://github.com/org/repo/tree/abc123/apps/x",
		"git@github.com:org/repo.git":                 "https://github.com/org/repo/tree/abc123/apps/x",
		"https://user:tok@gitlab.example.com/g/r.git": "https://gitlab.example.com/g/r/-/tree/abc123/apps/x",
		"ssh://git@bitbucket.org/ws/r.git":            "https://bitbucket.org/ws/r/src/abc123/apps/x",
		"https://git.internal/r.git":                  "",
		"":                                            "",
	}
	for in, want := range cases {
		if got := browseURL(in, rev, "./apps/x"); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
	if got := repoName("ssh://git@bitbucket.org/example-org/app-manifests.git"); got != "app-manifests" {
		t.Errorf("repoName: %q", got)
	}
}

// Same ids as Flux's inventory (cli-utils ObjMetadata.String()).
func TestInventoryID(t *testing.T) {
	cases := map[string][4]string{
		"pro-web_web_apps_Deployment": {"pro-web", "web", "apps", "Deployment"},
		"_pro-web__Namespace":         {"", "pro-web", "", "Namespace"},
		"_system__metrics-server_rbac.authorization.k8s.io_ClusterRole":           {"", "system:metrics-server", "rbac.authorization.k8s.io", "ClusterRole"},
		"kube-system_system__controller__x_rbac.authorization.k8s.io_RoleBinding": {"kube-system", "system:controller:x", "rbac.authorization.k8s.io", "RoleBinding"},
	}
	for want, in := range cases {
		if got := InventoryID(in[0], in[1], in[2], in[3]); got != want {
			t.Errorf("%v: got %q, want %q", in, got, want)
		}
	}
	// An object with ':' in its name listed by its Kustomization is confirmed.
	ks := mustUnstructured(t, `
metadata: {name: platform, namespace: team-gitops}
status: {inventory: {entries: [{id: _system__metrics-server_rbac.authorization.k8s.io_ClusterRole}]}}`)
	idx := NewOriginIndex(teamLayout(), []*unstructured.Unstructured{ks}, true, nil, true, nil)
	o := idx.Classify(objMeta("", "system:metrics-server", fluxLabels("kustomize", "team-gitops", "platform"), nil), "rbac.authorization.k8s.io", "ClusterRole")
	if o.Unconfirmed || !o.Guarded() {
		t.Fatalf("colon name: %+v", o)
	}
}

func TestOverridePolicyLocks(t *testing.T) {
	own := fluxLabels("kustomize", "team-gitops", "k")
	platform := fluxLabels("kustomize", "platform-system", "k")
	other := fluxLabels("kustomize", "elsewhere", "k")
	cases := []struct {
		override                  string
		wantOwn, wantPlat, wantOt bool
	}{
		{"", false, true, false}, // default: the platform only
		{OverrideAdminsNotPlatform, false, true, false},
		{OverrideAdmins, false, false, false},
		{OverrideNobody, true, true, true},
	}
	for _, c := range cases {
		idx := NewOriginIndex(MergeOriginConfig(teamLayout().OwnNamespaces, teamLayout().PlatformNamespaces, "", "", c.override), nil, false, nil, false, nil)
		for _, x := range []struct {
			labels map[string]string
			want   bool
		}{{own, c.wantOwn}, {platform, c.wantPlat}, {other, c.wantOt}} {
			if o := idx.Classify(objMeta("a", "b", x.labels, nil), "apps", "Deployment"); o.Locked != x.want {
				t.Errorf("override=%q %v: locked=%v, want %v", c.override, x.labels, o.Locked, x.want)
			}
		}
		// Inherited origins carry the lock of their owner.
		top := idx.Classify(objMeta("a", "b", platform, nil), "apps", "Deployment")
		if got := Inherit(&Origin{Category: OriginManual}, top, "Deployment", "b"); got.Locked != c.wantPlat {
			t.Errorf("override=%q inherited locked=%v", c.override, got.Locked)
		}
	}
	// Non-Flux origins are never locked.
	idx := NewOriginIndex(MergeOriginConfig(teamLayout().OwnNamespaces, teamLayout().PlatformNamespaces, "", "", OverrideNobody), nil, false, nil, false, nil)
	if o := idx.Classify(objMeta("a", "b", map[string]string{"app.kubernetes.io/managed-by": "Helm"}, nil), "apps", "Deployment"); o.Locked {
		t.Fatalf("helm: %+v", o)
	}
}
