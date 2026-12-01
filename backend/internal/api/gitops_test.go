package api

import (
	"testing"

	"github.com/bayplan/bayplan/internal/gitops"
)

const testKey = "-----BEGIN OPENSSH PRIVATE KEY-----\nx\n-----END OPENSSH PRIVATE KEY-----"

func TestSourceSpecNormalize(t *testing.T) {
	cases := []struct {
		name     string
		spec     sourceSpec
		creating bool
		wantErr  bool
	}{
		{"https defaults", sourceSpec{Name: "app", RepoURL: "https://git.example/r.git"}, true, false},
		{"bad name on create", sourceSpec{Name: "App", RepoURL: "https://git.example/r.git"}, true, true},
		{"name ignored on update", sourceSpec{Name: "App", RepoURL: "https://git.example/r.git"}, false, false},
		{"credentials in url", sourceSpec{Name: "app", RepoURL: "https://u:t@git.example/r.git"}, true, true},
		{"link-local", sourceSpec{Name: "app", RepoURL: "http://169.254.169.254/r.git"}, true, true},
		{"path escape", sourceSpec{Name: "app", RepoURL: "https://git.example/r.git", Path: "a/../b"}, true, true},
		{"interval too short", sourceSpec{Name: "app", RepoURL: "https://git.example/r.git", IntervalSeconds: 10}, true, true},
		{"ssh create needs key", sourceSpec{Name: "app", RepoURL: "git@git.example:o/r.git", AuthType: "ssh", SSHKnownHosts: "h k"}, true, true},
		{"ssh create needs known_hosts", sourceSpec{Name: "app", RepoURL: "git@git.example:o/r.git", AuthType: "ssh", Token: testKey}, true, true},
		{"ssh create ok", sourceSpec{Name: "app", RepoURL: "git@git.example:o/r.git", AuthType: "ssh", Token: testKey, SSHKnownHosts: "h k"}, true, false},
		{"ssh update keeps stored key", sourceSpec{RepoURL: "git@git.example:o/r.git", AuthType: "ssh"}, false, false},
		{"ssh update with a non-key", sourceSpec{RepoURL: "git@git.example:o/r.git", AuthType: "ssh", Token: "abc"}, false, true},
		{"ssh cannot clear key", sourceSpec{RepoURL: "git@git.example:o/r.git", AuthType: "ssh", ClearToken: true}, false, true},
		{"bad auth type", sourceSpec{Name: "app", RepoURL: "https://git.example/r.git", AuthType: "ftp"}, true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			msg := c.spec.normalize(c.creating)
			if (msg != "") != c.wantErr {
				t.Fatalf("wantErr=%v, got %q", c.wantErr, msg)
			}
		})
	}
	s := sourceSpec{Name: "app", RepoURL: " https://git.example/r.git ", Path: "/deploy/"}
	if msg := s.normalize(true); msg != "" || s.Branch != "main" || s.Path != "deploy" || s.IntervalSeconds != 300 || s.AuthType != gitops.AuthHTTPS || s.RepoURL != "https://git.example/r.git" {
		t.Fatalf("defaults not applied: %+v (%q)", s, msg)
	}
}

func TestSourceChangesNeverIncludesSecrets(t *testing.T) {
	before := gitops.Source{RepoURL: "https://a/r.git", Branch: "main", Path: ".", IntervalSeconds: 300, AuthType: "https", HasToken: true}
	after := before
	after.Branch = "prod"
	after.IntervalSeconds = 60
	got := sourceChanges(before, after, true, false)
	if len(got) != 3 || got["credential"] != "changed" {
		t.Fatalf("unexpected changes: %v", got)
	}
	if b, ok := got["branch"].(map[string]any); !ok || b["from"] != "main" || b["to"] != "prod" {
		t.Fatalf("branch change not recorded: %v", got["branch"])
	}
	if len(sourceChanges(before, before, false, false)) != 0 {
		t.Fatal("no change must produce an empty diff")
	}
}
