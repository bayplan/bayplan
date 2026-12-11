package api

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bayplan/bayplan/internal/gitops"
	"github.com/bayplan/bayplan/internal/registries"
	"github.com/bayplan/bayplan/internal/settings"
)

// fakeClock advances step on every call, so the measured latency is exact.
func fakeClock(step time.Duration) func() time.Time {
	t := time.Unix(0, 0)
	return func() time.Time { t = t.Add(step); return t }
}

func TestRunConnTest(t *testing.T) {
	ok := runConnTest(context.Background(), time.Second, fakeClock(40*time.Millisecond), func(context.Context) (string, map[string]any, error) {
		return "connected as x", map[string]any{"identity": "x"}, nil
	})
	if !ok.OK || ok.LatencyMs != 40 || ok.Message != "connected as x" || ok.Error != "" {
		t.Errorf("success: %+v", ok)
	}
	fail := runConnTest(context.Background(), time.Second, fakeClock(time.Millisecond), func(context.Context) (string, map[string]any, error) {
		return "ignored", map[string]any{"a": 1}, errors.New("auth failed")
	})
	if fail.OK || fail.Error != "auth failed" || fail.Message != "" || fail.Detail != nil {
		t.Errorf("failure must carry only the error: %+v", fail)
	}
	slow := runConnTest(context.Background(), 10*time.Millisecond, time.Now, func(ctx context.Context) (string, map[string]any, error) {
		<-ctx.Done()
		return "", nil, ctx.Err()
	})
	if slow.OK || !strings.Contains(slow.Error, "no answer from the server") {
		t.Errorf("timeout must be explained: %+v", slow)
	}
}

func TestSMTPFromInput(t *testing.T) {
	stored := settings.SMTP{Password: settings.Secret{KeyID: "k1", Ciphertext: []byte("x")}}
	pw := "new"
	empty := ""

	cfg, newPw, err := smtpFromInput(smtpInput{Host: " mail ", From: "a@b", Username: "u", Password: &empty}, stored)
	if err != nil || newPw != nil || !cfg.Password.IsSet() || cfg.Host != "mail" {
		t.Errorf("blank password must keep the stored one: %+v %v %v", cfg, newPw, err)
	}
	if _, newPw, _ = smtpFromInput(smtpInput{Host: "mail", From: "a@b", Username: "u", Password: &pw}, stored); newPw == nil || *newPw != "new" {
		t.Error("a typed password must be returned for use")
	}
	if cfg, newPw, _ = smtpFromInput(smtpInput{Host: "mail", From: "a@b", Password: &pw}, stored); newPw != nil || cfg.Password.IsSet() {
		t.Error("no username means no password")
	}
	for _, in := range []smtpInput{{Host: "mail"}, {Host: "mail", From: "a@b", Port: 70000}} {
		if _, _, err := smtpFromInput(in, stored); err == nil {
			t.Errorf("%+v must be rejected", in)
		}
	}
}

// The GitOps test validates the form like a save (sourceSpec.normalize), and
// a blank credential of a saved source is only reused for the same repository.
func TestGitOpsTestValidation(t *testing.T) {
	key := "-----BEGIN OPENSSH PRIVATE KEY-----\nx\n-----END OPENSSH PRIVATE KEY-----"
	good := []sourceSpec{
		{RepoURL: "https://git.example.com/org/repo.git"},
		{RepoURL: "git@git.example.com:org/repo.git", AuthType: gitops.AuthSSH, Token: key},
		{RepoURL: "https://git.example.com/org/repo.git", RefType: gitops.RefTag, Branch: "v1.2.0"},
	}
	for _, c := range good {
		if msg := c.normalize(false); msg != "" {
			t.Errorf("%+v: %s", c, msg)
		}
	}
	bad := []sourceSpec{
		{RepoURL: "https://user:tok@git.example.com/repo.git"},
		{RepoURL: "ftp://git.example.com/repo.git"},
		{RepoURL: "git@git.example.com:org/repo.git", AuthType: gitops.AuthSSH, Token: "not a key"},
		{RepoURL: "https://git.example.com/repo.git", AuthType: "ftp"},
		{RepoURL: "https://git.example.com/repo.git", RefType: gitops.RefCommit, Branch: "abc"},
		{RepoURL: "https://169.254.169.254/repo.git"},
	}
	for _, c := range bad {
		if msg := c.normalize(false); msg == "" {
			t.Errorf("%+v must be rejected", c)
		}
	}

	saved := gitops.Source{RepoURL: "https://git.example.com/org/repo.git", AuthType: gitops.AuthHTTPS, HasToken: true}
	cases := []struct {
		in   gitops.ProbeInput
		want bool
	}{
		{gitops.ProbeInput{RepoURL: "https://git.example.com/org/repo", AuthType: gitops.AuthHTTPS}, false},                  // same repo (.git ignored)
		{gitops.ProbeInput{RepoURL: "https://git.example.com/org/other.git", AuthType: gitops.AuthHTTPS}, true},              // another repo
		{gitops.ProbeInput{RepoURL: "https://evil.example.com/org/repo.git", AuthType: gitops.AuthHTTPS}, true},              // another host
		{gitops.ProbeInput{RepoURL: "https://evil.example.com/org/repo.git", AuthType: gitops.AuthHTTPS, Token: "x"}, false}, // typed again
	}
	for _, c := range cases {
		if got := gitops.ReusesStoredSecretElsewhere(saved, c.in); got != c.want {
			t.Errorf("%s: got %v, want %v", c.in.RepoURL, got, c.want)
		}
	}
}

func TestParseRepoForm(t *testing.T) {
	f := repoForm{URL: " oci://ghcr.io/org/charts/ "}
	u, err := parseRepoForm(&f, false)
	if err != nil || u.Host != "ghcr.io" || f.URL != "oci://ghcr.io/org/charts" {
		t.Errorf("got %v %v %q", u, err, f.URL)
	}
	if _, err := parseRepoForm(&repoForm{URL: "https://u:p@charts.example.com"}, false); err == nil {
		t.Error("credentials in the URL must be rejected")
	}
	if _, err := parseRepoForm(&repoForm{URL: "https://charts.example.com"}, true); err == nil {
		t.Error("create requires a name")
	}
	for _, raw := range []string{"oci://169.254.169.254/charts", "https://[fe80::1%25eth0]/charts", "oci://[fd00:ec2::254]/c"} {
		if _, err := parseRepoForm(&repoForm{URL: raw}, false); err == nil {
			t.Errorf("%s: a metadata address must be rejected", raw)
		}
	}
}

func TestReusesStoredPasswordElsewhere(t *testing.T) {
	cases := []struct {
		server   string
		insecure bool
		typed    bool
		want     bool
	}{
		{"ghcr.io", false, false, false}, // same server, stored password
		{"GHCR.io", false, false, false}, // case only
		{"evil.example.com", false, false, true},
		{"ghcr.io", true, false, true},          // TLS check turned off
		{"evil.example.com", true, true, false}, // password typed again
	}
	for _, c := range cases {
		reg := &registries.Registry{Server: c.server, InsecureSkipTLS: c.insecure, Password: "stored"}
		if got := reusesStoredPasswordElsewhere(reg, "ghcr.io", false, c.typed); got != c.want {
			t.Errorf("%+v: got %v, want %v", c, got, c.want)
		}
	}
}
