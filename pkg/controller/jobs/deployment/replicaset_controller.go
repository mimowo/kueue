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
	"strconv"
	"sync/atomic"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	deploymentconstants "sigs.k8s.io/kueue/pkg/controller/jobs/deployment/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/podset"
	"sigs.k8s.io/kueue/pkg/util/parallelize"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

// +kubebuilder:rbac:groups=scheduling.k8s.io,resources=priorityclasses,verbs=list;get;watch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;watch;update;patch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods/eviction,verbs=create
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=workloads,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=workloads/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=workloads/finalizers,verbs=update
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=resourceflavors,verbs=get;list;watch
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=workloadpriorityclasses,verbs=get;list;watch

// ReplicaSet adapts an apps/v1 ReplicaSet owned by an opted-in elastic Deployment
// to Kueue's jobframework.GenericJob (Option A: one Workload slice chain per ReplicaSet).
// Kueue never modifies the ReplicaSet itself.
type ReplicaSet struct {
	*appsv1.ReplicaSet
	deployment           *appsv1.Deployment
	pods                 []corev1.Pod
	myAdmitted           int32
	otherAdmitted        int32
	myActiveWorkloadName string
	skip                 bool
}

var (
	_ jobframework.GenericJob                       = (*ReplicaSet)(nil)
	_ jobframework.TopLevelJob                      = (*ReplicaSet)(nil)
	_ jobframework.JobWithCustomLoad                = (*ReplicaSet)(nil)
	_ jobframework.JobWithSkip                      = (*ReplicaSet)(nil)
	_ jobframework.JobWithCustomStop                = (*ReplicaSet)(nil)
	_ jobframework.JobWithPodLabelSelector          = (*ReplicaSet)(nil)
	_ jobframework.ElasticWorkloadSliceNameProvider = (*ReplicaSet)(nil)
	_ jobframework.JobWithCustomWorkloadAnnotations = (*ReplicaSet)(nil)
)

func newReplicaSetJob() jobframework.GenericJob {
	return &ReplicaSet{
		ReplicaSet: &appsv1.ReplicaSet{},
	}
}

var newReplicaSetReconciler = jobframework.NewGenericReconcilerFactory(
	newReplicaSetJob,
	func(b *builder.Builder, c client.Client) *builder.Builder {
		return b.
			Owns(&corev1.Pod{}, builder.WithPredicates(elasticPodPredicate())).
			Watches(&kueue.Workload{}, handler.EnqueueRequestsFromMapFunc(mapGroupWorkloadToReplicaSets(c)), builder.WithPredicates(workloadGroupPredicate())).
			Watches(&appsv1.Deployment{}, handler.EnqueueRequestsFromMapFunc(mapDeploymentToReplicaSets(c)), builder.WithPredicates(elasticDeploymentPredicate()))
	},
)

func mapGroupWorkloadToReplicaSets(c client.Client) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		wl, ok := obj.(*kueue.Workload)
		if !ok {
			return nil
		}
		group := workloadslicing.WorkloadGroup(wl)
		if group == "" {
			return nil
		}
		var rsList appsv1.ReplicaSetList
		if err := c.List(ctx, &rsList, client.InNamespace(wl.Namespace), client.MatchingFields{indexer.OwnerReferenceUID: group}); err != nil {
			return nil
		}
		reqs := make([]reconcile.Request, 0, len(rsList.Items))
		for i := range rsList.Items {
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&rsList.Items[i])})
		}
		return reqs
	}
}

func mapDeploymentToReplicaSets(c client.Client) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		dep, ok := obj.(*appsv1.Deployment)
		if !ok {
			return nil
		}
		var rsList appsv1.ReplicaSetList
		if err := c.List(ctx, &rsList, client.InNamespace(dep.Namespace), client.MatchingFields{indexer.OwnerReferenceUID: string(dep.UID)}); err != nil {
			return nil
		}
		reqs := make([]reconcile.Request, 0, len(rsList.Items))
		for i := range rsList.Items {
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&rsList.Items[i])})
		}
		return reqs
	}
}

