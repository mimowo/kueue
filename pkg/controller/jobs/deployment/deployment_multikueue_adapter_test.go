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
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/component-base/featuregate"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/constants"
	coreindexer "sigs.k8s.io/kueue/pkg/controller/core/indexer"
	deploymentconstants "sigs.k8s.io/kueue/pkg/controller/jobs/deployment/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/slices"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	utiltestingdeployment "sigs.k8s.io/kueue/pkg/util/testingjobs/deployment"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

// patchDeploymentStatusWithAnnotations emulates Kubernetes's built-in
// deploymentStatusStrategy for /status patches on the controller-runtime fake
// client, which otherwise strips metadata.annotations on WithStatusSubresource
// status patches.
func patchDeploymentStatusWithAnnotations(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	if subResourceName == "status" {
		if _, ok := obj.(*appsv1.Deployment); ok {
			return c.Patch(ctx, obj, patch)
		}
	}
	return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
}

const testNamespace = "ns"

func TestMultiKueueAdapter(t *testing.T) {
	objCheckOpts := cmp.Options{
		cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion"),
		cmpopts.EquateEmpty(),
	}

	makeDep := func(name, image, cpu string, replicas int32) *utiltestingdeployment.DeploymentWrapper {
		return utiltestingdeployment.MakeDeployment(name, testNamespace).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Image(image, nil).
			Request(corev1.ResourceCPU, cpu).
			Replicas(replicas)
	}

	makePausedDep := func(name, image, cpu string, replicas int32) *utiltestingdeployment.DeploymentWrapper {
		w := makeDep(name, image, cpu, replicas)
		w.Spec.Paused = true
		return w
	}

	const zeroWorkerStatus = `{"replicas":0,"updatedReplicas":0,"readyReplicas":0,"availableReplicas":0}`

	dep500v1 := makeDep("web", "app:v1", "500m", 2).UID("manager-uid").Obj()
	dep600 := makeDep("web", "app:v2", "600m", 4).UID("manager-uid").Obj()
	const (
		shape500 = kueue.DefaultPodSetName
		shape600 = kueue.PodSetReference("shape-2")
	)

	makeWl := func(name, sliceName string, podSets ...kueue.PodSet) *utiltestingapi.WorkloadWrapper {
		return utiltestingapi.MakeWorkload(name, testNamespace).
			Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Annotation(kueue.WorkloadSliceNameAnnotation, sliceName).
			PodSets(podSets...)
	}

	makePS := func(name kueue.PodSetReference, count int32, dep *appsv1.Deployment) kueue.PodSet {
		return kueue.PodSet{
			Name:     name,
			Template: *dep.Spec.Template.DeepCopy(),
			Count:    count,
		}
	}

	now := time.Now().Truncate(time.Second)

	cases := map[string]struct {
		featureGates       map[featuregate.Feature]bool
		managerDeployments []appsv1.Deployment
		managerReplicaSets []appsv1.ReplicaSet
		managerWorkloads   []kueue.Workload
		workerDeployments  []appsv1.Deployment
		operation          func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error
		wantError          error
		wantManagerDeps    []appsv1.Deployment
		wantWorkerDeps     []appsv1.Deployment
	}{
		"sync creates missing remote deployment unpaused and strips revision and worker-status annotations": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticDeployments:            true,
				features.WorkloadIdentifierAnnotations: false,
			},
			managerDeployments: []appsv1.Deployment{
				*makePausedDep("web", "app:v1", "500m", 2).
					UID("manager-uid").
					SetAnnotation(deploymentconstants.DeploymentRevisionAnnotation, "7").
					SetAnnotation(deploymentconstants.WorkerStatusAnnotation, zeroWorkerStatus).
					Obj(),
			},
			managerWorkloads: []kueue.Workload{
				*makeWl("wl1", "wl-slice", makePS(shape500, 2, dep500v1)).Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "web", Namespace: testNamespace}, "wl1", "origin1")
				return err
			},
			wantManagerDeps: []appsv1.Deployment{
				*makePausedDep("web", "app:v1", "500m", 2).
					UID("manager-uid").
					SetAnnotation(deploymentconstants.DeploymentRevisionAnnotation, "7").
					SetAnnotation(deploymentconstants.WorkerStatusAnnotation, zeroWorkerStatus).
					Obj(),
			},
			wantWorkerDeps: []appsv1.Deployment{
				*makeDep("web", "app:v1", "500m", 2).
					Label(constants.PrebuiltWorkloadLabel, "wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					SetAnnotation(kueue.MultiKueueOriginUIDAnnotation, "manager-uid").
					Obj(),
			},
		},
		"sync creates missing remote deployment (annotation prebuilt workload)": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticDeployments:            true,
				features.WorkloadIdentifierAnnotations: true,
			},
			managerDeployments: []appsv1.Deployment{
				*makePausedDep("web", "app:v1", "500m", 2).UID("manager-uid").Obj(),
			},
			managerWorkloads: []kueue.Workload{
				*makeWl("wl1", "wl-slice", makePS("custom-podset", 2, dep500v1)).Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "web", Namespace: testNamespace}, "wl1", "origin1")
				return err
			},
			wantManagerDeps: []appsv1.Deployment{
				*makePausedDep("web", "app:v1", "500m", 2).UID("manager-uid").Obj(),
			},
			wantWorkerDeps: []appsv1.Deployment{
				*makeDep("web", "app:v1", "500m", 2).
					SetAnnotation(constants.PrebuiltWorkloadAnnotation, "wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					SetAnnotation(kueue.MultiKueueOriginUIDAnnotation, "manager-uid").
					Obj(),
			},
		},
		"sync clamps initial remote replicas when local grew before creation": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticDeployments:            true,
				features.WorkloadIdentifierAnnotations: false,
			},
			managerDeployments: []appsv1.Deployment{
				*makePausedDep("web", "app:v1", "500m", 5).UID("manager-uid").Obj(),
			},
			managerWorkloads: []kueue.Workload{
				*makeWl("wl1", "wl-slice", makePS(shape500, 2, dep500v1)).Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "web", Namespace: testNamespace}, "wl1", "origin1")
				return err
			},
			wantManagerDeps: []appsv1.Deployment{
				*makePausedDep("web", "app:v1", "500m", 5).UID("manager-uid").Obj(),
			},
			wantWorkerDeps: []appsv1.Deployment{
				*makeDep("web", "app:v1", "500m", 2).
					Label(constants.PrebuiltWorkloadLabel, "wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					SetAnnotation(kueue.MultiKueueOriginUIDAnnotation, "manager-uid").
					Obj(),
			},
		},
		"sync defers initial creation when workload does not match local shape": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticDeployments:            true,
				features.WorkloadIdentifierAnnotations: false,
			},
			managerDeployments: []appsv1.Deployment{
				*makePausedDep("web", "app:v2", "600m", 4).UID("manager-uid").Obj(),
			},
			managerWorkloads: []kueue.Workload{
				*makeWl("wl1", "wl-slice", makePS(shape500, 2, dep500v1)).Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "web", Namespace: testNamespace}, "wl1", "origin1")
				return err
			},
			wantManagerDeps: []appsv1.Deployment{
				*makePausedDep("web", "app:v2", "600m", 4).UID("manager-uid").Obj(),
			},
		},
		"sync writes worker status annotation onto manager deployment": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticDeployments:            true,
				features.WorkloadIdentifierAnnotations: false,
			},
			managerDeployments: []appsv1.Deployment{
				*makePausedDep("web", "app:v1", "500m", 2).UID("manager-uid").Obj(),
			},
			managerWorkloads: []kueue.Workload{
				*makeWl("wl1", "wl-slice", makePS(shape500, 2, dep500v1)).Obj(),
			},
			workerDeployments: []appsv1.Deployment{
				func() appsv1.Deployment {
					d := *makeDep("web", "app:v1", "500m", 2).
						Label(constants.PrebuiltWorkloadLabel, "wl1").
						Label(kueue.MultiKueueOriginLabel, "origin1").
						SetAnnotation(kueue.MultiKueueOriginUIDAnnotation, "manager-uid").
						Obj()
					d.Status = appsv1.DeploymentStatus{
						Replicas:          2,
						UpdatedReplicas:   2,
						ReadyReplicas:     2,
						AvailableReplicas: 2,
					}
					return d
				}(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "web", Namespace: testNamespace}, "wl1", "origin1")
				return err
			},
			wantManagerDeps: []appsv1.Deployment{
				*makePausedDep("web", "app:v1", "500m", 2).
					UID("manager-uid").
					SetAnnotation(deploymentconstants.WorkerStatusAnnotation, `{"replicas":2,"updatedReplicas":2,"readyReplicas":2,"availableReplicas":2}`).
					Obj(),
			},
			wantWorkerDeps: []appsv1.Deployment{
				func() appsv1.Deployment {
					d := *makeDep("web", "app:v1", "500m", 2).
						Label(constants.PrebuiltWorkloadLabel, "wl1").
						Label(kueue.MultiKueueOriginLabel, "origin1").
						SetAnnotation(kueue.MultiKueueOriginUIDAnnotation, "manager-uid").
						Obj()
					d.Status = appsv1.DeploymentStatus{
						Replicas:          2,
						UpdatedReplicas:   2,
						ReadyReplicas:     2,
						AvailableReplicas: 2,
					}
					return d
				}(),
			},
		},
		"sync blocks scale-up on stale slice when workload count < desired while still syncing worker status": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticDeployments:            true,
				features.WorkloadIdentifierAnnotations: false,
			},
			managerDeployments: []appsv1.Deployment{
				*makePausedDep("web", "app:v1", "500m", 4).UID("manager-uid").Obj(),
			},
			managerWorkloads: []kueue.Workload{
				*makeWl("wl1", "wl-slice", makePS(shape500, 2, dep500v1)).Obj(),
			},
			workerDeployments: []appsv1.Deployment{
				*makeDep("web", "app:v1", "500m", 2).
					Label(constants.PrebuiltWorkloadLabel, "wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					SetAnnotation(kueue.MultiKueueOriginUIDAnnotation, "manager-uid").
					ReadyReplicas(2).
					Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "web", Namespace: testNamespace}, "wl1", "origin1")
				return err
			},
			wantManagerDeps: []appsv1.Deployment{
				*makePausedDep("web", "app:v1", "500m", 4).
					UID("manager-uid").
					SetAnnotation(deploymentconstants.WorkerStatusAnnotation, `{"replicas":0,"updatedReplicas":0,"readyReplicas":2,"availableReplicas":0}`).
					Obj(),
			},
			wantWorkerDeps: []appsv1.Deployment{
				*makeDep("web", "app:v1", "500m", 2).
					Label(constants.PrebuiltWorkloadLabel, "wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					SetAnnotation(kueue.MultiKueueOriginUIDAnnotation, "manager-uid").
					ReadyReplicas(2).
					Obj(),
			},
		},
		"sync applies scale-up unpaused and repoints prebuilt workload on covering replacement slice": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticDeployments:            true,
				features.WorkloadIdentifierAnnotations: false,
			},
			managerDeployments: []appsv1.Deployment{
				*makePausedDep("web", "app:v1", "500m", 4).UID("manager-uid").Obj(),
			},
			managerWorkloads: []kueue.Workload{
				*makeWl("wl1", "wl-slice", makePS(shape500, 2, dep500v1)).Obj(),
				*makeWl("wl2", "wl-slice", makePS(shape500, 4, dep500v1)).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, testNamespace+"/wl1").
					Obj(),
			},
			workerDeployments: []appsv1.Deployment{
				*makeDep("web", "app:v1", "500m", 2).
					Label(constants.PrebuiltWorkloadLabel, "wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					SetAnnotation(kueue.MultiKueueOriginUIDAnnotation, "manager-uid").
					Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "web", Namespace: testNamespace}, "wl2", "origin1")
				return err
			},
			wantManagerDeps: []appsv1.Deployment{
				*makePausedDep("web", "app:v1", "500m", 4).
					UID("manager-uid").
					SetAnnotation(deploymentconstants.WorkerStatusAnnotation, zeroWorkerStatus).
					Obj(),
			},
			wantWorkerDeps: []appsv1.Deployment{
				*makeDep("web", "app:v1", "500m", 4).
					Label(constants.PrebuiltWorkloadLabel, "wl2").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					SetAnnotation(kueue.MultiKueueOriginUIDAnnotation, "manager-uid").
					Obj(),
			},
		},
		"sync propagates same-shape image rollout unpaused without changing workload": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticDeployments:            true,
				features.WorkloadIdentifierAnnotations: false,
			},
			managerDeployments: []appsv1.Deployment{
				*makePausedDep("web", "app:v2", "500m", 2).UID("manager-uid").Obj(),
			},
			managerWorkloads: []kueue.Workload{
				*makeWl("wl1", "wl-slice", makePS(shape500, 2, dep500v1)).Obj(),
			},
			workerDeployments: []appsv1.Deployment{
				*makeDep("web", "app:v1", "500m", 2).
					Label(constants.PrebuiltWorkloadLabel, "wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					SetAnnotation(kueue.MultiKueueOriginUIDAnnotation, "manager-uid").
					Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "web", Namespace: testNamespace}, "wl1", "origin1")
				return err
			},
			wantManagerDeps: []appsv1.Deployment{
				*makePausedDep("web", "app:v2", "500m", 2).
					UID("manager-uid").
					SetAnnotation(deploymentconstants.WorkerStatusAnnotation, zeroWorkerStatus).
					Obj(),
			},
			wantWorkerDeps: []appsv1.Deployment{
				*makeDep("web", "app:v2", "500m", 2).
					Label(constants.PrebuiltWorkloadLabel, "wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					SetAnnotation(kueue.MultiKueueOriginUIDAnnotation, "manager-uid").
					Obj(),
			},
		},
		"sync blocks shape-changing rollout on old slice and applies on replacement slice": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticDeployments:            true,
				features.WorkloadIdentifierAnnotations: false,
			},
			managerDeployments: []appsv1.Deployment{
				*makePausedDep("web", "app:v2", "600m", 4).UID("manager-uid").Obj(),
			},
			managerWorkloads: []kueue.Workload{
				*makeWl("wl1", "wl-slice", makePS(shape500, 4, dep500v1)).Obj(),
				*makeWl("wl2", "wl-slice", makePS(shape500, 0, dep500v1), makePS(shape600, 4, dep600)).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, testNamespace+"/wl1").
					Obj(),
			},
			workerDeployments: []appsv1.Deployment{
				*makeDep("web", "app:v1", "500m", 4).
					Label(constants.PrebuiltWorkloadLabel, "wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					SetAnnotation(kueue.MultiKueueOriginUIDAnnotation, "manager-uid").
					Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				// First call for old slice wl1 must NOT push 600m.
				if _, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "web", Namespace: testNamespace}, "wl1", "origin1"); err != nil {
					return err
				}
				var mid appsv1.Deployment
				if err := workerClient.Get(ctx, types.NamespacedName{Name: "web", Namespace: testNamespace}, &mid); err != nil {
					return err
				}
				if got := mid.Spec.Template.Spec.Containers[0].Resources.Requests.Cpu().String(); got != "500m" {
					t.Errorf("old slice sync mutated CPU to %s, want 500m", got)
				}
				// Second call for replacement slice wl2 pushes 600m and repoints to wl2.
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "web", Namespace: testNamespace}, "wl2", "origin1")
				return err
			},
			wantManagerDeps: []appsv1.Deployment{
				*makePausedDep("web", "app:v2", "600m", 4).
					UID("manager-uid").
					SetAnnotation(deploymentconstants.WorkerStatusAnnotation, zeroWorkerStatus).
					Obj(),
			},
			wantWorkerDeps: []appsv1.Deployment{
				*makeDep("web", "app:v2", "600m", 4).
					Label(constants.PrebuiltWorkloadLabel, "wl2").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					SetAnnotation(kueue.MultiKueueOriginUIDAnnotation, "manager-uid").
					Obj(),
			},
		},
		"sync scale-to-zero with mismatched shape syncs full spec with zero replicas": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticDeployments:            true,
				features.WorkloadIdentifierAnnotations: false,
			},
			managerDeployments: []appsv1.Deployment{
				*makePausedDep("web", "app:v2", "600m", 0).UID("manager-uid").Obj(),
			},
			managerWorkloads: []kueue.Workload{
				*makeWl("wl1", "wl-slice", makePS(shape500, 0, dep500v1)).Obj(),
			},
			workerDeployments: []appsv1.Deployment{
				*makeDep("web", "app:v1", "500m", 4).
					Label(constants.PrebuiltWorkloadLabel, "wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					SetAnnotation(kueue.MultiKueueOriginUIDAnnotation, "manager-uid").
					Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "web", Namespace: testNamespace}, "wl1", "origin1")
				return err
			},
			wantManagerDeps: []appsv1.Deployment{
				*makePausedDep("web", "app:v2", "600m", 0).
					UID("manager-uid").
					SetAnnotation(deploymentconstants.WorkerStatusAnnotation, zeroWorkerStatus).
					Obj(),
			},
			wantWorkerDeps: []appsv1.Deployment{
				*makeDep("web", "app:v2", "600m", 0).
					Label(constants.PrebuiltWorkloadLabel, "wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					SetAnnotation(kueue.MultiKueueOriginUIDAnnotation, "manager-uid").
					Obj(),
			},
		},
		"sync refuses backwards repoint when remote already references a newer slice (2-hop chain)": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticDeployments:            true,
				features.WorkloadIdentifierAnnotations: false,
			},
			managerDeployments: []appsv1.Deployment{
				*makePausedDep("web", "app:v1", "500m", 4).UID("manager-uid").Obj(),
			},
			managerWorkloads: []kueue.Workload{
				*makeWl("wl1", "wl-slice", makePS(shape500, 2, dep500v1)).Obj(),
				*makeWl("wl2", "wl-slice", makePS(shape500, 3, dep500v1)).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, testNamespace+"/wl1").
					Obj(),
				*makeWl("wl3", "wl-slice", makePS(shape500, 4, dep500v1)).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, testNamespace+"/wl2").
					Obj(),
			},
			workerDeployments: []appsv1.Deployment{
				*makeDep("web", "app:v1", "500m", 4).
					Label(constants.PrebuiltWorkloadLabel, "wl3").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					SetAnnotation(kueue.MultiKueueOriginUIDAnnotation, "manager-uid").
					Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "web", Namespace: testNamespace}, "wl1", "origin1")
				return err
			},
			wantManagerDeps: []appsv1.Deployment{
				*makePausedDep("web", "app:v1", "500m", 4).UID("manager-uid").Obj(),
			},
			wantWorkerDeps: []appsv1.Deployment{
				*makeDep("web", "app:v1", "500m", 4).
					Label(constants.PrebuiltWorkloadLabel, "wl3").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					SetAnnotation(kueue.MultiKueueOriginUIDAnnotation, "manager-uid").
					Obj(),
			},
		},
		"sync allows fallback repoint if newer slice on remote is evicted": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticDeployments:            true,
				features.WorkloadIdentifierAnnotations: false,
			},
			managerDeployments: []appsv1.Deployment{
				*makePausedDep("web", "app:v1", "500m", 2).UID("manager-uid").Obj(),
			},
			managerWorkloads: []kueue.Workload{
				*makeWl("wl1", "wl-slice", makePS(shape500, 2, dep500v1)).Obj(),
				*makeWl("wl2", "wl-slice", makePS(shape500, 4, dep500v1)).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, testNamespace+"/wl1").
					EvictedAt(now).
					Obj(),
			},
			workerDeployments: []appsv1.Deployment{
				*makeDep("web", "app:v1", "500m", 4).
					Label(constants.PrebuiltWorkloadLabel, "wl2").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					SetAnnotation(kueue.MultiKueueOriginUIDAnnotation, "manager-uid").
					Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "web", Namespace: testNamespace}, "wl1", "origin1")
				return err
			},
			wantManagerDeps: []appsv1.Deployment{
				*makePausedDep("web", "app:v1", "500m", 2).
					UID("manager-uid").
					SetAnnotation(deploymentconstants.WorkerStatusAnnotation, zeroWorkerStatus).
					Obj(),
			},
			wantWorkerDeps: []appsv1.Deployment{
				*makeDep("web", "app:v1", "500m", 2).
					Label(constants.PrebuiltWorkloadLabel, "wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					SetAnnotation(kueue.MultiKueueOriginUIDAnnotation, "manager-uid").
					Obj(),
			},
		},
		"remote deployment is deleted": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticDeployments: true,
			},
			workerDeployments: []appsv1.Deployment{
				*makeDep("web", "app:v1", "500m", 2).
					Label(constants.PrebuiltWorkloadLabel, "wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				return adapter.DeleteRemoteObject(ctx, managerClient, workerClient, types.NamespacedName{Name: "web", Namespace: testNamespace})
			},
		},
		"IsJobManagedByKueue returns true for paused elastic deployment with no ReplicaSets": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticDeployments:           true,
				features.ElasticJobsViaWorkloadSlices: true,
			},
			managerDeployments: []appsv1.Deployment{
				*makePausedDep("web", "app:v1", "500m", 2).UID("manager-uid").Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, _ client.Client) error {
				managed, reason, err := adapter.IsJobManagedByKueue(ctx, managerClient, types.NamespacedName{Name: "web", Namespace: testNamespace})
				if err != nil {
					return err
				}
				if !managed || reason != "" {
					t.Errorf("IsJobManagedByKueue() = (%v, %q), want (true, \"\")", managed, reason)
				}
				return nil
			},
			wantManagerDeps: []appsv1.Deployment{
				*makePausedDep("web", "app:v1", "500m", 2).UID("manager-uid").Obj(),
			},
		},
		"IsJobManagedByKueue returns false when management deployment is not paused": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticDeployments:           true,
				features.ElasticJobsViaWorkloadSlices: true,
			},
			managerDeployments: []appsv1.Deployment{
				*makeDep("web", "app:v1", "500m", 2).UID("manager-uid").Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, _ client.Client) error {
				managed, reason, err := adapter.IsJobManagedByKueue(ctx, managerClient, types.NamespacedName{Name: "web", Namespace: testNamespace})
				if err != nil {
					return err
				}
				if managed || reason == "" {
					t.Errorf("IsJobManagedByKueue() = (%v, %q), want (false, non-empty)", managed, reason)
				}
				return nil
			},
			wantManagerDeps: []appsv1.Deployment{
				*makeDep("web", "app:v1", "500m", 2).UID("manager-uid").Obj(),
			},
		},
		"IsJobManagedByKueue returns false when management deployment owns a ReplicaSet": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticDeployments:           true,
				features.ElasticJobsViaWorkloadSlices: true,
			},
			managerDeployments: []appsv1.Deployment{
				*makePausedDep("web", "app:v1", "500m", 2).UID("manager-uid").Obj(),
			},
			managerReplicaSets: []appsv1.ReplicaSet{{
				Name:      "web-rs",
				Namespace: testNamespace,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: appsv1.SchemeGroupVersion.String(),
					Kind:       "Deployment",
					Name:       "web",
					UID:        "manager-uid",
					Controller: new(true),
				}},
			}},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, _ client.Client) error {
				managed, reason, err := adapter.IsJobManagedByKueue(ctx, managerClient, types.NamespacedName{Name: "web", Namespace: testNamespace})
				if err != nil {
					return err
				}
				if managed || reason == "" {
					t.Errorf("IsJobManagedByKueue() = (%v, %q), want (false, non-empty)", managed, reason)
				}
				return nil
			},
			wantManagerDeps: []appsv1.Deployment{
				*makePausedDep("web", "app:v1", "500m", 2).UID("manager-uid").Obj(),
			},
		},
		"IsJobManagedByKueue returns false when elastic annotation missing": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticDeployments:           true,
				features.ElasticJobsViaWorkloadSlices: true,
			},
			managerDeployments: []appsv1.Deployment{
				*utiltestingdeployment.MakeDeployment("web", testNamespace).Replicas(2).Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, _ client.Client) error {
				managed, reason, err := adapter.IsJobManagedByKueue(ctx, managerClient, types.NamespacedName{Name: "web", Namespace: testNamespace})
				if err != nil {
					return err
				}
				if managed || reason == "" {
					t.Errorf("IsJobManagedByKueue() = (%v, %q), want (false, non-empty)", managed, reason)
				}
				return nil
			},
			wantManagerDeps: []appsv1.Deployment{
				*utiltestingdeployment.MakeDeployment("web", testNamespace).Replicas(2).Obj(),
			},
		},
		"IsJobManagedByKueue returns false when ElasticDeployments gate disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticDeployments:           false,
				features.ElasticJobsViaWorkloadSlices: true,
			},
			managerDeployments: []appsv1.Deployment{
				*makePausedDep("web", "app:v1", "500m", 2).Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, _ client.Client) error {
				managed, reason, err := adapter.IsJobManagedByKueue(ctx, managerClient, types.NamespacedName{Name: "web", Namespace: testNamespace})
				if err != nil {
					return err
				}
				if managed || reason == "" {
					t.Errorf("IsJobManagedByKueue() = (%v, %q), want (false, non-empty)", managed, reason)
				}
				return nil
			},
			wantManagerDeps: []appsv1.Deployment{
				*makePausedDep("web", "app:v1", "500m", 2).Obj(),
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			managerBuilder := utiltesting.NewClientBuilder(appsv1.AddToScheme).
				WithIndex(&appsv1.ReplicaSet{}, coreindexer.OwnerReferenceUID, coreindexer.IndexOwnerUID).
				WithIndex(&kueue.Workload{}, coreindexer.OwnerReferenceIndexKey(gvk), coreindexer.WorkloadOwnerIndexFunc(gvk)).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
					SubResourcePatch: patchDeploymentStatusWithAnnotations,
				})
			managerBuilder = managerBuilder.WithLists(
				&appsv1.DeploymentList{Items: tc.managerDeployments},
				&appsv1.ReplicaSetList{Items: tc.managerReplicaSets},
				&kueue.WorkloadList{Items: tc.managerWorkloads},
			)
			managerBuilder = managerBuilder.WithStatusSubresource(slices.Map(tc.managerDeployments, func(d *appsv1.Deployment) client.Object { return d })...)
			managerClient := managerBuilder.Build()

			workerBuilder := utiltesting.NewClientBuilder(appsv1.AddToScheme).WithInterceptorFuncs(interceptor.Funcs{
				SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
			})
			workerBuilder = workerBuilder.WithLists(&appsv1.DeploymentList{Items: tc.workerDeployments})
			workerClient := workerBuilder.Build()

			ctx, _ := utiltesting.ContextWithLog(t)
			adapter := &multiKueueAdapter{}

			gotErr := tc.operation(ctx, adapter, managerClient, workerClient)
			if diff := cmp.Diff(tc.wantError, gotErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("unexpected error (-want/+got):\n%s", diff)
			}

			gotManagerDeps := &appsv1.DeploymentList{}
			if err := managerClient.List(ctx, gotManagerDeps); err != nil {
				t.Fatalf("unexpected list manager deployments error: %v", err)
			}
			if diff := cmp.Diff(tc.wantManagerDeps, gotManagerDeps.Items, objCheckOpts...); diff != "" {
				t.Errorf("unexpected manager deployments (-want/+got):\n%s", diff)
			}

			gotWorkerDeps := &appsv1.DeploymentList{}
			if err := workerClient.List(ctx, gotWorkerDeps); err != nil {
				t.Fatalf("unexpected list worker deployments error: %v", err)
			}
			if diff := cmp.Diff(tc.wantWorkerDeps, gotWorkerDeps.Items, objCheckOpts...); diff != "" {
				t.Errorf("unexpected worker deployments (-want/+got):\n%s", diff)
			}
		})
	}
}

