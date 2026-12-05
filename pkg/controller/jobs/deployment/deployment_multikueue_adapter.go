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
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	deploymentconstants "sigs.k8s.io/kueue/pkg/controller/jobs/deployment/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/api"
	clientutil "sigs.k8s.io/kueue/pkg/util/client"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

type multiKueueAdapter struct{}

var (
	_ jobframework.MultiKueueAdapter             = (*multiKueueAdapter)(nil)
	_ jobframework.MultiKueueWatcher             = (*multiKueueAdapter)(nil)
	_ jobframework.MultiKueueLocalJobWatcher     = (*multiKueueAdapter)(nil)
	_ jobframework.MultiKueueLocalStatusResetter = (*multiKueueAdapter)(nil)
)

const maxReplacementChainDepth = 16

// sliceCoversDeploymentSpec reports whether wl allows the worker to run dep's
// full spec: either dep is scaled to 0, or wl contains dep's Pod template shape
// with a count of at least dep's desired replicas.
func sliceCoversDeploymentSpec(wl *kueue.Workload, dep *appsv1.Deployment) bool {
	desired := ptr.Deref(dep.Spec.Replicas, 1)
	if desired == 0 {
		return true
	}
	ps := deploymentconstants.FindPodSetByShape(wl, &dep.Spec.Template.Spec)
	return ps != nil && ps.Count >= desired
}

func (b *multiKueueAdapter) SyncJob(ctx context.Context, localClient client.Client, remoteClient client.Client, key types.NamespacedName, workloadName, origin string) (bool, error) {
	localDep := appsv1.Deployment{}
	if err := localClient.Get(ctx, key, &localDep); err != nil {
		return false, err
	}

	localWl := kueue.Workload{}
	if err := localClient.Get(ctx, types.NamespacedName{Namespace: key.Namespace, Name: workloadName}, &localWl); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}

	remoteDep := appsv1.Deployment{}
	err := remoteClient.Get(ctx, key, &remoteDep)
	if apierrors.IsNotFound(err) {
		return false, b.createRemote(ctx, remoteClient, &localDep, &localWl, origin)
	}
	if err != nil {
		return false, err
	}

	return false, b.updateRemote(ctx, localClient, remoteClient, &localDep, &remoteDep, &localWl)
}

func (b *multiKueueAdapter) createRemote(ctx context.Context, remoteClient client.Client, localDep *appsv1.Deployment, localWl *kueue.Workload, origin string) error {
	log := ctrl.LoggerFrom(ctx)
	desired := ptr.Deref(localDep.Spec.Replicas, 1)
	ps := deploymentconstants.FindPodSetByShape(localWl, &localDep.Spec.Template.Spec)
	if desired > 0 && ps == nil {
		log.V(3).Info("Deferring remote Deployment creation until replacement workload slice matching current shape is admitted",
			"deployment", klog.KObj(localDep),
			"workload", klog.KObj(localWl))
		return nil
	}

	remoteDep := appsv1.Deployment{
		ObjectMeta: api.CloneObjectMetaForCreation(&localDep.ObjectMeta),
		Spec:       *localDep.Spec.DeepCopy(),
	}
	remoteDep.Spec.Paused = false
	delete(remoteDep.Annotations, deploymentconstants.DeploymentRevisionAnnotation)
	delete(remoteDep.Annotations, deploymentconstants.WorkerStatusAnnotation)
	if desired > 0 && ps.Count < desired {
		remoteDep.Spec.Replicas = new(ps.Count)
	}

	jobframework.SetMultiKueueMeta(&remoteDep, localWl.Name, origin)
	if remoteDep.Annotations == nil {
		remoteDep.Annotations = make(map[string]string, 1)
	}
	remoteDep.Annotations[kueue.MultiKueueOriginUIDAnnotation] = string(localDep.UID)

	return remoteClient.Create(ctx, &remoteDep)
}

