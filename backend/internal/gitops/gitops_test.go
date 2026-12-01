package gitops

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bayplan/bayplan/internal/k8s"
	"golang.org/x/crypto/ssh"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

const cmYAML = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: %s\ndata:\n  k: v\n"

func TestLoadManifestsIgnoresNonManifestsAndHiddenDirs(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "deploy", "b.yaml"), "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: b\n")
	writeFile(t, filepath.Join(root, "deploy", "a.yml"), "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: a\n")
	writeFile(t, filepath.Join(root, "deploy", "values.yaml"), "replicaCount: 2\nimage:\n  tag: 1.0\n")
	writeFile(t, filepath.Join(root, "deploy", ".hidden.yaml"), "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: hidden\n")
	writeFile(t, filepath.Join(root, "deploy", ".git", "x.yaml"), "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: git\n")
	writeFile(t, filepath.Join(root, "deploy", "README.md"), "# nothing")

	objs, invalid, err := loadManifests(root, "deploy")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, o := range objs {
		names = append(names, o.GetName())
	}
	if len(names) != 2 || names[0] != "a" || names[1] != "b" {
		t.Fatalf("expected [a b] (order by name, without values or hidden files), got %v", names)
	}
	if len(invalid) != 0 {
		t.Fatalf("values.yaml is not a broken manifest, got %v", invalid)
	}
}

// A file that looks like a manifest but does not parse must be reported, not
// silently dropped: with prune, dropping it would delete its objects.
func TestLoadManifestsReportsBrokenManifests(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "d", "ok.yaml"), "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: ok\n")
	writeFile(t, filepath.Join(root, "d", "syntax.yaml"), "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: [broken\n")
	writeFile(t, filepath.Join(root, "d", "noname.yaml"), "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  labels: {a: b}\n")
	writeFile(t, filepath.Join(root, "d", "sub", "mixed.yaml"), "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: m\n---\nkind: Secret\n")
	writeFile(t, filepath.Join(root, "d", "kustomization.yaml"), "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources: [ok.yaml]\n")
	writeFile(t, filepath.Join(root, "d", "list.yaml"), "- a\n- b\n")
	writeFile(t, filepath.Join(root, "d", "empty.yaml"), "---\n")

	objs, invalid, err := loadManifests(root, "d")
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != 1 || objs[0].GetName() != "ok" {
		t.Fatalf("expected only [ok] applied, got %d objects", len(objs))
	}
	var paths []string
	for _, f := range invalid {
		paths = append(paths, f.Path)
	}
	want := "noname.yaml,sub/mixed.yaml,syntax.yaml"
	if got := strings.Join(paths, ","); got != want {
		t.Fatalf("invalid files: want %s, got %s", want, got)
	}
}

func TestInvalidFilesError(t *testing.T) {
	var files []InvalidFile
	for i := 0; i < 7; i++ {
		files = append(files, InvalidFile{Path: "f" + string(rune('a'+i)) + ".yaml", Error: "bad"})
	}
	msg := invalidFilesError(files, true).Error()
	if !strings.Contains(msg, "7 YAML file(s)") || !strings.Contains(msg, "and 2 more") || strings.Contains(msg, "ff.yaml") || !strings.Contains(msg, "prune skipped") {
		t.Fatalf("unexpected message: %s", msg)
	}
	if strings.Contains(invalidFilesError(files[:1], false).Error(), "prune") {
		t.Fatal("without prune the message must not mention it")
	}
}

func TestLoadManifestsRejectsEscape(t *testing.T) {
	root := t.TempDir()
	if _, _, err := loadManifests(root, "../etc"); err == nil {
		t.Fatal("expected an error for escaping the repository")
	}
}

func TestLabelObjectsAndPruneCandidates(t *testing.T) {
	objs, err := k8s.ParseManifests("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: a\n  labels:\n    app: x\n---\napiVersion: v1\nkind: Service\nmetadata:\n  name: s\n  namespace: web\n")
	if err != nil {
		t.Fatal(err)
	}
	labelObjects(objs, 7)
	if objs[0].GetLabels()[SourceLabel] != "7" || objs[0].GetLabels()["app"] != "x" {
		t.Fatalf("label set wrong: %v", objs[0].GetLabels())
	}

}

