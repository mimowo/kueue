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
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	deploymentconstants "sigs.k8s.io/kueue/pkg/controller/jobs/deployment/constants"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

const testTerminationFinalizer = "test.kueue.x-k8s.io/hold-termination"

// holdBackAfterReady returns a FakeKubelet predicate that allows up to maxReady
// distinct Pods carrying image to become Running/Ready and holds back every
// subsequent Pod carrying image. Pods with other images are unaffected.
func holdBackAfterReady(image string, maxReady int) PodPredicate {
	var mu sync.Mutex
	allowed := make(map[types.UID]struct{}, maxReady)
	return func(pod *corev1.Pod) bool {
		if !HasImage(image)(pod) {
			return false
		}
		mu.Lock()
		defer mu.Unlock()
		if _, ok := allowed[pod.UID]; ok {
			return false
		}
		if len(allowed) < maxReady {
			allowed[pod.UID] = struct{}{}
			return false
		}
		return true
	}
}

func setDeploymentImageAndCPU(ctx context.Context, c client.Client, key types.NamespacedName, image, cpu string) *appsv1.Deployment {
	ginkgo.GinkgoHelper()
	qty := resource.MustParse(cpu)
	return UpdateDeployment(ctx, c, key, func(d *appsv1.Deployment) {
		c0 := &d.Spec.Template.Spec.Containers[0]
		c0.Image = image
		if c0.Resources.Requests == nil {
			c0.Resources.Requests = corev1.ResourceList{}
		}
		c0.Resources.Requests[corev1.ResourceCPU] = qty
	})
}

func setDeploymentImageCPUAndReplicas(ctx context.Context, c client.Client, key types.NamespacedName, image, cpu string, replicas int32) *appsv1.Deployment {
	ginkgo.GinkgoHelper()
	qty := resource.MustParse(cpu)
	return UpdateDeployment(ctx, c, key, func(d *appsv1.Deployment) {
		d.Spec.Replicas = new(replicas)
		c0 := &d.Spec.Template.Spec.Containers[0]
		c0.Image = image
		if c0.Resources.Requests == nil {
			c0.Resources.Requests = corev1.ResourceList{}
		}
		c0.Resources.Requests[corev1.ResourceCPU] = qty
	})
}

func podSpecForCPU(cpu string) *corev1.PodSpec {
	return &corev1.PodSpec{
		Containers: []corev1.Container{{
			Name: defaultContainerName,
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse(cpu),
				},
			},
		}},
	}
}

// podSetCountByCPU maps each PodSet in wl to its canonical CPU request string
// (verified via SameSchedulingShape against a single-container CPU spec) and
// asserts no two PodSets share the same scheduling shape.
func podSetCountByCPU(g gomega.Gomega, wl *WorkloadInfo) map[string]int32 {
	ginkgo.GinkgoHelper()
	out := make(map[string]int32, len(wl.Workload.Spec.PodSets))
	for i := range wl.Workload.Spec.PodSets {
		ps := &wl.Workload.Spec.PodSets[i]
		g.Expect(ps.Template.Spec.Containers).NotTo(gomega.BeEmpty(), "podset %s has no containers", ps.Name)
		cpuQty := ps.Template.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU]
		cpuKey := cpuQty.String()
		g.Expect(deploymentconstants.SameSchedulingShape(&ps.Template.Spec, podSpecForCPU(cpuKey))).To(gomega.BeTrue(),
			"podset %s template should match single-container %s CPU shape", ps.Name, cpuKey)
		g.Expect(out).NotTo(gomega.HaveKey(cpuKey), "duplicate PodSet for CPU shape %s", cpuKey)
		out[cpuKey] = ps.Count
	}
	return out
}

func activeWorkloadInfo(wls []WorkloadInfo) *WorkloadInfo {
	var active *WorkloadInfo
	for i := range wls {
		if wls[i].Admitted && !wls[i].Finished && !wls[i].Evicted {
			active = &wls[i]
		}
	}
	return active
}

func pendingWorkloadInfos(wls []WorkloadInfo) []WorkloadInfo {
	var out []WorkloadInfo
	for _, wl := range wls {
		if wl.Pending {
			out = append(out, wl)
		}
	}
	return out
}

func expectAllPodsOnImageAndCPU(ctx context.Context, c client.Client, depKey types.NamespacedName, image, cpu string, wantCount int) {
	ginkgo.GinkgoHelper()
	wantQty := resource.MustParse(cpu)
	var dep appsv1.Deployment
	gomega.Expect(c.Get(ctx, depKey, &dep)).To(gomega.Succeed())
	pods, err := ObserveDeploymentPods(ctx, c, &dep)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	gomega.Expect(pods.All).To(gomega.HaveLen(wantCount))
	for _, p := range pods.All {
		gomega.Expect(p.State).To(gomega.Equal(PodStateRunningAndReady), "pod %s state", p.Name)
		gomega.Expect(p.Image).To(gomega.Equal(image), "pod %s image", p.Name)
		gotCPU := p.Pod.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU]
		gomega.Expect(gotCPU.Cmp(wantQty)).To(gomega.Equal(0), "pod %s cpu=%s want=%s", p.Name, gotCPU.String(), wantQty.String())
	}
}

func countPodsByImageAndState(pods *DeploymentPods, image string, state PodState) int {
	n := 0
	for _, p := range pods.All {
		if p.Image == image && p.State == state {
			n++
		}
	}
	return n
}

