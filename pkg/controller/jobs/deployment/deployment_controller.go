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
	"slices"
	"strings"
	"sync/atomic"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	coreindexer "sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	deploymentconstants "sigs.k8s.io/kueue/pkg/controller/jobs/deployment/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/podset"
	"sigs.k8s.io/kueue/pkg/util/parallelize"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

var (
	gvk = appsv1.SchemeGroupVersion.WithKind("Deployment")
)

const (
	FrameworkName = deploymentconstants.FrameworkName
)

func RegisterIntegration(m *jobframework.IntegrationManager) error {
	return m.RegisterIntegration(FrameworkName, jobframework.IntegrationCallbacks{
		SetupIndexes:                    SetupIndexes,
		NewJob:                          NewJob,
		NewReconciler:                   NewReconciler,
		GVK:                             gvk,
		SetupWebhook:                    SetupWebhook,
		JobType:                         &appsv1.Deployment{},
		AddToScheme:                     appsv1.AddToScheme,
		ImplicitlyEnabledFrameworkNames: []string{"pod"},
		MultiKueueAdapter:               &multiKueueAdapter{},
	})
}

// +kubebuilder:rbac:groups="apps",resources=deployments,verbs=get;list;watch
// +kubebuilder:rbac:groups="apps",resources=deployments/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="apps",resources=replicasets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods/eviction,verbs=create
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=workloads,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=workloads/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=workloads/finalizers,verbs=update
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=resourceflavors,verbs=get;list;watch
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=workloadpriorityclasses,verbs=get;list;watch

func NewJob() jobframework.GenericJob {
	return &Deployment{Deployment: &appsv1.Deployment{}}
}

var NewReconciler = jobframework.NewGenericReconcilerFactory(NewJob, func(b *builder.Builder, c client.Client) *builder.Builder {
	return b.
		Owns(&appsv1.ReplicaSet{}).
		Watches(&corev1.Pod{}, enqueueDeploymentForPod(c))
})

func enqueueDeploymentForPod(c client.Client) handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
		if !features.Enabled(features.ElasticDeployments) {
			return nil
		}
		pod, ok := obj.(*corev1.Pod)
		if !ok || pod.Annotations[deploymentconstants.NativeElasticPodAnnotation] != "true" {
			return nil
		}
		rsOwner := metav1.GetControllerOfNoCopy(pod)
		if rsOwner == nil || rsOwner.APIVersion != appsv1.SchemeGroupVersion.String() || rsOwner.Kind != "ReplicaSet" {
			return nil
		}
		var rs appsv1.ReplicaSet
		if err := c.Get(ctx, types.NamespacedName{Namespace: pod.Namespace, Name: rsOwner.Name}, &rs); err != nil {
			return nil
		}
		depOwner := metav1.GetControllerOfNoCopy(&rs)
		if depOwner == nil || depOwner.APIVersion != appsv1.SchemeGroupVersion.String() || depOwner.Kind != "Deployment" {
			return nil
		}
		return []reconcile.Request{{
			Namespace: pod.Namespace, Name: depOwner.Name,
		}}
	})
}

// Deployment adapts apps/v1 Deployment to Kueue's GenericJob.
type Deployment struct {
	*appsv1.Deployment
	found          bool
	replicaSets    []appsv1.ReplicaSet
	pods           []*corev1.Pod
	activeWorkload *kueue.Workload
}

var (
	_ jobframework.GenericJob                         = (*Deployment)(nil)
	_ jobframework.JobWithCustomLoad                  = (*Deployment)(nil)
	_ jobframework.JobWithSkip                        = (*Deployment)(nil)
	_ jobframework.JobWithCustomStop                  = (*Deployment)(nil)
	_ jobframework.JobWithCustomEquivalence           = (*Deployment)(nil)
	_ jobframework.ElasticWorkloadNameProvider        = (*Deployment)(nil)
	_ jobframework.ElasticWorkloadSliceNameProvider   = (*Deployment)(nil)
	_ jobframework.JobWithDynamicWorkloadSlicePodSets = (*Deployment)(nil)
)

func fromObject(o runtime.Object) *Deployment {
	return &Deployment{Deployment: o.(*appsv1.Deployment)}
}

func (d *Deployment) Object() client.Object {
	return d.Deployment
}

func (d *Deployment) GVK() schema.GroupVersionKind {
	return gvk
}

func (d *Deployment) isNativeElastic() bool {
	return features.Enabled(features.ElasticDeployments) && workloadslicing.Enabled(d.Deployment)
}

