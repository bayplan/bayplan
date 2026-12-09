package mcp

import (
	"errors"
	"strings"
	"testing"
)

// The in-panel assistant must not learn, through a tag search, of clusters the
// AI may not touch or of objects in the panel's own namespace.
func TestGateTagSearch(t *testing.T) {
	c := &call{gate: &Gate{
		Allow: func(id int64, _ string) error {
			if id == 2 {
				return errors.New("the AI assistant requires the editor role")
			}
			return nil
		},
		Hidden: func(int64) string { return "bayplan" },
	}}
	body := `{"clusters":[{"id":1,"name":"prod"},{"id":2,"name":"secret-cluster"}],
	"objects":[
		{"clusterId":1,"kind":"deployments","namespace":"shop","name":"web"},
		{"clusterId":1,"kind":"secrets","namespace":"bayplan","name":"bayplan-0"},
		{"clusterId":1,"kind":"namespaces","namespace":"","name":"bayplan"},
		{"clusterId":2,"kind":"deployments","namespace":"x","name":"hidden-app"}],
	"truncated":false}`
	out, err := c.gateTagSearch([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `"web"`) || !strings.Contains(out, `"prod"`) {
		t.Errorf("allowed results dropped: %s", out)
	}
	for _, leak := range []string{"secret-cluster", "bayplan-0", `"name":"bayplan"`, "hidden-app"} {
		if strings.Contains(out, leak) {
			t.Errorf("leaked %s: %s", leak, out)
		}
	}
}