// tracked builds a live object as the source left it: label + the tracking
// annotation with its own identity, plus extra annotations.
func tracked(src int64, key, group, kind, ns, name string, extra map[string]string) k8s.ObjectRef {
	ann := map[string]string{TrackingAnnotation: trackingID(src, group, kind, ns, name)}
	for k, v := range extra {
		ann[k] = v
	}
	return k8s.ObjectRef{KindKey: key, Group: group, Kind: kind, Namespace: ns, Name: name, Annotations: ann}
}

func TestPruneCandidates(t *testing.T) {
	const src = 7
	copied := tracked(src, "configmaps", "", "ConfigMap", "default", "cfg", nil)
	copied.Namespace = "other" // kubectl get -o yaml | change namespace | apply: label and annotation copied
	renamed := tracked(src, "configmaps", "", "ConfigMap", "default", "cfg", nil)
	renamed.Name = "cfg-copy"
	otherSource := tracked(8, "configmaps", "", "ConfigMap", "default", "x", nil)
	legacy := k8s.ObjectRef{KindKey: "configmaps", Kind: "ConfigMap", Namespace: "default", Name: "legacy"} // applied before tracking
	existing := []k8s.ObjectRef{
		tracked(src, "configmaps", "", "ConfigMap", "default", "cfg", nil),    // still in the repo
		tracked(src, "services", "", "Service", "web", "s", nil),              // still in the repo
		tracked(src, "deployments", "apps", "Deployment", "web", "gone", nil), // removed from the repo
		tracked(src, "configmaps", "", "ConfigMap", "web", "keep", map[string]string{PruneAnnotation: "disabled"}),
		tracked(src, "namespaces", "", "Namespace", "", "web", nil), // protected
		tracked(src, "persistentvolumeclaims", "", "PersistentVolumeClaim", "web", "data", nil),
		tracked(src, "persistentvolumeclaims", "", "PersistentVolumeClaim", "web", "scratch", map[string]string{PruneAnnotation: "enabled"}),
		copied, renamed, otherSource, legacy,
	}
	applied := []k8s.ApplyResult{
		{Kind: "ConfigMap", APIVersion: "v1", Namespace: "default", Name: "cfg"},
		{Kind: "Service", APIVersion: "v1", Namespace: "web", Name: "s"},
	}
	// The inventory: what this source applied, server-side. The copies, the
	// other source's object and the legacy one are not in it; "forged" is,
	// but its annotation does not match (someone edited it).
	inventory := map[InventoryKey]bool{}
	for _, e := range existing {
		if e.Name == "cfg-copy" || e.Namespace == "other" || e.Name == "x" || e.Name == "legacy" {
			continue
		}
		inventory[inventoryKeyOfRef(e)] = true
	}
	forged := tracked(src, "configmaps", "", "ConfigMap", "web", "forged", nil)
	forged.Annotations[TrackingAnnotation] = "7:/ConfigMap:web/something-else"
	existing = append(existing, forged)
	inventory[inventoryKeyOfRef(forged)] = true

	toDelete, skipped := PruneCandidates(existing, applied, src, inventory)
	var del []string
	for _, r := range toDelete {
		del = append(del, r.Kind+"/"+r.Name)
	}
	if strings.Join(del, ",") != "Deployment/gone,PersistentVolumeClaim/scratch" {
		t.Fatalf("toDelete: %v", del)
	}
	reasons := map[string]string{}
	for _, sk := range skipped {
		reasons[sk.Ref.Namespace+"/"+sk.Ref.Name] = sk.Reason
	}
	want := map[string]string{
		"web/keep": "disabled", "/web": "protected", "web/data": "protected", "web/forged": "untracked",
		"other/cfg": "notInventoried", "default/cfg-copy": "notInventoried", "default/x": "notInventoried", "default/legacy": "notInventoried",
	}
	if len(reasons) != len(want) {
		t.Fatalf("skipped: %v", reasons)
	}
	for k, v := range want {
		if reasons[k] != v {
			t.Fatalf("%s: want %s, got %q (all: %v)", k, v, reasons[k], reasons)
		}
	}
}