func (d *Deployment) Load(ctx context.Context, c client.Client, key *types.NamespacedName) (*jobframework.LoadResult, error) {
	if d.Deployment == nil {
		d.Deployment = &appsv1.Deployment{}
	}
	if err := c.Get(ctx, *key, d.Deployment); err != nil {
		if client.IgnoreNotFound(err) != nil {
			return nil, err
		}
		d.found = false
		return jobframework.NewLoadResult(true, false), nil
	}
	d.found = true

	if !d.isNativeElastic() || !d.DeletionTimestamp.IsZero() {
		return jobframework.NewLoadResult(!d.DeletionTimestamp.IsZero(), true), nil
	}

	ownedRS, err := listOwnedReplicaSets(ctx, c, d.Deployment)
	if err != nil {
		return nil, err
	}
	sortReplicaSetsOldestFirst(ownedRS)
	d.replicaSets = ownedRS

	pods, err := workloadslicing.ListPodsForWorkloadSlice(ctx, c, d.Namespace, d.GetWorkloadSliceName())
	if err != nil {
		return nil, fmt.Errorf("listing Pods for Deployment %s: %w", key, err)
	}
	d.pods = pods

	notFinished, err := workloadslicing.FindNotFinishedWorkloads(ctx, c, d.Deployment, gvk)
	if err != nil {
		return nil, fmt.Errorf("finding active Workloads for Deployment %s: %w", key, err)
	}
	d.activeWorkload = workloadslicing.SelectLatestActiveWorkload(notFinished)

	return jobframework.NewLoadResult(false, true), nil
}

func (d *Deployment) Skip(context.Context) bool {
	if !features.Enabled(features.ElasticDeployments) {
		return true
	}
	if !d.found {
		// Allow finalizing orphaned Deployment-owned Workloads after deletion.
		return false
	}
	return !workloadslicing.Enabled(d.Deployment)
}

// IsSuspended always returns false: admission is controlled by gating Pods
// rather than toggling spec.paused.
func (d *Deployment) IsSuspended() bool {
	return false
}

func (d *Deployment) Suspend() {}

func (d *Deployment) RunWithPodSetsInfo(context.Context, client.Client, []podset.PodSetInfo) error {
	return nil
}

func (d *Deployment) RestorePodSetsInfo(context.Context, []podset.PodSetInfo) bool {
	return false
}

func (d *Deployment) Finished(context.Context) (string, bool, bool) {
	return "", true, false
}

// podHoldsQuota reports whether p has been released by Kueue and has not
// reached a terminal phase. Terminating Pods still hold quota until gone.
func podHoldsQuota(p *corev1.Pod) bool {
	return !utilpod.IsTerminated(p) && !utilpod.HasGate(p, kueue.ElasticJobSchedulingGate)
}

// podIsRunning reports whether p holds quota and is not being deleted.
func podIsRunning(p *corev1.Pod) bool {
	return podHoldsQuota(p) && p.DeletionTimestamp.IsZero()
}

// podIsReady reports whether p is running and carries PodReady=True.
func podIsReady(p *corev1.Pod) bool {
	return podIsRunning(p) && utilpod.HasCondition(p, &corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionTrue})
}

// IsActive reports whether any Pod of this Deployment still holds quota.
func (d *Deployment) IsActive() bool {
	return slices.ContainsFunc(d.pods, podHoldsQuota)
}

func (d *Deployment) SupportsDynamicWorkloadSlicePodSets() bool {
	return d.isNativeElastic()
}

// Stop evicts all running Pods in parallel via the Eviction API.
func (d *Deployment) Stop(ctx context.Context, c client.Client, _ []podset.PodSetInfo, _ jobframework.StopReason, _ string) (bool, error) {
	log := ctrl.LoggerFrom(ctx)
	toEvict := make([]*corev1.Pod, 0, len(d.pods))
	for _, p := range d.pods {
		if podIsRunning(p) {
			toEvict = append(toEvict, p)
		}
	}
	if len(toEvict) == 0 {
		return false, nil
	}

	var stoppedNow atomic.Bool
	errs := make([]error, len(toEvict))
	_ = parallelize.Until(ctx, len(toEvict), func(i int) error {
		p := toEvict[i]
		eviction := &policyv1.Eviction{
			Name:      p.Name,
			Namespace: p.Namespace,
		}
		if err := c.SubResource("eviction").Create(ctx, p, eviction); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			errs[i] = fmt.Errorf("evicting pod %s: %w", klog.KObj(p), err)
			return nil
		}
		log.V(3).Info("Evicted elastic Deployment pod", "pod", klog.KObj(p))
		stoppedNow.Store(true)
		return nil
	})
	return stoppedNow.Load(), errors.Join(errs...)
}

