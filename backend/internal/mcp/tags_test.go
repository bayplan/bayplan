package mcp

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// searchAPI answers a tag search over three clusters: 2 is refused by the
// gate, 3 has no live connection (its protected namespace cannot be told).
type searchAPI struct{ fakeAPI }

func (a *searchAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/api/clusters":
		_, _ = w.Write([]byte(`[{"id":1,"displayName":"prod","status":{"registered":true}},{"id":2,"displayName":"secret-cluster","status":{"registered":true}},{"id":3,"displayName":"offline","status":{"registered":false}}]`))
	case "/api/tags/search":
		_, _ = w.Write([]byte(`{"clusters":[{"id":1,"name":"prod"},{"id":2,"name":"secret-cluster"}],
		"objects":[
			{"clusterId":1,"kind":"deployments","namespace":"shop","name":"web"},
			{"clusterId":1,"kind":"secrets","namespace":"bayplan","name":"bayplan-0"},
			{"clusterId":1,"kind":"namespaces","namespace":"","name":"bayplan"},
			{"clusterId":2,"kind":"deployments","namespace":"x","name":"hidden-app"},
			{"clusterId":3,"kind":"secrets","namespace":"bayplan-agent","name":"offline-secret"}],
		"truncated":false}`))
	default:
		http.NotFound(w, r)
	}
}

// The in-panel assistant must not learn, through a tag search, of clusters the
// AI may not touch, of objects in the panel's own namespace, nor of objects
// of a cluster whose protected namespace cannot be told.
func TestGateTagSearch(t *testing.T) {
	s, _ := newTestServer()
	s.API = &searchAPI{}
	r := httptest.NewRequest(http.MethodPost, "/api/assistant/chat", nil)
	gate := &Gate{
		Allow: func(id int64, _ string) error {
			if id == 2 {
				return errors.New("the AI assistant requires the editor role")
			}
			return nil
		},
		Hidden: func(id int64) string {
			if id == 3 {
				return "" // no live connection
			}
			return "bayplan"
		},
	}
	out, isErr := s.RunReadTool(r, 7, "find_by_tag", map[string]any{"selector": "env"}, "assistant", gate)
	if isErr {
		t.Fatal(out)
	}
	if !strings.Contains(out, `"web"`) || !strings.Contains(out, `"prod"`) {
		t.Errorf("allowed results dropped: %s", out)
	}
	for _, leak := range []string{"secret-cluster", "bayplan-0", `"name":"bayplan"`, "hidden-app", "offline-secret"} {
		if strings.Contains(out, leak) {
			t.Errorf("leaked %s: %s", leak, out)
		}
	}
}

// keysAPI answers /api/tags/keys per cluster, recording what it was asked.
type keysAPI struct {
	fakeAPI
	asked []string
}

func (k *keysAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/api/clusters":
		_, _ = w.Write([]byte(`[{"id":1,"displayName":"prod","status":{"registered":true}},{"id":2,"displayName":"secret-cluster","status":{"registered":true}},{"id":3,"displayName":"offline","status":{"registered":false}}]`))
	case "/api/tags/keys":
		k.asked = append(k.asked, r.URL.RawQuery)
		if r.URL.Query().Get("cluster") == "2" {
			_, _ = w.Write([]byte(`{"secret-key":["x"]}`))
			return
		}
		_, _ = w.Write([]byte(`{"env":["prod"],"critical":[]}`))
	default:
		http.NotFound(w, r)
	}
}

// list_tags under the assistant's gate: only the allowed clusters, each asked
// without the hidden namespace.
func TestListTagsGated(t *testing.T) {
	s, _ := newTestServer()
	api := &keysAPI{}
	s.API = api
	r := httptest.NewRequest(http.MethodPost, "/api/assistant/chat", nil)
	gate := &Gate{
		Allow: func(id int64, _ string) error {
			if id == 2 {
				return errors.New("the AI assistant requires the editor role")
			}
			return nil
		},
		Hidden: func(int64) string { return "bayplan" },
	}
	text, isErr := s.RunReadTool(r, 7, "list_tags", map[string]any{}, "assistant", gate)
	if isErr {
		t.Fatal(text)
	}
	if strings.Contains(text, "secret-key") || !strings.Contains(text, `"env":["prod"]`) {
		t.Errorf("result: %s", text)
	}
	if len(api.asked) != 1 || !strings.Contains(api.asked[0], "cluster=1") || !strings.Contains(api.asked[0], "excludeNamespace=bayplan") {
		t.Errorf("asked: %v", api.asked)
	}
}