// After a prune the inventory forgets what was deleted and what disappeared
// from the cluster without being applied now; it keeps what is live.
func TestStaleInventory(t *testing.T) {
	k := func(kind, ns, name string) InventoryKey { return InventoryKey{"", kind, ns, name} }
	inv := map[InventoryKey]bool{
		k("ConfigMap", "a", "live"): true, k("ConfigMap", "a", "pruned"): true,
		k("ConfigMap", "a", "gone-by-hand"): true, k("ConfigMap", "a", "applied"): true,
	}
	existing := []k8s.ObjectRef{
		{Kind: "ConfigMap", Namespace: "a", Name: "live"},
		{Kind: "ConfigMap", Namespace: "a", Name: "pruned"},
	}
	applied := []k8s.ApplyResult{{Kind: "ConfigMap", APIVersion: "v1", Namespace: "a", Name: "applied"}}
	pruned := []k8s.ObjectRef{{Kind: "ConfigMap", Namespace: "a", Name: "pruned"}}
	var got []string
	for _, s := range StaleInventory(inv, existing, applied, pruned) {
		got = append(got, s.Name)
	}
	if strings.Join(got, ",") != "gone-by-hand,pruned" {
		t.Fatalf("stale: %v", got)
	}
}

func TestBuildKustomize(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "k", "kustomization.yaml"), "namespace: apps\nresources:\n- cm.yaml\ncommonLabels:\n  team: core\n")
	writeFile(t, filepath.Join(root, "k", "cm.yaml"), "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cfg\ndata:\n  k: v\n")
	objs, err := buildKustomize(root, "k")
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != 1 || objs[0].GetNamespace() != "apps" || objs[0].GetLabels()["team"] != "core" {
		t.Fatalf("kustomize did not apply namespace/labels: %+v", objs)
	}
	// A reference outside the root directory is rejected (LoadRestrictionsRootOnly).
	writeFile(t, filepath.Join(root, "outside.yaml"), "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: out\n")
	writeFile(t, filepath.Join(root, "k2", "kustomization.yaml"), "resources:\n- ../outside.yaml\n")
	if _, err := buildKustomize(root, "k2"); err == nil {
		t.Fatal("expected an error for a resource outside the kustomize root")
	}
}

func TestSSHAuthRequiresKeyAndKnownHosts(t *testing.T) {
	dir := t.TempDir()
	if _, err := sshAuth("git", "not a key", "github.com ssh-ed25519 AAAA", dir); err == nil {
		t.Fatal("expected an error with an invalid key")
	}
	key := genTestKey(t)
	if _, err := sshAuth("git", key, "", dir); err == nil || !strings.Contains(err.Error(), "known_hosts") {
		t.Fatalf("without known_hosts it must fail: %v", err)
	}
	if _, err := sshAuth("git", key, "github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl", dir); err != nil {
		t.Fatalf("with a valid known_hosts it must build: %v", err)
	}
}

func genTestKey(t *testing.T) string {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(block))
}

func TestRejectLinkLocal(t *testing.T) {
	for _, bad := range []string{"http://169.254.169.254/latest", "https://[fe80::1]/repo.git", "git@169.254.169.254:org/repo.git", "ssh://git@169.254.1.1:22/x"} {
		if err := RejectLinkLocal(bad); err == nil {
			t.Errorf("%q should be rejected", bad)
		}
	}
	for _, ok := range []string{"https://github.com/org/repo.git", "git@github.com:org/repo.git", "http://10.0.0.5/repo.git"} {
		if err := RejectLinkLocal(ok); err != nil {
			t.Errorf("%q should not be rejected: %v", ok, err)
		}
	}
}