func (d *Deployment) PodsReady(_ context.Context, _ client.Client, options ...jobframework.PodsReadyOption) bool {
	desiredTotal := ptr.Deref(d.Spec.Replicas, 1)
	if desiredTotal <= 0 {
		return true
	}
	minAvailable := d.minAvailableReplicas(desiredTotal)

	wl := jobframework.PodsReadyWorkload(options...)
	if wl == nil {
		return d.Status.ReadyReplicas >= minAvailable
	}
	var grantedTotal int32
	for _, count := range workload.ExtractGrantedPodSetCounts(wl) {
		grantedTotal += count
	}
	if grantedTotal <= 0 {
		return true
	}

	var readyTotal int32
	// On a paused MultiKueue management copy, read readyReplicas from the
	// worker-status annotation; an unparseable value counts as 0 ready.
	if raw, ok := d.Annotations[deploymentconstants.WorkerStatusAnnotation]; d.Spec.Paused && ok {
		var ws deploymentconstants.WorkerStatus
		if err := json.Unmarshal([]byte(raw), &ws); err == nil {
			readyTotal = ws.ReadyReplicas
		}
	} else {
		for _, p := range d.pods {
			if podIsReady(p) {
				readyTotal++
			}
		}
	}
	return readyTotal >= min(grantedTotal, minAvailable)
}

func (d *Deployment) GetWorkloadSliceName() string {
	return jobframework.GetWorkloadNameForOwnerWithGVK(d.Name, deploymentconstants.OwnerUID(d.Deployment), gvk)
}

// EquivalentToWorkload checks ownership, execution-time limit, and that the
// current Pod template shape is present in wl (or replicas == 0), allowing
// same-shape rollouts and transient replica lags without marking wl OutOfSync.
func (d *Deployment) EquivalentToWorkload(_ context.Context, _ client.Client, wl *kueue.Workload) (bool, error) {
	owner := metav1.GetControllerOfNoCopy(wl)
	if owner == nil ||
		owner.Kind != gvk.Kind ||
		owner.APIVersion != gvk.GroupVersion().String() ||
		owner.Name != d.Name {
		return false, nil
	}
	if features.Enabled(features.FinishOrphanedWorkloads) && owner.UID != d.UID {
		return false, nil
	}
	const defaultDuration = int32(-1)
	if ptr.Deref(wl.Spec.MaximumExecutionTimeSeconds, defaultDuration) != ptr.Deref(jobframework.MaximumExecutionTimeSeconds(d), defaultDuration) {
		return false, nil
	}
	if ptr.Deref(d.Spec.Replicas, 1) == 0 {
		return true, nil
	}
	return deploymentconstants.FindPodSetByShape(wl, &d.Spec.Template.Spec) != nil, nil
}

// GetWorkloadNameExtraPart anchors replacement slice names to the Deployment's
// generation and the reserved Workload being replaced (its UID, or its name
// when UID is empty) so retries are deterministic while new generations or
// successor slices get distinct names.
func (d *Deployment) GetWorkloadNameExtraPart() string {
	if d.activeWorkload != nil {
		if id := string(d.activeWorkload.UID); id != "" {
			return fmt.Sprintf("g%d-%s", d.Generation, id)
		}
		if d.activeWorkload.Name != "" {
			return fmt.Sprintf("g%d-%s", d.Generation, d.activeWorkload.Name)
		}
	}
	return fmt.Sprintf("g%d", d.Generation)
}

func SetupIndexes(ctx context.Context, indexer client.FieldIndexer) error {
	if err := jobframework.SetupWorkloadOwnerIndex(ctx, indexer, gvk); err != nil {
		return err
	}
	return indexer.IndexField(ctx, &appsv1.ReplicaSet{}, coreindexer.OwnerReferenceUID, coreindexer.IndexOwnerUID)
}

func listOwnedReplicaSets(ctx context.Context, c client.Client, dep *appsv1.Deployment) ([]appsv1.ReplicaSet, error) {
	var rsList appsv1.ReplicaSetList
	if err := c.List(ctx, &rsList,
		client.InNamespace(dep.Namespace),
		client.MatchingFields{coreindexer.OwnerReferenceUID: string(dep.UID)},
	); err != nil {
		return nil, fmt.Errorf("listing ReplicaSets for Deployment %s: %w", klog.KObj(dep), err)
	}
	owned := make([]appsv1.ReplicaSet, 0, len(rsList.Items))
	for i := range rsList.Items {
		if metav1.IsControlledBy(&rsList.Items[i], dep) {
			owned = append(owned, rsList.Items[i])
		}
	}
	return owned, nil
}

func sortReplicaSetsOldestFirst(rss []appsv1.ReplicaSet) {
	slices.SortFunc(rss, func(a, b appsv1.ReplicaSet) int {
		if c := deploymentconstants.CompareReplicaSetsNewestFirst(&b, &a); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
}
