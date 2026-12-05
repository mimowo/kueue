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

package elasticjobs

import (
	"context"
	"fmt"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	deploymentconstants "sigs.k8s.io/kueue/pkg/controller/jobs/deployment/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/podset"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
	utiltolerations "sigs.k8s.io/kueue/pkg/util/tolerations"
)

func isNativeDeploymentPod(p *corev1.Pod) bool {
	return features.Enabled(features.ElasticDeployments) &&
		p.Annotations[deploymentconstants.NativeElasticPodAnnotation] == "true"
}

type deploymentPodResolver struct {
	client  client.Client
	rsCache map[string]*appsv1.ReplicaSet
}

func newDeploymentPodResolver(c client.Client) *deploymentPodResolver {
	return &deploymentPodResolver{
		client:  c,
		rsCache: make(map[string]*appsv1.ReplicaSet),
	}
}

func (d *deploymentPodResolver) getOwningReplicaSet(ctx context.Context, pod *corev1.Pod) (*appsv1.ReplicaSet, error) {
	owner := metav1.GetControllerOfNoCopy(pod)
	if owner == nil || owner.APIVersion != appsv1.SchemeGroupVersion.String() || owner.Kind != "ReplicaSet" {
		return nil, nil
	}
	if rs, ok := d.rsCache[owner.Name]; ok {
		return rs, nil
	}
	var rs appsv1.ReplicaSet
	if err := d.client.Get(ctx, types.NamespacedName{Namespace: pod.Namespace, Name: owner.Name}, &rs); err != nil {
		if apierrors.IsNotFound(err) {
			d.rsCache[owner.Name] = nil
			return nil, nil
		}
		return nil, err
	}
	d.rsCache[owner.Name] = &rs
	return &rs, nil
}

// resolvePodSet matches a gated native elastic Deployment Pod against wl's
// PodSets using FindPodSetByShape on the owning ReplicaSet's un-defaulted
// template. A Pod with no owning ReplicaSet (or whose ReplicaSet is gone)
// stays gated rather than matching against pod.Spec, which admission plugins
// mutate after creation.
func (d *deploymentPodResolver) resolvePodSet(ctx context.Context, wl *kueue.Workload, pod *corev1.Pod) (kueue.PodSetReference, bool, error) {
	if existing := utilpod.PodSetName(pod); existing != "" {
		if slices.ContainsFunc(wl.Spec.PodSets, func(ps kueue.PodSet) bool { return ps.Name == existing }) {
			return existing, true, nil
		}
	}
	rs, err := d.getOwningReplicaSet(ctx, pod)
	if err != nil {
		return "", false, fmt.Errorf("getting owning ReplicaSet for elastic Deployment pod %s: %w", klog.KObj(pod), err)
	}
	if rs == nil {
		return "", false, nil
	}
	ps := deploymentconstants.FindPodSetByShape(wl, &rs.Spec.Template.Spec)
	if ps == nil {
		return "", false, nil
	}
	return ps.Name, true, nil
}

// applyFlavorAdmission adds the resolved PodSet label and the assigned
// ResourceFlavor's nodeSelector and tolerations to update.
func (d *deploymentPodResolver) applyFlavorAdmission(ctx context.Context, wl *kueue.Workload, podSetName kueue.PodSetReference, update *podAdmissionUpdate) error {
	update.labels[constants.PodSetLabel] = string(podSetName)
	if wl.Status.Admission == nil {
		return nil
	}
	psaIdx := slices.IndexFunc(wl.Status.Admission.PodSetAssignments, func(psa kueue.PodSetAssignment) bool {
		return psa.Name == podSetName
	})
	psIdx := slices.IndexFunc(wl.Spec.PodSets, func(ps kueue.PodSet) bool {
		return ps.Name == podSetName
	})
	if psaIdx < 0 || psIdx < 0 {
		return nil
	}
	info, err := podset.FromAssignment(ctx, d.client, &wl.Status.Admission.PodSetAssignments[psaIdx], &wl.Spec.PodSets[psIdx])
	if err != nil {
		return fmt.Errorf("resolving flavor assignment for PodSet %q: %w", podSetName, err)
	}
	for key, value := range info.NodeSelector {
		if old, exists := update.nodeSelector[key]; exists && old != value {
			return fmt.Errorf("conflicting %q node selector updates for PodSet %q", key, podSetName)
		}
		update.nodeSelector[key] = value
	}
	update.tolerations = utiltolerations.Merge(info.Tolerations, update.tolerations)
	return nil
}

// sortCandidates orders gated Deployment Pods newest ReplicaSet first (by
// rollout revision then creation timestamp), breaking ties by Pod name.
func (d *deploymentPodResolver) sortCandidates(ctx context.Context, candidates []*corev1.Pod) []*corev1.Pod {
	slices.SortFunc(candidates, func(a, b *corev1.Pod) int {
		rsA, _ := d.getOwningReplicaSet(ctx, a)
		rsB, _ := d.getOwningReplicaSet(ctx, b)
		if c := deploymentconstants.CompareReplicaSetsNewestFirst(rsA, rsB); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return candidates
}
