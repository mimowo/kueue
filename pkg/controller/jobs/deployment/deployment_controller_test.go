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
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	deploymentconstants "sigs.k8s.io/kueue/pkg/controller/jobs/deployment/constants"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestDeploymentPodsReady(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	makeReadyPods := func(ps kueue.PodSetReference, readyCount, notReadyCount int) []*corev1.Pod {
		pods := make([]*corev1.Pod, 0, readyCount+notReadyCount)
		for i := range readyCount {
			pods = append(pods, &corev1.Pod{
				Name:      fmt.Sprintf("%s-ready-%d", ps, i),
				Namespace: "ns",
				Labels:    map[string]string{constants.PodSetLabel: string(ps)},
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				},
			})
		}
		for i := range notReadyCount {
			pods = append(pods, &corev1.Pod{
				Name:      fmt.Sprintf("%s-notready-%d", ps, i),
				Namespace: "ns",
				Labels:    map[string]string{constants.PodSetLabel: string(ps)},
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}},
				},
			})
		}
		return pods
	}

	makeAdmittedWL := func(psCounts map[kueue.PodSetReference]int32) *kueue.Workload {
		podSets := make([]kueue.PodSet, 0, len(psCounts))
		psas := make([]kueue.PodSetAssignment, 0, len(psCounts))
		for name, count := range psCounts {
			podSets = append(podSets, *utiltestingapi.MakePodSet(name, int(count)).Obj())
			psas = append(psas, utiltestingapi.MakePodSetAssignment(name).Count(count).Obj())
		}
		return utiltestingapi.MakeWorkload("wl", "ns").
			PodSets(podSets...).
			ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(psas...).Obj(), now).
			AdmittedAt(true, now).
			Obj()
	}

	rollingDep := func(replicas int32, maxSurge, maxUnavailable *intstr.IntOrString) *appsv1.Deployment {
		var ru *appsv1.RollingUpdateDeployment
		if maxSurge != nil || maxUnavailable != nil {
			ru = &appsv1.RollingUpdateDeployment{MaxSurge: maxSurge, MaxUnavailable: maxUnavailable}
		}
		return &appsv1.Deployment{
			Name: "web", Namespace: "ns",
			Spec: appsv1.DeploymentSpec{
				Replicas: new(replicas),
				Strategy: appsv1.DeploymentStrategy{
					Type:          appsv1.RollingUpdateDeploymentStrategyType,
					RollingUpdate: ru,
				},
			},
		}
	}

	recreateDep := func(replicas int32) *appsv1.Deployment {
		return &appsv1.Deployment{
			Name: "web", Namespace: "ns",
			Spec: appsv1.DeploymentSpec{
				Replicas: new(replicas),
				Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
			},
		}
	}

	const (
		ps1 = kueue.PodSetReference("ps-v1")
		ps2 = kueue.PodSetReference("ps-v2")
	)

	testCases := map[string]struct {
		dep  *Deployment
		wl   *kueue.Workload
		want bool
	}{
		"initial startup with 0 ready pods is not ready": {
			dep: &Deployment{
				Deployment: rollingDep(4, new(intstr.FromInt32(0)), new(intstr.FromInt32(1))),
				pods:       makeReadyPods(ps1, 0, 4),
			},
			wl:   makeAdmittedWL(map[kueue.PodSetReference]int32{ps1: 4}),
			want: false,
		},
		"broken rolling update with maxUnavailable=1 keeps 3/4 ready -> PodsReady true": {
			dep: &Deployment{
				Deployment: rollingDep(4, new(intstr.FromInt32(0)), new(intstr.FromInt32(1))),
				pods:       makeReadyPods(ps1, 3, 1),
			},
			wl:   makeAdmittedWL(map[kueue.PodSetReference]int32{ps1: 4}),
			want: true,
		},
		"broken rolling update falling below floor (2/4 with maxUnavailable=1) -> PodsReady false": {
			dep: &Deployment{
				Deployment: rollingDep(4, new(intstr.FromInt32(0)), new(intstr.FromInt32(1))),
				pods:       makeReadyPods(ps1, 2, 2),
			},
			wl:   makeAdmittedWL(map[kueue.PodSetReference]int32{ps1: 4}),
			want: false,
		},
		"broken surge rollout (maxSurge=1, maxUnavailable=0, granted=5, 4 ready) -> PodsReady true": {
			dep: &Deployment{
				Deployment: rollingDep(4, new(intstr.FromInt32(1)), new(intstr.FromInt32(0))),
				pods:       makeReadyPods(ps1, 4, 1),
			},
			wl:   makeAdmittedWL(map[kueue.PodSetReference]int32{ps1: 5}),
			want: true,
		},
		"broken multi-shape rollout (maxUnavailable=1, granted={ps1:3, ps2:1}, 3 ready) -> PodsReady true": {
			dep: &Deployment{
				Deployment: rollingDep(4, new(intstr.FromInt32(0)), new(intstr.FromInt32(1))),
				pods:       append(makeReadyPods(ps1, 3, 0), makeReadyPods(ps2, 0, 1)...),
			},
			wl:   makeAdmittedWL(map[kueue.PodSetReference]int32{ps1: 3, ps2: 1}),
			want: true,
		},
		"default rolling update (25% maxUnavailable rounded down: 4 -> floor 3) with 3 ready -> true": {
			dep: &Deployment{
				Deployment: rollingDep(4, nil, nil),
				pods:       makeReadyPods(ps1, 3, 1),
			},
			wl:   makeAdmittedWL(map[kueue.PodSetReference]int32{ps1: 4}),
			want: true,
		},
		"maxUnavailable=100% still requires at least 1 ready pod": {
			dep: &Deployment{
				Deployment: rollingDep(4, new(intstr.FromInt32(0)), new(intstr.FromString("100%"))),
				pods:       makeReadyPods(ps1, 0, 4),
			},
			wl:   makeAdmittedWL(map[kueue.PodSetReference]int32{ps1: 4}),
			want: false,
		},
		"maxUnavailable=100% with 1 ready pod -> true": {
			dep: &Deployment{
				Deployment: rollingDep(4, new(intstr.FromInt32(0)), new(intstr.FromString("100%"))),
				pods:       makeReadyPods(ps1, 1, 3),
			},
			wl:   makeAdmittedWL(map[kueue.PodSetReference]int32{ps1: 4}),
			want: true,
		},
		"Recreate requires full granted count": {
			dep: &Deployment{
				Deployment: recreateDep(4),
				pods:       makeReadyPods(ps1, 3, 1),
			},
			wl:   makeAdmittedWL(map[kueue.PodSetReference]int32{ps1: 4}),
			want: false,
		},
		"Recreate with all 4 ready -> true": {
			dep: &Deployment{
				Deployment: recreateDep(4),
				pods:       makeReadyPods(ps1, 4, 0),
			},
			wl:   makeAdmittedWL(map[kueue.PodSetReference]int32{ps1: 4}),
			want: true,
		},
		"desired zero is always ready": {
			dep: &Deployment{
				Deployment: rollingDep(0, new(intstr.FromInt32(0)), new(intstr.FromInt32(1))),
			},
			wl:   makeAdmittedWL(map[kueue.PodSetReference]int32{ps1: 0}),
			want: true,
		},
		"MultiKueue paused worker-status annotation satisfies readiness with no local pods": {
			dep: func() *Deployment {
				d := rollingDep(4, new(intstr.FromInt32(0)), new(intstr.FromInt32(1)))
				d.Spec.Paused = true
				d.Annotations = map[string]string{
					deploymentconstants.WorkerStatusAnnotation: `{"replicas":4,"updatedReplicas":4,"readyReplicas":3,"availableReplicas":3}`,
				}
				return &Deployment{Deployment: d}
			}(),
			wl:   makeAdmittedWL(map[kueue.PodSetReference]int32{ps1: 4}),
			want: true,
		},
		"MultiKueue paused worker-status annotation below floor is not ready": {
			dep: func() *Deployment {
				d := rollingDep(4, new(intstr.FromInt32(0)), new(intstr.FromInt32(1)))
				d.Spec.Paused = true
				d.Annotations = map[string]string{
					deploymentconstants.WorkerStatusAnnotation: `{"replicas":4,"updatedReplicas":4,"readyReplicas":2,"availableReplicas":2}`,
				}
				return &Deployment{Deployment: d}
			}(),
			wl:   makeAdmittedWL(map[kueue.PodSetReference]int32{ps1: 4}),
			want: false,
		},
		"MultiKueue paused malformed worker-status annotation counts as 0 ready": {
			dep: func() *Deployment {
				d := rollingDep(4, new(intstr.FromInt32(0)), new(intstr.FromInt32(1)))
				d.Spec.Paused = true
				d.Annotations = map[string]string{
					deploymentconstants.WorkerStatusAnnotation: `not-json`,
				}
				return &Deployment{Deployment: d}
			}(),
			wl:   makeAdmittedWL(map[kueue.PodSetReference]int32{ps1: 4}),
			want: false,
		},
		"unpaused Deployment ignores worker-status annotation and uses local pods (not ready)": {
			dep: func() *Deployment {
				d := rollingDep(4, new(intstr.FromInt32(0)), new(intstr.FromInt32(1)))
				d.Annotations = map[string]string{
					deploymentconstants.WorkerStatusAnnotation: `{"replicas":4,"updatedReplicas":4,"readyReplicas":4,"availableReplicas":4}`,
				}
				return &Deployment{Deployment: d, pods: makeReadyPods(ps1, 0, 4)}
			}(),
			wl:   makeAdmittedWL(map[kueue.PodSetReference]int32{ps1: 4}),
			want: false,
		},
		"unpaused Deployment ignores worker-status annotation and uses local pods (ready)": {
			dep: func() *Deployment {
				d := rollingDep(4, new(intstr.FromInt32(0)), new(intstr.FromInt32(1)))
				d.Annotations = map[string]string{
					deploymentconstants.WorkerStatusAnnotation: `{"replicas":4,"updatedReplicas":4,"readyReplicas":0,"availableReplicas":0}`,
				}
				return &Deployment{Deployment: d, pods: makeReadyPods(ps1, 4, 0)}
			}(),
			wl:   makeAdmittedWL(map[kueue.PodSetReference]int32{ps1: 4}),
			want: true,
		},
		"paused single-cluster Deployment without worker-status annotation counts local pods": {
			dep: func() *Deployment {
				d := rollingDep(4, new(intstr.FromInt32(0)), new(intstr.FromInt32(1)))
				d.Spec.Paused = true
				return &Deployment{Deployment: d, pods: makeReadyPods(ps1, 4, 0)}
			}(),
			wl:   makeAdmittedWL(map[kueue.PodSetReference]int32{ps1: 4}),
			want: true,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			got := tc.dep.PodsReady(t.Context(), nil, jobframework.WithWorkload(tc.wl))
			if got != tc.want {
				t.Errorf("PodsReady() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDeploymentStopParallelEviction(t *testing.T) {
	now := metav1.Now()
	p1 := &corev1.Pod{Name: "p1", Namespace: "ns"}
	p2 := &corev1.Pod{Name: "p2", Namespace: "ns"}
	pMissing := &corev1.Pod{Name: "p-missing", Namespace: "ns"}
	pGated := &corev1.Pod{
		Name: "p-gated", Namespace: "ns",
		Spec: corev1.PodSpec{SchedulingGates: []corev1.PodSchedulingGate{{Name: kueue.ElasticJobSchedulingGate}}},
	}
	pTerminating := &corev1.Pod{
		Name: "p-terminating", Namespace: "ns",
		DeletionTimestamp: &now,
	}
	pSucceeded := &corev1.Pod{
		Name: "p-succeeded", Namespace: "ns",
		Status: corev1.PodStatus{Phase: corev1.PodSucceeded},
	}

	var (
		mu      sync.Mutex
		evicted []string
	)
	cli := utiltesting.NewClientBuilder().
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceCreate: func(_ context.Context, _ client.Client, subResourceName string, obj client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
				if subResourceName != "eviction" {
					return fmt.Errorf("unexpected subresource %q", subResourceName)
				}
				if obj.GetName() == pMissing.Name {
					return apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, obj.GetName())
				}
				mu.Lock()
				evicted = append(evicted, obj.GetName())
				mu.Unlock()
				return nil
			},
		}).
		Build()

	dep := &Deployment{
		Deployment: &appsv1.Deployment{Name: "web", Namespace: "ns"},
		pods:       []*corev1.Pod{p1, p2, pMissing, pGated, pTerminating, pSucceeded},
	}

	stoppedNow, err := dep.Stop(t.Context(), cli, nil, jobframework.StopReasonWorkloadEvicted, "evicted")
	if err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if !stoppedNow {
		t.Errorf("Stop() stoppedNow = false, want true")
	}
	slices.Sort(evicted)
	if diff := cmp.Diff([]string{"p1", "p2"}, evicted); diff != "" {
		t.Errorf("evicted pods mismatch (-want,+got):\n%s", diff)
	}
}