func workloadGroupPredicate() predicate.Predicate {
	isGroupWorkload := func(obj client.Object) bool {
		if !features.Enabled(features.ElasticDeployments) || obj == nil {
			return false
		}
		wl, ok := obj.(*kueue.Workload)
		return ok && workloadslicing.WorkloadGroup(wl) != ""
	}
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool { return isGroupWorkload(e.Object) },
		DeleteFunc: func(e event.DeleteEvent) bool { return isGroupWorkload(e.Object) },
		UpdateFunc: func(e event.UpdateEvent) bool {
			if !features.Enabled(features.ElasticDeployments) {
				return false
			}
			oldWl, okOld := e.ObjectOld.(*kueue.Workload)
			newWl, okNew := e.ObjectNew.(*kueue.Workload)
			if !okOld || !okNew {
				return false
			}
			if workloadslicing.WorkloadGroup(oldWl) == "" && workloadslicing.WorkloadGroup(newWl) == "" {
				return false
			}
			return workload.HasQuotaReservation(oldWl) != workload.HasQuotaReservation(newWl) ||
				workload.IsFinished(oldWl) != workload.IsFinished(newWl) ||
				workload.IsEvicted(oldWl) != workload.IsEvicted(newWl) ||
				workload.ExtractGrantedPodSetCounts(oldWl)[kueue.DefaultPodSetName] != workload.ExtractGrantedPodSetCounts(newWl)[kueue.DefaultPodSetName] ||
				workloadslicing.RolloutReleasableCount(oldWl) != workloadslicing.RolloutReleasableCount(newWl) ||
				workloadslicing.WorkloadGroup(oldWl) != workloadslicing.WorkloadGroup(newWl)
		},
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

func elasticDeploymentPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return false },
		DeleteFunc: func(e event.DeleteEvent) bool {
			dep, ok := e.Object.(*appsv1.Deployment)
			return features.Enabled(features.ElasticDeployments) && ok && deploymentconstants.IsElasticDeployment(dep)
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			if !features.Enabled(features.ElasticDeployments) {
				return false
			}
			oldDep, okOld := e.ObjectOld.(*appsv1.Deployment)
			newDep, okNew := e.ObjectNew.(*appsv1.Deployment)
			if !okOld || !okNew || !deploymentconstants.IsElasticDeployment(newDep) {
				return false
			}
			return ptr.Deref(oldDep.Spec.Replicas, 1) != ptr.Deref(newDep.Spec.Replicas, 1) ||
				oldDep.DeletionTimestamp.IsZero() != newDep.DeletionTimestamp.IsZero() ||
				oldDep.Labels[controllerconstants.QueueLabel] != newDep.Labels[controllerconstants.QueueLabel] ||
				oldDep.Labels[controllerconstants.WorkloadPriorityClassLabel] != newDep.Labels[controllerconstants.WorkloadPriorityClassLabel] ||
				oldDep.Labels[controllerconstants.MaxExecTimeSecondsLabel] != newDep.Labels[controllerconstants.MaxExecTimeSecondsLabel]
		},
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

func elasticPodPredicate() predicate.Predicate {
	isElasticPod := func(obj client.Object) bool {
		return features.Enabled(features.ElasticDeployments) &&
			obj != nil &&
			obj.GetAnnotations()[kueue.WorkloadSliceNameAnnotation] != ""
	}
	return predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return isElasticPod(e.Object) },
		UpdateFunc:  func(e event.UpdateEvent) bool { return isElasticPod(e.ObjectNew) },
		DeleteFunc:  func(e event.DeleteEvent) bool { return isElasticPod(e.Object) },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

func (r *ReplicaSet) Load(ctx context.Context, c client.Client, key *types.NamespacedName) (*jobframework.LoadResult, error) {
	if err := c.Get(ctx, *key, r.ReplicaSet); err != nil {
		if apierrors.IsNotFound(err) {
			if !features.Enabled(features.ElasticDeployments) {
				r.skip = true
				return jobframework.NewLoadResult(false, false), nil
			}
			return jobframework.NewLoadResult(true, false), nil
		}
		return nil, err
	}
	if !features.Enabled(features.ElasticDeployments) {
		r.skip = true
		return jobframework.NewLoadResult(false, true), nil
	}
	if !r.DeletionTimestamp.IsZero() {
		return jobframework.NewLoadResult(true, true), nil
	}

	owner := metav1.GetControllerOf(r.ReplicaSet)
	if owner == nil || owner.Kind != gvk.Kind || owner.APIVersion != gvk.GroupVersion().String() {
		r.skip = true
		return jobframework.NewLoadResult(false, true), nil
	}

	dep := &appsv1.Deployment{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: r.Namespace, Name: owner.Name}, dep); err != nil {
		if apierrors.IsNotFound(err) {
			r.skip = true
			return jobframework.NewLoadResult(false, true), nil
		}
		return nil, err
	}
	if dep.UID != owner.UID || !deploymentconstants.IsElasticDeployment(dep) {
		r.skip = true
		return jobframework.NewLoadResult(false, true), nil
	}

	r.deployment = dep
	// Propagate Deployment-level Kueue metadata onto the in-memory ReplicaSet copy
	// so generic JobReconciler helpers read queue and priority from the Deployment.
	// This integration never writes r.ReplicaSet back to the API server.
	r.syncInMemoryMetadataFromDeployment(dep)

	var podList corev1.PodList
	if err := c.List(ctx, &podList, client.InNamespace(r.Namespace), client.MatchingFields{indexer.OwnerReferenceUID: string(r.UID)}); err != nil {
		return nil, err
	}
	r.pods = podList.Items

	if err := r.loadGroupAdmittedCounts(ctx, c, dep); err != nil {
		return nil, err
	}

	return jobframework.NewLoadResult(false, true), nil
}

