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
	"fmt"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/component-base/featuregate"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/features"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

// Extra Option A+ ("ModeOptionAC") integration specs exercising the boundaries
// of the Stage 2 guarantee: both configurations where quota is kept / self-preemption
// is prevented, and realistic configurations where Option A+'s multi-Workload model
// still has gaps (StrictFIFO head-of-line blocking, LowerOrNewerEqualPriority
// post-transfer preemption).
var _ = ginkgo.Describe("Option A+ guarantees and gaps", func() {
	if NativeOption != ModeOptionAC {
		return
	}

	setupCustomCQ := func(strategy kueue.QueueingStrategy, preemption kueue.ClusterQueuePreemption) (*corev1.Namespace, []FlavorRef, *kueue.ClusterQueue, *kueue.LocalQueue) {
		ginkgo.GinkgoHelper()
		features.SetFeatureGatesDuringTest(ginkgo.GinkgoTB(), map[featuregate.Feature]bool{
			features.ElasticDeployments: true,
		})
		fakeKubelet.Reset()
		fwk.StartManagerForSpec(ctx, cfg, managerSetup(nil, nil))

		ns := behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "kep6334-aplus-")
		rfName := "f1-" + ns.Name
		nodeLabels := map[string]string{"pool": "f1"}
		rf := CreateResourceFlavor(ctx, k8sClient, rfName, nodeLabels)
		flavors := []FlavorRef{{
			ShortName:  "f1",
			ActualName: rfName,
			NodeLabels: nodeLabels,
		}}

		cq := utiltestingapi.MakeClusterQueue("cq-" + ns.Name).
			QueueingStrategy(strategy).
			Preemption(preemption).
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(rfName).Resource(corev1.ResourceCPU, "2").Obj()).
			Obj()
		behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)
		lq := CreateLocalQueue(ctx, k8sClient, "lq", ns.Name, cq.Name)

		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, rf, true)
		})
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		})
		ginkgo.DeferCleanup(func() {
			fakeKubelet.Reset()
			CleanupNamespace(ctx, k8sClient, ns)
		})
		return ns, flavors, cq, lq
	}

	ginkgo.It("GAP StrictFIFO [A+]: older pending competitor blocks rollout head-of-line without taking quota", func() {
		ns, flavors, cq, lq := setupCustomCQ(kueue.StrictFIFO, DefaultPreemption())

		web := NewDeployment("web", ns.Name).
			Replicas(4).CPU("500m").Image("app:v1").RollingUpdate(0, 1).
			Queue(lq.Name).Annotation(constants.ElasticJobAnnotation, "true").Obj()
		behavioral.MustCreate(ctx, k8sClient, web)
		webKey := client.ObjectKeyFromObject(web)
		ExpectRolloutComplete(ctx, k8sClient, webKey)

		other := NewDeployment("other", ns.Name).
			Replicas(2).CPU("500m").Image("other:v1").Queue(lq.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, other)
		waitPendingWorkloadsAndNextSecond(client.ObjectKeyFromObject(other), 2)

		tracker := NewAvailabilityTracker(kubeClient, ns.Name, "web")
		gomega.Expect(tracker.Start(ctx)).To(gomega.Succeed())
		ginkgo.DeferCleanup(tracker.Stop)

		SetDeploymentImage(ctx, k8sClient, webKey, "app:v2")

		// Under StrictFIFO, oldRS holds its 4th 500m slot (so other cannot steal quota),
		// but other sits at the head of the CQ ahead of newRS's newer Workload and blocks
		// the rollout permanently after the first old Pod terminates.
		observed := SteadyOutcome(ctx, k8sClient, ns.Name, cq.Name, []string{"web", "other"}, flavors, map[string]*AvailabilityTracker{"web": tracker})
		gomega.Expect(observed).To(gomega.Equal(webOtherOutcome(
			depOut(3, 3, 1, 0, 0, f1Only(3), 3),
			depOut(0, 0, 2, 0, 0, nil, MinAvailableAny),
			res1(2000),
		)))
	})

	ginkgo.It("GAP LowerOrNewerEqualPriority [A+]: older equal-priority competitor preempts newRS after transfer and takes quota", func() {
		ns, flavors, cq, lq := setupCustomCQ(kueue.BestEffortFIFO, kueue.ClusterQueuePreemption{
			WithinClusterQueue: kueue.PreemptionPolicyLowerOrNewerEqualPriority,
		})

		web := NewDeployment("web", ns.Name).
			Replicas(4).CPU("500m").Image("app:v1").RollingUpdate(0, 1).
			Queue(lq.Name).Annotation(constants.ElasticJobAnnotation, "true").Obj()
		behavioral.MustCreate(ctx, k8sClient, web)
		webKey := client.ObjectKeyFromObject(web)
		ExpectRolloutComplete(ctx, k8sClient, webKey)

		// Ensure other's CreationTimestamp is strictly after web's oldRS Workload
		// (so other cannot preempt oldRS), then wait for the next second before
		// starting web's rollout so other is strictly older than newRS.
		time.Sleep(1100 * time.Millisecond)
		other := NewDeployment("other", ns.Name).
			Replicas(1).CPU("500m").Image("other:v1").Queue(lq.Name).
			Annotation(constants.ElasticJobAnnotation, "true").Obj()
		behavioral.MustCreate(ctx, k8sClient, other)
		waitPendingWorkloadsAndNextSecond(client.ObjectKeyFromObject(other), 1)

		SetDeploymentImage(ctx, k8sClient, webKey, "app:v2")

		// oldRS atomically transfers 500m to newRS, whose Workload has a newer
		// CreationTimestamp than other. Under LowerOrNewerEqualPriority, other then
		// preempts newRS and takes the 500m slot. Depending on which rollout step k
		// other preempts newRS at (k=1..4), preempting newRS's all-or-nothing Workload
		// whole leaves web with 4-k running replicas (and strands up to (k-1)*500m
		// unreserved in the CQ) while other always steals the 500m slot (1/1/0/0/1).
		observed := SteadyOutcome(ctx, k8sClient, ns.Name, cq.Name, []string{"web", "other"}, flavors, nil)
		gomega.Expect(observed.Deployments["other"]).To(gomega.Equal(
			depOut(1, 1, 0, 0, 1, f1Only(1), MinAvailableAny),
		))
		webDep := observed.Deployments["web"]
		gomega.Expect(webDep.Running).To(gomega.BeNumerically("<=", 3))
		gomega.Expect(webDep.Gated).To(gomega.BeNumerically(">=", 1))
		gomega.Expect(webDep.Running + webDep.Gated).To(gomega.Equal(4))
		gomega.Expect(observed.ReservedMilliCPU["f1"]).To(gomega.BeNumerically(">=", int64((webDep.Running+1)*500)))
		gomega.Expect(observed.ReservedMilliCPU["f1"]).To(gomega.BeNumerically("<=", int64(2000)))
	})

	ginkgo.It("PASS HigherPriority PreemptionNever [A+]: higher-priority competitor cannot steal quota during rollout", func() {
		ns, flavors, cq, lq := setupCustomCQ(kueue.BestEffortFIFO, kueue.ClusterQueuePreemption{
			WithinClusterQueue: kueue.PreemptionPolicyNever,
		})

		lowWPC := CreateWorkloadPriorityClass(ctx, k8sClient, "low-"+ns.Name, 100)
		highWPC := CreateWorkloadPriorityClass(ctx, k8sClient, "high-"+ns.Name, 1000)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, highWPC, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lowWPC, true)
		})

		web := NewDeployment("web", ns.Name).
			Replicas(4).CPU("500m").Image("app:v1").RollingUpdate(0, 1).
			PriorityClass(lowWPC.Name).
			Queue(lq.Name).Annotation(constants.ElasticJobAnnotation, "true").Obj()
		behavioral.MustCreate(ctx, k8sClient, web)
		webKey := client.ObjectKeyFromObject(web)
		ExpectRolloutComplete(ctx, k8sClient, webKey)

		other := NewDeployment("other", ns.Name).
			Replicas(2).CPU("500m").Image("other:v1").
			PriorityClass(highWPC.Name).Queue(lq.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, other)
		waitPendingWorkloadsAndNextSecond(client.ObjectKeyFromObject(other), 2)

		tracker := NewAvailabilityTracker(kubeClient, ns.Name, "web")
		gomega.Expect(tracker.Start(ctx)).To(gomega.Succeed())
		ginkgo.DeferCleanup(tracker.Stop)

		SetDeploymentImage(ctx, k8sClient, webKey, "app:v2")

		observed := SteadyOutcome(ctx, k8sClient, ns.Name, cq.Name, []string{"web", "other"}, flavors, map[string]*AvailabilityTracker{"web": tracker})
		gomega.Expect(observed).To(gomega.Equal(webOtherOutcome(
			depOut(4, 4, 0, 0, 4, f1Only(4), 3),
			depOut(0, 0, 2, 0, 0, nil, MinAvailableAny),
			res1(2000),
		)))
	})

	ginkgo.It("PASS CohortBorrowing [A+]: rollout keeps borrowed quota when ReclaimWithinCohort is Never", func() {
		features.SetFeatureGatesDuringTest(ginkgo.GinkgoTB(), map[featuregate.Feature]bool{
			features.ElasticDeployments: true,
		})
		fakeKubelet.Reset()
		fwk.StartManagerForSpec(ctx, cfg, managerSetup(nil, nil))

		ns := behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "kep6334-cohort-")
		rfName := "f1-" + ns.Name
		nodeLabels := map[string]string{"pool": "f1"}
		rf := CreateResourceFlavor(ctx, k8sClient, rfName, nodeLabels)
		flavors := []FlavorRef{{
			ShortName:  "f1",
			ActualName: rfName,
			NodeLabels: nodeLabels,
		}}

		cohortName := kueue.CohortReference(fmt.Sprintf("cohort-%s", ns.Name))
		noReclaim := kueue.ClusterQueuePreemption{
			WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
			ReclaimWithinCohort: kueue.PreemptionPolicyNever,
		}
		cqA := utiltestingapi.MakeClusterQueue("cq-a-" + ns.Name).
			Cohort(cohortName).
			Preemption(noReclaim).
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(rfName).Resource(corev1.ResourceCPU, "1").Obj()).
			Obj()
		cqB := utiltestingapi.MakeClusterQueue("cq-b-" + ns.Name).
			Cohort(cohortName).
			Preemption(noReclaim).
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(rfName).Resource(corev1.ResourceCPU, "1").Obj()).
			Obj()
		behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cqA, cqB)
		lqA := CreateLocalQueue(ctx, k8sClient, "lq-a", ns.Name, cqA.Name)
		lqB := CreateLocalQueue(ctx, k8sClient, "lq-b", ns.Name, cqB.Name)

		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, rf, true)
		})
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cqB, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cqA, true)
		})
		ginkgo.DeferCleanup(func() {
			fakeKubelet.Reset()
			CleanupNamespace(ctx, k8sClient, ns)
		})

		web := NewDeployment("web", ns.Name).
			Replicas(4).CPU("500m").Image("app:v1").RollingUpdate(0, 1).
			Queue(lqA.Name).Annotation(constants.ElasticJobAnnotation, "true").Obj()
		behavioral.MustCreate(ctx, k8sClient, web)
		webKey := client.ObjectKeyFromObject(web)
		ExpectRolloutComplete(ctx, k8sClient, webKey)
		ExpectClusterQueueUsedQuota(ctx, k8sClient, cqA.Name, kueue.ResourceFlavorReference(rfName), corev1.ResourceCPU, "2")

		other := NewDeployment("other", ns.Name).
			Replicas(2).CPU("500m").Image("other:v1").Queue(lqB.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, other)
		waitPendingWorkloadsAndNextSecond(client.ObjectKeyFromObject(other), 2)

		tracker := NewAvailabilityTracker(kubeClient, ns.Name, "web")
		gomega.Expect(tracker.Start(ctx)).To(gomega.Succeed())
		ginkgo.DeferCleanup(tracker.Stop)

		SetDeploymentImage(ctx, k8sClient, webKey, "app:v2")

		observed := SteadyOutcome(ctx, k8sClient, ns.Name, cqA.Name, []string{"web", "other"}, flavors, map[string]*AvailabilityTracker{"web": tracker})
		gomega.Expect(observed).To(gomega.Equal(webOtherOutcome(
			depOut(4, 4, 0, 0, 4, f1Only(4), 3),
			depOut(0, 0, 2, 0, 0, nil, MinAvailableAny),
			res1(2000),
		)))
	})

	ginkgo.It("PASS ImmutablePriorityR2 [A+]: adding priorityClass to an unprioritized Deployment never self-preempts", func() {
		ns, flavors, cq, lq := setupCustomCQ(kueue.BestEffortFIFO, DefaultPreemption())

		highWPC := CreateWorkloadPriorityClass(ctx, k8sClient, "high-"+ns.Name, 1000)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, highWPC, true)
		})

		web := NewDeployment("web", ns.Name).
			Replicas(4).CPU("500m").Image("app:v1").RollingUpdate(1, 0).
			Queue(lq.Name).Annotation(constants.ElasticJobAnnotation, "true").Obj()
		behavioral.MustCreate(ctx, k8sClient, web)
		webKey := client.ObjectKeyFromObject(web)
		ExpectRolloutComplete(ctx, k8sClient, webKey)

		tracker := NewAvailabilityTracker(kubeClient, ns.Name, "web")
		gomega.Expect(tracker.Start(ctx)).To(gomega.Succeed())
		ginkgo.DeferCleanup(tracker.Stop)

		// Adding WorkloadPriorityClass when the admitted old Workload had none is
		// immutable in Kueue, so oldRS stays at priority 0 while newRS gets 1000.
		// Same-WorkloadGroup preemption exclusion must still keep availability at 4.
		UpdateDeployment(ctx, k8sClient, webKey, func(d *appsv1.Deployment) {
			d.Spec.Template.Spec.Containers[0].Image = "app:v2"
			if d.Labels == nil {
				d.Labels = map[string]string{}
			}
			d.Labels[controllerconstants.WorkloadPriorityClassLabel] = highWPC.Name
		})

		observed := SteadyOutcome(ctx, k8sClient, ns.Name, cq.Name, []string{"web"}, flavors, map[string]*AvailabilityTracker{"web": tracker})
		gomega.Expect(observed).To(gomega.Equal(webOutcome(
			depOut(4, 4, 1, 0, 0, f1Only(4), 4),
			res1(2000),
		)))
	})
})