func (b *multiKueueAdapter) updateRemote(ctx context.Context, localClient, remoteClient client.Client, localDep, remoteDep *appsv1.Deployment, localWl *kueue.Workload) error {
	log := ctrl.LoggerFrom(ctx)
	replaced, err := isReplacedByCurrentRemoteSlice(ctx, localClient, remoteDep, localWl)
	if err != nil {
		return err
	}
	if replaced {
		log.V(3).Info("Skipping Deployment sync for a workload slice already replaced on remote",
			"currentWorkload", klog.KRef(remoteDep.Namespace, jobframework.PrebuiltWorkloadNameFor(remoteDep)),
			"staleWorkload", klog.KObj(localWl))
		return nil
	}

	canSyncSpec := sliceCoversDeploymentSpec(localWl, localDep)
	if !canSyncSpec {
		log.V(3).Info("Skipping stale elastic Deployment spec sync until replacement workload slice is admitted",
			"deployment", klog.KObj(localDep),
			"workload", klog.KObj(localWl))
	}

	if err := clientutil.Patch(ctx, remoteClient, remoteDep, func() (bool, error) {
		changed := false
		if canSyncSpec {
			desiredSpec := localDep.Spec.DeepCopy()
			desiredSpec.Paused = false
			if remoteDep.Spec.Selector != nil {
				desiredSpec.Selector = remoteDep.Spec.Selector.DeepCopy()
			}
			if !equality.Semantic.DeepEqual(remoteDep.Spec, *desiredSpec) {
				remoteDep.Spec = *desiredSpec
				changed = true
			}
		}
		if jobframework.PrebuiltWorkloadNameFor(remoteDep) != localWl.Name {
			jobframework.SetPrebuiltWorkloadName(remoteDep, localWl.Name)
			changed = true
		}
		if remoteDep.Annotations[kueue.MultiKueueOriginUIDAnnotation] != string(localDep.UID) {
			if remoteDep.Annotations == nil {
				remoteDep.Annotations = make(map[string]string, 1)
			}
			remoteDep.Annotations[kueue.MultiKueueOriginUIDAnnotation] = string(localDep.UID)
			changed = true
		}
		return changed, nil
	}); err != nil {
		return fmt.Errorf("patching remote Deployment %s: %w", klog.KObj(remoteDep), err)
	}
	return syncWorkerStatus(ctx, localClient, localDep, remoteDep)
}

func syncWorkerStatus(ctx context.Context, localClient client.Client, localDep, remoteDep *appsv1.Deployment) error {
	payload, err := json.Marshal(deploymentconstants.WorkerStatus{
		Replicas:          remoteDep.Status.Replicas,
		UpdatedReplicas:   remoteDep.Status.UpdatedReplicas,
		ReadyReplicas:     remoteDep.Status.ReadyReplicas,
		AvailableReplicas: remoteDep.Status.AvailableReplicas,
	})
	if err != nil {
		return err
	}
	want := string(payload)
	if localDep.Annotations[deploymentconstants.WorkerStatusAnnotation] == want {
		return nil
	}
	// Patch through the status subresource so writing the annotation does not
	// bump the Deployment's metadata.generation (Kubernetes's deployment status
	// strategy keeps annotations without incrementing generation; watch this on
	// Kubernetes upgrades).
	return clientutil.PatchStatus(ctx, localClient, localDep, func() (bool, error) {
		if localDep.Annotations == nil {
			localDep.Annotations = make(map[string]string, 1)
		}
		localDep.Annotations[deploymentconstants.WorkerStatusAnnotation] = want
		return true, nil
	})
}

func (b *multiKueueAdapter) ResetLocalStatus(ctx context.Context, localClient client.Client, key types.NamespacedName) error {
	localDep := appsv1.Deployment{}
	if err := localClient.Get(ctx, key, &localDep); err != nil {
		return client.IgnoreNotFound(err)
	}
	if _, exists := localDep.Annotations[deploymentconstants.WorkerStatusAnnotation]; !exists {
		return nil
	}
	latest, err := workloadslicing.FindLatestActiveWorkload(ctx, localClient, &localDep, gvk)
	if err != nil {
		return err
	}
	if workerStillRuns(latest) {
		return nil
	}
	return clientutil.PatchStatus(ctx, localClient, &localDep, func() (bool, error) {
		delete(localDep.Annotations, deploymentconstants.WorkerStatusAnnotation)
		return true, nil
	})
}

// workerStillRuns reports whether a worker still runs the Deployment whose
// latest quota-reserved, non-evicted slice is latest, so that the status copied
// from that worker is still valid. That is the case when the slice is admitted,
// or when it is a replacement slice that waits for its worker and was never
// evicted: the Pods of the slice it replaces keep running there. An evicted
// slice lost its worker copy (the Evicted condition stays on the Workload, with
// status False, after it reserves quota again), so the copied status is stale
// until a worker admits it.
func workerStillRuns(latest *kueue.Workload) bool {
	if latest == nil {
		return false
	}
	if workload.IsAdmitted(latest) {
		return true
	}
	wasEvicted := apimeta.FindStatusCondition(latest.Status.Conditions, kueue.WorkloadEvicted) != nil
	return workloadslicing.ScaledUp(latest) && !wasEvicted
}

