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
	"testing"

	"github.com/google/go-cmp/cmp"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/component-base/featuregate"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	deploymentconstants "sigs.k8s.io/kueue/pkg/controller/jobs/deployment/constants"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingdeployment "sigs.k8s.io/kueue/pkg/util/testingjobs/deployment"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

func TestReplicaSetPodSetsAndFinished(t *testing.T) {
	activePod := *testingpod.MakePod("p-active", "ns").Obj()
	gatedPod := *testingpod.MakePod("p-gated", "ns").Gate(kueue.ElasticJobSchedulingGate).Obj()
	terminatedPod := *testingpod.MakePod("p-done", "ns").StatusPhase(corev1.PodSucceeded).Obj()

	testCases := map[string]struct {
		replicas     int32
		pods         []corev1.Pod
		wantCount    int32
		wantActive   bool
		wantFinished bool
	}{
		"steady state": {
			replicas:   4,
			pods:       []corev1.Pod{activePod, activePod, activePod, activePod},
			wantCount:  4,
			wantActive: true,
		},
		"scale down keeps quota for remaining active ungated pods": {
			replicas:   2,
			pods:       []corev1.Pod{activePod, activePod, activePod, gatedPod, terminatedPod},
			wantCount:  3,
			wantActive: true,
		},
		"all gated pods do not count as active": {
			replicas:   2,
			pods:       []corev1.Pod{gatedPod, gatedPod},
			wantCount:  2,
			wantActive: false,
		},
		"scaled to zero with active pod is not finished yet": {
			replicas:     0,
			pods:         []corev1.Pod{activePod},
			wantCount:    1,
			wantActive:   true,
			wantFinished: false,
		},
		"scaled to zero with no active pods finishes": {
			replicas:     0,
			pods:         []corev1.Pod{gatedPod, terminatedPod},
			wantCount:    0,
			wantActive:   false,
			wantFinished: true,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			rs := &ReplicaSet{
				ReplicaSet: &appsv1.ReplicaSet{
					Name: "web-rs1", Namespace: "ns", UID: "rs-uid",
					Spec: appsv1.ReplicaSetSpec{
						Replicas: new(tc.replicas),
					},
				},
				pods: tc.pods,
			}

			podSets, err := rs.PodSets(t.Context(), nil)
			if err != nil {
				t.Fatalf("PodSets() error = %v", err)
			}
			if len(podSets) != 1 || podSets[0].Name != kueue.DefaultPodSetName || podSets[0].Count != tc.wantCount {
				t.Errorf("PodSets() = %+v, want single %q PodSet with count %d", podSets, kueue.DefaultPodSetName, tc.wantCount)
			}
			if got := rs.IsActive(); got != tc.wantActive {
				t.Errorf("IsActive() = %v, want %v", got, tc.wantActive)
			}
			_, _, gotFinished := rs.Finished(t.Context())
			if gotFinished != tc.wantFinished {
				t.Errorf("Finished() = %v, want %v", gotFinished, tc.wantFinished)
			}
			wantSlice := jobframework.GetWorkloadNameForOwnerWithGVK("web-rs1", "rs-uid", deploymentconstants.ReplicaSetGVK)
			if got := rs.WorkloadSliceName(); got != wantSlice {
				t.Errorf("WorkloadSliceName() = %q, want %q", got, wantSlice)
			}
		})
	}
}