func TestBuildKustomizeRejectsRemoteResources(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "k", "kustomization.yaml"), "resources:\n- https://github.com/org/repo//base?ref=v1\n")
	if _, err := buildKustomize(root, "k"); err == nil || !strings.Contains(err.Error(), "remote") {
		t.Fatalf("expected rejection of a remote resource, got %v", err)
	}
	writeFile(t, filepath.Join(root, "k2", "kustomization.yaml"), "resources:\n- github.com/org/repo/base\n")
	if _, err := buildKustomize(root, "k2"); err == nil || !strings.Contains(err.Error(), "remote") {
		t.Fatalf("expected rejection of a nonexistent path (git), got %v", err)
	}
	// Nested local base: valid.
	writeFile(t, filepath.Join(root, "k3", "base", "kustomization.yaml"), "resources:\n- cm.yaml\n")
	writeFile(t, filepath.Join(root, "k3", "base", "cm.yaml"), "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cfg\n")
	writeFile(t, filepath.Join(root, "k3", "kustomization.yaml"), "resources:\n- base\nnamePrefix: dev-\n")
	objs, err := buildKustomize(root, "k3")
	if err != nil || len(objs) != 1 || objs[0].GetName() != "dev-cfg" {
		t.Fatalf("local base: %v %+v", err, objs)
	}
}

func TestFindRemoteRefAnywhere(t *testing.T) {
	root := t.TempDir()
	// Remote reference outside resources: helmCharts.repo.
	writeFile(t, filepath.Join(root, "h", "kustomization.yaml"), "helmCharts:\n- name: nginx\n  repo: https://charts.bitnami.com/bitnami\n")
	if _, err := buildKustomize(root, "h"); err == nil || !strings.Contains(err.Error(), "remote references") {
		t.Fatalf("helmCharts.repo should be rejected: %v", err)
	}
	// Scheme-less shortcut that kustomize treats as git.
	writeFile(t, filepath.Join(root, "g", "kustomization.yaml"), "resources:\n- github.com/org/repo/base\n")
	if _, err := buildKustomize(root, "g"); err == nil {
		t.Fatal("github.com/… should be rejected")
	}
	for _, ok := range []string{"base", "../base", "cm.yaml", "v1.2.3", "app.kubernetes.io/name"} {
		if looksRemote(ok) {
			t.Errorf("%q is not remote", ok)
		}
	}
}

func TestLoadManifestsIgnoresSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret.yaml")
	writeFile(t, outside, "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: leaked\n")
	writeFile(t, filepath.Join(root, "d", "ok.yaml"), "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: ok\n")
	if err := os.Symlink(outside, filepath.Join(root, "d", "link.yaml")); err != nil {
		t.Skip("no symlinks")
	}
	if err := os.Symlink(filepath.Dir(outside), filepath.Join(root, "d", "linkdir")); err != nil {
		t.Skip("no symlinks")
	}
	objs, _, err := loadManifests(root, "d")
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != 1 || objs[0].GetName() != "ok" {
		t.Fatalf("a symlink must not be read: %+v", objs)
	}
	// A path that is a symlink pointing outside the clone is rejected.
	if err := os.Symlink(filepath.Dir(outside), filepath.Join(root, "escape")); err == nil {
		if _, _, err := loadManifests(root, "escape"); err == nil {
			t.Fatal("expected rejection of a path linked outside the repo")
		}
	}
}

func TestBuildKustomizeRejectsSymlinks(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "k", "kustomization.yaml"), "configMapGenerator:\n- name: c\n  files:\n  - env.txt\n")
	if err := os.Symlink("/etc/hostname", filepath.Join(root, "k", "env.txt")); err != nil {
		t.Skip("no symlinks")
	}
	if _, err := buildKustomize(root, "k"); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("expected rejection for a symlink, got %v", err)
	}
}

