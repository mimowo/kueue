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

package elasticdeployment

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

const deploymentRevisionAnnotation = "deployment.kubernetes.io/revision"

// ReplicaSetInfo summarizes a ReplicaSet owned by a Deployment.
type ReplicaSetInfo struct {
	Name              string
	UID               types.UID
	Revision          int64
	SpecReplicas      int32
	StatusReplicas    int32
	ReadyReplicas     int32
	AvailableReplicas int32
	Image             string
	ReplicaSet        appsv1.ReplicaSet
}

// ListDeploymentReplicaSets returns the Deployment's ReplicaSets sorted by
// revision ascending (falling back to creation time, then name).
func ListDeploymentReplicaSets(ctx context.Context, c client.Client, dep *appsv1.Deployment) ([]ReplicaSetInfo, error) {
	var rsList appsv1.ReplicaSetList
	if err := c.List(ctx, &rsList, client.InNamespace(dep.Namespace)); err != nil {
		return nil, err
	}
	var out []ReplicaSetInfo
	for i := range rsList.Items {
		rs := rsList.Items[i]
		if !isOwnedByUID(&rs, dep.UID) {
			continue
		}
		rev, _ := strconv.ParseInt(rs.Annotations[deploymentRevisionAnnotation], 10, 64)
		image := ""
		if len(rs.Spec.Template.Spec.Containers) > 0 {
			image = rs.Spec.Template.Spec.Containers[0].Image
		}
		out = append(out, ReplicaSetInfo{
			Name:              rs.Name,
			UID:               rs.UID,
			Revision:          rev,
			SpecReplicas:      ptr.Deref(rs.Spec.Replicas, 1),
			StatusReplicas:    rs.Status.Replicas,
			ReadyReplicas:     rs.Status.ReadyReplicas,
			AvailableReplicas: rs.Status.AvailableReplicas,
			Image:             image,
			ReplicaSet:        rs,
		})
	}
	slices.SortFunc(out, func(a, b ReplicaSetInfo) int {
		return cmp.Or(
			cmp.Compare(a.Revision, b.Revision),
			a.ReplicaSet.CreationTimestamp.Compare(b.ReplicaSet.CreationTimestamp.Time),
			cmp.Compare(a.Name, b.Name),
		)
	})
	return out, nil
}

// PodState classifies a Pod for observation in Deployment tests.
type PodState string

const (
	PodStateGated           PodState = "Gated"
	PodStateRunningAndReady PodState = "RunningAndReady"
	PodStateNotReady        PodState = "NotReady"
	PodStateTerminating     PodState = "Terminating"
)

// PodInfo captures the test-relevant state and scheduling attributes of a Pod.
type PodInfo struct {
	Name            string
	UID             types.UID
	ReplicaSetName  string
	ReplicaSetUID   types.UID
	Image           string
	State           PodState
	SchedulingGates []string
	NodeSelector    map[string]string
	Tolerations     []corev1.Toleration
	Pod             corev1.Pod
}

// PodCounts aggregates Pod counts by state.
type PodCounts struct {
	Total           int
	Gated           int
	RunningAndReady int
	NotReady        int
	Terminating     int
}

func (c *PodCounts) add(state PodState) {
	c.Total++
	switch state {
	case PodStateGated:
		c.Gated++
	case PodStateRunningAndReady:
		c.RunningAndReady++
	case PodStateNotReady:
		c.NotReady++
	case PodStateTerminating:
		c.Terminating++
	}
}

// DeploymentPods holds a Deployment's Pods grouped by ReplicaSet and by PodState.
type DeploymentPods struct {
	All          []PodInfo
	ByReplicaSet map[string][]PodInfo
	ByState      map[PodState][]PodInfo
	Counts       PodCounts
	CountsByRS   map[string]PodCounts
}