func TestReplicaSetLoad(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)

	makeRS := func(name string, depUID types.UID) *appsv1.ReplicaSet {
		rs := &appsv1.ReplicaSet{
			Name:      name,
			Namespace: "ns",
			UID:       types.UID(name + "-uid"),
			Spec:      appsv1.ReplicaSetSpec{Replicas: new(int32(2))},
		}
		if depUID != "" {
			rs.OwnerReferences = []metav1.OwnerReference{{
				APIVersion: appsv1.SchemeGroupVersion.String(),
				Kind:       "Deployment",
				Name:       "web",
				UID:        depUID,
				Controller: new(true),
			}}
		}
		return rs
	}

	testCases := map[string]struct {
		featureGates map[featuregate.Feature]bool
		objects      []client.Object
		wantSkip     bool
		wantFinalize bool
		wantQueue    string
		wantPriority string
		wantPodCount int
	}{
		"skips when ElasticDeployments gate is disabled": {
			featureGates: map[featuregate.Feature]bool{features.ElasticDeployments: false},
			objects: []client.Object{
				testingdeployment.MakeDeployment("web", "ns").UID("dep-uid").Queue("lq").
					SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).Obj(),
				makeRS("web-rs", "dep-uid"),
			},
			wantSkip: true,
		},
		"skips non-elastic deployment ReplicaSet": {
			featureGates: map[featuregate.Feature]bool{features.ElasticDeployments: true},
			objects: []client.Object{
				testingdeployment.MakeDeployment("web", "ns").UID("dep-uid").Queue("lq").Obj(),
				makeRS("web-rs", "dep-uid"),
			},
			wantSkip: true,
		},
		"loads elastic deployment ReplicaSet and syncs Deployment labels in memory": {
			featureGates: map[featuregate.Feature]bool{features.ElasticDeployments: true},
			objects: []client.Object{
				testingdeployment.MakeDeployment("web", "ns").UID("dep-uid").Queue("lq").
					Label(controllerconstants.WorkloadPriorityClassLabel, "high").
					SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).Obj(),
				makeRS("web-rs", "dep-uid"),
				testingpod.MakePod("web-rs-p1", "ns").OwnerReference("web-rs", deploymentconstants.ReplicaSetGVK).Obj(),
			},
			wantQueue:    "lq",
			wantPriority: "high",
			wantPodCount: 1,
		},
		"finalizes deleted ReplicaSet when gate is enabled": {
			featureGates: map[featuregate.Feature]bool{features.ElasticDeployments: true},
			wantFinalize: true,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			// Ensure owned Pod's OwnerReference UID matches the RS UID.
			for _, obj := range tc.objects {
				if p, ok := obj.(*corev1.Pod); ok && len(p.OwnerReferences) > 0 {
					p.OwnerReferences[0].UID = types.UID(p.OwnerReferences[0].Name + "-uid")
				}
			}
			cl := utiltesting.NewClientBuilder().
				WithIndex(&corev1.Pod{}, indexer.OwnerReferenceUID, indexer.IndexOwnerUID).
				WithIndex(&kueue.Workload{}, indexer.WorkloadGroupKey, indexer.IndexWorkloadGroup).
				WithObjects(tc.objects...).
				Build()

			rs := newReplicaSetJob().(*ReplicaSet)
			res, err := rs.Load(ctx, cl, &types.NamespacedName{Namespace: "ns", Name: "web-rs"})
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			if rs.Skip(ctx) != tc.wantSkip {
				t.Errorf("Skip() = %v, want %v", rs.Skip(ctx), tc.wantSkip)
			}
			if res.ShouldFinalize != tc.wantFinalize {
				t.Errorf("ShouldFinalize = %v, want %v", res.ShouldFinalize, tc.wantFinalize)
			}
			if tc.wantSkip || tc.wantFinalize {
				return
			}
			if got := rs.Labels[controllerconstants.QueueLabel]; got != tc.wantQueue {
				t.Errorf("queue label = %q, want %q", got, tc.wantQueue)
			}
			if got := rs.Labels[controllerconstants.WorkloadPriorityClassLabel]; got != tc.wantPriority {
				t.Errorf("priority label = %q, want %q", got, tc.wantPriority)
			}
			if len(rs.pods) != tc.wantPodCount {
				t.Errorf("len(pods) = %d, want %d", len(rs.pods), tc.wantPodCount)
			}
		})
	}
}

func TestReplicaSetStopEvictsOnlyActiveNonTerminatingPods(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	now := metav1.Now()

	pActive := *testingpod.MakePod("p-active", "ns").Obj()
	pGated := *testingpod.MakePod("p-gated", "ns").Gate(kueue.ElasticJobSchedulingGate).Obj()
	pDeleting := *testingpod.MakePod("p-deleting", "ns").Obj()
	pDeleting.DeletionTimestamp = &now
	pDone := *testingpod.MakePod("p-done", "ns").StatusPhase(corev1.PodSucceeded).Obj()

	var evicted []string
	cl := utiltesting.NewClientBuilder().
		WithObjects(&pActive, &pGated, &pDone).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceCreate: func(_ context.Context, _ client.Client, subResourceName string, obj client.Object, subResource client.Object, _ ...client.SubResourceCreateOption) error {
				if subResourceName != "eviction" {
					t.Errorf("unexpected subresource %q", subResourceName)
				}
				if _, ok := subResource.(*policyv1.Eviction); !ok {
					t.Errorf("expected *policyv1.Eviction, got %T", subResource)
				}
				evicted = append(evicted, obj.GetName())
				return nil
			},
		}).
		Build()

	rs := &ReplicaSet{
		ReplicaSet: &appsv1.ReplicaSet{Name: "web-rs", Namespace: "ns"},
		pods:       []corev1.Pod{pActive, pGated, pDeleting, pDone},
	}

	stopped, err := rs.Stop(ctx, cl, nil, jobframework.StopReasonWorkloadEvicted, "Preempted")
	if err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if !stopped {
		t.Errorf("stopped = false, want true")
	}
	if diff := cmp.Diff([]string{"p-active"}, evicted); diff != "" {
		t.Errorf("evicted pods mismatch (-want,+got):\n%s", diff)
	}
}

