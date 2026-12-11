package k8s

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func ctrlRef(kind, name string) []metav1.OwnerReference {
	yes := true
	return []metav1.OwnerReference{{Kind: kind, Name: name, Controller: &yes}}
}

// A pod inherits the tags of the workload that keeps its name across
// rollouts: the Deployment behind the ReplicaSet, the CronJob behind the Job.
func TestPodWorkload(t *testing.T) {
	ns := "shop"
	conn := newTestConn(t,
		&appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "web-7d9f", OwnerReferences: ctrlRef("Deployment", "web")}},
		&appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "bare-rs"}},
		&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "nightly-123", OwnerReferences: ctrlRef("CronJob", "nightly")}},
		&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "once"}},
	)
	pod := func(refs []metav1.OwnerReference) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "p", OwnerReferences: refs}}
	}
	cases := []struct {
		refs []metav1.OwnerReference
		want *WorkloadRef
	}{
		{ctrlRef("ReplicaSet", "web-7d9f"), &WorkloadRef{"deployments", "web"}},
		{ctrlRef("ReplicaSet", "bare-rs"), nil},
		{ctrlRef("ReplicaSet", "unknown"), nil},
		{ctrlRef("StatefulSet", "db"), &WorkloadRef{"statefulsets", "db"}},
		{ctrlRef("DaemonSet", "agent"), &WorkloadRef{"daemonsets", "agent"}},
		{ctrlRef("Job", "nightly-123"), &WorkloadRef{KindCronJobs, "nightly"}},
		{ctrlRef("Job", "once"), &WorkloadRef{KindJobs, "once"}},
		{ctrlRef("Job", "not-cached"), &WorkloadRef{KindJobs, "not-cached"}},
		{[]metav1.OwnerReference{{Kind: "StatefulSet", Name: "x"}}, nil}, // not the controller
		{nil, nil},
	}
	for _, c := range cases {
		got := podWorkload(conn, pod(c.refs))
		if (got == nil) != (c.want == nil) || (got != nil && *got != *c.want) {
			t.Errorf("%v: got %+v, want %+v", c.refs, got, c.want)
		}
	}
}