func TestMultiKueueAdapterMetadataHelpers(t *testing.T) {
	adapter := &multiKueueAdapter{}
	if adapter.GVK() != gvk {
		t.Errorf("GVK() = %v, want %v", adapter.GVK(), gvk)
	}
	if _, ok := adapter.GetEmptyList().(*appsv1.DeploymentList); !ok {
		t.Errorf("GetEmptyList() returned %T, want *appsv1.DeploymentList", adapter.GetEmptyList())
	}
	if _, ok := adapter.NewEmptyLocalJob().(*appsv1.Deployment); !ok {
		t.Errorf("NewEmptyLocalJob() returned %T, want *appsv1.Deployment", adapter.NewEmptyLocalJob())
	}

	dep := utiltestingdeployment.MakeDeployment("web", testNamespace).
		Label(constants.PrebuiltWorkloadLabel, "wl1").
		Obj()
	keys, err := adapter.WorkloadKeysFor(dep)
	if err != nil {
		t.Fatalf("WorkloadKeysFor() error = %v", err)
	}
	want := []types.NamespacedName{{Namespace: testNamespace, Name: "wl1"}}
	if diff := cmp.Diff(want, keys); diff != "" {
		t.Errorf("WorkloadKeysFor() mismatch (-want/+got):\n%s", diff)
	}

	if _, err := adapter.WorkloadKeysFor(&corev1.Pod{}); err == nil {
		t.Error("WorkloadKeysFor(non-deployment) expected error, got nil")
	}
	if _, err := adapter.WorkloadKeysFor(utiltestingdeployment.MakeDeployment("web", testNamespace).Obj()); err == nil {
		t.Error("WorkloadKeysFor(missing prebuilt workload) expected error, got nil")
	}
}

