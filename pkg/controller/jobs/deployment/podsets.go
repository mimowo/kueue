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

package deployment

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	deploymentconstants "sigs.k8s.io/kueue/pkg/controller/jobs/deployment/constants"
)

const shapeNamePrefix = "shape-"

func (d *Deployment) PodSets(_ context.Context, _ client.Client) ([]kueue.PodSet, error) {
	return d.buildPodSets()
}

func shapeNumber(name kueue.PodSetReference) int {
	if name == kueue.DefaultPodSetName {
		return 1
	}
	if numStr, ok := strings.CutPrefix(string(name), shapeNamePrefix); ok {
		if n, err := strconv.Atoi(numStr); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

type shape struct {
	name       kueue.PodSetReference
	template   corev1.PodTemplateSpec
	wanted     int32
	holdsQuota int32
	admitted   int32
}

type decidedShape struct {
	name     kueue.PodSetReference
	template corev1.PodTemplateSpec
	count    int32
}

func (d *Deployment) buildPodSets() ([]kueue.PodSet, error) {
	desiredTotal := ptr.Deref(d.Spec.Replicas, 1)
	shapes, rsWithReplicas := d.observeShapes(desiredTotal)

	var decided []decidedShape
	if d.activeWorkload == nil {
		decided = make([]decidedShape, len(shapes))
		for i, s := range shapes {
			decided[i] = decidedShape{
				name:     s.name,
				template: s.template,
				count:    s.wanted,
			}
		}
	} else {
		decided = decideCounts(shapes, d.holdCap(desiredTotal, rsWithReplicas))
	}

	return renderPodSets(decided, jobframework.MaxPodSets)
}

func (d *Deployment) observeShapes(desiredTotal int32) ([]shape, int) {
	var shapes []shape
	nextNum := 1
	if d.activeWorkload != nil {
		// Never reuse "main" (1) once a reserved slice exists: start numbering
		// new shapes after the highest number present in the reserved slice.
		highest := 1
		for i := range d.activeWorkload.Spec.PodSets {
			ps := &d.activeWorkload.Spec.PodSets[i]
			highest = max(highest, shapeNumber(ps.Name))
			shapes = append(shapes, shape{
				name:     ps.Name,
				template: cleanPodTemplate(ps.Template),
				admitted: ps.Count,
			})
		}
		nextNum = highest + 1
	}

	addDemand := func(tpl corev1.PodTemplateSpec, replicas int32) {
		cleaned := cleanPodTemplate(tpl)
		idx := slices.IndexFunc(shapes, func(s shape) bool {
			return deploymentconstants.SameSchedulingShape(&cleaned.Spec, &s.template.Spec)
		})
		if idx >= 0 {
			shapes[idx].template = cleaned
			shapes[idx].wanted += replicas
			return
		}
		name := kueue.DefaultPodSetName
		if nextNum > 1 {
			name = kueue.PodSetReference(fmt.Sprintf("%s%d", shapeNamePrefix, nextNum))
		}
		nextNum++
		shapes = append(shapes, shape{
			name:     name,
			template: cleaned,
			wanted:   replicas,
		})
	}

	rsWithReplicas := 0
	if len(d.replicaSets) == 0 {
		// On a paused MultiKueue management copy or before RS1 exists, derive
		// demand directly from Deployment.Spec.
		if desiredTotal > 0 {
			addDemand(d.Spec.Template, desiredTotal)
		}
	} else {
		// d.replicaSets is sorted oldest-first so new shapes get deterministic
		// names (main, shape-2, ...) in age order, while each match overwrites
		// template so the newest ReplicaSet supplies it.
		for i := range d.replicaSets {
			rs := &d.replicaSets[i]
			replicas := ptr.Deref(rs.Spec.Replicas, 0)
			if replicas <= 0 {
				continue
			}
			rsWithReplicas++
			addDemand(rs.Spec.Template, replicas)
		}
	}

	for _, p := range d.pods {
		if !podHoldsQuota(p) {
			continue
		}
		psName := kueue.PodSetReference(p.Labels[constants.PodSetLabel])
		if idx := slices.IndexFunc(shapes, func(s shape) bool { return s.name == psName }); idx >= 0 {
			shapes[idx].holdsQuota++
		}
	}

	// A Workload requires at least one PodSet; when there is no reserved slice
	// and no ReplicaSet has replicas, fall back to the Deployment's template.
	if d.activeWorkload == nil && len(shapes) == 0 {
		addDemand(d.Spec.Template, desiredTotal)
	}

	return shapes, rsWithReplicas
}

// decideCounts computes the next PodSet counts given observed shapes (admitted
// shapes first, in admitted order) and holdCap:
//
//   - Each shape needs max(wanted, min(admitted, holdsQuota)): what its
//     ReplicaSets ask for, and never less than the admitted quota still held by
//     released (including terminating) Pods.
//   - If any shape needs more than it has admitted, a replacement slice is
//     requested with those exact needs, dropping shapes that have neither
//     admitted quota nor ReplicaSet demand.
//   - Otherwise the admitted shapes stay in admitted order for an in-place
//     update, and counts are topped up in admitted order (never above a shape's
//     admitted count) until the total reaches min(admitted total, holdCap).
func decideCounts(shapes []shape, holdCap int32) []decidedShape {
	needs := make([]int32, len(shapes))
	needsReplacement := false
	var admittedTotal, floorTotal int32
	for i, s := range shapes {
		need := max(s.wanted, min(s.admitted, s.holdsQuota))
		needs[i] = need
		if need > s.admitted {
			needsReplacement = true
		}
		admittedTotal += s.admitted
		floorTotal += need
	}

	if needsReplacement {
		out := make([]decidedShape, 0, len(shapes))
		for i, s := range shapes {
			if s.admitted == 0 && s.wanted == 0 {
				continue
			}
			out = append(out, decidedShape{
				name:     s.name,
				template: s.template,
				count:    needs[i],
			})
		}
		return out
	}

	remainder := min(admittedTotal, holdCap) - floorTotal
	out := make([]decidedShape, 0, len(shapes))
	for i, s := range shapes {
		count := needs[i]
		if remainder > 0 {
			add := min(s.admitted-count, remainder)
			count += add
			remainder -= add
		}
		out = append(out, decidedShape{
			name:     s.name,
			template: s.template,
			count:    count,
		})
	}
	return out
}

func (d *Deployment) holdCap(desiredTotal int32, rsWithReplicas int) int32 {
	limit := desiredTotal
	if desiredTotal > 0 && !d.Spec.Paused && rsWithReplicas > 1 {
		limit += d.maxSurge(desiredTotal)
	}
	return limit
}

func renderPodSets(decided []decidedShape, maxPodSets int) ([]kueue.PodSet, error) {
	if len(decided) > maxPodSets {
		return nil, fmt.Errorf("deployment has %d active scheduling shapes, exceeding maximum %d PodSets per Workload", len(decided), maxPodSets)
	}
	podSets := make([]kueue.PodSet, len(decided))
	for i, s := range decided {
		podSets[i] = kueue.PodSet{
			Name:     s.name,
			Template: *s.template.DeepCopy(),
			Count:    s.count,
		}
	}
	return podSets, nil
}

// rollingUpdateLimit scales a RollingUpdate IntOrString field (defaulting to
// 25%) against desiredTotal. It returns 0 for Recreate or non-positive totals.
func (d *Deployment) rollingUpdateLimit(raw *intstr.IntOrString, desiredTotal int32, roundUp bool) int32 {
	if desiredTotal <= 0 || d.Spec.Strategy.Type == appsv1.RecreateDeploymentStrategyType {
		return 0
	}
	if raw == nil {
		raw = new(intstr.FromString("25%"))
	}
	n, err := intstr.GetScaledValueFromIntOrPercent(raw, int(desiredTotal), roundUp)
	if err != nil || n < 0 {
		return 0
	}
	return int32(n)
}

func (d *Deployment) maxSurge(desiredTotal int32) int32 {
	var raw *intstr.IntOrString
	if ru := d.Spec.Strategy.RollingUpdate; ru != nil {
		raw = ru.MaxSurge
	}
	return d.rollingUpdateLimit(raw, desiredTotal, true)
}

// minAvailableReplicas returns the Deployment's availability floor for PodsReady:
//   - 0 when desiredTotal <= 0
//   - desiredTotal for Recreate strategy
//   - max(1, desiredTotal - maxUnavailable) for RollingUpdate so an unready
//     Deployment with zero ready Pods is still caught by WaitForPodsReady while a
//     rolling update within its own maxUnavailable budget never triggers
//     whole-Deployment eviction of healthy replicas.
func (d *Deployment) minAvailableReplicas(desiredTotal int32) int32 {
	if desiredTotal <= 0 {
		return 0
	}
	if d.Spec.Strategy.Type == appsv1.RecreateDeploymentStrategyType {
		return desiredTotal
	}
	var raw *intstr.IntOrString
	if ru := d.Spec.Strategy.RollingUpdate; ru != nil {
		raw = ru.MaxUnavailable
	}
	unavail := min(d.rollingUpdateLimit(raw, desiredTotal, false), desiredTotal)
	return max(1, desiredTotal-unavail)
}

// cleanPodTemplate strips metadata fields forbidden by Workload PodSet
// validation (leaving only labels and annotations) and removes pod-template-hash
// so PodSet templates stay minimal and deterministic.
func cleanPodTemplate(tpl corev1.PodTemplateSpec) corev1.PodTemplateSpec {
	out := corev1.PodTemplateSpec{
		Spec: *tpl.Spec.DeepCopy(),
	}
	if len(tpl.Labels) > 0 {
		out.Labels = maps.Clone(tpl.Labels)
		delete(out.Labels, appsv1.DefaultDeploymentUniqueLabelKey)
		if len(out.Labels) == 0 {
			out.Labels = nil
		}
	}
	if len(tpl.Annotations) > 0 {
		out.Annotations = maps.Clone(tpl.Annotations)
	}
	return out
}