// A sync requested while another is running (a webhook during the scheduled
// sync) must not be lost: the running one repeats once at the end, and several
// requests in the meantime collapse into that single extra run.
func TestSyncRepeatsWhenRequestedWhileRunning(t *testing.T) {
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	var triggers []string
	r := &Reconciler{running: map[int64]bool{}, pending: map[int64]bool{}}
	r.syncFn = func(_ context.Context, _ int64, trigger string) (SyncResult, error) {
		triggers = append(triggers, trigger)
		started <- struct{}{}
		<-release
		return SyncResult{Commit: trigger}, nil
	}
	done := make(chan SyncResult)
	go func() {
		res, _ := r.Sync(context.Background(), 1, "schedule")
		done <- res
	}()
	<-started
	for i := 0; i < 2; i++ {
		if res, _ := r.Sync(context.Background(), 1, "webhook"); !res.Skipped {
			t.Fatal("a concurrent sync must return Skipped")
		}
	}
	release <- struct{}{}
	<-started
	release <- struct{}{}
	select {
	case res := <-done:
		if res.Commit != "pending" {
			t.Fatalf("the caller must get the last run's result, got %q", res.Commit)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("sync did not finish")
	}
	if strings.Join(triggers, ",") != "schedule,pending" {
		t.Fatalf("expected exactly one repeat, got %v", triggers)
	}
	if r.running[1] || r.pending[1] {
		t.Fatal("state not cleaned up")
	}
}

// The stored credential is only reused against the same host: otherwise an
// editor could point the source at their own server and receive it.
func TestSameRepoHost(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"https://git.example/o/r.git", "https://git.example/o/other.git", true},
		{"https://git.example/o/r.git", "https://GIT.example/o/r.git", true},
		{"https://git.example/o/r.git", "http://git.example/o/r.git", false},
		{"https://git.example/o/r.git", "https://evil.example/o/r.git", false},
		{"https://git.example/o/r.git", "https://git.example:8443/o/r.git", false},
		{"https://git.example/o/r.git", "https://git.example@evil.example/o/r.git", false},
		{"git@git.example:o/r.git", "ssh://git@git.example/o/r.git", true},
		{"git@git.example:o/r.git", "git@evil.example:o/r.git", false},
		{"git@git.example:o/r.git", "ssh://git@git.example:2222/o/r.git", false},
		{"not a url", "not a url", false},
	}
	for _, c := range cases {
		if got := sameRepoHost(c.a, c.b); got != c.want {
			t.Errorf("sameRepoHost(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

// The stored credential is only reused for the very same repository: a token
// usually reaches other repos of the same host that the editor cannot read.
func TestSameRepo(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"https://git.example/o/r.git", "https://git.example/o/r", true},
		{"https://git.example/o/r.git", "https://GIT.example/o/r.git/", true},
		{"git@git.example:o/r.git", "ssh://git@git.example/o/r", true},
		{"https://git.example/o/r.git", "https://git.example/o/secret.git", false},
		{"https://git.example/o/r.git", "https://git.example/O/R.git", false},
		{"https://git.example/o/r.git", "https://evil.example/o/r.git", false},
		{"git@git.example:o/r.git", "git@git.example:o/other.git", false},
	}
	for _, c := range cases {
		if got := sameRepo(c.a, c.b); got != c.want {
			t.Errorf("sameRepo(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

func TestReservedMetadataIn(t *testing.T) {
	plain, _ := k8s.ParseManifests("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: a\n  labels: {app: x}\n")
	if got := ReservedMetadataIn(plain); got != "" {
		t.Fatalf("plain object flagged: %s", got)
	}
	label, _ := k8s.ParseManifests("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: b\n  labels: {bayplan.io/gitops-source: \"7\"}\n")
	ann, _ := k8s.ParseManifests("apiVersion: v1\nkind: Secret\nmetadata:\n  name: c\n  annotations: {bayplan.io/gitops-tracking: \"7:/Secret:default/c\"}\n")
	if ReservedMetadataIn(label) != "ConfigMap/b" || ReservedMetadataIn(ann) != "Secret/c" {
		t.Fatal("reserved GitOps metadata not detected")
	}
	// A non-string value elsewhere in the map makes GetLabels/GetAnnotations
	// return nil: the reserved key must still be found.
	mixed, _ := k8s.ParseManifests("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: d\n  labels: {bayplan.io/gitops-source: \"7\", other: 1}\n")
	mixedAnn, _ := k8s.ParseManifests("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: e\n  annotations: {bayplan.io/gitops-tracking: 7, x: true}\n")
	if ReservedMetadataIn(mixed) != "ConfigMap/d" || ReservedMetadataIn(mixedAnn) != "ConfigMap/e" {
		t.Fatal("reserved key hidden by a malformed sibling value")
	}
}

func TestFluxManagedErrorNamesObjectsAndOwners(t *testing.T) {
	err := fluxManagedError([]k8s.FluxManagedObject{
		{Object: "Deployment/podinfo", Namespace: "pro", Origin: k8s.Origin{Category: k8s.OriginGitOps, Owner: &k8s.GitOpsOwner{Kind: "Kustomization", Namespace: "team-gitops", Name: "pro"}}},
		{Object: "Namespace/pro"},
	})
	msg := err.Error()
	for _, want := range []string{"nothing applied", "pro/Deployment/podinfo (Kustomization team-gitops/pro)", "Namespace/pro"} {
		if !strings.Contains(msg, want) {
			t.Errorf("%q should contain %q", msg, want)
		}
	}
}

func TestWebhookRefs(t *testing.T) {
	cases := []struct {
		body  string
		want  string
		known bool
	}{
		{`{"ref":"refs/heads/main","after":"abc"}`, "refs/heads/main", true},                                                // GitHub / Gitea
		{`{"object_kind":"push","ref":"refs/heads/release/1.2"}`, "refs/heads/release/1.2", true},                           // GitLab
		{`{"ref":"refs/tags/v1.0.0"}`, "refs/tags/v1.0.0", true},                                                            // a tag
		{`{"push":{"changes":[{"new":{"type":"branch","name":"prod"}},{"new":null}]}}`, "refs/heads/prod", true},            // Bitbucket
		{`{"push":{"changes":[{"new":{"type":"tag","name":"v1"}},{"new":{"type":"x","name":"y"}}]}}`, "refs/tags/v1", true}, // Bitbucket tag
		{`{"zen":"Keep it logically awesome.","hook_id":1}`, "", false},                                                     // GitHub ping
		{`not json`, "", false},
	}
	for _, c := range cases {
		got, known := WebhookRefs([]byte(c.body))
		if known != c.known || strings.Join(got, ",") != c.want {
			t.Errorf("%s: got %v known=%v, want %q known=%v", c.body, got, known, c.want, c.known)
		}
	}
}

func TestValidateRef(t *testing.T) {
	ok := [][2]string{{RefBranch, "main"}, {RefBranch, "release/1.2"}, {RefTag, "v1.2.0"}, {RefCommit, strings.Repeat("a", 40)}, {RefCommit, strings.Repeat("0", 64)}}
	bad := [][2]string{{RefBranch, "a..b"}, {RefBranch, "with space"}, {RefTag, "v1~"}, {RefCommit, "abc1234"}, {RefCommit, strings.Repeat("A", 40)}, {"sha", "main"}}
	for _, c := range ok {
		if msg := ValidateRef(c[0], c[1]); msg != "" {
			t.Errorf("%v: %s", c, msg)
		}
	}
	for _, c := range bad {
		if ValidateRef(c[0], c[1]) == "" {
			t.Errorf("%v: want invalid", c)
		}
	}
	if FullRef(RefTag, "v1") != "refs/tags/v1" || FullRef(RefBranch, "main") != "refs/heads/main" || FullRef(RefCommit, "abc") != "" {
		t.Error("FullRef")
	}
}

func TestDriftedObjects(t *testing.T) {
	in := []k8s.ApplyResult{
		{Kind: "ConfigMap", Name: "same", Operation: "configured"},
		{Kind: "ConfigMap", Name: "edited", Operation: "configured", Changes: []string{"data.v"}},
		{Kind: "Secret", Name: "missing", Operation: "created"},
		{Kind: "Widget", Name: "w", Operation: k8s.OperationPendingCRD},
	}
	got := DriftedObjects(in)
	var names []string
	for _, g := range got {
		names = append(names, g.Name)
	}
	if strings.Join(names, ",") != "edited,missing,w" {
		t.Errorf("drifted = %v", names)
	}
}

func TestSortForDelete(t *testing.T) {
	in := []k8s.ObjectRef{{Kind: "Namespace", Name: "app"}, {Kind: "Deployment", Name: "web"}, {Kind: "ServiceAccount", Name: "sa"}, {Kind: "Widget", Name: "w"}, {Kind: "CustomResourceDefinition", Name: "widgets"}}
	var got []string
	for _, r := range SortForDelete(in) {
		got = append(got, r.Kind)
	}
	if strings.Join(got, ",") != "Widget,Deployment,CustomResourceDefinition,ServiceAccount,Namespace" {
		t.Errorf("order = %v", got)
	}
}