func TestMultiKueueAdapterWorkerStatusAndReset(t *testing.T) {
	features.SetFeatureGatesDuringTest(t, map[featuregate.Feature]bool{
		features.ElasticDeployments:            true,
		features.WorkloadIdentifierAnnotations: false,
	})

	localDep := utiltestingdeployment.MakeDeployment("web", testNamespace).
		UID("manager-uid").
		SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
		Image("app:v1", nil).
		Request(corev1.ResourceCPU, "500m").
		Replicas(2).
		Obj()
	localDep.Spec.Paused = true

	wl := utiltestingapi.MakeWorkload("wl1", testNamespace).
		ControllerReference(gvk, localDep.Name, string(localDep.UID)).
		Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
		Annotation(kueue.WorkloadSliceNameAnnotation, "wl-slice").
		Annotation(workloadslicing.WorkloadSliceReplacementFor, testNamespace+"/wl0").
		PodSets(kueue.PodSet{Name: kueue.DefaultPodSetName, Template: *localDep.Spec.Template.DeepCopy(), Count: 2}).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), time.Now()).
		Obj()

	remoteDep := utiltestingdeployment.MakeDeployment("web", testNamespace).
		SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
		Image("app:v1", nil).
		Request(corev1.ResourceCPU, "500m").
		Replicas(2).
		Label(constants.PrebuiltWorkloadLabel, "wl1").
		Label(kueue.MultiKueueOriginLabel, "origin1").
		SetAnnotation(kueue.MultiKueueOriginUIDAnnotation, "manager-uid").
		Obj()
	remoteDep.Status = appsv1.DeploymentStatus{
		Replicas:          2,
		UpdatedReplicas:   2,
		ReadyReplicas:     1,
		AvailableReplicas: 1,
	}

	var statusPatches, mainPatches int
	managerClient := utiltesting.NewClientBuilder(appsv1.AddToScheme).
		WithIndex(&appsv1.ReplicaSet{}, coreindexer.OwnerReferenceUID, coreindexer.IndexOwnerUID).
		WithIndex(&kueue.Workload{}, coreindexer.OwnerReferenceIndexKey(gvk), coreindexer.WorkloadOwnerIndexFunc(gvk)).
		WithObjects(localDep, wl).
		WithStatusSubresource(localDep, wl).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				mainPatches++
				return c.Patch(ctx, obj, patch, opts...)
			},
			SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if subResourceName == "status" {
					statusPatches++
				}
				return patchDeploymentStatusWithAnnotations(ctx, c, subResourceName, obj, patch, opts...)
			},
		}).
		Build()
	workerClient := utiltesting.NewClientBuilder(appsv1.AddToScheme).
		WithObjects(remoteDep).
		WithStatusSubresource(remoteDep).
		Build()

	ctx, _ := utiltesting.ContextWithLog(t)
	adapter := &multiKueueAdapter{}
	key := types.NamespacedName{Name: "web", Namespace: testNamespace}

	// First sync writes the status annotation via status subresource.
	if _, err := adapter.SyncJob(ctx, managerClient, workerClient, key, "wl1", "origin1"); err != nil {
		t.Fatalf("first SyncJob() error = %v", err)
	}
	if statusPatches != 1 || mainPatches != 0 {
		t.Fatalf("first sync patches: status=%d main=%d, want status=1 main=0", statusPatches, mainPatches)
	}
	var got appsv1.Deployment
	if err := managerClient.Get(ctx, key, &got); err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	const wantInitial = `{"replicas":2,"updatedReplicas":2,"readyReplicas":1,"availableReplicas":1}`
	if got.Annotations[deploymentconstants.WorkerStatusAnnotation] != wantInitial {
		t.Fatalf("WorkerStatusAnnotation = %q, want %q", got.Annotations[deploymentconstants.WorkerStatusAnnotation], wantInitial)
	}

	// Second sync with unchanged worker status is a no-op.
	if _, err := adapter.SyncJob(ctx, managerClient, workerClient, key, "wl1", "origin1"); err != nil {
		t.Fatalf("second SyncJob() error = %v", err)
	}
	if statusPatches != 1 || mainPatches != 0 {
		t.Fatalf("no-op sync patches: status=%d main=%d, want status=1 main=0", statusPatches, mainPatches)
	}

	// ResetLocalStatus keeps the annotation for a replacement slice that has
	// quota, was never evicted and still waits for its worker.
	if err := adapter.ResetLocalStatus(ctx, managerClient, key); err != nil {
		t.Fatalf("ResetLocalStatus() with active slice error = %v", err)
	}
	if statusPatches != 1 || mainPatches != 0 {
		t.Fatalf("active-slice reset patches: status=%d main=%d, want status=1 main=0", statusPatches, mainPatches)
	}
	if err := managerClient.Get(ctx, key, &got); err != nil {
		t.Fatalf("Get() after active-slice reset error = %v", err)
	}
	if got.Annotations[deploymentconstants.WorkerStatusAnnotation] != wantInitial {
		t.Fatalf("WorkerStatusAnnotation = %q after active-slice reset, want %q", got.Annotations[deploymentconstants.WorkerStatusAnnotation], wantInitial)
	}

	// Once the active slice is evicted, ResetLocalStatus removes the annotation
	// via the status subresource.
	var curWl kueue.Workload
	if err := managerClient.Get(ctx, types.NamespacedName{Name: "wl1", Namespace: testNamespace}, &curWl); err != nil {
		t.Fatalf("Get(wl1) error = %v", err)
	}
	curWl.Status.Conditions = append(curWl.Status.Conditions, metav1.Condition{
		Type:   kueue.WorkloadEvicted,
		Status: metav1.ConditionTrue,
		Reason: kueue.WorkloadEvictedByPreemption,
	})
	if err := managerClient.Status().Update(ctx, &curWl); err != nil {
		t.Fatalf("Status().Update(wl1) error = %v", err)
	}

	if err := adapter.ResetLocalStatus(ctx, managerClient, key); err != nil {
		t.Fatalf("ResetLocalStatus() after eviction error = %v", err)
	}
	if statusPatches != 2 || mainPatches != 0 {
		t.Fatalf("reset patches: status=%d main=%d, want status=2 main=0", statusPatches, mainPatches)
	}
	if err := managerClient.Get(ctx, key, &got); err != nil {
		t.Fatalf("Get() after reset error = %v", err)
	}
	if _, exists := got.Annotations[deploymentconstants.WorkerStatusAnnotation]; exists {
		t.Fatalf("WorkerStatusAnnotation still present after ResetLocalStatus: %q", got.Annotations[deploymentconstants.WorkerStatusAnnotation])
	}

	// Second ResetLocalStatus when absent is a no-op.
	if err := adapter.ResetLocalStatus(ctx, managerClient, key); err != nil {
		t.Fatalf("second ResetLocalStatus() error = %v", err)
	}
	if statusPatches != 2 || mainPatches != 0 {
		t.Fatalf("second reset patches: status=%d main=%d, want status=2 main=0", statusPatches, mainPatches)
	}

	setWorkloadCondition := func(cond metav1.Condition) {
		t.Helper()
		if err := managerClient.Get(ctx, types.NamespacedName{Name: "wl1", Namespace: testNamespace}, &curWl); err != nil {
			t.Fatalf("Get(wl1) error = %v", err)
		}
		apimeta.SetStatusCondition(&curWl.Status.Conditions, cond)
		if err := managerClient.Status().Update(ctx, &curWl); err != nil {
			t.Fatalf("Status().Update(wl1) error = %v", err)
		}
	}
	hasWorkerStatus := func() bool {
		t.Helper()
		if err := managerClient.Get(ctx, key, &got); err != nil {
			t.Fatalf("Get() error = %v", err)
		}
		_, exists := got.Annotations[deploymentconstants.WorkerStatusAnnotation]
		return exists
	}

	// The evicted slice reserves quota again before any worker admits it: an
	// annotation left from the earlier worker is stale and is removed.
	setWorkloadCondition(metav1.Condition{Type: kueue.WorkloadEvicted, Status: metav1.ConditionFalse, Reason: "QuotaReserved"})
	if _, err := adapter.SyncJob(ctx, managerClient, workerClient, key, "wl1", "origin1"); err != nil {
		t.Fatalf("SyncJob() after re-reservation error = %v", err)
	}
	if !hasWorkerStatus() {
		t.Fatalf("WorkerStatusAnnotation missing after SyncJob")
	}
	if err := adapter.ResetLocalStatus(ctx, managerClient, key); err != nil {
		t.Fatalf("ResetLocalStatus() after re-reservation error = %v", err)
	}
	if hasWorkerStatus() {
		t.Fatalf("WorkerStatusAnnotation still present for a re-reserved slice that no worker admitted")
	}

	// Once a worker admits that slice, ResetLocalStatus keeps the annotation.
	setWorkloadCondition(metav1.Condition{Type: kueue.WorkloadAdmitted, Status: metav1.ConditionTrue, Reason: "Admitted"})
	if _, err := adapter.SyncJob(ctx, managerClient, workerClient, key, "wl1", "origin1"); err != nil {
		t.Fatalf("SyncJob() after admission error = %v", err)
	}
	if err := adapter.ResetLocalStatus(ctx, managerClient, key); err != nil {
		t.Fatalf("ResetLocalStatus() after admission error = %v", err)
	}
	if !hasWorkerStatus() {
		t.Fatalf("WorkerStatusAnnotation removed although the slice is admitted")
	}
}

