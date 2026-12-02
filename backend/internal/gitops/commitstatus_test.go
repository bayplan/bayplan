package gitops

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCommitStatusRequest(t *testing.T) {
	ok := commitStatus{SHA: "abc123", Success: true, Context: "bayplan/pro/web", Description: "Applied 3 objects to pro", TargetURL: "https://bayplan.example/clusters/1/gitops"}
	fail := ok
	fail.Success = false
	cases := []struct {
		name, provider, repo, user string
		st                         commitStatus
		wantURL                    string
		wantHeader                 [2]string
		wantBody                   map[string]string
	}{
		{"github.com uses the API host", ProviderGitHub, "https://github.com/org/app.git", "", ok,
			"https://api.github.com/repos/org/app/statuses/abc123", [2]string{"Authorization", "Bearer tok"},
			map[string]string{"state": "success", "context": "bayplan/pro/web"}},
		{"GitHub Enterprise stays on its host", ProviderGitHub, "https://ghe.corp/org/app", "", fail,
			"https://ghe.corp/api/v3/repos/org/app/statuses/abc123", [2]string{"Authorization", "Bearer tok"},
			map[string]string{"state": "failure"}},
		{"GitLab nested group, one encoded segment", ProviderGitLab, "https://gitlab.corp:8443/grp/sub/app.git", "", fail,
			"https://gitlab.corp:8443/api/v4/projects/grp%2Fsub%2Fapp/statuses/abc123", [2]string{"PRIVATE-TOKEN", "tok"},
			map[string]string{"state": "failed", "name": "bayplan/pro/web"}},
		{"Gitea", ProviderGitea, "http://gitea.lan/org/app", "", ok,
			"http://gitea.lan/api/v1/repos/org/app/statuses/abc123", [2]string{"Authorization", "token tok"},
			map[string]string{"state": "success"}},
		{"Bitbucket app password", ProviderBitbucket, "https://bitbucket.org/ws/app.git", "me", ok,
			"https://api.bitbucket.org/2.0/repositories/ws/app/commit/abc123/statuses/build", [2]string{"Authorization", basicAuth("me", "tok")},
			map[string]string{"state": "SUCCESSFUL", "key": "bayplan/pro/web", "url": ok.TargetURL}},
		{"Bitbucket access token, repo as the link without a public URL", ProviderBitbucket, "https://bitbucket.org/ws/app", "x-token-auth", commitStatus{SHA: "abc123", Context: "c"},
			"https://api.bitbucket.org/2.0/repositories/ws/app/commit/abc123/statuses/build", [2]string{"Authorization", "Bearer tok"},
			map[string]string{"state": "FAILED", "url": "https://bitbucket.org/ws/app"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req, err := commitStatusRequest(c.provider, c.repo, c.user, "tok", c.st)
			if err != nil {
				t.Fatal(err)
			}
			if got := req.URL.String(); got != c.wantURL {
				t.Errorf("url = %s, want %s", got, c.wantURL)
			}
			if got := req.Header.Get(c.wantHeader[0]); got != c.wantHeader[1] {
				t.Errorf("%s = %q, want %q", c.wantHeader[0], got, c.wantHeader[1])
			}
			raw, _ := io.ReadAll(req.Body)
			var body map[string]string
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Fatal(err)
			}
			for k, v := range c.wantBody {
				if body[k] != v {
					t.Errorf("body[%s] = %q, want %q", k, body[k], v)
				}
			}
		})
	}
}

func TestCommitStatusRequestRejects(t *testing.T) {
	st := commitStatus{SHA: "abc", Context: "c"}
	for _, c := range []struct{ provider, repo string }{
		{ProviderBitbucket, "https://bitbucket.corp/ws/app"}, // Data Center: another API, the token stays home
		{ProviderGitHub, "https://github.com/org/sub/app"},
		{ProviderGitHub, "https://github.com/app"},
		{ProviderGitHub, "git@github.com:org/app.git"},
		{"svn", "https://github.com/org/app"},
	} {
		if _, err := commitStatusRequest(c.provider, c.repo, "", "tok", st); err == nil {
			t.Errorf("%s %s: want error", c.provider, c.repo)
		}
	}
}

// The token only ever goes to the repository's host or the provider's fixed
// API host, whatever provider an editor picks.
func TestCommitStatusTokenStaysOnHost(t *testing.T) {
	st := commitStatus{SHA: "abc", Context: "c"}
	for _, p := range []string{ProviderGitHub, ProviderGitLab, ProviderGitea} {
		req, err := commitStatusRequest(p, "https://git.corp/org/app", "", "tok", st)
		if err != nil {
			t.Fatal(err)
		}
		if req.URL.Host != "git.corp" {
			t.Errorf("%s: token sent to %s", p, req.URL.Host)
		}
	}
}

func TestBitbucketKey(t *testing.T) {
	if got := bitbucketKey("bayplan/pro/web"); got != "bayplan/pro/web" {
		t.Errorf("short key changed: %s", got)
	}
	long := "bayplan/" + strings.Repeat("x", 60)
	if got := bitbucketKey(long); len(got) > 40 || got != bitbucketKey(long) {
		t.Errorf("long key = %q", got)
	}
}

func TestStatusDescription(t *testing.T) {
	if got := statusDescription(true, 3, "pro"); got != "Applied 3 objects to pro" {
		t.Errorf("success: %q", got)
	}
	if got := statusDescription(true, 1, "pro"); got != "Applied 1 object to pro" {
		t.Errorf("singular: %q", got)
	}
	if got := statusDescription(false, 0, strings.Repeat("c", 200)); len(got) > maxStatusDescription {
		t.Errorf("not capped: %d", len(got))
	}
}

func TestSendCommitStatusDoesNotFollowRedirects(t *testing.T) {
	var hits int
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	req, err := commitStatusRequest(ProviderGitLab, srv.URL+"/org/app", "", "tok", commitStatus{SHA: "abc", Context: "c"})
	if err != nil {
		t.Fatal(err)
	}
	if err := sendCommitStatus(context.Background(), req); err == nil || !strings.Contains(err.Error(), "307") {
		t.Errorf("want a 307 error, got %v", err)
	}
	if hits != 0 {
		t.Error("the redirect was followed: the token reached another host")
	}
}

func TestSendCommitStatusOK(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "token tok" || !strings.HasSuffix(r.URL.Path, "/statuses/abc") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	req, err := commitStatusRequest(ProviderGitea, srv.URL+"/org/app", "", "tok", commitStatus{SHA: "abc", Success: true, Context: "c"})
	if err != nil {
		t.Fatal(err)
	}
	if err := sendCommitStatus(context.Background(), req); err != nil {
		t.Fatal(err)
	}
}

func TestStatusContextIsStable(t *testing.T) {
	if got := statusContext(7, "app"); got != "bayplan/cluster-7/app" {
		t.Errorf("context = %q", got)
	}
}