func TestReplicaSetRolloutHoldAndAnnotations(t *testing.T) {
	now := metav1.Now()
	activePod := *testingpod.MakePod("p-active", "ns").Obj()

	testCases := map[string]struct {
		depReplicas       int32
		depDeleting       bool
		rsReplicas        int32
		pods              []corev1.Pod
		myAdmitted        int32
		otherAdmitted     int32
		wantKeep          int32
		wantReleasable    int32
		wantFinished      bool
		wantReleasableAnn string
	}{
		"normal scale-down releases immediately": {
			depReplicas:       2,
			rsReplicas:        2,
			pods:              []corev1.Pod{activePod, activePod},
			myAdmitted:        4,
			otherAdmitted:     0,
			wantKeep:          2,
			wantReleasable:    0,
			wantFinished:      false,
			wantReleasableAnn: "",
		},
		"rollout step holds excess quota and advertises releasable count": {
			depReplicas:       4,
			rsReplicas:        3,
			pods:              []corev1.Pod{activePod, activePod, activePod},
			myAdmitted:        4,
			otherAdmitted:     0,
			wantKeep:          4,
			wantReleasable:    1,
			wantFinished:      false,
			wantReleasableAnn: "1",
		},
		"rollout final step at zero replicas stays unfinished while holding last slot": {
			depReplicas:       4,
			rsReplicas:        0,
			myAdmitted:        1,
			otherAdmitted:     3,
			wantKeep:          1,
			wantReleasable:    1,
			wantFinished:      false,
			wantReleasableAnn: "1",
		},
		"rollout final step finishes once sibling holds full desired count": {
			depReplicas:       4,
			rsReplicas:        0,
			myAdmitted:        1,
			otherAdmitted:     4,
			wantKeep:          0,
			wantReleasable:    0,
			wantFinished:      true,
			wantReleasableAnn: "",
		},
		"deleting deployment does not hold excess quota": {
			depReplicas:       4,
			depDeleting:       true,
			rsReplicas:        0,
			myAdmitted:        1,
			otherAdmitted:     0,
			wantKeep:          0,
			wantReleasable:    0,
			wantFinished:      true,
			wantReleasableAnn: "",
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			dep := testingdeployment.MakeDeployment("web", "ns").UID("dep-uid").Replicas(tc.depReplicas).Obj()
			if tc.depDeleting {
				dep.DeletionTimestamp = &now
			}
			rs := &ReplicaSet{
				ReplicaSet: &appsv1.ReplicaSet{
					Name: "web-old", Namespace: "ns", UID: "old-uid",
					Spec: appsv1.ReplicaSetSpec{Replicas: new(tc.rsReplicas)},
				},
				deployment:           dep,
				pods:                 tc.pods,
				myAdmitted:           tc.myAdmitted,
				otherAdmitted:        tc.otherAdmitted,
				myActiveWorkloadName: "wl-active",
			}

			gotKeep, gotReleasable := rs.holdAndReleasableCounts()
			if gotKeep != tc.wantKeep || gotReleasable != tc.wantReleasable {
				t.Errorf("holdAndReleasableCounts() = (%d, %d), want (%d, %d)", gotKeep, gotReleasable, tc.wantKeep, tc.wantReleasable)
			}
			_, _, gotFinished := rs.Finished(t.Context())
			if gotFinished != tc.wantFinished {
				t.Errorf("Finished() = %v, want %v", gotFinished, tc.wantFinished)
			}
			activeWl := utiltestingapi.MakeWorkload("wl-active", "ns").Obj()
			anns := rs.CustomWorkloadAnnotations(activeWl)
			if anns[constants.WorkloadGroupAnnotation] != "dep-uid" {
				t.Errorf("workload-group = %q, want dep-uid", anns[constants.WorkloadGroupAnnotation])
			}
			if anns[constants.WorkloadRolloutReleasableCountAnnotation] != tc.wantReleasableAnn {
				t.Errorf("rollout-releasable-count = %q, want %q", anns[constants.WorkloadRolloutReleasableCountAnnotation], tc.wantReleasableAnn)
			}
		})
	}
}