func TestWorkerStillRuns(t *testing.T) {
	evicted := func(status metav1.ConditionStatus) metav1.Condition {
		return metav1.Condition{Type: kueue.WorkloadEvicted, Status: status, Reason: "Reason"}
	}
	admitted := metav1.Condition{Type: kueue.WorkloadAdmitted, Status: metav1.ConditionTrue, Reason: "Admitted"}
	replacement := func() *utiltestingapi.WorkloadWrapper {
		return utiltestingapi.MakeWorkload("wl2", testNamespace).
			Annotation(workloadslicing.WorkloadSliceReplacementFor, testNamespace+"/wl1")
	}

	cases := map[string]struct {
		latest *kueue.Workload
		want   bool
	}{
		"no quota-reserved slice": {
			latest: nil,
			want:   false,
		},
		"first slice waits for its first worker": {
			latest: utiltestingapi.MakeWorkload("wl1", testNamespace).Obj(),
			want:   false,
		},
		"admitted slice": {
			latest: utiltestingapi.MakeWorkload("wl1", testNamespace).Condition(admitted).Obj(),
			want:   true,
		},
		"admitted slice that was evicted before": {
			latest: utiltestingapi.MakeWorkload("wl1", testNamespace).
				Condition(evicted(metav1.ConditionFalse)).
				Condition(admitted).
				Obj(),
			want: true,
		},
		"replacement slice waits for its worker": {
			latest: replacement().Obj(),
			want:   true,
		},
		"replacement slice reserved quota again after an eviction": {
			latest: replacement().Condition(evicted(metav1.ConditionFalse)).Obj(),
			want:   false,
		},
		"first slice reserved quota again after an eviction": {
			latest: utiltestingapi.MakeWorkload("wl1", testNamespace).Condition(evicted(metav1.ConditionFalse)).Obj(),
			want:   false,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := workerStillRuns(tc.latest); got != tc.want {
				t.Errorf("workerStillRuns() = %v, want %v", got, tc.want)
			}
		})
	}
}
