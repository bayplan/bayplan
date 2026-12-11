package k8s

import (
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
)

// Tags are stored in the panel's database, not on the objects (see "Tags" in
// docs/ARCHITECTURE.md); this file only answers the two questions the tag
// handlers need from the cache: which kinds can be tagged and whether an object
// is there.

// untaggableKinds are the kinds whose objects are ephemeral: a Pod or a
// ReplicaSet is replaced under another name on the next rollout, so a tag keyed
// by name would be orphaned within hours. Tag the owner instead.
var untaggableKinds = map[string]bool{"pods": true}

// TaggableKind says whether objects of a kind (a yamlKinds key) can be tagged.
func TaggableKind(kind string) bool {
	_, ok := yamlKinds[kind]
	return ok && !untaggableKinds[kind]
}

// TaggableKinds lists the kinds that can be tagged (unordered).
func TaggableKinds() []string {
	out := make([]string, 0, len(yamlKinds))
	for k := range yamlKinds {
		if TaggableKind(k) {
			out = append(out, k)
		}
	}
	return out
}

// ObjectExists says whether an object is in the cluster's informer cache. The
// error is not nil when the cache cannot answer (cluster not connected or not
// synced, optional informer without permission): callers must not read that as
// "the object is gone".
func (m *Manager) ObjectExists(id int64, kind, namespace, name string) (bool, error) {
	k, ok := yamlKinds[kind]
	if !ok {
		return false, fmt.Errorf("%w: %q", ErrUnsupportedKind, kind)
	}
	var conn *clusterConn
	var err error
	if k.optional != "" {
		conn, err = m.getOptionalConn(id, k.optional)
	} else {
		conn, err = m.getSyncedConn(id)
	}
	if err != nil {
		return false, err
	}
	if !k.namespaced {
		namespace = ""
	}
	if _, err := k.get(conn, namespace, name); err != nil {
		if errors.Is(translateNotFound(err), ErrResourceNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// podWorkload returns the workload a pod inherits its tags from: the
// Deployment behind its ReplicaSet, its StatefulSet or DaemonSet, and for a
// Job the CronJob that created it (those Jobs are as short-lived as their
// pods). nil for a bare pod or a ReplicaSet without a Deployment. The topmost
// owner is chosen because it is the object that keeps its name across
// rollouts, which is what a tag keyed by name needs.
func podWorkload(conn *clusterConn, p *corev1.Pod) *WorkloadRef {
	for _, ref := range p.OwnerReferences {
		if ref.Controller == nil || !*ref.Controller {
			continue
		}
		switch ref.Kind {
		case "ReplicaSet":
			rs, err := conn.replicaSetLister.ReplicaSets(p.Namespace).Get(ref.Name)
			if err != nil {
				return nil
			}
			for _, r := range rs.OwnerReferences {
				if r.Kind == "Deployment" {
					return &WorkloadRef{Kind: "deployments", Name: r.Name}
				}
			}
			return nil
		case "StatefulSet":
			return &WorkloadRef{Kind: "statefulsets", Name: ref.Name}
		case "DaemonSet":
			return &WorkloadRef{Kind: "daemonsets", Name: ref.Name}
		case "Job":
			// The Jobs informer is optional: without it (or without the Job in
			// it) the Job itself is the owner.
			if conn.opt != nil && conn.opt.jobs != nil {
				if job, err := conn.opt.jobs.Jobs(p.Namespace).Get(ref.Name); err == nil {
					for _, r := range job.OwnerReferences {
						if r.Kind == "CronJob" {
							return &WorkloadRef{Kind: KindCronJobs, Name: r.Name}
						}
					}
				}
			}
			return &WorkloadRef{Kind: KindJobs, Name: ref.Name}
		}
	}
	return nil
}