// isReplacedByCurrentRemoteSlice reports whether remoteDep already references a
// non-evicted, non-finished slice in the same chain that replaces localWl.
// This prevents a stale reconcile of an older slice from repointing remoteDep
// backwards before the scheduler finishes marking the older slice replaced.
func isReplacedByCurrentRemoteSlice(ctx context.Context, localClient client.Client, remoteDep *appsv1.Deployment, localWl *kueue.Workload) (bool, error) {
	currentName := jobframework.PrebuiltWorkloadNameFor(remoteDep)
	if currentName == "" || currentName == localWl.Name {
		return false, nil
	}
	localKey := workload.Key(localWl)
	sliceName := workloadslicing.SliceName(localWl)

	visited := sets.New[workload.Reference]()
	cursorName := currentName
	for range maxReplacementChainDepth {
		cursorKey := workload.NewReference(remoteDep.Namespace, cursorName)
		if visited.Has(cursorKey) {
			return false, nil
		}
		visited.Insert(cursorKey)

		cursor := &kueue.Workload{}
		if err := localClient.Get(ctx, types.NamespacedName{Namespace: remoteDep.Namespace, Name: cursorName}, cursor); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		if cursorName == currentName && (workload.IsEvicted(cursor) || workload.IsFinished(cursor)) {
			return false, nil
		}
		if workloadslicing.SliceName(cursor) != sliceName {
			return false, nil
		}
		replKey := workloadslicing.ReplacementForKey(cursor)
		if replKey == nil {
			return false, nil
		}
		if *replKey == localKey {
			return true, nil
		}
		_, nextName, ok := strings.Cut(string(*replKey), "/")
		if !ok {
			return false, nil
		}
		cursorName = nextName
	}
	return false, nil
}

func (b *multiKueueAdapter) DeleteRemoteObject(ctx context.Context, _ client.Client, remoteClient client.Client, key types.NamespacedName) error {
	dep := appsv1.Deployment{}
	dep.SetName(key.Name)
	dep.SetNamespace(key.Namespace)
	return client.IgnoreNotFound(remoteClient.Delete(ctx, &dep, client.PropagationPolicy(metav1.DeletePropagationBackground)))
}

func (b *multiKueueAdapter) IsJobManagedByKueue(ctx context.Context, c client.Client, key types.NamespacedName) (bool, string, error) {
	dep := appsv1.Deployment{}
	if err := c.Get(ctx, key, &dep); err != nil {
		return false, "", err
	}
	if !features.Enabled(features.ElasticDeployments) {
		return false, fmt.Sprintf("feature gate %s is not enabled", features.ElasticDeployments), nil
	}
	if !workloadslicing.Enabled(&dep) {
		return false, fmt.Sprintf("Deployment does not have %s=%s enabled", workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue), nil
	}
	if !dep.Spec.Paused {
		return false, "Deployment must be paused on the management cluster for MultiKueue; set spec.paused=true", nil
	}
	ownedRS, err := listOwnedReplicaSets(ctx, c, &dep)
	if err != nil {
		return false, "", err
	}
	if len(ownedRS) > 0 {
		return false, "Deployment owns local ReplicaSets on the management cluster; recreate it paused in a MultiKueue queue", nil
	}
	return true, "", nil
}

func (b *multiKueueAdapter) GVK() schema.GroupVersionKind {
	return gvk
}

func (*multiKueueAdapter) GetEmptyList() client.ObjectList {
	return &appsv1.DeploymentList{}
}

// NewEmptyLocalJob lets the MultiKueue workload reconciler watch manager-side
// Deployments so same-shape spec updates (such as image or env rollouts that do
// not alter Workload PodSets) promptly trigger SyncJob.
func (*multiKueueAdapter) NewEmptyLocalJob() client.Object {
	return &appsv1.Deployment{}
}

func (*multiKueueAdapter) WorkloadKeysFor(o runtime.Object) ([]types.NamespacedName, error) {
	dep, isDep := o.(*appsv1.Deployment)
	if !isDep {
		return nil, errors.New("not a deployment")
	}

	prebuiltWorkload := jobframework.PrebuiltWorkloadNameFor(dep)
	if prebuiltWorkload == "" {
		return nil, fmt.Errorf("no prebuilt workload found for deployment: %s", klog.KObj(dep))
	}

	return []types.NamespacedName{{Name: prebuiltWorkload, Namespace: dep.Namespace}}, nil
}
