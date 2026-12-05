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
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
)

func TestSameSchedulingShape(t *testing.T) {
	baseSpec := func() *corev1.PodSpec {
		return &corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:  "app",
				Image: "app:v1",
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("500m"),
					},
				},
			}},
		}
	}

	if !SameSchedulingShape(nil, nil) {
		t.Error("SameSchedulingShape(nil, nil) = false, want true")
	}
	if SameSchedulingShape(baseSpec(), nil) || SameSchedulingShape(nil, baseSpec()) {
		t.Error("SameSchedulingShape with one nil spec = true, want false")
	}

	sameCases := map[string]func(*corev1.PodSpec){
		"image change": func(s *corev1.PodSpec) {
			s.Containers[0].Image = "app:v2"
		},
		"env change": func(s *corev1.PodSpec) {
			s.Containers[0].Env = []corev1.EnvVar{{Name: "FOO", Value: "bar"}}
		},
		"limits-only matches equivalent requests": func(s *corev1.PodSpec) {
			s.Containers[0].Resources.Requests = nil
			s.Containers[0].Resources.Limits = corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("500m"),
			}
		},
		"limit added when request already set": func(s *corev1.PodSpec) {
			s.Containers[0].Resources.Limits = corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("1"),
			}
		},
		"equivalent canonical quantity (500m vs 0.5)": func(s *corev1.PodSpec) {
			s.Containers[0].Resources.Requests[corev1.ResourceCPU] = resource.MustParse("0.5")
		},
		"empty vs nil maps, slices, Affinity and Resources": func(s *corev1.PodSpec) {
			s.NodeSelector = map[string]string{}
			s.Tolerations = []corev1.Toleration{}
			s.ResourceClaims = []corev1.PodResourceClaim{}
			s.InitContainers = []corev1.Container{}
			s.Affinity = &corev1.Affinity{}
			s.Resources = &corev1.ResourceRequirements{}
		},
	}
	for name, mutate := range sameCases {
		t.Run("same/"+name, func(t *testing.T) {
			spec := baseSpec()
			mutate(spec)
			if !SameSchedulingShape(baseSpec(), spec) {
				t.Errorf("SameSchedulingShape() = false, want true")
			}
		})
	}

	diffCases := map[string]func(*corev1.PodSpec){
		"cpu request increase": func(s *corev1.PodSpec) {
			s.Containers[0].Resources.Requests[corev1.ResourceCPU] = resource.MustParse("600m")
		},
		"limit added for resource without request": func(s *corev1.PodSpec) {
			s.Containers[0].Resources.Limits = corev1.ResourceList{
				corev1.ResourceMemory: resource.MustParse("128Mi"),
			}
		},
		"nodeSelector added": func(s *corev1.PodSpec) {
			s.NodeSelector = map[string]string{"pool": "gpu"}
		},
		"toleration added": func(s *corev1.PodSpec) {
			s.Tolerations = []corev1.Toleration{{Key: "gpu", Operator: corev1.TolerationOpExists}}
		},
		"priorityClassName changed": func(s *corev1.PodSpec) {
			s.PriorityClassName = "high"
		},
		"runtimeClassName changed": func(s *corev1.PodSpec) {
			s.RuntimeClassName = new("gvisor")
		},
		"container ports changed": func(s *corev1.PodSpec) {
			s.Containers[0].Ports = []corev1.ContainerPort{{ContainerPort: 8080}}
		},
		"topologySpreadConstraints changed": func(s *corev1.PodSpec) {
			s.TopologySpreadConstraints = []corev1.TopologySpreadConstraint{{
				MaxSkew:           1,
				TopologyKey:       "topology.kubernetes.io/zone",
				WhenUnsatisfiable: corev1.DoNotSchedule,
			}}
		},
		"pod-level resources added": func(s *corev1.PodSpec) {
			s.Resources = &corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
			}
		},
	}
	for name, mutate := range diffCases {
		t.Run("diff/"+name, func(t *testing.T) {
			spec := baseSpec()
			mutate(spec)
			if SameSchedulingShape(baseSpec(), spec) {
				t.Errorf("SameSchedulingShape() = true, want false")
			}
		})
	}

	t.Run("same/limits-only vs requests+limits", func(t *testing.T) {
		limitsOnly := baseSpec()
		limitsOnly.Containers[0].Resources = corev1.ResourceRequirements{
			Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")},
		}
		reqAndLimits := baseSpec()
		reqAndLimits.Containers[0].Resources.Limits = corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("1"),
		}
		if !SameSchedulingShape(limitsOnly, reqAndLimits) {
			t.Errorf("SameSchedulingShape() = false, want true")
		}
	})

	t.Run("diff/native sidecar restartPolicy toggle", func(t *testing.T) {
		initSpec := baseSpec()
		initSpec.InitContainers = []corev1.Container{{
			Name: "helper",
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")},
			},
		}}
		sidecarSpec := initSpec.DeepCopy()
		sidecarSpec.InitContainers[0].RestartPolicy = new(corev1.ContainerRestartPolicyAlways)
		if SameSchedulingShape(initSpec, sidecarSpec) {
			t.Errorf("SameSchedulingShape() = true, want false")
		}
	})
}

