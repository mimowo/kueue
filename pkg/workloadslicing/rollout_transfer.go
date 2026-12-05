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
	"cmp"
	"maps"
	"slices"
	"strconv"

	corev1 "k8s.io/api/core/v1"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	"sigs.k8s.io/kueue/pkg/workload"
)

// RolloutDonor describes an admitted sibling Workload in the same WorkloadGroup
// that holds excess reserved replicas available for atomic rollout transfer.
type RolloutDonor struct {
	Info           *workload.Info
	PodSet         kueue.PodSetReference
	CurrentCount   int32
	Releasable     int32
	PerPodUsage    resources.FlavorResourceQuantities
	MaxReducedInfo *workload.Info
}

// RolloutDonorTransfer records how many replicas are atomically transferred
// from Donor to an incoming sibling Workload in the same WorkloadGroup.
type RolloutDonorTransfer struct {
	Donor         *workload.Info
	PodSet        kueue.PodSetReference
	ReduceBy      int32
	RetainedCount int32
	// ReducedInfo is the Donor after lowering PodSet to RetainedCount, or nil
	// when RetainedCount == 0 (full transfer, donor will be finished).
	ReducedInfo *workload.Info
}

// WorkloadGroup returns the Workload's group identifier, or empty if unset.
func WorkloadGroup(wl *kueue.Workload) string {
	if wl == nil {
		return ""
	}
	return wl.Annotations[constants.WorkloadGroupAnnotation]
}

// RolloutReleasableCount parses the number of excess replicas a Workload
// advertises as available for atomic rollout transfer to sibling Workloads.
func RolloutReleasableCount(wl *kueue.Workload) int32 {
	if wl == nil {
		return 0
	}
	raw := wl.Annotations[constants.WorkloadRolloutReleasableCountAnnotation]
	if raw == "" {
		return 0
	}
	v, err := strconv.ParseInt(raw, 10, 32)
	if err != nil || v <= 0 {
		return 0
	}
	return int32(v)
}

// RolloutReleasableCountIncreased reports whether newWl advertises more
// rollout-transferable replicas than oldWl.
func RolloutReleasableCountIncreased(oldWl, newWl *kueue.Workload) bool {
	return RolloutReleasableCount(newWl) > RolloutReleasableCount(oldWl)
}

// DecrementRolloutReleasableCount lowers wl's rollout-releasable-count annotation
// by reducedBy, deleting the annotation if it reaches zero.
func DecrementRolloutReleasableCount(wl *kueue.Workload, reducedBy int32) {
	if wl == nil || reducedBy <= 0 {
		return
	}
	cur := RolloutReleasableCount(wl)
	if cur <= reducedBy {
		delete(wl.Annotations, constants.WorkloadRolloutReleasableCountAnnotation)
		return
	}
	if wl.Annotations == nil {
		wl.Annotations = make(map[string]string, 1)
	}
	wl.Annotations[constants.WorkloadRolloutReleasableCountAnnotation] = strconv.FormatInt(int64(cur-reducedBy), 10)
}

// ReducedWorkloadInfo returns a shallow copy of info with the named PodSet's
// usage scaled down to retainedCount and its releasable annotation decremented
// (or nil when retainedCount <= 0).
func ReducedWorkloadInfo(info *workload.Info, podSet kueue.PodSetReference, retainedCount int32) *workload.Info {
	if retainedCount <= 0 {
		return nil
	}
	reduced := *info
	reduced.TotalRequests = make([]workload.PodSetResources, len(info.TotalRequests))
	var reducedBy int32
	for i := range info.TotalRequests {
		psr := info.TotalRequests[i]
		if psr.Name == podSet && retainedCount < psr.Count {
			reducedBy = psr.Count - retainedCount
			psr = *psr.ScaledTo(retainedCount)
		}
		reduced.TotalRequests[i] = psr
	}
	if reducedBy > 0 && info.Obj != nil {
		objCopy := *info.Obj
		objCopy.Annotations = maps.Clone(info.Obj.Annotations)
		DecrementRolloutReleasableCount(&objCopy, reducedBy)
		reduced.Obj = &objCopy
	}
	return &reduced
}

