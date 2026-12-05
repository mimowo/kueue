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
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

var _ = ginkgo.Describe("Deployment integration harness smoke tests (Pod-based integration)", ginkgo.Label("job:pod", "area:jobs"), func() {
	var (
		ns *corev1.Namespace
		rf *kueue.ResourceFlavor
		cq *kueue.ClusterQueue
		lq *kueue.LocalQueue
	)

	setupQueue := func(cpuQuota string) {
		ginkgo.GinkgoHelper()
		cq = CreateClusterQueue(ctx, k8sClient, "cq-"+ns.Name, DefaultPreemption(), FlavorSpec{
			Name: rf.Name,
			Quotas: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse(cpuQuota),
			},
		})
		lq = CreateLocalQueue(ctx, k8sClient, "lq", ns.Name, cq.Name)
	}

	ginkgo.BeforeEach(func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ElasticDeployments, false)
		fakeKubelet.Reset()
		fwk.StartManagerForSpec(ctx, cfg, managerSetup(nil, nil))
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "elastic-deploy-")
		rf = CreateResourceFlavor(ctx, k8sClient, "rf-"+ns.Name, map[string]string{"pool": "general"})
	})

	ginkgo.AfterEach(func() {
		fakeKubelet.Reset()
		CleanupNamespace(ctx, k8sClient, ns)
		if cq != nil {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			cq = nil
		}
		if rf != nil {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, rf, true)
			rf = nil
		}
	})

	ginkgo.It("admits all 4 replicas of web when the ClusterQueue has 2 CPU", func() {
		setupQueue("2")

		dep := NewDeployment("web", ns.Name).
			Replicas(4).
			CPU("500m").
			Image("app:v1").
			Queue(lq.Name).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, dep)
		depKey := client.ObjectKeyFromObject(dep)

		ginkgo.By("waiting for all 4 replicas to become available")
		ExpectRolloutComplete(ctx, k8sClient, depKey)
		ExpectDeploymentPodCounts(ctx, k8sClient, depKey, 4, 0)
		ExpectClusterQueueUsedQuota(ctx, k8sClient, cq.Name, kueue.ResourceFlavorReference(rf.Name), corev1.ResourceCPU, "2")

		ginkgo.By("verifying ReplicaSet, Pod, and Workload observations")
		var freshDep appsv1.Deployment
		gomega.Expect(k8sClient.Get(ctx, depKey, &freshDep)).To(gomega.Succeed())

		rss, err := ListDeploymentReplicaSets(ctx, k8sClient, &freshDep)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(rss).To(gomega.HaveLen(1))
		gomega.Expect(rss[0].Revision).To(gomega.Equal(int64(1)))
		gomega.Expect(rss[0].AvailableReplicas).To(gomega.Equal(int32(4)))

		pods, err := ObserveDeploymentPods(ctx, k8sClient, &freshDep)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(pods.Counts.RunningAndReady).To(gomega.Equal(4))
		for _, p := range pods.All {
			gomega.Expect(p.NodeSelector).To(gomega.HaveKeyWithValue("pool", "general"))
		}

		wls, err := ListDeploymentWorkloads(ctx, k8sClient, &freshDep)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(wls).To(gomega.HaveLen(4))
		for _, wl := range wls {
			gomega.Expect(wl.Owner.Kind).To(gomega.Equal("Pod"))
			gomega.Expect(wl.Admitted).To(gomega.BeTrue())
			gomega.Expect(wl.Finished).To(gomega.BeFalse())
			gomega.Expect(wl.PodSets).To(gomega.HaveLen(1))
			gomega.Expect(wl.PodSets[0].Count).To(gomega.Equal(int32(1)))
			gomega.Expect(wl.PodSets[0].AssignedFlavors).To(gomega.HaveKeyWithValue(corev1.ResourceCPU, kueue.ResourceFlavorReference(rf.Name)))
		}
	})

	ginkgo.It("runs 2 Pods and keeps 2 gated when the ClusterQueue has 1 CPU", func() {
		setupQueue("1")

		dep := NewDeployment("web", ns.Name).
			Replicas(4).
			CPU("500m").
			Image("app:v1").
			Queue(lq.Name).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, dep)
		depKey := client.ObjectKeyFromObject(dep)

		ginkgo.By("waiting for 2 running Pods and 2 gated Pods")
		ExpectDeploymentPodCounts(ctx, k8sClient, depKey, 2, 2)
		ExpectDeploymentAvailableReplicas(ctx, k8sClient, depKey, 2)
		ExpectClusterQueueUsedQuota(ctx, k8sClient, cq.Name, kueue.ResourceFlavorReference(rf.Name), corev1.ResourceCPU, "1")

		ginkgo.By("verifying 2 admitted and 2 pending Workloads")
		var freshDep appsv1.Deployment
		gomega.Expect(k8sClient.Get(ctx, depKey, &freshDep)).To(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			wls, err := ListDeploymentWorkloads(ctx, k8sClient, &freshDep)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			admitted, pending := 0, 0
			for _, wl := range wls {
				if wl.Admitted {
					admitted++
				}
				if wl.Pending {
					pending++
				}
			}
			g.Expect(admitted).To(gomega.Equal(2))
			g.Expect(pending).To(gomega.Equal(2))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ConsistentlyDeploymentAvailableReplicas(ctx, k8sClient, depKey, 2, behavioral.LongConsistentDuration)
	})

	ginkgo.It("completes an image-only rolling update with maxSurge 0, maxUnavailable 1 when the queue has no competitors", func() {
		setupQueue("2")

		dep := NewDeployment("web", ns.Name).
			Replicas(4).
			CPU("500m").
			Image("app:v1").
			RollingUpdate(0, 1).
			Queue(lq.Name).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, dep)
		depKey := client.ObjectKeyFromObject(dep)

		ExpectRolloutComplete(ctx, k8sClient, depKey)

		ginkgo.By("updating image to app:v2")
		SetDeploymentImage(ctx, k8sClient, depKey, "app:v2")
		ExpectRolloutComplete(ctx, k8sClient, depKey)

		ginkgo.By("verifying all 4 available replicas belong to revision 2 with image app:v2")
		var freshDep appsv1.Deployment
		gomega.Expect(k8sClient.Get(ctx, depKey, &freshDep)).To(gomega.Succeed())

		rss, err := ListDeploymentReplicaSets(ctx, k8sClient, &freshDep)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(rss).To(gomega.HaveLen(2))
		gomega.Expect(rss[0].Revision).To(gomega.Equal(int64(1)))
		gomega.Expect(rss[0].SpecReplicas).To(gomega.Equal(int32(0)))
		gomega.Expect(rss[1].Revision).To(gomega.Equal(int64(2)))
		gomega.Expect(rss[1].AvailableReplicas).To(gomega.Equal(int32(4)))
		gomega.Expect(rss[1].Image).To(gomega.Equal("app:v2"))

		pods, err := ObserveDeploymentPods(ctx, k8sClient, &freshDep)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(pods.Counts.RunningAndReady).To(gomega.Equal(4))
		gomega.Expect(pods.CountsByRS[rss[1].Name].RunningAndReady).To(gomega.Equal(4))

		ginkgo.By("verifying RollbackDeployment restores app:v1")
		RollbackDeployment(ctx, k8sClient, depKey)
		ExpectRolloutComplete(ctx, k8sClient, depKey)

		gomega.Expect(k8sClient.Get(ctx, depKey, &freshDep)).To(gomega.Succeed())
		pods, err = ObserveDeploymentPods(ctx, k8sClient, &freshDep)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(pods.Counts.RunningAndReady).To(gomega.Equal(4))
		for _, p := range pods.All {
			gomega.Expect(p.Image).To(gomega.Equal("app:v1"))
		}
	})

	ginkgo.It("KEP Scenario 1 (Today): competing pending Deployment takes quota freed during web rollout", func() {
		setupQueue("2")

		web := NewDeployment("web", ns.Name).
			Replicas(4).
			CPU("500m").
			Image("app:v1").
			RollingUpdate(0, 1).
			Queue(lq.Name).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, web)
		webKey := client.ObjectKeyFromObject(web)

		ginkgo.By("filling the 2 CPU ClusterQueue with web")
		ExpectRolloutComplete(ctx, k8sClient, webKey)
		ExpectClusterQueueUsedQuota(ctx, k8sClient, cq.Name, kueue.ResourceFlavorReference(rf.Name), corev1.ResourceCPU, "2")

		ginkgo.By("creating a competing same-priority Deployment whose 2 Pods stay gated")
		other := NewDeployment("other", ns.Name).
			Replicas(2).
			CPU("500m").
			Image("other:v1").
			Queue(lq.Name).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, other)
		otherKey := client.ObjectKeyFromObject(other)

		ExpectDeploymentPodCounts(ctx, k8sClient, otherKey, 0, 2)

		// Wait until other's 2 Workloads exist and are strictly older (1s timestamp
		// granularity in Kubernetes) than the replacement Pod Workload web will create.
		var freshOther appsv1.Deployment
		gomega.Expect(k8sClient.Get(ctx, otherKey, &freshOther)).To(gomega.Succeed())
		var newestOtherWl *kueue.Workload
		gomega.Eventually(func(g gomega.Gomega) {
			wls, err := ListDeploymentWorkloads(ctx, k8sClient, &freshOther)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(wls).To(gomega.HaveLen(2))
			for _, wl := range wls {
				g.Expect(wl.Pending).To(gomega.BeTrue())
			}
			wlCopy := wls[len(wls)-1].Workload
			newestOtherWl = &wlCopy
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		behavioral.WaitForNextSecondAfterCreation(newestOtherWl)

		ginkgo.By("rolling out web to app:v2 with maxSurge 0, maxUnavailable 1")
		SetDeploymentImage(ctx, k8sClient, webKey, "app:v2")

		ginkgo.By("verifying other takes the freed 500m slot and web stalls at 3 of 4 replicas")
		ExpectDeploymentPodCounts(ctx, k8sClient, otherKey, 1, 1)
		ExpectDeploymentPodCounts(ctx, k8sClient, webKey, 3, 1)
		ExpectDeploymentAvailableReplicas(ctx, k8sClient, webKey, 3)

		ConsistentlyDeploymentAvailableReplicas(ctx, k8sClient, webKey, 3, behavioral.LongConsistentDuration)
		ConsistentlyDeploymentRunningPods(ctx, k8sClient, otherKey, 1, behavioral.LongConsistentDuration)
	})

	ginkgo.It("stalls a rollout when fake kubelet holds back the new image, and finishes after release", func() {
		setupQueue("2")

		dep := NewDeployment("web", ns.Name).
			Replicas(4).
			CPU("500m").
			Image("app:v1").
			RollingUpdate(0, 1).
			Queue(lq.Name).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, dep)
		depKey := client.ObjectKeyFromObject(dep)

		ExpectRolloutComplete(ctx, k8sClient, depKey)

		ginkgo.By("holding back Pods running app:broken in fake kubelet")
		release := fakeKubelet.HoldBack(HasImage("app:broken"))
		defer release()

		SetDeploymentImage(ctx, k8sClient, depKey, "app:broken")

		ginkgo.By("verifying rollout stalls with 3 old Pods available and 1 new Pod ungated but NotReady")
		var freshDep appsv1.Deployment
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, depKey, &freshDep)).To(gomega.Succeed())
			pods, err := ObserveDeploymentPods(ctx, k8sClient, &freshDep)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(pods.Counts.RunningAndReady).To(gomega.Equal(3))
			g.Expect(pods.Counts.NotReady).To(gomega.Equal(1))
			g.Expect(pods.Counts.Gated).To(gomega.Equal(0))
			g.Expect(pods.ByState[PodStateNotReady][0].Image).To(gomega.Equal("app:broken"))
		}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
		ExpectDeploymentAvailableReplicas(ctx, k8sClient, depKey, 3)
		ConsistentlyDeploymentAvailableReplicas(ctx, k8sClient, depKey, 3, behavioral.LongConsistentDuration)

		ginkgo.By("releasing the hold-back and verifying the rollout completes")
		release()
		ExpectRolloutComplete(ctx, k8sClient, depKey)

		ginkgo.By("verifying global Pause and Resume on fake kubelet")
		fakeKubelet.Pause()
		SetDeploymentImage(ctx, k8sClient, depKey, "app:v3")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, depKey, &freshDep)).To(gomega.Succeed())
			pods, err := ObserveDeploymentPods(ctx, k8sClient, &freshDep)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(pods.Counts.RunningAndReady).To(gomega.Equal(3))
			g.Expect(pods.Counts.NotReady).To(gomega.Equal(1))
		}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
		ConsistentlyDeploymentAvailableReplicas(ctx, k8sClient, depKey, 3, behavioral.ConsistentDuration)

		fakeKubelet.Resume()
		ExpectRolloutComplete(ctx, k8sClient, depKey)
	})
})