func (r *ReplicaSet) loadGroupAdmittedCounts(ctx context.Context, c client.Client, dep *appsv1.Deployment) error {
	var wlList kueue.WorkloadList
	if err := c.List(ctx, &wlList, client.InNamespace(r.Namespace), client.MatchingFields{indexer.WorkloadGroupKey: string(dep.UID)}); err != nil {
		return err
	}

	active := make([]*kueue.Workload, 0, len(wlList.Items))
	replacedNames := sets.New[string]()
	for i := range wlList.Items {
		wl := &wlList.Items[i]
		if workload.IsFinished(wl) || workload.IsEvicted(wl) || !workload.HasQuotaReservation(wl) {
			continue
		}
		active = append(active, wl)
		if prev := wl.Annotations[workloadslicing.WorkloadSliceReplacementFor]; prev != "" {
			replacedNames.Insert(prev)
		}
	}

	latestByOwner := make(map[types.UID]*kueue.Workload, len(active))
	for _, wl := range active {
		if replacedNames.Has(wl.Name) {
			continue
		}
		owner := metav1.GetControllerOf(wl)
		if owner == nil {
			continue
		}
		if existing, ok := latestByOwner[owner.UID]; !ok || isNewerWorkload(wl, existing) {
			latestByOwner[owner.UID] = wl
		}
	}

	r.myAdmitted = 0
	r.otherAdmitted = 0
	r.myActiveWorkloadName = ""
	for ownerUID, wl := range latestByOwner {
		granted := workload.ExtractGrantedPodSetCounts(wl)[kueue.DefaultPodSetName]
		if ownerUID == r.UID {
			r.myAdmitted = granted
			r.myActiveWorkloadName = wl.Name
		} else {
			r.otherAdmitted += granted
		}
	}
	return nil
}

func isNewerWorkload(cand, cur *kueue.Workload) bool {
	if !cand.CreationTimestamp.Equal(&cur.CreationTimestamp) {
		return cand.CreationTimestamp.After(cur.CreationTimestamp.Time)
	}
	return cand.Name > cur.Name
}

func (r *ReplicaSet) syncInMemoryMetadataFromDeployment(dep *appsv1.Deployment) {
	if r.Annotations == nil {
		r.Annotations = make(map[string]string, 1)
	}
	r.Annotations[workloadslicing.EnabledAnnotationKey] = workloadslicing.EnabledAnnotationValue

	if r.Labels == nil {
		r.Labels = make(map[string]string)
	}
	if queueName := dep.Labels[controllerconstants.QueueLabel]; queueName != "" {
		r.Labels[controllerconstants.QueueLabel] = queueName
	}
	if priorityClass, ok := dep.Labels[controllerconstants.WorkloadPriorityClassLabel]; ok {
		r.Labels[controllerconstants.WorkloadPriorityClassLabel] = priorityClass
	} else {
		delete(r.Labels, controllerconstants.WorkloadPriorityClassLabel)
	}
	if maxExecTime, ok := dep.Labels[controllerconstants.MaxExecTimeSecondsLabel]; ok {
		r.Labels[controllerconstants.MaxExecTimeSecondsLabel] = maxExecTime
	} else {
		delete(r.Labels, controllerconstants.MaxExecTimeSecondsLabel)
	}
}

func (r *ReplicaSet) Skip(_ context.Context) bool {
	return r.skip
}

func (r *ReplicaSet) Object() client.Object {
	return r.ReplicaSet
}

func (r *ReplicaSet) GVK() schema.GroupVersionKind {
	return deploymentconstants.ReplicaSetGVK
}

func (r *ReplicaSet) IsTopLevel() bool {
	return true
}

func (r *ReplicaSet) IsSuspended() bool {
	return false
}

func (r *ReplicaSet) Suspend() {}

func (r *ReplicaSet) RunWithPodSetsInfo(_ context.Context, _ client.Client, _ []podset.PodSetInfo) error {
	return nil
}

func (r *ReplicaSet) RestorePodSetsInfo(_ context.Context, _ []podset.PodSetInfo) bool {
	return false
}