func TestOwnerUID(t *testing.T) {
	cases := map[string]struct {
		dep  *appsv1.Deployment
		want types.UID
	}{
		"local deployment uses own UID": {
			dep: &appsv1.Deployment{
				UID: "local-uid",
			},
			want: "local-uid",
		},
		"MultiKueue remote deployment uses origin UID annotation": {
			dep: &appsv1.Deployment{
				UID:         "worker-uid",
				Labels:      map[string]string{kueue.MultiKueueOriginLabel: "manager"},
				Annotations: map[string]string{kueue.MultiKueueOriginUIDAnnotation: "manager-uid"},
			},
			want: "manager-uid",
		},
		"origin UID annotation ignored without MultiKueueOriginLabel": {
			dep: &appsv1.Deployment{
				UID:         "local-uid",
				Annotations: map[string]string{kueue.MultiKueueOriginUIDAnnotation: "spoofed-uid"},
			},
			want: "local-uid",
		},
		"empty origin UID falls back to deployment UID": {
			dep: &appsv1.Deployment{
				UID:         "worker-uid",
				Labels:      map[string]string{kueue.MultiKueueOriginLabel: "manager"},
				Annotations: map[string]string{kueue.MultiKueueOriginUIDAnnotation: ""},
			},
			want: "worker-uid",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := OwnerUID(tc.dep); got != tc.want {
				t.Errorf("OwnerUID() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFindPodSetByShape(t *testing.T) {
	specFor := func(cpu string) corev1.PodSpec {
		return corev1.PodSpec{
			Containers: []corev1.Container{{
				Name: "app",
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu)},
				},
			}},
		}
	}
	spec500 := specFor("500m")
	spec600 := specFor("600m")

	if got := FindPodSetByShape(nil, &spec500); got != nil {
		t.Fatalf("FindPodSetByShape(nil, ...) = %v, want nil", got)
	}

	wl := &kueue.Workload{
		Spec: kueue.WorkloadSpec{
			PodSets: []kueue.PodSet{
				{Name: "main", Count: 0, Template: corev1.PodTemplateSpec{Spec: spec500}},
				{Name: "shape-2", Count: 3, Template: corev1.PodTemplateSpec{Spec: spec500}},
			},
		},
	}
	if got := FindPodSetByShape(wl, &spec500); got == nil || got.Name != "shape-2" {
		t.Errorf("FindPodSetByShape(prefer non-zero) = %v, want shape-2", got)
	}
	if got := FindPodSetByShape(wl, &spec600); got != nil {
		t.Errorf("FindPodSetByShape(no match) = %v, want nil", got)
	}

	wlZeroOnly := &kueue.Workload{
		Spec: kueue.WorkloadSpec{
			PodSets: []kueue.PodSet{
				{Name: "main", Count: 0, Template: corev1.PodTemplateSpec{Spec: spec500}},
			},
		},
	}
	if got := FindPodSetByShape(wlZeroOnly, &spec500); got == nil || got.Name != "main" {
		t.Errorf("FindPodSetByShape(zero fallback) = %v, want main", got)
	}
}

func TestCompareReplicaSetsNewestFirst(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	makeRS := func(rev string, created time.Time) *appsv1.ReplicaSet {
		return &appsv1.ReplicaSet{
			CreationTimestamp: metav1.NewTime(created),
			Annotations:       map[string]string{DeploymentRevisionAnnotation: rev},
		}
	}

	if got := CompareReplicaSetsNewestFirst(makeRS("2", now.Add(-time.Minute)), makeRS("1", now)); got >= 0 {
		t.Errorf("higher revision should sort first, got %d", got)
	}
	if got := CompareReplicaSetsNewestFirst(makeRS("1", now), makeRS("1", now.Add(-time.Minute))); got >= 0 {
		t.Errorf("newer creation time should sort first on equal revision, got %d", got)
	}
	if got := CompareReplicaSetsNewestFirst(makeRS("1", now), makeRS("1", now)); got != 0 {
		t.Errorf("equal revision and creation time should return 0, got %d", got)
	}
	if got := CompareReplicaSetsNewestFirst(nil, makeRS("1", now)); got <= 0 {
		t.Errorf("nil RS should sort after non-nil RS, got %d", got)
	}
	if got := CompareReplicaSetsNewestFirst(makeRS("1", now), nil); got >= 0 {
		t.Errorf("non-nil RS should sort before nil RS, got %d", got)
	}
	if got := CompareReplicaSetsNewestFirst(nil, nil); got != 0 {
		t.Errorf("nil vs nil should return 0, got %d", got)
	}
}
