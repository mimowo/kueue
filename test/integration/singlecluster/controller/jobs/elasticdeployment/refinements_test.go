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
	"slices"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/component-base/featuregate"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	deploymentconstants "sigs.k8s.io/kueue/pkg/controller/jobs/deployment/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

var _ = ginkgo.Describe("Option B Refinements", ginkgo.Label("job:pod", "area:jobs", "kep6334"), func() {
	if NativeOption != ModeOptionB {
		return
	}

	ginkgo.It("REF01 [B] WaitForPodsReady does not evict healthy replicas during a broken rolling update", func() {
		features.SetFeatureGatesDuringTest(ginkgo.GinkgoTB(), map[featuregate.Feature]bool{
			features.ElasticDeployments: true,
		})
		fakeKubelet.Reset()
		kueueCfg := &configapi.Configuration{
			WaitForPodsReady: &configapi.WaitForPodsReady{
				Timeout:         metav1.Duration{Duration: 5 * time.Second},
				RecoveryTimeout: &metav1.Duration{Duration: 5 * time.Second},
			},
		}
		fwk.StartManagerForSpec(ctx, cfg, managerSetup(kueueCfg, nil))

		ns := behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "kep6334-ref-wfpr-")
		rfName := "f1-" + ns.Name
		nodeLabels := map[string]string{"pool": "f1"}
		rf := CreateResourceFlavor(ctx, k8sClient, rfName, nodeLabels)
		flavors := []FlavorRef{{ShortName: "f1", ActualName: rfName, NodeLabels: nodeLabels}}
		cq := CreateClusterQueue(ctx, k8sClient, "cq-"+ns.Name, DefaultPreemption(), FlavorSpec{
			Name:   rfName,
			Quotas: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
		})
		lq := CreateLocalQueue(ctx, k8sClient, "lq", ns.Name, cq.Name)
		ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, rf, true) })
		ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true) })
		ginkgo.DeferCleanup(func() {
			fakeKubelet.Reset()
			CleanupNamespace(ctx, k8sClient, ns)
		})

		web := NewDeployment("web", ns.Name).
			Replicas(4).CPU("500m").Image("app:v1").RollingUpdate(0, 1).
			Queue(lq.Name).Annotation(constants.ElasticJobAnnotation, "true").Obj()
		behavioral.MustCreate(ctx, k8sClient, web)
		webKey := client.ObjectKeyFromObject(web)
		ExpectRolloutComplete(ctx, k8sClient, webKey)

		tracker := NewAvailabilityTracker(kubeClient, ns.Name, "web")
		gomega.Expect(tracker.Start(ctx)).To(gomega.Succeed())
		ginkgo.DeferCleanup(tracker.Stop)

		release := fakeKubelet.HoldBack(HasImage("app:broken"))
		ginkgo.DeferCleanup(release)
		SetDeploymentImage(ctx, k8sClient, webKey, "app:broken")

		// Wait until the rollout reaches 3 available + 1 broken not-ready Pod.
		gomega.Eventually(func(g gomega.Gomega) {
			out, _, err := ObserveOutcome(ctx, k8sClient, ns.Name, cq.Name, []string{"web"}, flavors,
				map[string]*AvailabilityTracker{"web": tracker})
			g.Expect(err).NotTo(gomega.HaveOccurred())
			w := out.Deployments["web"]
			g.Expect(w.Available).To(gomega.Equal(int32(3)))
			g.Expect(w.NotReady).To(gomega.Equal(1))
			g.Expect(w.Gated).To(gomega.Equal(0))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		// Hold past 2x the 5s WFPR timeout + recoveryTimeout: healthy replicas must stay up.
		gomega.Consistently(func(g gomega.Gomega) {
			out, _, err := ObserveOutcome(ctx, k8sClient, ns.Name, cq.Name, []string{"web"}, flavors,
				map[string]*AvailabilityTracker{"web": tracker})
			g.Expect(err).NotTo(gomega.HaveOccurred())
			w := out.Deployments["web"]
			g.Expect(w.Available).To(gomega.Equal(int32(3)))
			g.Expect(w.Running).To(gomega.Equal(3))
			g.Expect(w.NotReady).To(gomega.Equal(1))
			g.Expect(w.Gated).To(gomega.Equal(0))
			g.Expect(w.MinAvailable).To(gomega.Equal(int32(3)))
			g.Expect(out.ReservedMilliCPU["f1"]).To(gomega.Equal(int64(2000)))

			var wls kueue.WorkloadList
			g.Expect(k8sClient.List(ctx, &wls, client.InNamespace(ns.Name))).To(gomega.Succeed())
			g.Expect(wls.Items).To(gomega.HaveLen(1))
			g.Expect(workload.IsPodsReady(&wls.Items[0])).To(gomega.BeTrue())
			g.Expect(workload.IsEvicted(&wls.Items[0])).To(gomega.BeFalse())
		}, 12*time.Second, 500*time.Millisecond).Should(gomega.Succeed())
	})

	ginkgo.It("REF02 [B] WaitForPodsReady still evicts an initially stuck Deployment with zero ready replicas", func() {
		features.SetFeatureGatesDuringTest(ginkgo.GinkgoTB(), map[featuregate.Feature]bool{
			features.ElasticDeployments: true,
		})
		fakeKubelet.Reset()
		kueueCfg := &configapi.Configuration{
			WaitForPodsReady: &configapi.WaitForPodsReady{
				Timeout:         metav1.Duration{Duration: 3 * time.Second},
				RecoveryTimeout: &metav1.Duration{Duration: 3 * time.Second},
			},
		}
		fwk.StartManagerForSpec(ctx, cfg, managerSetup(kueueCfg, nil))

		ns := behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "kep6334-ref-wfpr-stuck-")
		rfName := "f1-" + ns.Name
		rf := CreateResourceFlavor(ctx, k8sClient, rfName, map[string]string{"pool": "f1"})
		cq := CreateClusterQueue(ctx, k8sClient, "cq-"+ns.Name, DefaultPreemption(), FlavorSpec{
			Name:   rfName,
			Quotas: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
		})
		lq := CreateLocalQueue(ctx, k8sClient, "lq", ns.Name, cq.Name)
		ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, rf, true) })
		ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true) })
		ginkgo.DeferCleanup(func() {
			fakeKubelet.Reset()
			CleanupNamespace(ctx, k8sClient, ns)
		})

		release := fakeKubelet.HoldBack(HasImage("app:stuck"))
		ginkgo.DeferCleanup(release)

		web := NewDeployment("web", ns.Name).
			Replicas(4).CPU("500m").Image("app:stuck").RollingUpdate(0, 1).
			Queue(lq.Name).Annotation(constants.ElasticJobAnnotation, "true").Obj()
		behavioral.MustCreate(ctx, k8sClient, web)

		// Because 0 < availability floor (3), PodsReady stays false and WFPR evicts after 3s.
		gomega.Eventually(func(g gomega.Gomega) {
			var wls kueue.WorkloadList
			g.Expect(k8sClient.List(ctx, &wls, client.InNamespace(ns.Name))).To(gomega.Succeed())
			g.Expect(wls.Items).To(gomega.HaveLen(1))
			wl := &wls.Items[0]
			evCond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadEvicted)
			g.Expect(evCond).NotTo(gomega.BeNil())
			g.Expect(evCond.Reason).To(gomega.Equal(kueue.WorkloadEvictedByPodsReadyTimeout))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("REF05 [B] Recreate rollout holds quota against a competing Deployment", func() {
		env := setupScenario(ModeOptionB, []flavorQuotaSpec{{shortName: "f1", cpu: "2"}}, nil)
		web := env.newWeb().Recreate().Obj()
		behavioral.MustCreate(ctx, k8sClient, web)
		webKey := client.ObjectKeyFromObject(web)
		ExpectRolloutComplete(ctx, k8sClient, webKey)

		other := env.newCompeting("other", 2, "500m").
			Annotation(constants.ElasticJobAnnotation, "true").Obj()
		behavioral.MustCreate(ctx, k8sClient, other)
		otherKey := client.ObjectKeyFromObject(other)
		ExpectDeploymentPodCounts(ctx, k8sClient, otherKey, 0, 2)
		waitPendingWorkloadsAndNextSecond(otherKey, 1)

		SetDeploymentImage(ctx, k8sClient, webKey, "app:v2")
		ExpectRolloutComplete(ctx, k8sClient, webKey)

		out := SteadyOutcome(ctx, k8sClient, env.ns.Name, env.cq.Name, []string{"web", "other"}, env.flavors, nil)
		gomega.Expect(out.Deployments["web"].Available).To(gomega.Equal(int32(4)))
		gomega.Expect(out.Deployments["web"].Updated).To(gomega.Equal(4))
		gomega.Expect(out.Deployments["other"].Available).To(gomega.Equal(int32(0)))
		gomega.Expect(out.Deployments["other"].Gated).To(gomega.Equal(2))
		gomega.Expect(out.ReservedMilliCPU["f1"]).To(gomega.Equal(int64(2000)))
	})

	ginkgo.It("REF06 [B] shape-changing rollout holds old shape quota until slow-terminating Pod disappears", func() {
		const holdFinalizer = "test.kueue.x-k8s.io/slow-terminate"
		env := setupScenario(ModeOptionB, []flavorQuotaSpec{{shortName: "f1", cpu: "1600m"}}, nil)
		web := env.newWeb().Replicas(3).Obj()
		behavioral.MustCreate(ctx, k8sClient, web)
		webKey := client.ObjectKeyFromObject(web)
		ExpectRolloutComplete(ctx, k8sClient, webKey)
		ExpectClusterQueueUsedQuota(ctx, k8sClient, env.cq.Name, kueue.ResourceFlavorReference(env.flavors[0].ActualName), corev1.ResourceCPU, "1500m")

		// Add a test finalizer to all 3 old Pods so whichever Pod ReplicaSetController
		// deletes remains in Terminating state until we release it.
		var freshWeb appsv1.Deployment
		gomega.Expect(k8sClient.Get(ctx, webKey, &freshWeb)).To(gomega.Succeed())
		podsBefore, err := ObserveDeploymentPods(ctx, k8sClient, &freshWeb)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(podsBefore.All).To(gomega.HaveLen(3))
		for _, p := range podsBefore.All {
			podKey := client.ObjectKey{Namespace: p.Pod.Namespace, Name: p.Pod.Name}
			gomega.Eventually(func(g gomega.Gomega) {
				var cur corev1.Pod
				g.Expect(k8sClient.Get(ctx, podKey, &cur)).To(gomega.Succeed())
				if controllerutil.AddFinalizer(&cur, holdFinalizer) {
					g.Expect(k8sClient.Update(ctx, &cur)).To(gomega.Succeed())
				}
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		}
		ginkgo.DeferCleanup(func() {
			var podList corev1.PodList
			if err := k8sClient.List(ctx, &podList, client.InNamespace(env.ns.Name)); err != nil {
				return
			}
			for i := range podList.Items {
				p := &podList.Items[i]
				if controllerutil.RemoveFinalizer(p, holdFinalizer) {
					_ = k8sClient.Update(ctx, p)
				}
			}
		})

		SetDeploymentCPU(ctx, k8sClient, webKey, "600m")

		// Wait until 1 old Pod is Terminating and 1 new 600m Pod exists gated.
		var terminatingPodKey client.ObjectKey
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, webKey, &freshWeb)).To(gomega.Succeed())
			pods, err := ObserveDeploymentPods(ctx, k8sClient, &freshWeb)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(pods.Counts.Terminating).To(gomega.Equal(1))
			g.Expect(pods.Counts.Gated).To(gomega.Equal(1))
			terminatingPodKey = client.ObjectKey{
				Namespace: pods.ByState[PodStateTerminating][0].Pod.Namespace,
				Name:      pods.ByState[PodStateTerminating][0].Pod.Name,
			}
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		// While the old Pod is terminating, the replacement slice must clamp the old
		// shape at 3 (total 3*500m + 1*600m = 2100m > 1600m), keeping the new 600m Pod gated.
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, webKey, &freshWeb)).To(gomega.Succeed())
			pods, err := ObserveDeploymentPods(ctx, k8sClient, &freshWeb)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(pods.Counts.Terminating).To(gomega.Equal(1))
			g.Expect(pods.Counts.Gated).To(gomega.Equal(1))
			out, _, err := ObserveOutcome(ctx, k8sClient, env.ns.Name, env.cq.Name, []string{"web"}, env.flavors, nil)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(out.ReservedMilliCPU["f1"]).To(gomega.Equal(int64(1500)))
		}, 2*time.Second, 250*time.Millisecond).Should(gomega.Succeed())

		// Release the terminating Pod: quota drops 3 -> 2 on the old shape and the
		// replacement slice {old:2, new:1} (1600m) admits and ungates the 600m Pod.
		gomega.Eventually(func(g gomega.Gomega) {
			var cur corev1.Pod
			err := k8sClient.Get(ctx, terminatingPodKey, &cur)
			if client.IgnoreNotFound(err) == nil && err != nil {
				return
			}
			g.Expect(err).NotTo(gomega.HaveOccurred())
			if controllerutil.RemoveFinalizer(&cur, holdFinalizer) {
				g.Expect(k8sClient.Update(ctx, &cur)).To(gomega.Succeed())
			}
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		gomega.Eventually(func(g gomega.Gomega) {
			out, _, err := ObserveOutcome(ctx, k8sClient, env.ns.Name, env.cq.Name, []string{"web"}, env.flavors, nil)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(out.Deployments["web"].Updated).To(gomega.Equal(1))
			g.Expect(out.ReservedMilliCPU["f1"]).To(gomega.Equal(int64(1600)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("REF07 [B] PodSet identity is non-hash, PodSetLabel is stamped on ungate, and queue change avoids rollout", func() {
		env := setupScenario(ModeOptionB, []flavorQuotaSpec{{shortName: "f1", cpu: "1"}}, nil)
		lq2 := CreateLocalQueue(ctx, k8sClient, "lq2", env.ns.Name, env.cq.Name)

		web := env.newWeb().Replicas(4).Obj()
		behavioral.MustCreate(ctx, k8sClient, web)
		webKey := client.ObjectKeyFromObject(web)

		// Pending in 1 CPU CQ: verify Deployment template metadata, gated Pod labels,
		// and non-hash Workload PodSet naming.
		var freshWeb appsv1.Deployment
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, webKey, &freshWeb)).To(gomega.Succeed())
			g.Expect(freshWeb.Spec.Template.Labels).NotTo(gomega.HaveKey(controllerconstants.QueueLabel))
			g.Expect(freshWeb.Spec.Template.Annotations).To(gomega.HaveKeyWithValue(deploymentconstants.NativeElasticPodAnnotation, "true"))

			pods, err := ObserveDeploymentPods(ctx, k8sClient, &freshWeb)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(pods.Counts.Gated).To(gomega.Equal(4))
			for _, p := range pods.All {
				g.Expect(p.Pod.Labels).NotTo(gomega.HaveKey(constants.PodSetLabel))
				g.Expect(p.Pod.Labels).NotTo(gomega.HaveKey(controllerconstants.QueueLabel))
				g.Expect(p.Pod.Annotations).To(gomega.HaveKey(kueue.WorkloadSliceNameAnnotation))
			}

			wls, err := ListDeploymentWorkloads(ctx, k8sClient, &freshWeb)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(wls).To(gomega.HaveLen(1))
			g.Expect(wls[0].Workload.Spec.PodSets).To(gomega.HaveLen(1))
			psName := string(wls[0].Workload.Spec.PodSets[0].Name)
			g.Expect(psName).To(gomega.Or(
				gomega.Equal(string(kueue.DefaultPodSetName)),
				gomega.MatchRegexp(`^shape-[0-9]+$`),
			), "unexpected PodSet name %q", psName)
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		rssBefore, err := ListDeploymentReplicaSets(ctx, k8sClient, &freshWeb)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(rssBefore).To(gomega.HaveLen(1))

		// Changing queue-name on the Deployment must NOT create a new ReplicaSet (no rollout).
		UpdateDeployment(ctx, k8sClient, webKey, func(d *appsv1.Deployment) {
			d.Labels[controllerconstants.QueueLabel] = lq2.Name
		})
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, webKey, &freshWeb)).To(gomega.Succeed())
			wls, err := ListDeploymentWorkloads(ctx, k8sClient, &freshWeb)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(wls).To(gomega.HaveLen(1))
			g.Expect(string(wls[0].Workload.Spec.QueueName)).To(gomega.Equal(lq2.Name))
			rss, err := ListDeploymentReplicaSets(ctx, k8sClient, &freshWeb)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(rss).To(gomega.HaveLen(1))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		// Scale down to 2 so it fits 1 CPU CQ: ElasticJobUngater must stamp PodSetLabel on ungate.
		ScaleDeployment(ctx, k8sClient, webKey, 2)
		ExpectRolloutComplete(ctx, k8sClient, webKey)

		gomega.Expect(k8sClient.Get(ctx, webKey, &freshWeb)).To(gomega.Succeed())
		wls, err := ListDeploymentWorkloads(ctx, k8sClient, &freshWeb)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(wls).To(gomega.HaveLen(1))
		wantPS := string(wls[0].Workload.Spec.PodSets[0].Name)
		podsAfter, err := ObserveDeploymentPods(ctx, k8sClient, &freshWeb)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(podsAfter.Counts.RunningAndReady).To(gomega.Equal(2))
		for _, p := range podsAfter.All {
			gomega.Expect(p.Pod.Labels).To(gomega.HaveKeyWithValue(constants.PodSetLabel, wantPS))
			gomega.Expect(slices.ContainsFunc(p.Pod.Spec.SchedulingGates, func(g corev1.PodSchedulingGate) bool {
				return g.Name == kueue.ElasticJobSchedulingGate
			})).To(gomega.BeFalse())
		}
	})

	ginkgo.It("REF08 [B] elastic Deployment created paused gets a Workload from its spec with no ReplicaSet or Pod", func() {
		env := setupScenario(ModeOptionB, []flavorQuotaSpec{{shortName: "f1", cpu: "4"}}, nil)
		web := env.newWeb().Replicas(3).Obj()
		web.Spec.Paused = true
		behavioral.MustCreate(ctx, k8sClient, web)
		webKey := client.ObjectKeyFromObject(web)

		gomega.Eventually(func(g gomega.Gomega) {
			var dep appsv1.Deployment
			g.Expect(k8sClient.Get(ctx, webKey, &dep)).To(gomega.Succeed())
			g.Expect(dep.Spec.Paused).To(gomega.BeTrue())
			wls, err := ListDeploymentWorkloads(ctx, k8sClient, &dep)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(wls).To(gomega.HaveLen(1))
			g.Expect(wls[0].Admitted).To(gomega.BeTrue())
			g.Expect(wls[0].Workload.Spec.PodSets).To(gomega.HaveLen(1))
			g.Expect(wls[0].Workload.Spec.PodSets[0].Name).To(gomega.Equal(kueue.DefaultPodSetName))
			g.Expect(wls[0].Workload.Spec.PodSets[0].Count).To(gomega.Equal(int32(3)))
		}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())

		gomega.Consistently(func(g gomega.Gomega) {
			var dep appsv1.Deployment
			g.Expect(k8sClient.Get(ctx, webKey, &dep)).To(gomega.Succeed())
			rss, err := ListDeploymentReplicaSets(ctx, k8sClient, &dep)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(rss).To(gomega.BeEmpty())
			pods, err := ObserveDeploymentPods(ctx, k8sClient, &dep)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(pods.All).To(gomega.BeEmpty())
		}, behavioral.ConsistentDuration, behavioral.Interval).Should(gomega.Succeed())
	})
})
