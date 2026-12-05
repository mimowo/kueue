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
	"fmt"
	"testing"

	"github.com/google/go-cmp/cmp"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestBuildPodSets(t *testing.T) {
	makeTemplate := func(image, cpu string) corev1.PodTemplateSpec {
		return corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name:  "app",
					Image: image,
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse(cpu),
						},
					},
				}},
			},
		}
	}

	tpl500v1 := makeTemplate("app:v1", "500m")
	tpl500v2 := makeTemplate("app:v2", "500m")
	tpl600 := makeTemplate("app:v2", "600m")
	tpl700 := makeTemplate("app:v3", "700m")
	const (
		shape500 = kueue.DefaultPodSetName
		shape600 = kueue.PodSetReference("shape-2")
		shape700 = kueue.PodSetReference("shape-3")
	)

	makeRS := func(name, hash string, replicas int32, tpl corev1.PodTemplateSpec) appsv1.ReplicaSet {
		rs := appsv1.ReplicaSet{
			Name: name, Namespace: "ns",
			Spec: appsv1.ReplicaSetSpec{
				Replicas: new(replicas),
				Template: tpl,
			},
		}
		if hash != "" {
			rs.Labels = map[string]string{appsv1.DefaultDeploymentUniqueLabelKey: hash}
		}
		return rs
	}

	makeUngatedPod := func(name, rsName string, shape kueue.PodSetReference) *corev1.Pod {
		return &corev1.Pod{
			Name:      name,
			Namespace: "ns",
			Labels:    map[string]string{constants.PodSetLabel: string(shape)},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: appsv1.SchemeGroupVersion.String(),
				Kind:       "ReplicaSet",
				Name:       rsName,
				Controller: new(true),
			}},
		}
	}

	makeActiveWL := func(ps ...kueue.PodSet) *kueue.Workload {
		return utiltestingapi.MakeWorkload("wl", "ns").PodSets(ps...).Obj()
	}

	makeDeployment := func(replicas int32, maxSurge, maxUnavailable int, tpl corev1.PodTemplateSpec, status appsv1.DeploymentStatus) *appsv1.Deployment {
		return &appsv1.Deployment{
			Name: "web", Namespace: "ns", Generation: 2,
			Spec: appsv1.DeploymentSpec{
				Replicas: new(replicas),
				Strategy: appsv1.DeploymentStrategy{
					Type: appsv1.RollingUpdateDeploymentStrategyType,
					RollingUpdate: &appsv1.RollingUpdateDeployment{
						MaxSurge:       new(intstr.FromInt(maxSurge)),
						MaxUnavailable: new(intstr.FromInt(maxUnavailable)),
					},
				},
				Template: tpl,
			},
			Status: status,
		}
	}

	extractCounts := func(podSets []kueue.PodSet) map[kueue.PodSetReference]int32 {
		out := make(map[kueue.PodSetReference]int32, len(podSets))
		for _, ps := range podSets {
			out[ps.Name] = ps.Count
		}
		return out
	}

	testCases := map[string]struct {
		dep        *Deployment
		wantCounts map[kueue.PodSetReference]int32
		wantOrder  []kueue.PodSetReference
	}{
		"initial create before any ReplicaSet falls back to Deployment template with DefaultPodSetName": {
			dep: &Deployment{
				Deployment: makeDeployment(4, 0, 1, tpl500v1, appsv1.DeploymentStatus{}),
			},
			wantCounts: map[kueue.PodSetReference]int32{kueue.DefaultPodSetName: 4},
			wantOrder:  []kueue.PodSetReference{kueue.DefaultPodSetName},
		},
		"initial create with ReplicaSet uses DefaultPodSetName to stay consistent with pre-RS1 creation": {
			dep: &Deployment{
				Deployment: makeDeployment(4, 0, 1, tpl500v1, appsv1.DeploymentStatus{}),
				replicaSets: []appsv1.ReplicaSet{
					makeRS("web-h500", "h500", 4, tpl500v1),
				},
			},
			wantCounts: map[kueue.PodSetReference]int32{kueue.DefaultPodSetName: 4},
			wantOrder:  []kueue.PodSetReference{kueue.DefaultPodSetName},
		},
		"initial create with two ReplicaSets names oldest RS main and newer shape-2": {
			dep: &Deployment{
				Deployment: makeDeployment(4, 0, 1, tpl600, appsv1.DeploymentStatus{}),
				replicaSets: []appsv1.ReplicaSet{
					makeRS("rs-old", "h500", 3, tpl500v1),
					makeRS("rs-new", "h600", 1, tpl600),
				},
			},
			wantCounts: map[kueue.PodSetReference]int32{shape500: 3, shape600: 1},
			wantOrder:  []kueue.PodSetReference{shape500, shape600},
		},
		"same-shape rollout maxUnavailable dip preserves admitted count": {
			dep: &Deployment{
				Deployment: makeDeployment(4, 0, 1, tpl500v2, appsv1.DeploymentStatus{
					ObservedGeneration: 2,
					Replicas:           3,
					UpdatedReplicas:    0,
				}),
				replicaSets: []appsv1.ReplicaSet{
					makeRS("rs-old", "h500", 3, tpl500v1),
					makeRS("rs-new", "h500v2", 0, tpl500v2),
				},
				activeWorkload: makeActiveWL(kueue.PodSet{Name: shape500, Template: tpl500v1, Count: 4}),
			},
			wantCounts: map[kueue.PodSetReference]int32{shape500: 4},
			wantOrder:  []kueue.PodSetReference{shape500},
		},
		"same-shape rollout with maxSurge requests surge reusing existing PodSet name": {
			dep: &Deployment{
				Deployment: makeDeployment(4, 1, 0, tpl500v2, appsv1.DeploymentStatus{
					ObservedGeneration: 2,
					Replicas:           5,
					UpdatedReplicas:    1,
				}),
				replicaSets: []appsv1.ReplicaSet{
					makeRS("rs-old", "h500", 4, tpl500v1),
					makeRS("rs-new", "h500v2", 1, tpl500v2),
				},
				activeWorkload: makeActiveWL(kueue.PodSet{Name: shape500, Template: tpl500v1, Count: 4}),
			},
			wantCounts: map[kueue.PodSetReference]int32{shape500: 5},
			wantOrder:  []kueue.PodSetReference{shape500},
		},
		"pure scale-down waits for excess ungated Pods to leave": {
			dep: &Deployment{
				Deployment: makeDeployment(2, 0, 1, tpl500v1, appsv1.DeploymentStatus{
					ObservedGeneration: 2,
					Replicas:           2,
					UpdatedReplicas:    2,
				}),
				replicaSets: []appsv1.ReplicaSet{
					makeRS("rs-old", "h500", 2, tpl500v1),
				},
				pods: []*corev1.Pod{
					makeUngatedPod("p1", "rs-old", shape500),
					makeUngatedPod("p2", "rs-old", shape500),
					makeUngatedPod("p3", "rs-old", shape500),
				},
				activeWorkload: makeActiveWL(kueue.PodSet{Name: shape500, Template: tpl500v1, Count: 4}),
			},
			wantCounts: map[kueue.PodSetReference]int32{shape500: 3},
			wantOrder:  []kueue.PodSetReference{shape500},
		},
		"shape-changing rollout adds shape-2 while keeping admitted shape first": {
			dep: &Deployment{
				Deployment: makeDeployment(3, 0, 1, tpl600, appsv1.DeploymentStatus{
					ObservedGeneration: 2,
					Replicas:           3,
					UpdatedReplicas:    1,
				}),
				replicaSets: []appsv1.ReplicaSet{
					makeRS("rs-old", "h500", 2, tpl500v1),
					makeRS("rs-new", "h600", 1, tpl600),
				},
				activeWorkload: makeActiveWL(kueue.PodSet{Name: shape500, Template: tpl500v1, Count: 3}),
			},
			wantCounts: map[kueue.PodSetReference]int32{shape500: 2, shape600: 1},
			wantOrder:  []kueue.PodSetReference{shape500, shape600},
		},
		"final rollout step retains drained old shape at count 0": {
			dep: &Deployment{
				Deployment: makeDeployment(3, 0, 1, tpl600, appsv1.DeploymentStatus{
					ObservedGeneration: 2,
					Replicas:           3,
					UpdatedReplicas:    3,
				}),
				replicaSets: []appsv1.ReplicaSet{
					makeRS("rs-old", "h500", 0, tpl500v1),
					makeRS("rs-new", "h600", 3, tpl600),
				},
				activeWorkload: makeActiveWL(
					kueue.PodSet{Name: shape500, Template: tpl500v1, Count: 1},
					kueue.PodSet{Name: shape600, Template: tpl600, Count: 2},
				),
			},
			wantCounts: map[kueue.PodSetReference]int32{shape500: 0, shape600: 3},
			wantOrder:  []kueue.PodSetReference{shape500, shape600},
		},
		"subsequent replacement slice drops shape already at count 0": {
			dep: &Deployment{
				Deployment: makeDeployment(4, 0, 1, tpl600, appsv1.DeploymentStatus{
					ObservedGeneration: 2,
					Replicas:           4,
					UpdatedReplicas:    4,
				}),
				replicaSets: []appsv1.ReplicaSet{
					makeRS("rs-old", "h500", 0, tpl500v1),
					makeRS("rs-new", "h600", 4, tpl600),
				},
				activeWorkload: makeActiveWL(
					kueue.PodSet{Name: shape500, Template: tpl500v1, Count: 0},
					kueue.PodSet{Name: shape600, Template: tpl600, Count: 3},
				),
			},
			wantCounts: map[kueue.PodSetReference]int32{shape600: 4},
			wantOrder:  []kueue.PodSetReference{shape600},
		},
		"scale to zero with maxSurge: 1 while two ReplicaSets have replicas does not add surge to holdCap": {
			dep: &Deployment{
				Deployment: makeDeployment(0, 1, 0, tpl500v2, appsv1.DeploymentStatus{}),
				replicaSets: []appsv1.ReplicaSet{
					makeRS("rs-old", "h500", 1, tpl500v1),
					makeRS("rs-new", "h500v2", 1, tpl500v2),
				},
				activeWorkload: makeActiveWL(kueue.PodSet{Name: shape500, Template: tpl500v1, Count: 5}),
			},
			wantCounts: map[kueue.PodSetReference]int32{shape500: 2},
			wantOrder:  []kueue.PodSetReference{shape500},
		},
		"scale to zero with maxSurge: 3 while two ReplicaSets have replicas ignores surge": {
			dep: &Deployment{
				Deployment: makeDeployment(0, 3, 0, tpl500v2, appsv1.DeploymentStatus{}),
				replicaSets: []appsv1.ReplicaSet{
					makeRS("rs-old", "h500", 1, tpl500v1),
					makeRS("rs-new", "h500v2", 1, tpl500v2),
				},
				activeWorkload: makeActiveWL(kueue.PodSet{Name: shape500, Template: tpl500v1, Count: 5}),
			},
			wantCounts: map[kueue.PodSetReference]int32{shape500: 2},
			wantOrder:  []kueue.PodSetReference{shape500},
		},
		"scale to zero drops count in place even while rolloutInProgress": {
			dep: &Deployment{
				Deployment: makeDeployment(0, 1, 0, tpl500v2, appsv1.DeploymentStatus{
					ObservedGeneration: 1,
					Replicas:           4,
				}),
				replicaSets: []appsv1.ReplicaSet{
					makeRS("rs-old", "h500", 0, tpl500v1),
				},
				activeWorkload: makeActiveWL(kueue.PodSet{Name: shape500, Template: tpl500v1, Count: 4}),
			},
			wantCounts: map[kueue.PodSetReference]int32{shape500: 0},
			wantOrder:  []kueue.PodSetReference{shape500},
		},
		"spec-only hold preserves quota on maxUnavailable dip even with empty Deployment.Status": {
			dep: &Deployment{
				Deployment: makeDeployment(4, 0, 1, tpl500v2, appsv1.DeploymentStatus{}),
				replicaSets: []appsv1.ReplicaSet{
					makeRS("rs-old", "h500", 3, tpl500v1),
				},
				activeWorkload: makeActiveWL(kueue.PodSet{Name: shape500, Template: tpl500v1, Count: 4}),
			},
			wantCounts: map[kueue.PodSetReference]int32{shape500: 4},
			wantOrder:  []kueue.PodSetReference{shape500},
		},
		"spec-only hold preserves surge across inter-step dip while >1 RS has replicas": {
			dep: &Deployment{
				Deployment: makeDeployment(4, 1, 0, tpl500v2, appsv1.DeploymentStatus{}),
				replicaSets: []appsv1.ReplicaSet{
					makeRS("rs-old", "h500", 3, tpl500v1),
					makeRS("rs-new", "h500v2", 1, tpl500v2),
				},
				activeWorkload: makeActiveWL(kueue.PodSet{Name: shape500, Template: tpl500v1, Count: 5}),
			},
			wantCounts: map[kueue.PodSetReference]int32{shape500: 5},
			wantOrder:  []kueue.PodSetReference{shape500},
		},
		"spec-only hold releases surge once old RS reaches 0 replicas": {
			dep: &Deployment{
				Deployment: makeDeployment(4, 1, 0, tpl500v2, appsv1.DeploymentStatus{}),
				replicaSets: []appsv1.ReplicaSet{
					makeRS("rs-old", "h500", 0, tpl500v1),
					makeRS("rs-new", "h500v2", 4, tpl500v2),
				},
				activeWorkload: makeActiveWL(kueue.PodSet{Name: shape500, Template: tpl500v1, Count: 5}),
			},
			wantCounts: map[kueue.PodSetReference]int32{shape500: 4},
			wantOrder:  []kueue.PodSetReference{shape500},
		},
		"paused mid-rollout releases idle surge slot while keeping desired replicas": {
			dep: func() *Deployment {
				d := makeDeployment(4, 1, 0, tpl500v2, appsv1.DeploymentStatus{})
				d.Spec.Paused = true
				return &Deployment{
					Deployment: d,
					replicaSets: []appsv1.ReplicaSet{
						makeRS("rs-old", "h500", 3, tpl500v1),
						makeRS("rs-new", "h500v2", 1, tpl500v2),
					},
					activeWorkload: makeActiveWL(kueue.PodSet{Name: shape500, Template: tpl500v1, Count: 5}),
				}
			}(),
			wantCounts: map[kueue.PodSetReference]int32{shape500: 4},
			wantOrder:  []kueue.PodSetReference{shape500},
		},
		"explicit scale-down releases quota immediately once Pods leave": {
			dep: &Deployment{
				Deployment: makeDeployment(2, 0, 1, tpl500v1, appsv1.DeploymentStatus{}),
				replicaSets: []appsv1.ReplicaSet{
					makeRS("rs-old", "h500", 2, tpl500v1),
				},
				activeWorkload: makeActiveWL(kueue.PodSet{Name: shape500, Template: tpl500v1, Count: 4}),
			},
			wantCounts: map[kueue.PodSetReference]int32{shape500: 2},
			wantOrder:  []kueue.PodSetReference{shape500},
		},
		"mid-rollout scale-down lowers quota to new desired plus surge": {
			dep: &Deployment{
				Deployment: makeDeployment(2, 1, 0, tpl500v2, appsv1.DeploymentStatus{}),
				replicaSets: []appsv1.ReplicaSet{
					makeRS("rs-old", "h500", 1, tpl500v1),
					makeRS("rs-new", "h500v2", 1, tpl500v2),
				},
				activeWorkload: makeActiveWL(kueue.PodSet{Name: shape500, Template: tpl500v1, Count: 5}),
			},
			wantCounts: map[kueue.PodSetReference]int32{shape500: 3},
			wantOrder:  []kueue.PodSetReference{shape500},
		},
		"Recreate strategy holds quota across zero-replica gap": {
			dep: func() *Deployment {
				d := makeDeployment(4, 0, 0, tpl500v2, appsv1.DeploymentStatus{})
				d.Spec.Strategy = appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType}
				return &Deployment{
					Deployment: d,
					replicaSets: []appsv1.ReplicaSet{
						makeRS("rs-old", "h500", 0, tpl500v1),
					},
					activeWorkload: makeActiveWL(kueue.PodSet{Name: shape500, Template: tpl500v1, Count: 4}),
				}
			}(),
			wantCounts: map[kueue.PodSetReference]int32{shape500: 4},
			wantOrder:  []kueue.PodSetReference{shape500},
		},
		"multi-shape inter-step dip holds quota on shrinking shape": {
			dep: &Deployment{
				Deployment: makeDeployment(3, 0, 1, tpl600, appsv1.DeploymentStatus{}),
				replicaSets: []appsv1.ReplicaSet{
					makeRS("rs-old", "h500", 1, tpl500v1),
					makeRS("rs-new", "h600", 1, tpl600),
				},
				activeWorkload: makeActiveWL(
					kueue.PodSet{Name: shape500, Template: tpl500v1, Count: 2},
					kueue.PodSet{Name: shape600, Template: tpl600, Count: 1},
				),
			},
			wantCounts: map[kueue.PodSetReference]int32{shape500: 2, shape600: 1},
			wantOrder:  []kueue.PodSetReference{shape500, shape600},
		},
		"growth path clamps shrinking old shape to still-ungated terminating Pods": {
			dep: &Deployment{
				Deployment: makeDeployment(3, 0, 1, tpl600, appsv1.DeploymentStatus{}),
				replicaSets: []appsv1.ReplicaSet{
					makeRS("rs-old", "h500", 2, tpl500v1),
					makeRS("rs-new", "h600", 1, tpl600),
				},
				pods: []*corev1.Pod{
					makeUngatedPod("p1", "rs-old", shape500),
					makeUngatedPod("p2", "rs-old", shape500),
					makeUngatedPod("p3-terminating", "rs-old", shape500),
				},
				activeWorkload: makeActiveWL(kueue.PodSet{Name: shape500, Template: tpl500v1, Count: 3}),
			},
			wantCounts: map[kueue.PodSetReference]int32{shape500: 3, shape600: 1},
			wantOrder:  []kueue.PodSetReference{shape500, shape600},
		},
		"zero ReplicaSets (MultiKueue manager) scales up from Deployment spec": {
			dep: &Deployment{
				Deployment:     makeDeployment(6, 0, 1, tpl500v1, appsv1.DeploymentStatus{}),
				activeWorkload: makeActiveWL(kueue.PodSet{Name: kueue.DefaultPodSetName, Template: tpl500v1, Count: 4}),
			},
			wantCounts: map[kueue.PodSetReference]int32{kueue.DefaultPodSetName: 6},
			wantOrder:  []kueue.PodSetReference{kueue.DefaultPodSetName},
		},
		"zero ReplicaSets (MultiKueue manager) scales down from Deployment spec": {
			dep: &Deployment{
				Deployment:     makeDeployment(2, 0, 1, tpl500v1, appsv1.DeploymentStatus{}),
				activeWorkload: makeActiveWL(kueue.PodSet{Name: kueue.DefaultPodSetName, Template: tpl500v1, Count: 4}),
			},
			wantCounts: map[kueue.PodSetReference]int32{kueue.DefaultPodSetName: 2},
			wantOrder:  []kueue.PodSetReference{kueue.DefaultPodSetName},
		},
		"zero ReplicaSets (MultiKueue manager) introduces new shape on template CPU change": {
			dep: &Deployment{
				Deployment:     makeDeployment(4, 0, 1, tpl600, appsv1.DeploymentStatus{}),
				activeWorkload: makeActiveWL(kueue.PodSet{Name: kueue.DefaultPodSetName, Template: tpl500v1, Count: 4}),
			},
			wantCounts: map[kueue.PodSetReference]int32{kueue.DefaultPodSetName: 0, shape600: 4},
			wantOrder:  []kueue.PodSetReference{kueue.DefaultPodSetName, shape600},
		},
		"reserved slice with only shape-2 names new shape shape-3 without reusing main": {
			dep: &Deployment{
				Deployment: makeDeployment(4, 0, 1, tpl700, appsv1.DeploymentStatus{}),
				replicaSets: []appsv1.ReplicaSet{
					makeRS("rs-v2", "h600", 3, tpl600),
					makeRS("rs-v3", "h700", 1, tpl700),
				},
				activeWorkload: makeActiveWL(kueue.PodSet{Name: shape600, Template: tpl600, Count: 4}),
			},
			wantCounts: map[kueue.PodSetReference]int32{shape600: 3, shape700: 1},
			wantOrder:  []kueue.PodSetReference{shape600, shape700},
		},
		"two new shapes in one reconcile are numbered oldest ReplicaSet first": {
			dep: &Deployment{
				Deployment: makeDeployment(4, 0, 1, tpl700, appsv1.DeploymentStatus{}),
				replicaSets: []appsv1.ReplicaSet{
					makeRS("rs-v1", "h500", 2, tpl500v1),
					makeRS("rs-v2", "h600", 1, tpl600),
					makeRS("rs-v3", "h700", 1, tpl700),
				},
				activeWorkload: makeActiveWL(kueue.PodSet{Name: shape500, Template: tpl500v1, Count: 4}),
			},
			wantCounts: map[kueue.PodSetReference]int32{shape500: 2, shape600: 1, shape700: 1},
			wantOrder:  []kueue.PodSetReference{shape500, shape600, shape700},
		},
		"3-way multi-shape rollover keeps all three shapes in admitted order": {
			dep: &Deployment{
				Deployment: makeDeployment(4, 0, 1, tpl700, appsv1.DeploymentStatus{}),
				replicaSets: []appsv1.ReplicaSet{
					makeRS("rs-v1", "h500", 2, tpl500v1),
					makeRS("rs-v2", "h600", 1, tpl600),
					makeRS("rs-v3", "h700", 1, tpl700),
				},
				activeWorkload: makeActiveWL(
					kueue.PodSet{Name: shape500, Template: tpl500v1, Count: 2},
					kueue.PodSet{Name: shape600, Template: tpl600, Count: 2},
				),
			},
			wantCounts: map[kueue.PodSetReference]int32{shape500: 2, shape600: 1, shape700: 1},
			wantOrder:  []kueue.PodSetReference{shape500, shape600, shape700},
		},
		"multi-shape rollover clamps drained shape with terminating ungated Pod": {
			dep: &Deployment{
				Deployment: makeDeployment(4, 0, 1, tpl700, appsv1.DeploymentStatus{}),
				replicaSets: []appsv1.ReplicaSet{
					makeRS("rs-v1", "h500", 3, tpl500v1),
					makeRS("rs-v2", "h600", 0, tpl600),
					makeRS("rs-v3", "h700", 1, tpl700),
				},
				pods: []*corev1.Pod{
					makeUngatedPod("p1", "rs-v1", shape500),
					makeUngatedPod("p2", "rs-v1", shape500),
					makeUngatedPod("p3", "rs-v1", shape500),
					func() *corev1.Pod {
						p := makeUngatedPod("p4-term", "rs-v2", shape600)
						now := metav1.Now()
						p.DeletionTimestamp = &now
						return p
					}(),
				},
				activeWorkload: makeActiveWL(
					kueue.PodSet{Name: shape500, Template: tpl500v1, Count: 3},
					kueue.PodSet{Name: shape600, Template: tpl600, Count: 1},
				),
			},
			wantCounts: map[kueue.PodSetReference]int32{shape500: 3, shape600: 1, shape700: 1},
			wantOrder:  []kueue.PodSetReference{shape500, shape600, shape700},
		},
		"rollover combined with scale-down drains unneeded middle shape": {
			dep: &Deployment{
				Deployment: makeDeployment(2, 0, 1, tpl700, appsv1.DeploymentStatus{}),
				replicaSets: []appsv1.ReplicaSet{
					makeRS("rs-v1", "h500", 1, tpl500v1),
					makeRS("rs-v2", "h600", 0, tpl600),
					makeRS("rs-v3", "h700", 1, tpl700),
				},
				activeWorkload: makeActiveWL(
					kueue.PodSet{Name: shape500, Template: tpl500v1, Count: 2},
					kueue.PodSet{Name: shape600, Template: tpl600, Count: 2},
				),
			},
			wantCounts: map[kueue.PodSetReference]int32{shape500: 1, shape600: 0, shape700: 1},
			wantOrder:  []kueue.PodSetReference{shape500, shape600, shape700},
		},
		"mid-rollout rollback to earlier shape grows S1 while shrinking S2": {
			dep: &Deployment{
				Deployment: makeDeployment(4, 0, 1, tpl500v1, appsv1.DeploymentStatus{}),
				replicaSets: []appsv1.ReplicaSet{
					makeRS("rs-v2", "h600", 1, tpl600),
					makeRS("rs-v1", "h500", 3, tpl500v1),
				},
				activeWorkload: makeActiveWL(
					kueue.PodSet{Name: shape500, Template: tpl500v1, Count: 2},
					kueue.PodSet{Name: shape600, Template: tpl600, Count: 2},
				),
			},
			wantCounts: map[kueue.PodSetReference]int32{shape500: 3, shape600: 1},
			wantOrder:  []kueue.PodSetReference{shape500, shape600},
		},
		"chained rollover drops previously drained shape while draining current shape": {
			dep: &Deployment{
				Deployment: makeDeployment(4, 0, 1, tpl700, appsv1.DeploymentStatus{}),
				replicaSets: []appsv1.ReplicaSet{
					makeRS("rs-v1", "h500", 0, tpl500v1),
					makeRS("rs-v2", "h600", 3, tpl600),
					makeRS("rs-v3", "h700", 1, tpl700),
				},
				activeWorkload: makeActiveWL(
					kueue.PodSet{Name: shape500, Template: tpl500v1, Count: 0},
					kueue.PodSet{Name: shape600, Template: tpl600, Count: 4},
				),
			},
			wantCounts: map[kueue.PodSetReference]int32{shape600: 3, shape700: 1},
			wantOrder:  []kueue.PodSetReference{shape600, shape700},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			got, err := tc.dep.buildPodSets()
			if err != nil {
				t.Fatalf("buildPodSets() error = %v", err)
			}
			if diff := cmp.Diff(tc.wantCounts, extractCounts(got)); diff != "" {
				t.Errorf("PodSets counts mismatch (-want,+got):\n%s", diff)
			}
			gotOrder := make([]kueue.PodSetReference, len(got))
			for i, ps := range got {
				gotOrder[i] = ps.Name
			}
			if diff := cmp.Diff(tc.wantOrder, gotOrder); diff != "" {
				t.Errorf("PodSets order mismatch (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestDecideCounts(t *testing.T) {
	type wantEntry struct {
		name  kueue.PodSetReference
		count int32
	}

	testCases := map[string]struct {
		shapes  []shape
		holdCap int32
		want    []wantEntry
	}{
		"dip with maxUnavailable holds admitted quota": {
			shapes: []shape{
				{name: "s1", wanted: 3, holdsQuota: 3, admitted: 4},
			},
			holdCap: 4,
			want:    []wantEntry{{name: "s1", count: 4}},
		},
		"surge rollout requests replacement above admitted": {
			shapes: []shape{
				{name: "s1", wanted: 5, holdsQuota: 4, admitted: 4},
			},
			holdCap: 5,
			want:    []wantEntry{{name: "s1", count: 5}},
		},
		"inter-step surge dip holds surge capacity": {
			shapes: []shape{
				{name: "s1", wanted: 4, holdsQuota: 4, admitted: 5},
			},
			holdCap: 5,
			want:    []wantEntry{{name: "s1", count: 5}},
		},
		"paused during a surge releases idle surge slot": {
			shapes: []shape{
				{name: "s1", wanted: 4, holdsQuota: 4, admitted: 5},
			},
			holdCap: 4,
			want:    []wantEntry{{name: "s1", count: 4}},
		},
		"scale to 0 releases quota immediately": {
			shapes: []shape{
				{name: "s1", wanted: 0, holdsQuota: 0, admitted: 5},
			},
			holdCap: 0,
			want:    []wantEntry{{name: "s1", count: 0}},
		},
		"scale to 0 while two ReplicaSets still draining holds only wanted": {
			shapes: []shape{
				{name: "s1", wanted: 2, holdsQuota: 2, admitted: 5},
			},
			holdCap: 0,
			want:    []wantEntry{{name: "s1", count: 2}},
		},
		"Recreate zero-replica gap holds admitted quota": {
			shapes: []shape{
				{name: "s1", wanted: 0, holdsQuota: 0, admitted: 4},
			},
			holdCap: 4,
			want:    []wantEntry{{name: "s1", count: 4}},
		},
		"three live shapes keep admitted order and append new shape": {
			shapes: []shape{
				{name: "s1", wanted: 2, holdsQuota: 2, admitted: 2},
				{name: "s2", wanted: 1, holdsQuota: 1, admitted: 2},
				{name: "s3", wanted: 1, holdsQuota: 0, admitted: 0},
			},
			holdCap: 4,
			want: []wantEntry{
				{name: "s1", count: 2},
				{name: "s2", count: 1},
				{name: "s3", count: 1},
			},
		},
		"rollback of a shape at count 0 grows it back while keeping active shape": {
			shapes: []shape{
				{name: "s1", wanted: 1, holdsQuota: 0, admitted: 0},
				{name: "s2", wanted: 3, holdsQuota: 3, admitted: 4},
			},
			holdCap: 4,
			want: []wantEntry{
				{name: "s1", count: 1},
				{name: "s2", count: 3},
			},
		},
		"slow-terminating Pod keeps quota on scale-down": {
			shapes: []shape{
				{name: "s1", wanted: 2, holdsQuota: 3, admitted: 4},
			},
			holdCap: 2,
			want:    []wantEntry{{name: "s1", count: 3}},
		},
		"slow-terminating Pod keeps quota on replacement slice": {
			shapes: []shape{
				{name: "s1", wanted: 2, holdsQuota: 3, admitted: 3},
				{name: "s2", wanted: 1, holdsQuota: 0, admitted: 0},
			},
			holdCap: 3,
			want: []wantEntry{
				{name: "s1", count: 3},
				{name: "s2", count: 1},
			},
		},
		"replacement drops shape already at count 0": {
			shapes: []shape{
				{name: "s1", wanted: 0, holdsQuota: 0, admitted: 0},
				{name: "s2", wanted: 4, holdsQuota: 3, admitted: 3},
			},
			holdCap: 4,
			want:    []wantEntry{{name: "s2", count: 4}},
		},
		"hold retains 0-count admitted shape for in-place scale-down": {
			shapes: []shape{
				{name: "s1", wanted: 0, holdsQuota: 0, admitted: 0},
				{name: "s2", wanted: 2, holdsQuota: 2, admitted: 4},
			},
			holdCap: 2,
			want: []wantEntry{
				{name: "s1", count: 0},
				{name: "s2", count: 2},
			},
		},
		"multi-shape hold tops up in admitted order never above admitted": {
			shapes: []shape{
				{name: "s1", wanted: 1, holdsQuota: 1, admitted: 2},
				{name: "s2", wanted: 1, holdsQuota: 1, admitted: 2},
			},
			holdCap: 3,
			want: []wantEntry{
				{name: "s1", count: 2},
				{name: "s2", count: 1},
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			gotDecided := decideCounts(tc.shapes, tc.holdCap)
			got := make([]wantEntry, len(gotDecided))
			for i, d := range gotDecided {
				got[i] = wantEntry{name: d.name, count: d.count}
			}
			if diff := cmp.Diff(tc.want, got, cmp.AllowUnexported(wantEntry{})); diff != "" {
				t.Errorf("decideCounts() mismatch (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestRenderPodSetsMaxPodSetsError(t *testing.T) {
	decided := make([]decidedShape, 0, jobframework.MaxPodSets)
	for i := range jobframework.MaxPodSets {
		decided = append(decided, decidedShape{
			name:  kueue.PodSetReference(fmt.Sprintf("ps-%02d", i)),
			count: 1,
		})
	}

	got, err := renderPodSets(decided, jobframework.MaxPodSets)
	if err != nil {
		t.Fatalf("renderPodSets(exact cap) unexpected error = %v", err)
	}
	if len(got) != jobframework.MaxPodSets {
		t.Fatalf("len(renderPodSets) = %d, want %d", len(got), jobframework.MaxPodSets)
	}

	decided = append(decided, decidedShape{name: "ps-overflow", count: 1})
	if _, err := renderPodSets(decided, jobframework.MaxPodSets); err == nil {
		t.Fatalf("renderPodSets(exceeding MaxPodSets) error = nil, want error")
	}
}

func TestReservedPodSetKeepsNameAcrossIgnoredFieldEdits(t *testing.T) {
	tplV1 := corev1.PodTemplateSpec{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:  "app",
				Image: "app:v1",
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")},
				},
			}},
		},
	}
	tplV2IgnoredFields := *tplV1.DeepCopy()
	tplV2IgnoredFields.Spec.Containers[0].Image = "app:v2"
	tplV2IgnoredFields.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "MODE", Value: "canary"}}
	tplV2IgnoredFields.Spec.Containers[0].Resources.Limits = corev1.ResourceList{
		corev1.ResourceCPU: resource.MustParse("1"),
	}

	tplV3NewShape := *tplV1.DeepCopy()
	tplV3NewShape.Spec.Containers[0].Image = "app:v3"
	tplV3NewShape.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU] = resource.MustParse("600m")

	const reservedName = kueue.PodSetReference("custom-ps")
	activeWl := utiltestingapi.MakeWorkload("wl", "ns").
		PodSets(kueue.PodSet{Name: reservedName, Template: cleanPodTemplate(tplV1), Count: 4}).
		Obj()

	dep := &Deployment{
		Deployment: &appsv1.Deployment{
			Name: "web", Namespace: "ns", Generation: 3,
			Spec: appsv1.DeploymentSpec{
				Replicas: new(int32(4)),
				Template: tplV2IgnoredFields,
			},
		},
		// Sorted oldest-first as produced by Load.
		replicaSets: []appsv1.ReplicaSet{
			{
				Name: "web-v1", Namespace: "ns",
				Spec: appsv1.ReplicaSetSpec{Replicas: new(int32(3)), Template: tplV1},
			},
			{
				Name: "web-v2", Namespace: "ns",
				Spec: appsv1.ReplicaSetSpec{Replicas: new(int32(1)), Template: tplV2IgnoredFields},
			},
		},
		activeWorkload: activeWl,
	}

	got, err := dep.buildPodSets()
	if err != nil {
		t.Fatalf("buildPodSets() error = %v", err)
	}
	if len(got) != 1 || got[0].Name != reservedName || got[0].Count != 4 {
		t.Fatalf("expected reserved PodSet name %q to stay unchanged, got %+v", reservedName, got)
	}
	if gotImg := got[0].Template.Spec.Containers[0].Image; gotImg != "app:v2" {
		t.Errorf("expected newest ReplicaSet template (app:v2), got %q", gotImg)
	}

	// Only when a ReplicaSet changes a scheduling-relevant field is a new PodSet
	// added (numbered shape-2, never reusing main), while the reserved PodSet
	// keeps its name.
	dep.replicaSets[1].Spec.Template = tplV3NewShape
	got, err = dep.buildPodSets()
	if err != nil {
		t.Fatalf("buildPodSets() error = %v", err)
	}
	if len(got) != 2 || got[0].Name != reservedName || got[0].Count != 3 || got[1].Name != "shape-2" || got[1].Count != 1 {
		t.Fatalf("unexpected PodSets after shape-changing rollout: %+v", got)
	}
}