// ObserveDeploymentPods lists all Pods belonging to the Deployment's ReplicaSets,
// grouped by ReplicaSet name and by PodState.
func ObserveDeploymentPods(ctx context.Context, c client.Client, dep *appsv1.Deployment) (*DeploymentPods, error) {
	rss, err := ListDeploymentReplicaSets(ctx, c, dep)
	if err != nil {
		return nil, err
	}
	rsByUID := make(map[types.UID]string, len(rss))
	for _, rs := range rss {
		rsByUID[rs.UID] = rs.Name
	}

	var podList corev1.PodList
	if err := c.List(ctx, &podList, client.InNamespace(dep.Namespace)); err != nil {
		return nil, err
	}

	res := &DeploymentPods{
		ByReplicaSet: make(map[string][]PodInfo, len(rss)),
		ByState:      make(map[PodState][]PodInfo),
		CountsByRS:   make(map[string]PodCounts, len(rss)),
	}
	for i := range podList.Items {
		pod := podList.Items[i]
		rsName, rsUID, ok := owningReplicaSet(&pod, rsByUID)
		if !ok {
			continue
		}
		state := classifyPod(&pod)
		gates := make([]string, 0, len(pod.Spec.SchedulingGates))
		for _, g := range pod.Spec.SchedulingGates {
			gates = append(gates, g.Name)
		}
		image := ""
		if len(pod.Spec.Containers) > 0 {
			image = pod.Spec.Containers[0].Image
		}
		info := PodInfo{
			Name:            pod.Name,
			UID:             pod.UID,
			ReplicaSetName:  rsName,
			ReplicaSetUID:   rsUID,
			Image:           image,
			State:           state,
			SchedulingGates: gates,
			NodeSelector:    maps.Clone(pod.Spec.NodeSelector),
			Tolerations:     slices.Clone(pod.Spec.Tolerations),
			Pod:             pod,
		}
		res.All = append(res.All, info)
		res.ByReplicaSet[rsName] = append(res.ByReplicaSet[rsName], info)
		res.ByState[state] = append(res.ByState[state], info)
		res.Counts.add(state)
		rsCounts := res.CountsByRS[rsName]
		rsCounts.add(state)
		res.CountsByRS[rsName] = rsCounts
	}
	slices.SortFunc(res.All, func(a, b PodInfo) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return res, nil
}

func owningReplicaSet(pod *corev1.Pod, rsByUID map[types.UID]string) (string, types.UID, bool) {
	for _, ref := range pod.OwnerReferences {
		if ref.Kind == "ReplicaSet" {
			if name, ok := rsByUID[ref.UID]; ok {
				return name, ref.UID, true
			}
		}
	}
	return "", "", false
}

func classifyPod(pod *corev1.Pod) PodState {
	if !pod.DeletionTimestamp.IsZero() {
		return PodStateTerminating
	}
	if len(pod.Spec.SchedulingGates) > 0 {
		return PodStateGated
	}
	if isPodRunningAndReady(pod) {
		return PodStateRunningAndReady
	}
	return PodStateNotReady
}

// OwnerInfo identifies the controller owner of a Workload.
type OwnerInfo struct {
	Kind string
	Name string
	UID  types.UID
}

// PodSetSummary summarizes one PodSet of a Workload together with its admitted
// count and flavor assignments, if any.
type PodSetSummary struct {
	Name            kueue.PodSetReference
	Count           int32
	AssignedCount   *int32
	AssignedFlavors map[corev1.ResourceName]kueue.ResourceFlavorReference
}

// WorkloadInfo summarizes a Kueue Workload associated with a Deployment,
// regardless of whether it is owned by the Deployment, a ReplicaSet, or a Pod.
type WorkloadInfo struct {
	Name          string
	UID           types.UID
	Owner         OwnerInfo
	Admitted      bool
	QuotaReserved bool
	Pending       bool
	Finished      bool
	Evicted       bool
	PodSets       []PodSetSummary
	ReplacedSlice string
	SliceName     string
	Workload      kueue.Workload
}

// ListDeploymentWorkloads returns all Kueue Workloads belonging to dep:
// those owned by dep directly, by any of its ReplicaSets, by any of its Pods,
// or labelled with dep's UID via kueue.x-k8s.io/job-uid (which also catches
// finished Workloads whose Pod has already been deleted).
func ListDeploymentWorkloads(ctx context.Context, c client.Client, dep *appsv1.Deployment) ([]WorkloadInfo, error) {
	rss, err := ListDeploymentReplicaSets(ctx, c, dep)
	if err != nil {
		return nil, err
	}
	pods, err := ObserveDeploymentPods(ctx, c, dep)
	if err != nil {
		return nil, err
	}

	ownerUIDs := sets.New[types.UID](dep.UID)
	for _, rs := range rss {
		ownerUIDs.Insert(rs.UID)
	}
	for _, p := range pods.All {
		ownerUIDs.Insert(p.UID)
	}

	var wlList kueue.WorkloadList
	if err := c.List(ctx, &wlList, client.InNamespace(dep.Namespace)); err != nil {
		return nil, err
	}

	var out []WorkloadInfo
	for i := range wlList.Items {
		wl := wlList.Items[i]
		if !isOwnedByAnyUID(&wl, ownerUIDs) && wl.Labels[controllerconstants.JobUIDLabel] != string(dep.UID) {
			continue
		}

		admitted := workload.IsAdmitted(&wl)
		finished := workload.IsFinished(&wl)
		info := WorkloadInfo{
			Name:          wl.Name,
			UID:           wl.UID,
			Owner:         workloadOwner(&wl),
			Admitted:      admitted,
			QuotaReserved: workload.HasQuotaReservation(&wl),
			Pending:       !admitted && !finished,
			Finished:      finished,
			Evicted:       workload.IsEvicted(&wl),
			PodSets:       summarizePodSets(&wl),
			ReplacedSlice: wl.Annotations[workloadslicing.WorkloadSliceReplacementFor],
			SliceName:     wl.Annotations[kueue.WorkloadSliceNameAnnotation],
			Workload:      wl,
		}
		out = append(out, info)
	}

	slices.SortFunc(out, func(a, b WorkloadInfo) int {
		return cmp.Or(
			a.Workload.CreationTimestamp.Compare(b.Workload.CreationTimestamp.Time),
			cmp.Compare(a.Name, b.Name),
		)
	})
	return out, nil
}

func workloadOwner(wl *kueue.Workload) OwnerInfo {
	if ref := metav1.GetControllerOf(wl); ref != nil {
		return OwnerInfo{Kind: ref.Kind, Name: ref.Name, UID: ref.UID}
	}
	if len(wl.OwnerReferences) > 0 {
		ref := wl.OwnerReferences[0]
		return OwnerInfo{Kind: ref.Kind, Name: ref.Name, UID: ref.UID}
	}
	return OwnerInfo{}
}

func summarizePodSets(wl *kueue.Workload) []PodSetSummary {
	assignments := make(map[kueue.PodSetReference]kueue.PodSetAssignment)
	if wl.Status.Admission != nil {
		for _, psa := range wl.Status.Admission.PodSetAssignments {
			assignments[psa.Name] = psa
		}
	}
	out := make([]PodSetSummary, 0, len(wl.Spec.PodSets))
	for _, ps := range wl.Spec.PodSets {
		summary := PodSetSummary{
			Name:  ps.Name,
			Count: ps.Count,
		}
		if psa, ok := assignments[ps.Name]; ok {
			summary.AssignedFlavors = maps.Clone(psa.Flavors)
			if psa.Count != nil {
				summary.AssignedCount = new(*psa.Count)
			}
		}
		out = append(out, summary)
	}
	return out
}

// ClusterQueueQuota summarizes a ClusterQueue's reserved and used quota per
// flavor and resource.
type ClusterQueueQuota struct {
	Reserved          map[kueue.ResourceFlavorReference]corev1.ResourceList
	Used              map[kueue.ResourceFlavorReference]corev1.ResourceList
	AdmittedWorkloads int32
	PendingWorkloads  int32
}

// ReservedQty returns the reserved quantity for flavor and res (zero if absent).
func (q *ClusterQueueQuota) ReservedQty(flavor kueue.ResourceFlavorReference, res corev1.ResourceName) resource.Quantity {
	if m, ok := q.Reserved[flavor]; ok {
		return m[res]
	}
	return resource.Quantity{}
}

// UsedQty returns the used quantity for flavor and res (zero if absent).
func (q *ClusterQueueQuota) UsedQty(flavor kueue.ResourceFlavorReference, res corev1.ResourceName) resource.Quantity {
	if m, ok := q.Used[flavor]; ok {
		return m[res]
	}
	return resource.Quantity{}
}

// ObserveClusterQueueQuota reads the ClusterQueue status and extracts reserved
// and used quotas per flavor and resource.
func ObserveClusterQueueQuota(ctx context.Context, c client.Client, cqName string) (*ClusterQueueQuota, error) {
	var cq kueue.ClusterQueue
	if err := c.Get(ctx, types.NamespacedName{Name: cqName}, &cq); err != nil {
		return nil, err
	}
	return &ClusterQueueQuota{
		Reserved:          flavorUsageMap(cq.Status.FlavorsReservation),
		Used:              flavorUsageMap(cq.Status.FlavorsUsage),
		AdmittedWorkloads: cq.Status.AdmittedWorkloads,
		PendingWorkloads:  cq.Status.PendingWorkloads,
	}, nil
}

func flavorUsageMap(usages []kueue.FlavorUsage) map[kueue.ResourceFlavorReference]corev1.ResourceList {
	out := make(map[kueue.ResourceFlavorReference]corev1.ResourceList, len(usages))
	for _, fu := range usages {
		rl := make(corev1.ResourceList, len(fu.Resources))
		for _, r := range fu.Resources {
			rl[r.Name] = r.Total.DeepCopy()
		}
		out[fu.Name] = rl
	}
	return out
}

// ExpectDeploymentRunningPods waits until the Deployment has exactly want
// Running-and-Ready Pods.
func ExpectDeploymentRunningPods(ctx context.Context, c client.Client, key types.NamespacedName, want int) {
	ginkgo.GinkgoHelper()
	var lastCounts PodCounts
	gomega.Eventually(func(g gomega.Gomega) {
		var dep appsv1.Deployment
		g.Expect(c.Get(ctx, key, &dep)).To(gomega.Succeed())
		pods, err := ObserveDeploymentPods(ctx, c, &dep)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		lastCounts = pods.Counts
		g.Expect(pods.Counts.RunningAndReady).To(gomega.Equal(want))
	}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed(),
		func() string {
			return fmt.Sprintf("Deployment %s did not reach %d RunningAndReady pods (last counts: %+v)", key, want, lastCounts)
		})
}

// ExpectDeploymentPodCounts waits until the Deployment has wantRunning Running-and-Ready
// Pods and wantGated gated Pods.
func ExpectDeploymentPodCounts(ctx context.Context, c client.Client, key types.NamespacedName, wantRunning, wantGated int) {
	ginkgo.GinkgoHelper()
	var lastCounts PodCounts
	gomega.Eventually(func(g gomega.Gomega) {
		var dep appsv1.Deployment
		g.Expect(c.Get(ctx, key, &dep)).To(gomega.Succeed())
		pods, err := ObserveDeploymentPods(ctx, c, &dep)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		lastCounts = pods.Counts
		g.Expect(pods.Counts.RunningAndReady).To(gomega.Equal(wantRunning))
		g.Expect(pods.Counts.Gated).To(gomega.Equal(wantGated))
	}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed(),
		func() string {
			return fmt.Sprintf("Deployment %s did not reach running=%d gated=%d (last counts: %+v)", key, wantRunning, wantGated, lastCounts)
		})
}

// ExpectDeploymentAvailableReplicas waits until the Deployment's observed
// status reports want available replicas.
func ExpectDeploymentAvailableReplicas(ctx context.Context, c client.Client, key types.NamespacedName, want int32) {
	ginkgo.GinkgoHelper()
	var dep appsv1.Deployment
	gomega.Eventually(func(g gomega.Gomega) {
		g.Expect(c.Get(ctx, key, &dep)).To(gomega.Succeed())
		g.Expect(dep.Status.ObservedGeneration).To(gomega.BeNumerically(">=", dep.Generation))
		g.Expect(dep.Status.AvailableReplicas).To(gomega.Equal(want))
	}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed(),
		behavioral.AssertMsg(fmt.Sprintf("Deployment %s did not reach %d available replicas", key, want), &dep))
}

// ExpectRolloutComplete waits until the Deployment has finished rolling out to
// its latest generation, with all desired replicas updated and available.
func ExpectRolloutComplete(ctx context.Context, c client.Client, key types.NamespacedName) {
	ginkgo.GinkgoHelper()
	var dep appsv1.Deployment
	gomega.Eventually(func(g gomega.Gomega) {
		g.Expect(c.Get(ctx, key, &dep)).To(gomega.Succeed())
		want := ptr.Deref(dep.Spec.Replicas, 1)
		g.Expect(dep.Status.ObservedGeneration).To(gomega.BeNumerically(">=", dep.Generation))
		g.Expect(dep.Status.UpdatedReplicas).To(gomega.Equal(want))
		g.Expect(dep.Status.Replicas).To(gomega.Equal(want))
		g.Expect(dep.Status.AvailableReplicas).To(gomega.Equal(want))
		g.Expect(dep.Status.ReadyReplicas).To(gomega.Equal(want))
	}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed(),
		behavioral.AssertMsg(fmt.Sprintf("Deployment %s rollout did not complete", key), &dep))
}

// ConsistentlyDeploymentAvailableReplicas asserts that the Deployment stays at
// want available replicas for the given duration.
func ConsistentlyDeploymentAvailableReplicas(ctx context.Context, c client.Client, key types.NamespacedName, want int32, duration time.Duration) {
	ginkgo.GinkgoHelper()
	var dep appsv1.Deployment
	gomega.Consistently(func(g gomega.Gomega) {
		g.Expect(c.Get(ctx, key, &dep)).To(gomega.Succeed())
		g.Expect(dep.Status.ObservedGeneration).To(gomega.BeNumerically(">=", dep.Generation))
		g.Expect(dep.Status.AvailableReplicas).To(gomega.Equal(want))
	}, duration, behavioral.Interval).Should(gomega.Succeed(),
		behavioral.AssertMsg(fmt.Sprintf("Deployment %s available replicas did not stay at %d", key, want), &dep))
}

// ConsistentlyDeploymentRunningPods asserts that the Deployment stays at want
// Running-and-Ready Pods for the given duration.
func ConsistentlyDeploymentRunningPods(ctx context.Context, c client.Client, key types.NamespacedName, want int, duration time.Duration) {
	ginkgo.GinkgoHelper()
	var lastCounts PodCounts
	gomega.Consistently(func(g gomega.Gomega) {
		var dep appsv1.Deployment
		g.Expect(c.Get(ctx, key, &dep)).To(gomega.Succeed())
		pods, err := ObserveDeploymentPods(ctx, c, &dep)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		lastCounts = pods.Counts
		g.Expect(pods.Counts.RunningAndReady).To(gomega.Equal(want))
	}, duration, behavioral.Interval).Should(gomega.Succeed(),
		func() string {
			return fmt.Sprintf("Deployment %s RunningAndReady pods did not stay at %d (last counts: %+v)", key, want, lastCounts)
		})
}

// ExpectClusterQueueUsedQuota waits until the ClusterQueue reports wantQty for
// the given flavor and resource in both FlavorsUsage and FlavorsReservation.
func ExpectClusterQueueUsedQuota(
	ctx context.Context,
	c client.Client,
	cqName string,
	flavor kueue.ResourceFlavorReference,
	res corev1.ResourceName,
	wantQty string,
) {
	ginkgo.GinkgoHelper()
	want := resource.MustParse(wantQty)
	var last *ClusterQueueQuota
	gomega.Eventually(func(g gomega.Gomega) {
		q, err := ObserveClusterQueueQuota(ctx, c, cqName)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		last = q
		used := q.UsedQty(flavor, res)
		reserved := q.ReservedQty(flavor, res)
		g.Expect(used.Cmp(want)).To(gomega.Equal(0), "used %s on flavor %s: got %s, want %s", res, flavor, used.String(), want.String())
		g.Expect(reserved.Cmp(want)).To(gomega.Equal(0), "reserved %s on flavor %s: got %s, want %s", res, flavor, reserved.String(), want.String())
	}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed(),
		func() string {
			return fmt.Sprintf("ClusterQueue %s quota for %s/%s did not reach %s (last: %+v)", cqName, flavor, res, wantQty, last)
		})
}
