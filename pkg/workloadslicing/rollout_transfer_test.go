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
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
)

func TestRolloutDonorsAndTransfers(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)
	features.SetFeatureGateDuringTest(t, features.ElasticDeployments, true)

	now := time.Now()
	makeAdmitted := func(name, ns, group, cq, flavor string, count int32, cpu string, releasable string, created time.Time) *kueue.Workload {
		perPod := resource.MustParse(cpu)
		b := utiltestingapi.MakeWorkload(name, ns).
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, int(count)).
				Request(corev1.ResourceCPU, cpu).Obj()).
			Annotation(constants.WorkloadGroupAnnotation, group).
			Creation(created).
			ReserveQuotaAt(utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq)).
				PodSets(kueue.PodSetAssignment{
					Name:    kueue.DefaultPodSetName,
					Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{corev1.ResourceCPU: kueue.ResourceFlavorReference(flavor)},
					ResourceUsage: corev1.ResourceList{
						corev1.ResourceCPU: *resource.NewMilliQuantity(perPod.MilliValue()*int64(count), resource.DecimalSI),
					},
					Count: new(count),
				}).Obj(), created).
			AdmittedAt(true, created)
		if releasable != "" {
			b.Annotation(constants.WorkloadRolloutReleasableCountAnnotation, releasable)
		}
		return b.Obj()
	}

	t.Run("exact transfer in full standalone CQ and full drain to zero", func(t *testing.T) {
		cl := utiltesting.NewClientBuilder().Build()
		cache := schdcache.New(cl)
		rf := utiltestingapi.MakeResourceFlavor("f1").Obj()
		cache.AddOrUpdateResourceFlavor(log, rf)
		cq := utiltestingapi.MakeClusterQueue("cq").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "2").Obj()).Obj()
		if err := cache.AddClusterQueue(ctx, cq); err != nil {
			t.Fatalf("AddClusterQueue: %v", err)
		}

		donor := makeAdmitted("old-wl", "ns", "dep-1", "cq", "f1", 4, "500m", "1", now)
		unrelated := makeAdmitted("other-dep", "ns", "dep-2", "cq", "f1", 1, "500m", "1", now)
		// Only add donor so CQ is exactly full at 2000m.
		cache.AddOrUpdateWorkload(ctx, log, donor)
		_ = unrelated

		snap, err := cache.Snapshot(ctx)
		if err != nil {
			t.Fatalf("Snapshot: %v", err)
		}

		incoming := workload.NewInfo(log, utiltestingapi.MakeWorkload("new-wl", "ns").
			Annotation(constants.WorkloadGroupAnnotation, "dep-1").Obj())
		incoming.ClusterQueue = "cq"

		donors := RolloutDonors(incoming, snap)
		if len(donors) != 1 || donors[0].Releasable != 1 || donors[0].CurrentCount != 4 {
			t.Fatalf("RolloutDonors() = %+v, want 1 donor with CurrentCount=4 Releasable=1", donors)
		}

		transfers := ComputeDonorTransfers(snap.ClusterQueue("cq"), resources.FlavorResourceQuantities{
			{Flavor: "f1", Resource: corev1.ResourceCPU}: resources.NewAmount(500),
		}, donors)
		if len(transfers) != 1 {
			t.Fatalf("ComputeDonorTransfers() len = %d, want 1", len(transfers))
		}
		if transfers[0].ReduceBy != 1 || transfers[0].RetainedCount != 3 || transfers[0].ReducedInfo == nil {
			t.Errorf("unexpected transfer: %+v", transfers[0])
		}
		if got := RolloutReleasableCount(transfers[0].ReducedInfo.Obj); got != 0 {
			t.Errorf("ReducedInfo releasable annotation = %d, want 0", got)
		}
	})

	t.Run("partial free quota plus donor covers larger pod (SC10 pattern)", func(t *testing.T) {
		cl := utiltesting.NewClientBuilder().Build()
		cache := schdcache.New(cl)
		cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor("f1").Obj())
		cq := utiltestingapi.MakeClusterQueue("cq").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "1600m").Obj()).Obj()
		if err := cache.AddClusterQueue(ctx, cq); err != nil {
			t.Fatalf("AddClusterQueue: %v", err)
		}

		// 3x500m = 1500m used (100m free), releasable=1.
		donor := makeAdmitted("old-wl", "ns", "dep-1", "cq", "f1", 3, "500m", "1", now)
		cache.AddOrUpdateWorkload(ctx, log, donor)

		snap, err := cache.Snapshot(ctx)
		if err != nil {
			t.Fatalf("Snapshot: %v", err)
		}
		incoming := workload.NewInfo(log, utiltestingapi.MakeWorkload("new-wl", "ns").
			Annotation(constants.WorkloadGroupAnnotation, "dep-1").Obj())
		incoming.ClusterQueue = "cq"

		donors := RolloutDonors(incoming, snap)
		transfers := ComputeDonorTransfers(snap.ClusterQueue("cq"), resources.FlavorResourceQuantities{
			{Flavor: "f1", Resource: corev1.ResourceCPU}: resources.NewAmount(600),
		}, donors)
		if len(transfers) != 1 || transfers[0].ReduceBy != 1 || transfers[0].RetainedCount != 2 {
			t.Fatalf("ComputeDonorTransfers() = %+v, want ReduceBy=1 RetainedCount=2", transfers)
		}
	})

	t.Run("full drain sets RetainedCount=0 and ReducedInfo=nil", func(t *testing.T) {
		cl := utiltesting.NewClientBuilder().Build()
		cache := schdcache.New(cl)
		cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor("f1").Obj())
		cq := utiltestingapi.MakeClusterQueue("cq").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "2").Obj()).Obj()
		if err := cache.AddClusterQueue(ctx, cq); err != nil {
			t.Fatalf("AddClusterQueue: %v", err)
		}

		oldWl := makeAdmitted("old-wl", "ns", "dep-1", "cq", "f1", 1, "500m", "1", now)
		newWl := makeAdmitted("new-wl-3", "ns", "dep-1", "cq", "f1", 3, "500m", "", now.Add(time.Second))
		cache.AddOrUpdateWorkload(ctx, log, oldWl)
		cache.AddOrUpdateWorkload(ctx, log, newWl)

		snap, err := cache.Snapshot(ctx)
		if err != nil {
			t.Fatalf("Snapshot: %v", err)
		}
		incoming := workload.NewInfo(log, utiltestingapi.MakeWorkload("new-wl-4", "ns").
			Annotation(constants.WorkloadGroupAnnotation, "dep-1").
			Annotation(WorkloadSliceReplacementFor, "new-wl-3").Obj())
		incoming.ClusterQueue = "cq"

		donors := RolloutDonors(incoming, snap)
		if len(donors) != 1 || donors[0].Info.Obj.Name != "old-wl" {
			t.Fatalf("RolloutDonors() = %+v, want only old-wl", donors)
		}
		transfers := ComputeDonorTransfers(snap.ClusterQueue("cq"), resources.FlavorResourceQuantities{
			{Flavor: "f1", Resource: corev1.ResourceCPU}: resources.NewAmount(500),
		}, donors)
		if len(transfers) != 1 || transfers[0].ReduceBy != 1 || transfers[0].RetainedCount != 0 || transfers[0].ReducedInfo != nil {
			t.Fatalf("ComputeDonorTransfers() = %+v, want RetainedCount=0 ReducedInfo=nil", transfers)
		}
	})

	t.Run("borrowing CQ in cohort transfers from donor instead of borrowing more", func(t *testing.T) {
		cl := utiltesting.NewClientBuilder().Build()
		cache := schdcache.New(cl)
		cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor("f1").Obj())
		cqA := utiltestingapi.MakeClusterQueue("cq-a").Cohort("c").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "1").Obj()).Obj()
		cqB := utiltestingapi.MakeClusterQueue("cq-b").Cohort("c").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "2").Obj()).Obj()
		if err := cache.AddClusterQueue(ctx, cqA); err != nil {
			t.Fatalf("AddClusterQueue(cq-a): %v", err)
		}
		if err := cache.AddClusterQueue(ctx, cqB); err != nil {
			t.Fatalf("AddClusterQueue(cq-b): %v", err)
		}

		// cq-a uses 2000m (1000m nominal + 1000m borrowed), cohort still has 1000m free in cq-b.
		donor := makeAdmitted("old-wl", "ns", "dep-1", "cq-a", "f1", 4, "500m", "1", now)
		cache.AddOrUpdateWorkload(ctx, log, donor)

		snap, err := cache.Snapshot(ctx)
		if err != nil {
			t.Fatalf("Snapshot: %v", err)
		}
		incoming := workload.NewInfo(log, utiltestingapi.MakeWorkload("new-wl", "ns").
			Annotation(constants.WorkloadGroupAnnotation, "dep-1").Obj())
		incoming.ClusterQueue = "cq-a"

		donors := RolloutDonors(incoming, snap)
		transfers := ComputeDonorTransfers(snap.ClusterQueue("cq-a"), resources.FlavorResourceQuantities{
			{Flavor: "f1", Resource: corev1.ResourceCPU}: resources.NewAmount(500),
		}, donors)
		if len(transfers) != 1 || transfers[0].ReduceBy != 1 || transfers[0].RetainedCount != 3 {
			t.Fatalf("ComputeDonorTransfers() = %+v, want ReduceBy=1 RetainedCount=3", transfers)
		}
	})
}