func TestGetWorkloadNameExtraPartIsStateless(t *testing.T) {
	tpl := corev1.PodTemplateSpec{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:  "app",
				Image: "app:v1",
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")},
				},
			}},
		},
	}
	dep := &Deployment{
		Deployment: &appsv1.Deployment{
			Name: "web", Namespace: "ns", Generation: 4,
			Spec: appsv1.DeploymentSpec{Replicas: new(int32(3)), Template: tpl},
		},
		replicaSets: []appsv1.ReplicaSet{{
			Name: "web-h1", Namespace: "ns",
			Labels: map[string]string{appsv1.DefaultDeploymentUniqueLabelKey: "abc123"},
			Spec:   appsv1.ReplicaSetSpec{Replicas: new(int32(3)), Template: tpl},
		}},
	}
	// Without a reserved slice, GetWorkloadNameExtraPart returns g<generation>
	// regardless of whether ReplicaSets exist yet.
	if got, want := dep.GetWorkloadNameExtraPart(), "g4"; got != want {
		t.Errorf("GetWorkloadNameExtraPart() with RS1 = %q, want %q", got, want)
	}
	dep.replicaSets = nil
	if got, want := dep.GetWorkloadNameExtraPart(), "g4"; got != want {
		t.Errorf("GetWorkloadNameExtraPart() without RS1 = %q, want %q", got, want)
	}

	// Anchoring to activeWorkload UID/Name ensures retries are deterministic while
	// a newer active slice or a new Deployment generation (e.g. after a Finished
	// pending replacement) produces a distinct name.
	dep.activeWorkload = utiltestingapi.MakeWorkload("wl-1", "ns").
		UID("uid-1").
		PodSets(kueue.PodSet{Name: kueue.DefaultPodSetName, Template: tpl, Count: 2}).
		Obj()
	first := dep.GetWorkloadNameExtraPart()
	if retry := dep.GetWorkloadNameExtraPart(); retry != first {
		t.Fatalf("expected deterministic extra part on retry: got %q, want %q", retry, first)
	}
	if first != "g4-uid-1" {
		t.Errorf("GetWorkloadNameExtraPart() with activeWorkload UID = %q, want %q", first, "g4-uid-1")
	}

	// A generation bump against the same activeWorkload (for example after an
	// earlier pending replacement was Finished) produces a fresh name.
	dep.Generation = 5
	if got, want := dep.GetWorkloadNameExtraPart(), "g5-uid-1"; got != want {
		t.Errorf("GetWorkloadNameExtraPart() after generation bump = %q, want %q", got, want)
	}
	dep.Generation = 4

	dep.activeWorkload = utiltestingapi.MakeWorkload("wl-2", "ns").
		UID("uid-2").
		PodSets(kueue.PodSet{Name: kueue.DefaultPodSetName, Template: tpl, Count: 2}).
		Obj()
	second := dep.GetWorkloadNameExtraPart()
	if second != "g4-uid-2" {
		t.Errorf("GetWorkloadNameExtraPart() with second activeWorkload UID = %q, want %q", second, "g4-uid-2")
	}

	dep.activeWorkload = utiltestingapi.MakeWorkload("wl-3", "ns").
		PodSets(kueue.PodSet{Name: kueue.DefaultPodSetName, Template: tpl, Count: 2}).
		Obj()
	if got, want := dep.GetWorkloadNameExtraPart(), "g4-wl-3"; got != want {
		t.Errorf("GetWorkloadNameExtraPart() activeWorkload Name fallback = %q, want %q", got, want)
	}
}