func (r *ReplicaSet) PodLabelSelector() string {
	return metav1.FormatLabelSelector(r.Spec.Selector)
}

func (r *ReplicaSet) WorkloadSliceName() string {
	return jobframework.GetWorkloadNameForOwnerWithGVK(r.Name, r.UID, deploymentconstants.ReplicaSetGVK)
}

func isActiveReplicaSetPod(p *corev1.Pod) bool {
	return !utilpod.IsTerminated(p) && !utilpod.HasGate(p, kueue.ElasticJobSchedulingGate)
}

func (r *ReplicaSet) activeUngatedPodCount() int32 {
	var count int32
	for i := range r.pods {
		if isActiveReplicaSetPod(&r.pods[i]) {
			count++
		}
	}
	return count
}

func (r *ReplicaSet) IsActive() bool {
	return r.activeUngatedPodCount() > 0
}

func (r *ReplicaSet) holdAndReleasableCounts() (int32, int32) {
	// Keep quota reserved for any ungated Pods that have not yet finished terminating
	// during a scale-down; the PodSet count drops only once the extra Pods are gone.
	need := max(ptr.Deref(r.Spec.Replicas, 1), r.activeUngatedPodCount())
	if r.deployment == nil || !r.deployment.DeletionTimestamp.IsZero() {
		return need, 0
	}
	depDesired := ptr.Deref(r.deployment.Spec.Replicas, 1)
	if r.myAdmitted > need {
		target := max(need, depDesired-r.otherAdmitted)
		keep := min(r.myAdmitted, target)
		return keep, keep - need
	}
	return need, 0
}

func (r *ReplicaSet) CustomWorkloadAnnotations(wl *kueue.Workload) map[string]string {
	if r.deployment == nil {
		return nil
	}
	anns := map[string]string{
		constants.WorkloadGroupAnnotation: string(r.deployment.UID),
	}
	_, releasable := r.holdAndReleasableCounts()
	if wl != nil && wl.Name == r.myActiveWorkloadName && releasable > 0 {
		anns[constants.WorkloadRolloutReleasableCountAnnotation] = strconv.FormatInt(int64(releasable), 10)
	} else {
		anns[constants.WorkloadRolloutReleasableCountAnnotation] = ""
	}
	return anns
}

func (r *ReplicaSet) PodSets(_ context.Context, _ client.Client) ([]kueue.PodSet, error) {
	count, _ := r.holdAndReleasableCounts()
	return []kueue.PodSet{{
		Name:     kueue.DefaultPodSetName,
		Template: *r.Spec.Template.DeepCopy(),
		Count:    count,
	}}, nil
}

func (r *ReplicaSet) Finished(_ context.Context) (string, bool, bool) {
	if count, _ := r.holdAndReleasableCounts(); count == 0 {
		return "ReplicaSet scaled to zero", true, true
	}
	return "", true, false
}

func (r *ReplicaSet) PodsReady(_ context.Context, _ client.Client, options ...jobframework.PodsReadyOption) bool {
	target := ptr.Deref(r.Spec.Replicas, 1)
	wl := jobframework.PodsReadyWorkload(options...)
	if wl != nil && workload.IsAdmitted(wl) {
		if granted, ok := workload.ExtractGrantedPodSetCounts(wl)[kueue.DefaultPodSetName]; ok && granted < target {
			target = granted
		}
		if features.Enabled(features.PartialPreemption) {
			if preemptionTarget, ok := workload.PreemptionRetainedCount(wl, kueue.DefaultPodSetName); ok {
				target = min(target, preemptionTarget)
			}
		}
	}
	return r.Status.ReadyReplicas >= target
}

func (r *ReplicaSet) Stop(ctx context.Context, c client.Client, _ []podset.PodSetInfo, _ jobframework.StopReason, _ string) (bool, error) {
	var toEvict []*corev1.Pod
	for i := range r.pods {
		p := &r.pods[i]
		if isActiveReplicaSetPod(p) && p.DeletionTimestamp.IsZero() {
			toEvict = append(toEvict, p)
		}
	}
	if len(toEvict) == 0 {
		return false, nil
	}

	var evicted atomic.Int32
	err := parallelize.Until(ctx, len(toEvict), func(i int) error {
		p := toEvict[i]
		eviction := &policyv1.Eviction{
			Name:      p.Name,
			Namespace: p.Namespace,
		}
		if err := c.SubResource("eviction").Create(ctx, p, eviction); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return fmt.Errorf("evicting pod %s/%s: %w", p.Namespace, p.Name, err)
		}
		evicted.Add(1)
		return nil
	})
	return evicted.Load() > 0, err
}
