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

package workloadslicing

import (
	"context"
	"fmt"
	"slices"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/events"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	"sigs.k8s.io/kueue/pkg/workload"
)

// Manager holds the dependencies for managing workload slices.
type Manager struct {
	Client       client.Client
	Clock        clock.Clock
	Recorder     events.EventRecorder
	CustomLabels *metrics.CustomLabels
	RoleTracker  *roletracker.RoleTracker
}

// EnsureWorkloadSlices processes the Job object and returns the appropriate workload slice.
// When allowDynamicPodSets is true, slices may add new PodSets, drop zero-count
// PodSets, withdraw unneeded pending replacements, and rewrite unreserved slices
// in place whenever PodSets differ.
//
// Returns:
// - *Workload, true, nil: when a compatible workload exists or a new slice is needed.
// - nil, false, nil: when an incompatible workload exists and no update is performed.
// - error: on failure to fetch, update, or deactivate a workload slice.
func (r *Manager) EnsureWorkloadSlices(
	ctx context.Context,
	jobPodSets []kueue.PodSet,
	jobObject client.Object,
	jobObjectGVK schema.GroupVersionKind,
	allowDynamicPodSets bool,
) (*kueue.Workload, bool, error) {
	jobPodSetsCounts := workload.ExtractPodSetCounts(jobPodSets)

	workloads, err := FindNotFinishedWorkloads(ctx, r.Client, jobObject, jobObjectGVK)
	if err != nil {
		return nil, true, fmt.Errorf("failed to find active workload slices: %w", err)
	}

	if wl := evictedSliceOwningPods(workloads); wl != nil {
		return wl, true, nil
	}

	var wl *kueue.Workload
	switch len(workloads) {
	case 0:
		// No existing slices found — new slice should be created.
		return nil, true, nil
	case 1:
		wl = &workloads[0]
	default:
		var retained *kueue.Workload
		if wl, retained, err = normalizeActiveSlices(ctx, r.Client, r.Clock, workloads); err != nil || wl == nil {
			return nil, true, err
		}
		// Pending replacement slice alongside a retained quota-reserved slice.
		if retained != nil && wl != retained && !workload.HasQuotaReservation(wl) {
			return r.reconcilePendingReplacement(ctx, wl, retained, jobPodSets, jobPodSetsCounts, allowDynamicPodSets)
		}
	}

	return r.reconcileSelectedSlice(ctx, wl, jobPodSets, jobPodSetsCounts, len(workloads) == 1, allowDynamicPodSets)
}

// evictedSliceOwningPods returns the first evicted slice that still holds quota, since it
// can own running Pods, skipping slices already replaced by an admitted slice.
func evictedSliceOwningPods(workloads []kueue.Workload) *kueue.Workload {
	for i := range workloads {
		wl := &workloads[i]
		if !workload.IsEvicted(wl) || !workload.HasQuotaReservation(wl) {
			continue
		}
		replaced := slices.ContainsFunc(workloads, func(candidate kueue.Workload) bool {
			key := ReplacementForKey(&candidate)
			return key != nil && *key == workload.Key(wl) && workload.IsAdmitted(&candidate) && !workload.IsEvicted(&candidate)
		})
		if !replaced {
			return wl
		}
	}
	return nil
}

// reconcilePendingReplacement handles an unreserved replacement slice alongside a
// retained quota-reserved slice. When dynamic PodSets are enabled and the retained
// slice can already cover jobCounts in place, the unneeded pending replacement is
// deleted and reconciliation falls back to the retained slice.
func (r *Manager) reconcilePendingReplacement(
	ctx context.Context,
	pending, retained *kueue.Workload,
	jobPodSets []kueue.PodSet,
	jobCounts workload.PodSetsCounts,
	allowDynamicPodSets bool,
) (*kueue.Workload, bool, error) {
	retainedCounts := workload.ExtractPodSetCountsFromWorkload(retained)
	if !podSetsCompatibleForSlicing(retainedCounts, jobCounts, allowDynamicPodSets) {
		return nil, false, nil
	}
	if allowDynamicPodSets {
		if retainedCanTakeInPlace(retained, jobCounts) {
			if _, err := workload.Delete(ctx, r.Client, pending); err != nil && !apierrors.IsNotFound(err) {
				return nil, true, fmt.Errorf("failed to delete unneeded pending replacement slice: %w", err)
			}
			return r.reconcileSelectedSlice(ctx, retained, jobPodSets, jobCounts, true, allowDynamicPodSets)
		}
		return r.syncUnreservedDynamicSlice(ctx, pending, jobPodSets)
	}
	return r.reconcileSelectedSlice(ctx, pending, jobPodSets, jobCounts, false, false)
}

