package k8s

import "testing"

// A workload's pods are found by owner, not by name prefix: "api" must not
// take the pods of "api-gateway".
func TestWorkloadOwns(t *testing.T) {
	rs := map[string]bool{"api-7d9f": true}
	cases := []struct {
		kind, name, refKind, refName string
		want                         bool
	}{
		{"deployments", "api", "ReplicaSet", "api-7d9f", true},
		{"deployments", "api", "ReplicaSet", "api-gateway-5c4b", false},
		{"statefulsets", "db", "StatefulSet", "db", true},
		{"statefulsets", "db", "StatefulSet", "db-replica", false},
		{"daemonsets", "agent", "DaemonSet", "agent", true},
		{"daemonsets", "agent", "StatefulSet", "agent", false},
		{"jobs", "migrate", "Job", "migrate", true},
		{"jobs", "migrate", "Job", "migrate-2", false},
		{"cronjobs", "report", "Job", "report-29100000", true},
		{"cronjobs", "report", "Job", "report-weekly-29100000", false},
		{"cronjobs", "report", "Job", "report-", false},
	}
	for _, c := range cases {
		if got := workloadOwns(c.kind, c.name, rs, c.refKind, c.refName); got != c.want {
			t.Errorf("%s %s owns %s/%s = %v, want %v", c.kind, c.name, c.refKind, c.refName, got, c.want)
		}
	}
}