func TestBuildPodSetsSpecOnly(t *testing.T) {
	makeTemplate := func(image, cpu string) corev1.PodTemplateSpec {
		return corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name:  "app",
					Image: image,
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse(cpu),
						},
					},
				}},
			},
		}
	}

	tpl500v1 := makeTemplate("app:v1", "500m")
	tpl500v2 := makeTemplate("app:v2", "500m")
	tpl600 := makeTemplate("app:v2", "600m")
	const (
		shape500 = kueue.DefaultPodSetName
		shape600 = kueue.PodSetReference("shape-2")
	)

	makeDep := func(replicas int32, tpl corev1.PodTemplateSpec) *appsv1.Deployment {
		return &appsv1.Deployment{
			Name: "web", Namespace: "ns",
			Spec: appsv1.DeploymentSpec{
				Replicas: new(replicas),
				Template: tpl,
			},
		}
	}
	makeActiveWL := func(ps ...kueue.PodSet) *kueue.Workload {
		return utiltestingapi.MakeWorkload("wl", "ns").PodSets(ps...).Obj()
	}

	cases := map[string]struct {
		dep        *Deployment
		wantCounts map[kueue.PodSetReference]int32
		wantOrder  []kueue.PodSetReference
	}{
		"no local RSs: scale-up updates desired shape": {
			dep: &Deployment{
				Deployment:     makeDep(4, tpl500v1),
				activeWorkload: makeActiveWL(kueue.PodSet{Name: shape500, Template: tpl500v1, Count: 2}),
			},
			wantCounts: map[kueue.PodSetReference]int32{shape500: 4},
			wantOrder:  []kueue.PodSetReference{shape500},
		},
		"no local RSs: scale-down shrinks in place": {
			dep: &Deployment{
				Deployment:     makeDep(2, tpl500v1),
				activeWorkload: makeActiveWL(kueue.PodSet{Name: shape500, Template: tpl500v1, Count: 4}),
			},
			wantCounts: map[kueue.PodSetReference]int32{shape500: 2},
			wantOrder:  []kueue.PodSetReference{shape500},
		},
		"no local RSs: same-shape image rollout keeps counts unchanged": {
			dep: &Deployment{
				Deployment:     makeDep(4, tpl500v2),
				activeWorkload: makeActiveWL(kueue.PodSet{Name: shape500, Template: tpl500v1, Count: 4}),
			},
			wantCounts: map[kueue.PodSetReference]int32{shape500: 4},
			wantOrder:  []kueue.PodSetReference{shape500},
		},
		"no local RSs: shape change zeroes old shape and adds new shape": {
			dep: &Deployment{
				Deployment:     makeDep(4, tpl600),
				activeWorkload: makeActiveWL(kueue.PodSet{Name: shape500, Template: tpl500v1, Count: 4}),
			},
			wantCounts: map[kueue.PodSetReference]int32{shape500: 0, shape600: 4},
			wantOrder:  []kueue.PodSetReference{shape500, shape600},
		},
		"no local RSs: subsequent scale-up drops old shape already at count 0": {
			dep: &Deployment{
				Deployment: makeDep(6, tpl600),
				activeWorkload: makeActiveWL(
					kueue.PodSet{Name: shape500, Template: tpl500v1, Count: 0},
					kueue.PodSet{Name: shape600, Template: tpl600, Count: 4},
				),
			},
			wantCounts: map[kueue.PodSetReference]int32{shape600: 6},
			wantOrder:  []kueue.PodSetReference{shape600},
		},
		"no local RSs: subsequent scale-down retains 0-count key to allow in-place update": {
			dep: &Deployment{
				Deployment: makeDep(2, tpl600),
				activeWorkload: makeActiveWL(
					kueue.PodSet{Name: shape500, Template: tpl500v1, Count: 0},
					kueue.PodSet{Name: shape600, Template: tpl600, Count: 4},
				),
			},
			wantCounts: map[kueue.PodSetReference]int32{shape500: 0, shape600: 2},
			wantOrder:  []kueue.PodSetReference{shape500, shape600},
		},
		"no local RSs: scale to zero keeps admitted shape keys at count 0": {
			dep: &Deployment{
				Deployment:     makeDep(0, tpl600),
				activeWorkload: makeActiveWL(kueue.PodSet{Name: shape500, Template: tpl500v1, Count: 4}),
			},
			wantCounts: map[kueue.PodSetReference]int32{shape500: 0},
			wantOrder:  []kueue.PodSetReference{shape500},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := tc.dep.buildPodSets()
			if err != nil {
				t.Fatalf("buildPodSets() error = %v", err)
			}
			gotCounts := make(map[kueue.PodSetReference]int32, len(got))
			gotOrder := make([]kueue.PodSetReference, len(got))
			for i, ps := range got {
				gotCounts[ps.Name] = ps.Count
				gotOrder[i] = ps.Name
			}
			if diff := cmp.Diff(tc.wantCounts, gotCounts); diff != "" {
				t.Errorf("PodSets counts mismatch (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantOrder, gotOrder); diff != "" {
				t.Errorf("PodSets order mismatch (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestEquivalentToWorkload(t *testing.T) {
	makeTemplate := func(image, cpu string) corev1.PodTemplateSpec {
		return corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name:  "app",
					Image: image,
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse(cpu),
						},
					},
				}},
			},
		}
	}
	tpl500v1 := makeTemplate("app:v1", "500m")
	tpl500v2 := makeTemplate("app:v2", "500m")
	tpl600 := makeTemplate("app:v2", "600m")

	baseWl := func() *kueue.Workload {
		return utiltestingapi.MakeWorkload("wl1", "ns").
			ControllerReference(gvk, "web", "dep-uid").
			PodSets(kueue.PodSet{Name: kueue.DefaultPodSetName, Template: tpl500v1, Count: 4}).
			Obj()
	}

	cases := map[string]struct {
		dep  *Deployment
		wl   *kueue.Workload
		want bool
	}{
		"same shape after image-only update and replica change is equivalent": {
			dep: &Deployment{Deployment: &appsv1.Deployment{
				Name: "web", Namespace: "ns", UID: "dep-uid",
				Spec: appsv1.DeploymentSpec{Replicas: new(int32(2)), Template: tpl500v2},
			}},
			wl:   baseWl(),
			want: true,
		},
		"matches by scheduling shape regardless of PodSet name": {
			dep: &Deployment{Deployment: &appsv1.Deployment{
				Name: "web", Namespace: "ns", UID: "dep-uid",
				Spec: appsv1.DeploymentSpec{Replicas: new(int32(4)), Template: tpl500v2},
			}},
			wl: utiltestingapi.MakeWorkload("wl1", "ns").
				ControllerReference(gvk, "web", "dep-uid").
				PodSets(kueue.PodSet{Name: "custom-ps", Template: tpl500v1, Count: 4}).
				Obj(),
			want: true,
		},
		"different scheduling shape is not equivalent": {
			dep: &Deployment{Deployment: &appsv1.Deployment{
				Name: "web", Namespace: "ns", UID: "dep-uid",
				Spec: appsv1.DeploymentSpec{Replicas: new(int32(4)), Template: tpl600},
			}},
			wl:   baseWl(),
			want: false,
		},
		"drained zero-count shape in workload is still equivalent": {
			dep: &Deployment{Deployment: &appsv1.Deployment{
				Name: "web", Namespace: "ns", UID: "dep-uid",
				Spec: appsv1.DeploymentSpec{Replicas: new(int32(4)), Template: tpl500v1},
			}},
			wl: utiltestingapi.MakeWorkload("wl2", "ns").
				ControllerReference(gvk, "web", "dep-uid").
				PodSets(
					kueue.PodSet{Name: kueue.DefaultPodSetName, Template: tpl500v1, Count: 0},
					kueue.PodSet{Name: "shape-2", Template: tpl600, Count: 4},
				).
				Obj(),
			want: true,
		},
		"scaled-to-zero deployment with different shape is equivalent": {
			dep: &Deployment{Deployment: &appsv1.Deployment{
				Name: "web", Namespace: "ns", UID: "dep-uid",
				Spec: appsv1.DeploymentSpec{Replicas: new(int32(0)), Template: tpl600},
			}},
			wl: utiltestingapi.MakeWorkload("wl1", "ns").
				ControllerReference(gvk, "web", "dep-uid").
				PodSets(kueue.PodSet{Name: kueue.DefaultPodSetName, Template: tpl500v1, Count: 0}).
				Obj(),
			want: true,
		},
		"scaled-to-zero deployment matches zero-count PodSet": {
			dep: &Deployment{Deployment: &appsv1.Deployment{
				Name: "web", Namespace: "ns", UID: "dep-uid",
				Spec: appsv1.DeploymentSpec{Replicas: new(int32(0)), Template: tpl500v1},
			}},
			wl: utiltestingapi.MakeWorkload("wl1", "ns").
				ControllerReference(gvk, "web", "dep-uid").
				PodSets(kueue.PodSet{Name: kueue.DefaultPodSetName, Template: tpl500v1, Count: 0}).
				Obj(),
			want: true,
		},
		"transient scale-to-zero handover lag (all-zero workload, desired > 0) stays equivalent": {
			dep: &Deployment{Deployment: &appsv1.Deployment{
				Name: "web", Namespace: "ns", UID: "dep-uid",
				Spec: appsv1.DeploymentSpec{Replicas: new(int32(4)), Template: tpl500v1},
			}},
			wl: utiltestingapi.MakeWorkload("wl1", "ns").
				ControllerReference(gvk, "web", "dep-uid").
				PodSets(kueue.PodSet{Name: kueue.DefaultPodSetName, Template: tpl500v1, Count: 0}).
				Obj(),
			want: true,
		},
		"different owner UID is not equivalent": {
			dep: &Deployment{Deployment: &appsv1.Deployment{
				Name: "web", Namespace: "ns", UID: "other-uid",
				Spec: appsv1.DeploymentSpec{Replicas: new(int32(4)), Template: tpl500v1},
			}},
			wl:   baseWl(),
			want: false,
		},
		"missing controller ref is not equivalent": {
			dep: &Deployment{Deployment: &appsv1.Deployment{
				Name: "web", Namespace: "ns", UID: "dep-uid",
				Spec: appsv1.DeploymentSpec{Replicas: new(int32(4)), Template: tpl500v1},
			}},
			wl:   utiltestingapi.MakeWorkload("wl1", "ns").PodSets(kueue.PodSet{Name: kueue.DefaultPodSetName, Template: tpl500v1, Count: 4}).Obj(),
			want: false,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := tc.dep.EquivalentToWorkload(t.Context(), nil, tc.wl)
			if err != nil {
				t.Fatalf("EquivalentToWorkload() error = %v", err)
			}
			if got != tc.want {
				t.Errorf("EquivalentToWorkload() = %v, want %v", got, tc.want)
			}
		})
	}
}