// RolloutDonors returns all admitted, non-evicted sibling Workloads in wl's
// ClusterQueue and WorkloadGroup that advertise rollout-releasable replicas.
func RolloutDonors(wl *workload.Info, snap *schdcache.Snapshot) []RolloutDonor {
	if !features.Enabled(features.ElasticDeployments) || wl == nil || snap == nil {
		return nil
	}
	group := WorkloadGroup(wl.Obj)
	if group == "" {
		return nil
	}
	cq := snap.ClusterQueue(wl.ClusterQueue)
	if cq == nil {
		return nil
	}

	selfKey := workload.Key(wl.Obj)
	replacedKey := ReplacementForKey(wl.Obj)

	var donors []RolloutDonor
	for key, cand := range cq.Workloads {
		if key == selfKey || (replacedKey != nil && key == *replacedKey) {
			continue
		}
		if cand.Obj.Namespace != wl.Obj.Namespace || WorkloadGroup(cand.Obj) != group {
			continue
		}
		if workload.IsEvicted(cand.Obj) || workload.IsFinished(cand.Obj) || !workload.IsAdmitted(cand.Obj) {
			continue
		}
		if cand.IsUsingTAS() {
			continue
		}
		releasable := RolloutReleasableCount(cand.Obj)
		if releasable <= 0 {
			continue
		}
		for i := range cand.TotalRequests {
			psr := &cand.TotalRequests[i]
			if psr.Name != kueue.DefaultPodSetName || psr.Count <= 0 {
				continue
			}
			availReleasable := min(releasable, psr.Count)
			perPod := make(resources.FlavorResourceQuantities)
			if psr.Requests != nil {
				psr.Requests.ForEach(func(rName corev1.ResourceName, totalVal resources.Amount) {
					flavor, ok := psr.Flavors[rName]
					if !ok {
						return
					}
					unit := totalVal.QuoInt64(int64(psr.Count))
					if unit.Sign() > 0 {
						perPod[resources.FlavorResource{Flavor: flavor, Resource: rName}] = unit
					}
				})
			}
			if len(perPod) == 0 {
				continue
			}
			donors = append(donors, RolloutDonor{
				Info:           cand,
				PodSet:         psr.Name,
				CurrentCount:   psr.Count,
				Releasable:     availReleasable,
				PerPodUsage:    perPod,
				MaxReducedInfo: ReducedWorkloadInfo(cand, psr.Name, psr.Count-availReleasable),
			})
		}
	}

	slices.SortFunc(donors, func(a, b RolloutDonor) int {
		if c := a.Info.Obj.CreationTimestamp.Compare(b.Info.Obj.CreationTimestamp.Time); c != 0 {
			return c
		}
		return cmp.Compare(a.Info.Obj.UID, b.Info.Obj.UID)
	})
	return donors
}

// ComputeDonorTransfers computes the minimum replicas to transfer from donors
// so netUsage fits in cq without borrowing when donor quota covers the shortfall.
// cq must be the ClusterQueueSnapshot BEFORE simulating donor removal.
func ComputeDonorTransfers(
	cq *schdcache.ClusterQueueSnapshot,
	netUsage resources.FlavorResourceQuantities,
	donors []RolloutDonor,
) []RolloutDonorTransfer {
	if cq == nil || len(donors) == 0 || len(netUsage) == 0 {
		return nil
	}

	shortfall := make(resources.FlavorResourceQuantities)
	zero := resources.NewAmount(0)
	for fr, need := range netUsage {
		if need.Sign() <= 0 {
			continue
		}
		nominalFree := resources.MaxAmount(zero, cq.QuotaFor(fr).Nominal.Sub(cq.ResourceNode.Usage[fr]))
		free := resources.MinAmount(nominalFree, cq.Available(fr))
		if need.Cmp(free) > 0 {
			shortfall[fr] = need.Sub(free)
		}
	}
	if len(shortfall) == 0 {
		return nil
	}

	var transfers []RolloutDonorTransfer
	for i := range donors {
		d := &donors[i]
		var reduceBy int32
		for fr, deficit := range shortfall {
			if deficit.Sign() <= 0 {
				continue
			}
			perPod, ok := d.PerPodUsage[fr]
			if !ok || perPod.Sign() <= 0 {
				continue
			}
			// ceil(deficit / perPod)
			neededReplicas := deficit.Add(perPod).SubInt64(1).Quo(perPod)
			n, ok := neededReplicas.Int64()
			if !ok || n > int64(d.Releasable) {
				reduceBy = d.Releasable
				break
			}
			if int32(n) > reduceBy {
				reduceBy = int32(n)
			}
		}
		if reduceBy <= 0 {
			continue
		}
		if reduceBy > d.Releasable {
			reduceBy = d.Releasable
		}
		retained := d.CurrentCount - reduceBy
		transfers = append(transfers, RolloutDonorTransfer{
			Donor:         d.Info,
			PodSet:        d.PodSet,
			ReduceBy:      reduceBy,
			RetainedCount: retained,
			ReducedInfo:   ReducedWorkloadInfo(d.Info, d.PodSet, retained),
		})
		for fr, perPod := range d.PerPodUsage {
			if deficit, ok := shortfall[fr]; ok && deficit.Sign() > 0 {
				covered := perPod.MulInt64(int64(reduceBy))
				if covered.Cmp(deficit) >= 0 {
					delete(shortfall, fr)
				} else {
					shortfall[fr] = deficit.Sub(covered)
				}
			}
		}
		if len(shortfall) == 0 {
			break
		}
	}
	return transfers
}
