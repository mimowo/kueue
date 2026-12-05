/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package constants

import (
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/utils/ptr"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
	"sigs.k8s.io/kueue/pkg/workload"
)

// FindPodSetByShape returns the PodSet in wl whose template matches spec under
// SameSchedulingShape. If multiple PodSets match, a PodSet with count > 0 is
// preferred over a drained zero-count entry.
func FindPodSetByShape(wl *kueue.Workload, spec *corev1.PodSpec) *kueue.PodSet {
	if wl == nil {
		return nil
	}
	var fallback *kueue.PodSet
	for i := range wl.Spec.PodSets {
		ps := &wl.Spec.PodSets[i]
		if SameSchedulingShape(&ps.Template.Spec, spec) {
			if ps.Count > 0 {
				return ps
			}
			if fallback == nil {
				fallback = ps
			}
		}
	}
	return fallback
}

// SameSchedulingShape reports whether two PodSpecs have the same
// Kueue-scheduling-relevant shape via utilpod.SpecShape, which covers the
// requests and ports of init and app containers, node selector, affinity,
// tolerations, runtime class, topology spread constraints, overhead, resource
// claims and Pod-level requests.
//
// In addition to SpecShape, it compares:
//   - PriorityClassName, because SpecShape reads spec.priority, which a Pod
//     template does not have until the Priority admission plugin populates it;
//   - init container RestartPolicy pairwise, because a native sidecar's
//     requests add to the Pod's total instead of taking max with app containers.
func SameSchedulingShape(a, b *corev1.PodSpec) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.PriorityClassName != b.PriorityClassName {
		return false
	}
	if len(a.InitContainers) != len(b.InitContainers) {
		return false
	}
	for i := range a.InitContainers {
		if !ptr.Equal(a.InitContainers[i].RestartPolicy, b.InitContainers[i].RestartPolicy) {
			return false
		}
	}
	return apiequality.Semantic.DeepEqual(
		utilpod.SpecShape(normalizeForShape(a)),
		utilpod.SpecShape(normalizeForShape(b)),
	)
}

func normalizeForShape(spec *corev1.PodSpec) *corev1.PodSpec {
	cp := spec.DeepCopy()
	workload.UseLimitsAsMissingRequestsInPod(cp)
	if cp.Affinity != nil &&
		cp.Affinity.NodeAffinity == nil &&
		cp.Affinity.PodAffinity == nil &&
		cp.Affinity.PodAntiAffinity == nil {
		cp.Affinity = nil
	}
	if cp.Resources != nil && len(cp.Resources.Requests) == 0 {
		cp.Resources = nil
	}
	return cp
}