func addFinalizerToPod(ctx context.Context, c client.Client, podKey types.NamespacedName, finalizer string) {
	ginkgo.GinkgoHelper()
	gomega.Eventually(func(g gomega.Gomega) {
		var p corev1.Pod
		g.Expect(c.Get(ctx, podKey, &p)).To(gomega.Succeed())
		if controllerutil.AddFinalizer(&p, finalizer) {
			g.Expect(c.Update(ctx, &p)).To(gomega.Succeed())
		}
	}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
}

func removeFinalizerFromPod(ctx context.Context, c client.Client, podKey types.NamespacedName, finalizer string) {
	ginkgo.GinkgoHelper()
	gomega.Eventually(func(g gomega.Gomega) {
		var p corev1.Pod
		if err := c.Get(ctx, podKey, &p); err != nil {
			g.Expect(client.IgnoreNotFound(err)).To(gomega.Succeed())
			return
		}
		if controllerutil.RemoveFinalizer(&p, finalizer) {
			g.Expect(client.IgnoreNotFound(c.Update(ctx, &p))).To(gomega.Succeed())
		}
	}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
}

var _ = ginkgo.Describe("Option B Rollover", ginkgo.Label("job:pod", "area:jobs", "kep6334", "rollover"), func() {
	if NativeOption != ModeOptionB {
		return
	}

	defaultF1 := func(cpu string) []flavorQuotaSpec {
		return []flavorQuotaSpec{{shortName: "f1", cpu: cpu}}
	}

	ginkgo.It("RO01 [B] same-shape 3-way rollover (v1 -> held v2 -> healthy v3) with maxSurge 0 and competing Deployment", func() {
		env := setupScenario(ModeOptionB, defaultF1("2"), nil)
		web := env.newWeb().Obj()
		behavioral.MustCreate(ctx, k8sClient, web)
		webKey := client.ObjectKeyFromObject(web)

		ExpectRolloutComplete(ctx, k8sClient, webKey)
		tracker := env.startWebTracker()

		other := env.newCompeting("other", 2, "500m").Obj()
		behavioral.MustCreate(ctx, k8sClient, other)
		otherKey := client.ObjectKeyFromObject(other)
		ExpectDeploymentPodCounts(ctx, k8sClient, otherKey, 0, 2)
		waitPendingWorkloadsAndNextSecond(otherKey, 2)

		releaseV2 := fakeKubelet.HoldBack(holdBackAfterReady("app:v2", 1))
		ginkgo.DeferCleanup(releaseV2)

		SetDeploymentImage(ctx, k8sClient, webKey, "app:v2")

		// Wait until v2 is halfway through: 2 Ready v1 + 1 Ready v2 + 1 NotReady v2.
		gomega.Eventually(func(g gomega.Gomega) {
			var dep appsv1.Deployment
			g.Expect(k8sClient.Get(ctx, webKey, &dep)).To(gomega.Succeed())
			pods, err := ObserveDeploymentPods(ctx, k8sClient, &dep)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(countPodsByImageAndState(pods, "app:v1", PodStateRunningAndReady)).To(gomega.Equal(2))
			g.Expect(countPodsByImageAndState(pods, "app:v2", PodStateRunningAndReady)).To(gomega.Equal(1))
			g.Expect(countPodsByImageAndState(pods, "app:v2", PodStateNotReady)).To(gomega.Equal(1))
			g.Expect(pods.Counts.Gated).To(gomega.Equal(0))
		}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())

		// Roll over directly to healthy v3 while v1 and v2 Pods coexist.
		SetDeploymentImage(ctx, k8sClient, webKey, "app:v3")

		observed := SteadyOutcome(ctx, k8sClient, env.ns.Name, env.cq.Name, []string{"web", "other"}, env.flavors, map[string]*AvailabilityTracker{"web": tracker})
		gomega.Expect(observed).To(gomega.Equal(webOtherOutcome(
			depOut(4, 4, 0, 0, 4, f1Only(4), 3),
			depOut(0, 0, 2, 0, 0, nil, MinAvailableAny),
			res1(2000),
		)))

		expectAllPodsOnImageAndCPU(ctx, k8sClient, webKey, "app:v3", "500m", 4)

		// Same-shape rollover with maxSurge=0 must reuse the single initial Workload without replacement slices.
		var freshWeb appsv1.Deployment
		gomega.Expect(k8sClient.Get(ctx, webKey, &freshWeb)).To(gomega.Succeed())
		wls, err := ListDeploymentWorkloads(ctx, k8sClient, &freshWeb)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(wls).To(gomega.HaveLen(1))
		gomega.Expect(wls[0].Admitted).To(gomega.BeTrue())
		gomega.Expect(wls[0].Finished).To(gomega.BeFalse())
	})

	ginkgo.It("RO02 [B] same-shape 3-way rollover with surge (maxSurge 1, maxUnavailable 0) in 2.5 CPU CQ", func() {
		env := setupScenario(ModeOptionB, defaultF1("2500m"), nil)
		web := env.newWeb().RollingUpdate(1, 0).Obj()
		behavioral.MustCreate(ctx, k8sClient, web)
		webKey := client.ObjectKeyFromObject(web)

		ExpectRolloutComplete(ctx, k8sClient, webKey)
		tracker := env.startWebTracker()

		releaseV2 := fakeKubelet.HoldBack(holdBackAfterReady("app:v2", 1))
		ginkgo.DeferCleanup(releaseV2)

		SetDeploymentImage(ctx, k8sClient, webKey, "app:v2")

		// Wait until v2 is halfway through with surge active: 3 Ready v1 + 1 Ready v2 + 1 NotReady v2.
		gomega.Eventually(func(g gomega.Gomega) {
			var dep appsv1.Deployment
			g.Expect(k8sClient.Get(ctx, webKey, &dep)).To(gomega.Succeed())
			pods, err := ObserveDeploymentPods(ctx, k8sClient, &dep)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(countPodsByImageAndState(pods, "app:v1", PodStateRunningAndReady)).To(gomega.Equal(3))
			g.Expect(countPodsByImageAndState(pods, "app:v2", PodStateRunningAndReady)).To(gomega.Equal(1))
			g.Expect(countPodsByImageAndState(pods, "app:v2", PodStateNotReady)).To(gomega.Equal(1))
			g.Expect(pods.Counts.Gated).To(gomega.Equal(0))
		}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
		ExpectClusterQueueUsedQuota(ctx, k8sClient, env.cq.Name, kueue.ResourceFlavorReference(env.flavors[0].ActualName), corev1.ResourceCPU, "2500m")

		// Roll over to healthy v3 while surge is held.
		SetDeploymentImage(ctx, k8sClient, webKey, "app:v3")

		observed := SteadyOutcome(ctx, k8sClient, env.ns.Name, env.cq.Name, []string{"web"}, env.flavors, map[string]*AvailabilityTracker{"web": tracker})
		gomega.Expect(observed).To(gomega.Equal(webOutcome(
			depOut(4, 4, 0, 0, 4, f1Only(4), 4),
			res1(2000),
		)))
		expectAllPodsOnImageAndCPU(ctx, k8sClient, webKey, "app:v3", "500m", 4)
	})

	ginkgo.It("RO03 [B] multi-shape 3-way rollover (500m -> 600m -> 700m) with 3 shapes coexisting live", func() {
		env := setupScenario(ModeOptionB, defaultF1("3"), nil)
		web := env.newWeb().Obj()
		behavioral.MustCreate(ctx, k8sClient, web)
		webKey := client.ObjectKeyFromObject(web)

		ExpectRolloutComplete(ctx, k8sClient, webKey)
		tracker := env.startWebTracker()

		releaseV2 := fakeKubelet.HoldBack(holdBackAfterReady("app:v2", 1))
		ginkgo.DeferCleanup(releaseV2)

		setDeploymentImageAndCPU(ctx, k8sClient, webKey, "app:v2", "600m")

		// Wait until v2 is halfway admitted: 2 Ready v1 + 1 Ready v2 + 1 NotReady v2.
		gomega.Eventually(func(g gomega.Gomega) {
			var dep appsv1.Deployment
			g.Expect(k8sClient.Get(ctx, webKey, &dep)).To(gomega.Succeed())
			pods, err := ObserveDeploymentPods(ctx, k8sClient, &dep)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(countPodsByImageAndState(pods, "app:v1", PodStateRunningAndReady)).To(gomega.Equal(2))
			g.Expect(countPodsByImageAndState(pods, "app:v2", PodStateRunningAndReady)).To(gomega.Equal(1))
			g.Expect(countPodsByImageAndState(pods, "app:v2", PodStateNotReady)).To(gomega.Equal(1))
		}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())

		// Hold v3 briefly so we can assert all 3 shapes coexist live simultaneously.
		releaseV3 := fakeKubelet.HoldBack(HasImage("app:v3"))
		ginkgo.DeferCleanup(releaseV3)

		setDeploymentImageAndCPU(ctx, k8sClient, webKey, "app:v3", "700m")

		gomega.Eventually(func(g gomega.Gomega) {
			var dep appsv1.Deployment
			g.Expect(k8sClient.Get(ctx, webKey, &dep)).To(gomega.Succeed())
			pods, err := ObserveDeploymentPods(ctx, k8sClient, &dep)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(countPodsByImageAndState(pods, "app:v1", PodStateRunningAndReady)).To(gomega.Equal(2))
			g.Expect(countPodsByImageAndState(pods, "app:v2", PodStateRunningAndReady)).To(gomega.Equal(1))
			g.Expect(countPodsByImageAndState(pods, "app:v3", PodStateNotReady)).To(gomega.Equal(1))

			wls, err := ListDeploymentWorkloads(ctx, k8sClient, &dep)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			active := activeWorkloadInfo(wls)
			g.Expect(active).NotTo(gomega.BeNil())
			g.Expect(podSetCountByCPU(g, active)).To(gomega.Equal(map[string]int32{
				"500m": 2,
				"600m": 1,
				"700m": 1,
			}))
		}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
		ExpectClusterQueueUsedQuota(ctx, k8sClient, env.cq.Name, kueue.ResourceFlavorReference(env.flavors[0].ActualName), corev1.ResourceCPU, "2300m")

		// Release v3 and verify full convergence to 4 x 700m.
		releaseV3()

		observed := SteadyOutcome(ctx, k8sClient, env.ns.Name, env.cq.Name, []string{"web"}, env.flavors, map[string]*AvailabilityTracker{"web": tracker})
		gomega.Expect(observed).To(gomega.Equal(webOutcome(
			depOut(4, 4, 0, 0, 4, f1Only(4), 3),
			res1(2800),
		)))
		expectAllPodsOnImageAndCPU(ctx, k8sClient, webKey, "app:v3", "700m", 4)

		var freshWeb appsv1.Deployment
		gomega.Expect(k8sClient.Get(ctx, webKey, &freshWeb)).To(gomega.Succeed())
		wls, err := ListDeploymentWorkloads(ctx, k8sClient, &freshWeb)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(pendingWorkloadInfos(wls)).To(gomega.BeEmpty())
		active := activeWorkloadInfo(wls)
		gomega.Expect(active).NotTo(gomega.BeNil())
		counts := podSetCountByCPU(gomega.Default, active)
		gomega.Expect(counts["700m"]).To(gomega.Equal(int32(4)))
		for cpu, count := range counts {
			if cpu != "700m" {
				gomega.Expect(count).To(gomega.Equal(int32(0)), "stale shape %s should be drained to 0", cpu)
			}
		}
		gomega.Expect(len(counts)).To(gomega.BeNumerically("<=", 2), "at most one drained shape should remain on the final slice")
	})

	ginkgo.It("RO04 [B] rollover superseding an unadmitted pending replacement slice (500m -> unfit 1000m -> 600m)", func() {
		env := setupScenario(ModeOptionB, defaultF1("2400m"), nil)
		web := env.newWeb().Obj()
		behavioral.MustCreate(ctx, k8sClient, web)
		webKey := client.ObjectKeyFromObject(web)

		ExpectRolloutComplete(ctx, k8sClient, webKey)
		tracker := env.startWebTracker()

		// v2 asks for 1000m: replacement slice {S1: 3, S2: 1} needs 2500m > 2400m CQ and stays unadmitted.
		setDeploymentImageAndCPU(ctx, k8sClient, webKey, "app:v2", "1")

		gomega.Eventually(func(g gomega.Gomega) {
			var dep appsv1.Deployment
			g.Expect(k8sClient.Get(ctx, webKey, &dep)).To(gomega.Succeed())
			pods, err := ObserveDeploymentPods(ctx, k8sClient, &dep)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(countPodsByImageAndState(pods, "app:v1", PodStateRunningAndReady)).To(gomega.Equal(3))
			g.Expect(countPodsByImageAndState(pods, "app:v2", PodStateGated)).To(gomega.Equal(1))

			wls, err := ListDeploymentWorkloads(ctx, k8sClient, &dep)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			active := activeWorkloadInfo(wls)
			g.Expect(active).NotTo(gomega.BeNil())
			g.Expect(podSetCountByCPU(g, active)).To(gomega.Equal(map[string]int32{"500m": 4}))

			pending := pendingWorkloadInfos(wls)
			g.Expect(pending).To(gomega.HaveLen(1))
			g.Expect(pending[0].ReplacedSlice).NotTo(gomega.BeEmpty())
			g.Expect(podSetCountByCPU(g, &pending[0])).To(gomega.Equal(map[string]int32{
				"500m": 3,
				"1":    1,
			}))
		}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())

		// Roll over to v3 (600m), which fits within 2400m.
		setDeploymentImageAndCPU(ctx, k8sClient, webKey, "app:v3", "600m")

		observed := SteadyOutcome(ctx, k8sClient, env.ns.Name, env.cq.Name, []string{"web"}, env.flavors, map[string]*AvailabilityTracker{"web": tracker})
		gomega.Expect(observed).To(gomega.Equal(webOutcome(
			depOut(4, 4, 0, 0, 4, f1Only(4), 3),
			res1(2400),
		)))
		expectAllPodsOnImageAndCPU(ctx, k8sClient, webKey, "app:v3", "600m", 4)

		var freshWeb appsv1.Deployment
		gomega.Expect(k8sClient.Get(ctx, webKey, &freshWeb)).To(gomega.Succeed())
		wls, err := ListDeploymentWorkloads(ctx, k8sClient, &freshWeb)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(pendingWorkloadInfos(wls)).To(gomega.BeEmpty())
		active := activeWorkloadInfo(wls)
		gomega.Expect(active).NotTo(gomega.BeNil())
		counts := podSetCountByCPU(gomega.Default, active)
		gomega.Expect(counts["600m"]).To(gomega.Equal(int32(4)))
		gomega.Expect(counts).NotTo(gomega.HaveKey("1"))
	})

	ginkgo.It("RO05 [B] mid-rollout multi-shape rollback (500m -> 600m -> 500m) with a competing pending Deployment", func() {
		env := setupScenario(ModeOptionB, defaultF1("2400m"), nil)
		web := env.newWeb().Obj()
		behavioral.MustCreate(ctx, k8sClient, web)
		webKey := client.ObjectKeyFromObject(web)

		ExpectRolloutComplete(ctx, k8sClient, webKey)
		tracker := env.startWebTracker()

		// Competitor requests 500m: blocked while web holds >= 2000m in 2400m CQ, but would steal
		// quota if web ever released a 500m slot during rollout or rollback.
		other := env.newCompeting("other", 1, "500m").Obj()
		behavioral.MustCreate(ctx, k8sClient, other)
		otherKey := client.ObjectKeyFromObject(other)
		ExpectDeploymentPodCounts(ctx, k8sClient, otherKey, 0, 1)
		waitPendingWorkloadsAndNextSecond(otherKey, 1)

		releaseV2 := fakeKubelet.HoldBack(holdBackAfterReady("app:v2", 1))
		ginkgo.DeferCleanup(releaseV2)

		setDeploymentImageAndCPU(ctx, k8sClient, webKey, "app:v2", "600m")

		// Wait until v2 is halfway through: 2 Ready v1 + 1 Ready v2 + 1 NotReady v2 (2200m reserved).
		gomega.Eventually(func(g gomega.Gomega) {
			var dep appsv1.Deployment
			g.Expect(k8sClient.Get(ctx, webKey, &dep)).To(gomega.Succeed())
			pods, err := ObserveDeploymentPods(ctx, k8sClient, &dep)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(countPodsByImageAndState(pods, "app:v1", PodStateRunningAndReady)).To(gomega.Equal(2))
			g.Expect(countPodsByImageAndState(pods, "app:v2", PodStateRunningAndReady)).To(gomega.Equal(1))
			g.Expect(countPodsByImageAndState(pods, "app:v2", PodStateNotReady)).To(gomega.Equal(1))
		}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
		ExpectClusterQueueUsedQuota(ctx, k8sClient, env.cq.Name, kueue.ResourceFlavorReference(env.flavors[0].ActualName), corev1.ResourceCPU, "2200m")

		// Roll back to v1 (500m).
		RollbackDeployment(ctx, k8sClient, webKey)

		observed := SteadyOutcome(ctx, k8sClient, env.ns.Name, env.cq.Name, []string{"web", "other"}, env.flavors, map[string]*AvailabilityTracker{"web": tracker})
		gomega.Expect(observed).To(gomega.Equal(webOtherOutcome(
			depOut(4, 4, 0, 0, 4, f1Only(4), 3),
			depOut(0, 0, 1, 0, 0, nil, MinAvailableAny),
			res1(2000),
		)))
		expectAllPodsOnImageAndCPU(ctx, k8sClient, webKey, "app:v1", "500m", 4)

		var freshWeb appsv1.Deployment
		gomega.Expect(k8sClient.Get(ctx, webKey, &freshWeb)).To(gomega.Succeed())
		wls, err := ListDeploymentWorkloads(ctx, k8sClient, &freshWeb)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(pendingWorkloadInfos(wls)).To(gomega.BeEmpty())
		active := activeWorkloadInfo(wls)
		gomega.Expect(active).NotTo(gomega.BeNil())
		counts := podSetCountByCPU(gomega.Default, active)
		gomega.Expect(counts["500m"]).To(gomega.Equal(int32(4)))
		gomega.Expect(counts["600m"]).To(gomega.Equal(int32(0)))
	})

	ginkgo.It("RO06 [B] multi-shape rollover with a slow-terminating v2 Pod preserves v2 quota until exit", func() {
		env := setupScenario(ModeOptionB, defaultF1("2400m"), nil)
		web := env.newWeb().Obj()
		behavioral.MustCreate(ctx, k8sClient, web)
		webKey := client.ObjectKeyFromObject(web)

		ExpectRolloutComplete(ctx, k8sClient, webKey)

		releaseV2 := fakeKubelet.HoldBack(HasImage("app:v2"))
		ginkgo.DeferCleanup(releaseV2)

		// Roll to v2 (600m): 3 Ready v1 + 1 ungated NotReady v2 (2100m reserved).
		setDeploymentImageAndCPU(ctx, k8sClient, webKey, "app:v2", "600m")

		var v2PodKey types.NamespacedName
		gomega.Eventually(func(g gomega.Gomega) {
			var dep appsv1.Deployment
			g.Expect(k8sClient.Get(ctx, webKey, &dep)).To(gomega.Succeed())
			pods, err := ObserveDeploymentPods(ctx, k8sClient, &dep)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(countPodsByImageAndState(pods, "app:v1", PodStateRunningAndReady)).To(gomega.Equal(3))
			g.Expect(countPodsByImageAndState(pods, "app:v2", PodStateNotReady)).To(gomega.Equal(1))
			for _, p := range pods.All {
				if p.Image == "app:v2" && p.State == PodStateNotReady {
					v2PodKey = types.NamespacedName{Namespace: env.ns.Name, Name: p.Name}
				}
			}
			g.Expect(v2PodKey.Name).NotTo(gomega.BeEmpty())
		}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
		ExpectClusterQueueUsedQuota(ctx, k8sClient, env.cq.Name, kueue.ResourceFlavorReference(env.flavors[0].ActualName), corev1.ResourceCPU, "2100m")

		// Hold the ungated v2 Pod in Terminating state once RS2 scales down to 0.
		addFinalizerToPod(ctx, k8sClient, v2PodKey, testTerminationFinalizer)
		ginkgo.DeferCleanup(func() {
			removeFinalizerFromPod(ctx, k8sClient, v2PodKey, testTerminationFinalizer)
		})

		// Roll over to v3 (550m). Because the terminating v2 Pod still consumes 600m,
		// the replacement slice needs {S1: 3, S2: 1, S3: 1} = 2650m > 2400m CQ, so v3
		// must stay gated and v2's 600m quota must stay reserved until v2 actually exits.
		setDeploymentImageAndCPU(ctx, k8sClient, webKey, "app:v3", "550m")

		gomega.Eventually(func(g gomega.Gomega) {
			var dep appsv1.Deployment
			g.Expect(k8sClient.Get(ctx, webKey, &dep)).To(gomega.Succeed())
			pods, err := ObserveDeploymentPods(ctx, k8sClient, &dep)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(countPodsByImageAndState(pods, "app:v2", PodStateTerminating)).To(gomega.Equal(1))
			g.Expect(countPodsByImageAndState(pods, "app:v3", PodStateGated)).To(gomega.Equal(1))

			wls, err := ListDeploymentWorkloads(ctx, k8sClient, &dep)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			active := activeWorkloadInfo(wls)
			g.Expect(active).NotTo(gomega.BeNil())
			g.Expect(podSetCountByCPU(g, active)).To(gomega.Equal(map[string]int32{
				"500m": 3,
				"600m": 1,
			}))
			pending := pendingWorkloadInfos(wls)
			g.Expect(pending).To(gomega.HaveLen(1))
			g.Expect(podSetCountByCPU(g, &pending[0])).To(gomega.Equal(map[string]int32{
				"500m": 3,
				"600m": 1,
				"550m": 1,
			}))
		}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())

		// Verify consistently that v2's quota is not released early and v3 stays gated.
		f1Ref := kueue.ResourceFlavorReference(env.flavors[0].ActualName)
		wantReservedWhileTerminating := resource.MustParse("2100m")
		gomega.Consistently(func(g gomega.Gomega) {
			var dep appsv1.Deployment
			g.Expect(k8sClient.Get(ctx, webKey, &dep)).To(gomega.Succeed())
			pods, err := ObserveDeploymentPods(ctx, k8sClient, &dep)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(countPodsByImageAndState(pods, "app:v2", PodStateTerminating)).To(gomega.Equal(1))
			g.Expect(countPodsByImageAndState(pods, "app:v3", PodStateGated)).To(gomega.Equal(1))

			q, err := ObserveClusterQueueQuota(ctx, k8sClient, env.cq.Name)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			reserved := q.ReservedQty(f1Ref, corev1.ResourceCPU)
			g.Expect(reserved.Cmp(wantReservedWhileTerminating)).To(gomega.Equal(0), "reserved=%s want=%s", reserved.String(), wantReservedWhileTerminating.String())
		}, behavioral.ConsistentDuration, behavioral.Interval).Should(gomega.Succeed())

		// Let the terminating v2 Pod finish exiting: v3 should admit and complete to 4 x 550m = 2200m.
		removeFinalizerFromPod(ctx, k8sClient, v2PodKey, testTerminationFinalizer)

		observed := SteadyOutcome(ctx, k8sClient, env.ns.Name, env.cq.Name, []string{"web"}, env.flavors, nil)
		gomega.Expect(observed).To(gomega.Equal(webOutcome(
			depOut(4, 4, 0, 0, 4, f1Only(4), MinAvailableAny),
			res1(2200),
		)))
		expectAllPodsOnImageAndCPU(ctx, k8sClient, webKey, "app:v3", "550m", 4)

		var freshWeb appsv1.Deployment
		gomega.Expect(k8sClient.Get(ctx, webKey, &freshWeb)).To(gomega.Succeed())
		wls, err := ListDeploymentWorkloads(ctx, k8sClient, &freshWeb)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(pendingWorkloadInfos(wls)).To(gomega.BeEmpty())
		active := activeWorkloadInfo(wls)
		gomega.Expect(active).NotTo(gomega.BeNil())
		counts := podSetCountByCPU(gomega.Default, active)
		gomega.Expect(counts["550m"]).To(gomega.Equal(int32(4)))
		gomega.Expect(counts).NotTo(gomega.HaveKey("600m"), "v2 shape should have been dropped after draining to 0")
	})

	ginkgo.It("RO07 [B] chained multi-shape rollovers (S1 -> S2 -> S3 -> S4) drop drained shapes cleanly", func() {
		env := setupScenario(ModeOptionB, defaultF1("3"), nil)
		web := env.newWeb().CPU("400m").Obj()
		behavioral.MustCreate(ctx, k8sClient, web)
		webKey := client.ObjectKeyFromObject(web)

		ExpectRolloutComplete(ctx, k8sClient, webKey)
		tracker := env.startWebTracker()

		waitNextSecondAfterLatestRS := func() {
			ginkgo.GinkgoHelper()
			var dep appsv1.Deployment
			gomega.Expect(k8sClient.Get(ctx, webKey, &dep)).To(gomega.Succeed())
			rss, err := ListDeploymentReplicaSets(ctx, k8sClient, &dep)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(rss).NotTo(gomega.BeEmpty())
			behavioral.WaitForNextSecondAfterCreation(&rss[len(rss)-1].ReplicaSet)
		}

		// Ensure RS1, RS2, and RS3 have strictly increasing 1-second CreationTimestamps
		// so Kubernetes DeploymentController's ReplicaSetsByCreationTimestamp drains
		// S1 -> S2 -> S3 deterministically instead of breaking same-second ties by name.
		waitNextSecondAfterLatestRS()

		// S1 (400m) -> S2 (500m), hold after 1 Ready v2 Pod.
		releaseV2 := fakeKubelet.HoldBack(holdBackAfterReady("app:v2", 1))
		ginkgo.DeferCleanup(releaseV2)
		setDeploymentImageAndCPU(ctx, k8sClient, webKey, "app:v2", "500m")

		gomega.Eventually(func(g gomega.Gomega) {
			var dep appsv1.Deployment
			g.Expect(k8sClient.Get(ctx, webKey, &dep)).To(gomega.Succeed())
			pods, err := ObserveDeploymentPods(ctx, k8sClient, &dep)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(countPodsByImageAndState(pods, "app:v2", PodStateRunningAndReady)).To(gomega.Equal(1))
			g.Expect(countPodsByImageAndState(pods, "app:v2", PodStateNotReady)).To(gomega.Equal(1))
		}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())

		waitNextSecondAfterLatestRS()

		// S2 (500m) -> S3 (600m), hold after 1 Ready v3 Pod.
		releaseV3 := fakeKubelet.HoldBack(holdBackAfterReady("app:v3", 1))
		ginkgo.DeferCleanup(releaseV3)
		setDeploymentImageAndCPU(ctx, k8sClient, webKey, "app:v3", "600m")

		gomega.Eventually(func(g gomega.Gomega) {
			var dep appsv1.Deployment
			g.Expect(k8sClient.Get(ctx, webKey, &dep)).To(gomega.Succeed())
			pods, err := ObserveDeploymentPods(ctx, k8sClient, &dep)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(countPodsByImageAndState(pods, "app:v3", PodStateRunningAndReady)).To(gomega.Equal(1))
			g.Expect(countPodsByImageAndState(pods, "app:v3", PodStateNotReady)).To(gomega.Equal(1))
		}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())

		// S3 (600m) -> S4 (700m), healthy: completes all 4 replicas on S4.
		setDeploymentImageAndCPU(ctx, k8sClient, webKey, "app:v4", "700m")

		observed := SteadyOutcome(ctx, k8sClient, env.ns.Name, env.cq.Name, []string{"web"}, env.flavors, map[string]*AvailabilityTracker{"web": tracker})
		gomega.Expect(observed).To(gomega.Equal(webOutcome(
			depOut(4, 4, 0, 0, 4, f1Only(4), 3),
			res1(2800),
		)))
		expectAllPodsOnImageAndCPU(ctx, k8sClient, webKey, "app:v4", "700m", 4)

		var freshWeb appsv1.Deployment
		gomega.Expect(k8sClient.Get(ctx, webKey, &freshWeb)).To(gomega.Succeed())
		wls, err := ListDeploymentWorkloads(ctx, k8sClient, &freshWeb)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(pendingWorkloadInfos(wls)).To(gomega.BeEmpty())
		active := activeWorkloadInfo(wls)
		gomega.Expect(active).NotTo(gomega.BeNil())
		counts := podSetCountByCPU(gomega.Default, active)
		gomega.Expect(counts["700m"]).To(gomega.Equal(int32(4)))
		gomega.Expect(counts).NotTo(gomega.HaveKey("400m"), "earliest drained shape S1 must not accumulate")
		gomega.Expect(counts).NotTo(gomega.HaveKey("500m"), "earlier drained shape S2 must not accumulate")
		gomega.Expect(len(counts)).To(gomega.BeNumerically("<=", 2), fmt.Sprintf("unexpected PodSets on final Workload: %v", counts))
		for cpu, count := range counts {
			if cpu != "700m" {
				gomega.Expect(count).To(gomega.Equal(int32(0)))
			}
		}
	})

	ginkgo.It("RO08 [B] rollback superseding an unadmitted pending replacement slice withdraws the pending slice", func() {
		env := setupScenario(ModeOptionB, defaultF1("2400m"), nil)
		web := env.newWeb().Obj()
		behavioral.MustCreate(ctx, k8sClient, web)
		webKey := client.ObjectKeyFromObject(web)

		ExpectRolloutComplete(ctx, k8sClient, webKey)
		tracker := env.startWebTracker()

		var initialWLName string
		var dep appsv1.Deployment
		gomega.Expect(k8sClient.Get(ctx, webKey, &dep)).To(gomega.Succeed())
		wls, err := ListDeploymentWorkloads(ctx, k8sClient, &dep)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		active := activeWorkloadInfo(wls)
		gomega.Expect(active).NotTo(gomega.BeNil())
		initialWLName = active.Name

		// v2 (1000m) creates an unadmitted pending replacement slice.
		setDeploymentImageAndCPU(ctx, k8sClient, webKey, "app:v2", "1")
		gomega.Eventually(func(g gomega.Gomega) {
			var cur appsv1.Deployment
			g.Expect(k8sClient.Get(ctx, webKey, &cur)).To(gomega.Succeed())
			curWLs, err := ListDeploymentWorkloads(ctx, k8sClient, &cur)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(pendingWorkloadInfos(curWLs)).To(gomega.HaveLen(1))
		}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())

		// Roll back to v1: pending replacement slice must be withdrawn while initial slice stays active.
		RollbackDeployment(ctx, k8sClient, webKey)

		observed := SteadyOutcome(ctx, k8sClient, env.ns.Name, env.cq.Name, []string{"web"}, env.flavors, map[string]*AvailabilityTracker{"web": tracker})
		gomega.Expect(observed).To(gomega.Equal(webOutcome(
			depOut(4, 4, 0, 0, 4, f1Only(4), 3),
			res1(2000),
		)))
		expectAllPodsOnImageAndCPU(ctx, k8sClient, webKey, "app:v1", "500m", 4)

		var freshWeb appsv1.Deployment
		gomega.Expect(k8sClient.Get(ctx, webKey, &freshWeb)).To(gomega.Succeed())
		finalWLs, err := ListDeploymentWorkloads(ctx, k8sClient, &freshWeb)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(finalWLs).To(gomega.HaveLen(1))
		gomega.Expect(finalWLs[0].Name).To(gomega.Equal(initialWLName))
		gomega.Expect(finalWLs[0].Admitted).To(gomega.BeTrue())
		gomega.Expect(finalWLs[0].Finished).To(gomega.BeFalse())
	})

	ginkgo.It("RO09 [B] multi-shape rollover combined with scale-down and smaller CPU shape (500m -> 600m -> 400m @ 3 replicas)", func() {
		env := setupScenario(ModeOptionB, defaultF1("2400m"), nil)
		web := env.newWeb().Obj()
		behavioral.MustCreate(ctx, k8sClient, web)
		webKey := client.ObjectKeyFromObject(web)

		ExpectRolloutComplete(ctx, k8sClient, webKey)

		releaseV2 := fakeKubelet.HoldBack(holdBackAfterReady("app:v2", 1))
		ginkgo.DeferCleanup(releaseV2)

		setDeploymentImageAndCPU(ctx, k8sClient, webKey, "app:v2", "600m")
		gomega.Eventually(func(g gomega.Gomega) {
			var dep appsv1.Deployment
			g.Expect(k8sClient.Get(ctx, webKey, &dep)).To(gomega.Succeed())
			pods, err := ObserveDeploymentPods(ctx, k8sClient, &dep)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(countPodsByImageAndState(pods, "app:v1", PodStateRunningAndReady)).To(gomega.Equal(2))
			g.Expect(countPodsByImageAndState(pods, "app:v2", PodStateRunningAndReady)).To(gomega.Equal(1))
			g.Expect(countPodsByImageAndState(pods, "app:v2", PodStateNotReady)).To(gomega.Equal(1))
		}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())

		// Simultaneously roll over to a smaller CPU shape (400m) and scale down from 4 to 3 replicas.
		setDeploymentImageCPUAndReplicas(ctx, k8sClient, webKey, "app:v3", "400m", 3)

		observed := SteadyOutcome(ctx, k8sClient, env.ns.Name, env.cq.Name, []string{"web"}, env.flavors, nil)
		gomega.Expect(observed).To(gomega.Equal(webOutcome(
			depOut(3, 3, 0, 0, 3, f1Only(3), MinAvailableAny),
			res1(1200),
		)))
		expectAllPodsOnImageAndCPU(ctx, k8sClient, webKey, "app:v3", "400m", 3)

		var freshWeb appsv1.Deployment
		gomega.Expect(k8sClient.Get(ctx, webKey, &freshWeb)).To(gomega.Succeed())
		wls, err := ListDeploymentWorkloads(ctx, k8sClient, &freshWeb)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(pendingWorkloadInfos(wls)).To(gomega.BeEmpty())
		active := activeWorkloadInfo(wls)
		gomega.Expect(active).NotTo(gomega.BeNil())
		counts := podSetCountByCPU(gomega.Default, active)
		gomega.Expect(counts["400m"]).To(gomega.Equal(int32(3)))
		// Verify no non-v3 PodSet remains with non-zero count.
		nonZero := make([]string, 0, len(counts))
		for cpu, c := range counts {
			if c > 0 {
				nonZero = append(nonZero, cpu)
			}
		}
		gomega.Expect(slices.Equal(nonZero, []string{"400m"})).To(gomega.BeTrue())
	})

	ginkgo.It("RO10 [B] rollover mutates pending replacement slice PodSet keys in place through webhook and scheduler", func() {
		env := setupScenario(ModeOptionB, defaultF1("3600m"), nil)
		web := env.newWeb().RollingUpdate(1, 0).Obj()
		behavioral.MustCreate(ctx, k8sClient, web)
		webKey := client.ObjectKeyFromObject(web)

		ExpectRolloutComplete(ctx, k8sClient, webKey)

		// v2 requests 2 CPU per Pod: {S1: 4, S2: 1} needs 4000m > 3600m CQ and stays pending.
		setDeploymentImageAndCPU(ctx, k8sClient, webKey, "app:v2", "2")

		var pendingWLName string
		gomega.Eventually(func(g gomega.Gomega) {
			var dep appsv1.Deployment
			g.Expect(k8sClient.Get(ctx, webKey, &dep)).To(gomega.Succeed())
			wls, err := ListDeploymentWorkloads(ctx, k8sClient, &dep)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			pending := pendingWorkloadInfos(wls)
			g.Expect(pending).To(gomega.HaveLen(1))
			g.Expect(podSetCountByCPU(g, &pending[0])).To(gomega.Equal(map[string]int32{
				"500m": 4,
				"2":    1,
			}))
			pendingWLName = pending[0].Name
		}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())

		// Roll over to v3 (600m) while raising maxSurge 1 -> 2 (keeping replicas=4 so Kubernetes
		// DeploymentController enters rolloutRolling directly instead of isScalingEvent/sync):
		// reconcileNewReplicaSet scales RS3 up (0 -> 1) before reconcileOldReplicaSets scales RS2
		// down (1 -> 0), so rsCounts never transiently drops back to {S1: 4} and the existing
		// pending replacement slice mutates its PodSet keys in place (S2 -> S3) without withdrawal.
		qty600 := resource.MustParse("600m")
		UpdateDeployment(ctx, k8sClient, webKey, func(d *appsv1.Deployment) {
			d.Spec.Strategy.RollingUpdate.MaxSurge = new(intstr.FromInt32(2))
			c0 := &d.Spec.Template.Spec.Containers[0]
			c0.Image = "app:v3"
			c0.Resources.Requests[corev1.ResourceCPU] = qty600
		})

		observed := SteadyOutcome(ctx, k8sClient, env.ns.Name, env.cq.Name, []string{"web"}, env.flavors, nil)
		gomega.Expect(observed).To(gomega.Equal(webOutcome(
			depOut(4, 4, 0, 0, 4, f1Only(4), MinAvailableAny),
			res1(2400),
		)))
		expectAllPodsOnImageAndCPU(ctx, k8sClient, webKey, "app:v3", "600m", 4)

		// Verify the original pending slice was mutated in place to S3 and admitted (not stuck or rejected).
		var freshWeb appsv1.Deployment
		gomega.Expect(k8sClient.Get(ctx, webKey, &freshWeb)).To(gomega.Succeed())
		wls, err := ListDeploymentWorkloads(ctx, k8sClient, &freshWeb)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(pendingWorkloadInfos(wls)).To(gomega.BeEmpty())
		mutatedIdx := slices.IndexFunc(wls, func(w WorkloadInfo) bool { return w.Name == pendingWLName })
		gomega.Expect(mutatedIdx).To(gomega.BeNumerically(">=", 0), "expected pending Workload %s to remain in slice history", pendingWLName)
		mutatedWL := wls[mutatedIdx]
		gomega.Expect(mutatedWL.Workload.Status.Admission).NotTo(gomega.BeNil(), "mutated pending Workload %s should have been admitted", pendingWLName)
		mutatedCounts := podSetCountByCPU(gomega.Default, &mutatedWL)
		gomega.Expect(mutatedCounts).To(gomega.HaveKey("600m"))
		gomega.Expect(mutatedCounts).NotTo(gomega.HaveKey("2"))
	})

	ginkgo.It("RO11 [B] pending Deployment follows CPU request change in place and is admitted when it fits", func() {
		env := setupScenario(ModeOptionB, defaultF1("500m"), nil)
		web := env.newWeb().Replicas(1).CPU("1").Obj()
		behavioral.MustCreate(ctx, k8sClient, web)
		webKey := client.ObjectKeyFromObject(web)

		var pendingWLName string
		gomega.Eventually(func(g gomega.Gomega) {
			var dep appsv1.Deployment
			g.Expect(k8sClient.Get(ctx, webKey, &dep)).To(gomega.Succeed())
			wls, err := ListDeploymentWorkloads(ctx, k8sClient, &dep)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(wls).To(gomega.HaveLen(1))
			g.Expect(wls[0].Pending).To(gomega.BeTrue())
			g.Expect(wls[0].Workload.Spec.PodSets).To(gomega.HaveLen(1))
			g.Expect(wls[0].Workload.Spec.PodSets[0].Name).To(gomega.Equal(kueue.DefaultPodSetName))
			g.Expect(podSetCountByCPU(g, &wls[0])).To(gomega.Equal(map[string]int32{"1": 1}))
			pendingWLName = wls[0].Name
		}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())

		// Lower CPU request so 1 x 500m fits the ClusterQueue; the pending Workload
		// updates its PodSet template in place (same name "main" and count 1) and
		// gets admitted.
		setDeploymentImageAndCPU(ctx, k8sClient, webKey, "app:v2", "500m")

		observed := SteadyOutcome(ctx, k8sClient, env.ns.Name, env.cq.Name, []string{"web"}, env.flavors, nil)
		gomega.Expect(observed).To(gomega.Equal(webOutcome(
			depOut(1, 1, 0, 0, 1, f1Only(1), MinAvailableAny),
			res1(500),
		)))
		expectAllPodsOnImageAndCPU(ctx, k8sClient, webKey, "app:v2", "500m", 1)

		var freshWeb appsv1.Deployment
		gomega.Expect(k8sClient.Get(ctx, webKey, &freshWeb)).To(gomega.Succeed())
		wls, err := ListDeploymentWorkloads(ctx, k8sClient, &freshWeb)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(wls).To(gomega.HaveLen(1))
		gomega.Expect(wls[0].Name).To(gomega.Equal(pendingWLName))
		gomega.Expect(wls[0].Admitted).To(gomega.BeTrue())
		gomega.Expect(podSetCountByCPU(gomega.Default, &wls[0])).To(gomega.Equal(map[string]int32{"500m": 1}))
	})
})