// reconcileSelectedSlice reconciles the single selected slice against jobPodSets,
// updating it in place when possible or returning nil to create a replacement slice.
func (r *Manager) reconcileSelectedSlice(
	ctx context.Context,
	wl *kueue.Workload,
	jobPodSets []kueue.PodSet,
	jobCounts workload.PodSetsCounts,
	allowScaleUpProbe bool,
	allowDynamicPodSets bool,
) (*kueue.Workload, bool, error) {
	if allowDynamicPodSets && !workload.HasQuotaReservation(wl) {
		return r.syncUnreservedDynamicSlice(ctx, wl, jobPodSets)
	}

	wlCounts := workload.ExtractPodSetCountsFromWorkload(wl)

	if !podSetsCompatibleForSlicing(wlCounts, jobCounts, allowDynamicPodSets) {
		return nil, false, nil
	}
	if !jobCounts.HasSamePodSetKeys(wlCounts) {
		if workload.HasPendingPreemptionRetainedCount(wl) {
			klog.FromContext(ctx).V(3).Info("Deferring workload slice replacement while a partial-preemption reclaim target is still pending", "workload", klog.KObj(wl))
			return wl, true, nil
		}
		// PodSet keys changed on a quota-reserved slice (new PodSet added or a
		// zero-count PodSet dropped) -> create a replacement slice.
		return nil, true, nil
	}
	if !jobCounts.EqualTo(wlCounts) {
		wl, err := r.resizeExistingSlice(ctx, wl, wlCounts, jobCounts)
		return wl, true, err
	}
	// With several slices, normalizeActiveSlices first finishes the slices the
	// selected one replaced. A partially admitted slice gets its scale-up probe
	// on the next reconcile, when it is the only slice left.
	if allowScaleUpProbe && isPartiallyAdmitted(wl, wlCounts) {
		if workload.HasPendingPreemptionRetainedCount(wl) {
			klog.FromContext(ctx).V(3).Info("Deferring scale-up probe while a partial-preemption request is pending", "workload", klog.KObj(wl))
			return wl, true, nil
		}
		// The workload was partially admitted, create the full scale up probe
		return nil, true, nil
	}

	return wl, true, nil
}

// resizeExistingSlice updates the slice in place if unadmitted or scaled down, keeps it
// while a partial-preemption reclaim is pending, and otherwise returns nil to create a new slice.
func (r *Manager) resizeExistingSlice(
	ctx context.Context,
	wl *kueue.Workload,
	wlCounts, jobCounts workload.PodSetsCounts,
) (*kueue.Workload, error) {
	// Allow updating the existing slice if:
	// a. It hasn't been admitted (no quota reserved), or
	// b. It's a scale-down event.
	if !workload.HasQuotaReservation(wl) || ScaledDown(wlCounts, jobCounts) {
		workload.ApplyPodSetCounts(wl, jobCounts)
		if err := r.Client.Update(ctx, wl); err != nil {
			return nil, fmt.Errorf("failed to update workload's pod set counts: %w", err)
		}
		return wl, nil
	}

	// Scale-up on an admitted workload. A pending partial-preemption reclaim target means a
	// preemptor already asked this workload to scale down; keep the current slice until the
	// reclaim completes instead of creating a larger one.
	if workload.HasPendingPreemptionRetainedCount(wl) {
		klog.FromContext(ctx).V(3).Info("Deferring workload slice scale-up while a partial-preemption reclaim target is still pending", "workload", klog.KObj(wl))
		return wl, nil
	}

	// Scale-up on an admitted workload -> create a new slice.
	return nil, nil
}

// isPartiallyAdmitted reports whether wl is admitted with fewer Pods than it requests in some pod set.
func isPartiallyAdmitted(wl *kueue.Workload, counts workload.PodSetsCounts) bool {
	return workload.IsAdmitted(wl) &&
		slices.ContainsFunc(wl.Status.Admission.PodSetAssignments, func(psa kueue.PodSetAssignment) bool { return counts[psa.Name] > *psa.Count })
}

// retainedCanTakeInPlace reports whether retained already has the same PodSet
// names as jobCounts and can cover every count without exceeding what it was
// granted, making a pending replacement slice unnecessary.
func retainedCanTakeInPlace(retained *kueue.Workload, jobCounts workload.PodSetsCounts) bool {
	specCounts := workload.ExtractPodSetCountsFromWorkload(retained)
	if !jobCounts.HasSamePodSetKeys(specCounts) {
		return false
	}
	granted := workload.ExtractGrantedPodSetCounts(retained)
	if granted == nil {
		granted = specCounts
	}
	for name, count := range jobCounts {
		if count > granted[name] {
			return false
		}
	}
	return true
}

func (r *Manager) syncUnreservedDynamicSlice(ctx context.Context, wl *kueue.Workload, jobPodSets []kueue.PodSet) (*kueue.Workload, bool, error) {
	if apiequality.Semantic.DeepEqual(wl.Spec.PodSets, jobPodSets) {
		return wl, true, nil
	}
	wl.Spec.PodSets = slices.Clone(jobPodSets)
	if err := r.Client.Update(ctx, wl); err != nil {
		return nil, true, fmt.Errorf("failed to update workload's pod sets: %w", err)
	}
	return wl, true, nil
}

// podSetsCompatibleForSlicing reports whether a slice with oldCounts can transition
// to newCounts through workload slicing. When allowDynamicPodSets is false, both
// slices must have identical PodSet keys. When allowDynamicPodSets is true, adding
// new PodSets and dropping PodSets whose count is already 0 in oldCounts are
// allowed; dropping a PodSet with a non-zero count in oldCounts remains
// incompatible so flavor assignment always observes the negative delta when a
// PodSet drains to zero.
func podSetsCompatibleForSlicing(oldCounts, newCounts workload.PodSetsCounts, allowDynamicPodSets bool) bool {
	if oldCounts.HasSamePodSetKeys(newCounts) {
		return true
	}
	if !allowDynamicPodSets {
		return false
	}
	for key, count := range oldCounts {
		if count > 0 {
			if _, ok := newCounts[key]; !ok {
				return false
			}
		}
	}
	return true
}
