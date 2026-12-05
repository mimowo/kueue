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

package multikueue

import (
	"context"
	"encoding/json"
	"maps"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/admissionchecks/multikueue"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	workloaddeployment "sigs.k8s.io/kueue/pkg/controller/jobs/deployment"
	deploymentconstants "sigs.k8s.io/kueue/pkg/controller/jobs/deployment/constants"
	"sigs.k8s.io/kueue/pkg/features"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	utiltestingdeployment "sigs.k8s.io/kueue/pkg/util/testingjobs/deployment"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var _ = ginkgo.Describe("MultiKueue Elastic Deployment", ginkgo.Label("area:multikueue", "feature:multikueue"), ginkgo.Ordered, ginkgo.ContinueOnFailure, func() {
	var f *multiKueueFixture

	depGVK := appsv1.SchemeGroupVersion.WithKind("Deployment")

	ginkgo.BeforeAll(func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ElasticDeployments, true)
		managerTestCluster.fwk.StartManagerForSpec(managerTestCluster.ctx, managerTestCluster.cfg, func(ctx context.Context, mgr manager.Manager) {
			enabledIntegrations := defaultEnabledIntegrations.Union(sets.New(workloaddeployment.FrameworkName))
			// A long worker lost timeout ensures MK03 (same-shape image rollout)
			// is driven by the local Deployment watch rather than periodic requeue.
			managerAndMultiKueueSetup(ctx, mgr, 2*time.Second, enabledIntegrations, config.MultiKueueDispatcherModeAllAtOnce,
				multikueue.WithWorkerLostTimeout(time.Minute))
		})
	})

	ginkgo.BeforeEach(func() {
		f = setupMultiKueueFixture()
	})

	ginkgo.AfterEach(func() {
		f.teardown()
	})

	makeElasticDeployment := func(name, image, cpu string, replicas int32) *appsv1.Deployment {
		return utiltestingdeployment.MakeDeployment(name, f.managerNs.Name).
			Queue(f.managerLq.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Image(image, nil).
			Request(corev1.ResourceCPU, cpu).
			Replicas(replicas).
			Obj()
	}

	podSpecForCPU := func(cpu string) *corev1.PodSpec {
		return &corev1.PodSpec{
			Containers: []corev1.Container{{
				Name: "c",
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse(cpu),
					},
				},
			}},
		}
	}

	// podSetCountByCPU maps each PodSet in wl to its canonical CPU request
	// (verified via SameSchedulingShape) and verifies PodSet names are main or
	// shape-<number>.
	podSetCountByCPU := func(g gomega.Gomega, wl *kueue.Workload) map[string]int32 {
		ginkgo.GinkgoHelper()
		out := make(map[string]int32, len(wl.Spec.PodSets))
		for i := range wl.Spec.PodSets {
			ps := &wl.Spec.PodSets[i]
			g.Expect(string(ps.Name)).To(gomega.Or(
				gomega.Equal(string(kueue.DefaultPodSetName)),
				gomega.MatchRegexp(`^shape-[0-9]+$`),
			), "unexpected PodSet name %q", ps.Name)
			g.Expect(ps.Template.Spec.Containers).NotTo(gomega.BeEmpty(), "podset %s has no containers", ps.Name)
			cpuKey := ps.Template.Spec.Containers[0].Resources.Requests.Cpu().String()
			g.Expect(deploymentconstants.SameSchedulingShape(&ps.Template.Spec, podSpecForCPU(cpuKey))).To(gomega.BeTrue(),
				"podset %s template should match single-container %s CPU shape", ps.Name, cpuKey)
			g.Expect(out).NotTo(gomega.HaveKey(cpuKey), "duplicate PodSet for CPU shape %s", cpuKey)
			out[cpuKey] = ps.Count
		}
		return out
	}

	makeAdmissionForWorkload := func(cqName string, flavor kueue.ResourceFlavorReference, wl *kueue.Workload) *kueue.Admission {
		assignments := make([]kueue.PodSetAssignment, 0, len(wl.Spec.PodSets))
		for _, ps := range wl.Spec.PodSets {
			assignments = append(assignments,
				utiltestingapi.MakePodSetAssignment(ps.Name).
					Flavor(corev1.ResourceCPU, flavor).
					Count(ps.Count).
					Obj(),
			)
		}
		return utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cqName)).PodSets(assignments...).Obj()
	}

	waitForManagerWorkload := func(wantCounts map[string]int32, wantSliceName string, exclude sets.Set[string]) *kueue.Workload {
		ginkgo.GinkgoHelper()
		var matched *kueue.Workload
		gomega.Eventually(func(g gomega.Gomega) {
			list := &kueue.WorkloadList{}
			g.Expect(managerTestCluster.client.List(managerTestCluster.ctx, list, client.InNamespace(f.managerNs.Name))).To(gomega.Succeed())
			var found *kueue.Workload
			for i := range list.Items {
				wl := &list.Items[i]
				if exclude.Has(wl.Name) || workload.IsFinished(wl) {
					continue
				}
				counts := podSetCountByCPU(g, wl)
				if maps.Equal(counts, wantCounts) {
					g.Expect(found).To(gomega.BeNil(), "expected unique matching workload")
					found = wl.DeepCopy()
				}
			}
			g.Expect(found).NotTo(gomega.BeNil(), "waiting for manager workload with CPU counts %v", wantCounts)
			g.Expect(found.Annotations[kueue.WorkloadSliceNameAnnotation]).To(gomega.Equal(wantSliceName))
			matched = found
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		return matched
	}

	admitInitialOnWorker1 := func(dep *appsv1.Deployment, worker1Flavor kueue.ResourceFlavorReference) (types.NamespacedName, *kueue.Workload, string) {
		ginkgo.GinkgoHelper()
		behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, dep)
		gomega.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, client.ObjectKeyFromObject(dep), dep)).To(gomega.Succeed())

		cpuKey := dep.Spec.Template.Spec.Containers[0].Resources.Requests.Cpu().String()
		sliceName := jobframework.GetWorkloadNameForOwnerWithGVK(dep.Name, dep.UID, depGVK)
		wl := waitForManagerWorkload(map[string]int32{cpuKey: *dep.Spec.Replicas}, sliceName, nil)
		gomega.Expect(wl.Spec.PodSets).To(gomega.HaveLen(1))
		gomega.Expect(wl.Spec.PodSets[0].Name).To(gomega.Equal(kueue.DefaultPodSetName))
		wlKey := client.ObjectKeyFromObject(wl)

		integration.SetQuotaReservation(managerTestCluster.ctx, managerTestCluster.client, wlKey,
			makeAdmissionForWorkload(f.managerCq.Name, multikueueTestFlavor, wl))

		gomega.Eventually(func(g gomega.Gomega) {
			w1 := &kueue.Workload{}
			g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, wlKey, w1)).To(gomega.Succeed())
			behavioral.ExpectRemoteWorkloadSpec(g, w1, wl)
			g.Expect(w1.Annotations[kueue.WorkloadSliceNameAnnotation]).To(gomega.Equal(sliceName))

			w2 := &kueue.Workload{}
			g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, wlKey, w2)).To(gomega.Succeed())
			behavioral.ExpectRemoteWorkloadSpec(g, w2, wl)
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		integration.SetQuotaReservation(worker1TestCluster.ctx, worker1TestCluster.client, wlKey,
			makeAdmissionForWorkload(f.worker1Cq.Name, worker1Flavor, wl))

		behavioral.ExpectAdmissionCheckStateWithMessage(
			managerTestCluster.ctx, managerTestCluster.client, wlKey,
			f.multiKueueAC.Name,
			kueue.CheckStateReady,
			`The workload was admitted on "worker1"`,
		)

		gomega.Eventually(func(g gomega.Gomega) {
			remoteDep := &appsv1.Deployment{}
			g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, client.ObjectKeyFromObject(dep), remoteDep)).To(gomega.Succeed())
			g.Expect(remoteDep.Spec.Replicas).To(gomega.Equal(dep.Spec.Replicas))
			g.Expect(jobframework.PrebuiltWorkloadNameFor(remoteDep)).To(gomega.Equal(wlKey.Name))
			g.Expect(remoteDep.Labels[kueue.MultiKueueOriginLabel]).NotTo(gomega.BeEmpty())
			g.Expect(remoteDep.Annotations[kueue.MultiKueueOriginUIDAnnotation]).To(gomega.Equal(string(dep.UID)))
			g.Expect(deploymentconstants.OwnerUID(remoteDep)).To(gomega.Equal(dep.UID))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, wlKey, &kueue.Workload{})).To(utiltesting.BeNotFoundError())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		return wlKey, wl, sliceName
	}

	promoteReplacementOnManager := func(oldKey, newKey types.NamespacedName, newWl *kueue.Workload) {
		ginkgo.GinkgoHelper()
		oldWl := &kueue.Workload{}
		gomega.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, oldKey, oldWl)).To(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			fresh := &kueue.Workload{}
			g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, newKey, fresh)).To(gomega.Succeed())
			fresh.Status.ClusterName = oldWl.Status.ClusterName
			g.Expect(managerTestCluster.client.Status().Update(managerTestCluster.ctx, fresh)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		// Match the real scheduler (pkg/scheduler/scheduler.go): reserve quota on
		// the replacement slice first, then finish the replaced slice.
		integration.SetQuotaReservation(managerTestCluster.ctx, managerTestCluster.client, newKey,
			makeAdmissionForWorkload(f.managerCq.Name, multikueueTestFlavor, newWl))

		gomega.Eventually(func(g gomega.Gomega) {
			freshOld := &kueue.Workload{}
			g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, oldKey, freshOld)).To(gomega.Succeed())
			if workload.IsFinished(freshOld) {
				return
			}
			g.Expect(workload.Finish(managerTestCluster.ctx, managerTestCluster.client, freshOld, kueue.WorkloadSliceReplaced, "Replaced to accommodate a new slice", behavioral.RealClock)).
				To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	}

	admitReplacementOnWorker1 := func(oldKey, newKey types.NamespacedName, newWl *kueue.Workload, worker1Flavor kueue.ResourceFlavorReference) {
		ginkgo.GinkgoHelper()
		integration.SetQuotaReservation(worker1TestCluster.ctx, worker1TestCluster.client, newKey,
			makeAdmissionForWorkload(f.worker1Cq.Name, worker1Flavor, newWl))
		gomega.Eventually(func(g gomega.Gomega) {
			freshOld := &kueue.Workload{}
			g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, oldKey, freshOld)).To(gomega.Succeed())
			if workload.IsFinished(freshOld) {
				return
			}
			g.Expect(workload.Finish(worker1TestCluster.ctx, worker1TestCluster.client, freshOld, kueue.WorkloadSliceReplaced, "Replaced to accommodate a new slice", behavioral.RealClock)).
				To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	}

	expectWorker2Empty := func(g gomega.Gomega) {
		ginkgo.GinkgoHelper()
		wls := &kueue.WorkloadList{}
		g.Expect(worker2TestCluster.client.List(worker2TestCluster.ctx, wls, client.InNamespace(f.managerNs.Name))).To(gomega.Succeed())
		g.Expect(wls.Items).To(gomega.BeEmpty())
		deps := &appsv1.DeploymentList{}
		g.Expect(worker2TestCluster.client.List(worker2TestCluster.ctx, deps, client.InNamespace(f.managerNs.Name))).To(gomega.Succeed())
		g.Expect(deps.Items).To(gomega.BeEmpty())
	}

	ginkgo.It("MK01: should dispatch an elastic Deployment to worker1, pause manager copy, unpause worker copy, and clean up worker2", func() {
		dep := makeElasticDeployment("web", "app:v1", "500m", 2)
		wlKey, _, sliceName := admitInitialOnWorker1(dep, multikueueTestFlavor)

		ginkgo.By("verifying manager copy is paused while worker1 copy is unpaused with manager-consistent slice identity", func() {
			mgrDep := &appsv1.Deployment{}
			gomega.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, client.ObjectKeyFromObject(dep), mgrDep)).To(gomega.Succeed())
			gomega.Expect(mgrDep.Spec.Paused).To(gomega.BeTrue())

			remoteDep := &appsv1.Deployment{}
			gomega.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, client.ObjectKeyFromObject(dep), remoteDep)).To(gomega.Succeed())
			gomega.Expect(remoteDep.Spec.Paused).To(gomega.BeFalse())
			gomega.Expect(remoteDep.UID).NotTo(gomega.Equal(dep.UID))
			gomega.Expect(remoteDep.Annotations[kueue.MultiKueueOriginUIDAnnotation]).To(gomega.Equal(string(dep.UID)))
			gomega.Expect(remoteDep.Spec.Template.Annotations[deploymentconstants.NativeElasticPodAnnotation]).To(gomega.Equal("true"))
			gomega.Expect(jobframework.GetWorkloadNameForOwnerWithGVK(remoteDep.Name, deploymentconstants.OwnerUID(remoteDep), depGVK)).To(gomega.Equal(sliceName))

			remoteWl := &kueue.Workload{}
			gomega.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, wlKey, remoteWl)).To(gomega.Succeed())
			gomega.Expect(remoteWl.Annotations[kueue.WorkloadSliceNameAnnotation]).To(gomega.Equal(sliceName))
			behavioral.ExpectWorkloadsToBeAdmitted(worker1TestCluster.ctx, worker1TestCluster.client, remoteWl)
		})

		ginkgo.By("verifying worker2 has neither Workloads nor Deployments", func() {
			expectWorker2Empty(gomega.Default)
		})
	})

	ginkgo.It("MK02: should keep scale-up and scale-down pinned to worker1", func() {
		dep := makeElasticDeployment("web", "app:v1", "500m", 2)
		w1Key, _, sliceName := admitInitialOnWorker1(dep, multikueueTestFlavor)

		ginkgo.By("scaling the manager Deployment up from 2 to 4", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				fresh := &appsv1.Deployment{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, client.ObjectKeyFromObject(dep), fresh)).To(gomega.Succeed())
				fresh.Spec.Replicas = new(int32(4))
				g.Expect(managerTestCluster.client.Update(managerTestCluster.ctx, fresh)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		w2 := waitForManagerWorkload(map[string]int32{"500m": 4}, sliceName, sets.New(w1Key.Name))
		w2Key := client.ObjectKeyFromObject(w2)
		gomega.Expect(workloadslicing.ReplacementForKey(w2)).To(gomega.Equal(new(workload.NewReference(w1Key.Namespace, w1Key.Name))))

		ginkgo.By("promoting replacement slice on manager pinned to worker1", func() {
			promoteReplacementOnManager(w1Key, w2Key, w2)
		})

		ginkgo.By("verifying replacement slice is dispatched only to worker1 and remote Deployment stays at 2 while pending", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				remoteW2 := &kueue.Workload{}
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, w2Key, remoteW2)).To(gomega.Succeed())
				behavioral.ExpectRemoteWorkloadSpec(g, remoteW2, w2)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			gomega.Consistently(func(g gomega.Gomega) {
				expectWorker2Empty(g)
				remoteW1 := &kueue.Workload{}
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, w1Key, remoteW1)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(remoteW1)).To(gomega.BeTrue())
				remoteDep := &appsv1.Deployment{}
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, client.ObjectKeyFromObject(dep), remoteDep)).To(gomega.Succeed())
				g.Expect(remoteDep.Spec.Replicas).To(gomega.Equal(new(int32(2))))
				g.Expect(jobframework.PrebuiltWorkloadNameFor(remoteDep)).To(gomega.Equal(w1Key.Name))
			}, behavioral.ShortConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.By("admitting replacement slice on worker1 and verifying remote Deployment updates to 4", func() {
			admitReplacementOnWorker1(w1Key, w2Key, w2, multikueueTestFlavor)
			behavioral.ExpectAdmissionCheckStateWithMessage(
				managerTestCluster.ctx, managerTestCluster.client, w2Key,
				f.multiKueueAC.Name,
				kueue.CheckStateReady,
				`The workload was admitted on "worker1"`,
			)
			gomega.Eventually(func(g gomega.Gomega) {
				remoteDep := &appsv1.Deployment{}
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, client.ObjectKeyFromObject(dep), remoteDep)).To(gomega.Succeed())
				g.Expect(remoteDep.Spec.Replicas).To(gomega.Equal(new(int32(4))))
				g.Expect(jobframework.PrebuiltWorkloadNameFor(remoteDep)).To(gomega.Equal(w2Key.Name))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("scaling the manager Deployment down from 4 to 2 (in-place Workload shrink)", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				fresh := &appsv1.Deployment{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, client.ObjectKeyFromObject(dep), fresh)).To(gomega.Succeed())
				fresh.Spec.Replicas = new(int32(2))
				g.Expect(managerTestCluster.client.Update(managerTestCluster.ctx, fresh)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				mgrW2 := &kueue.Workload{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, w2Key, mgrW2)).To(gomega.Succeed())
				g.Expect(podSetCountByCPU(g, mgrW2)).To(gomega.Equal(map[string]int32{"500m": 2}))

				remW2 := &kueue.Workload{}
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, w2Key, remW2)).To(gomega.Succeed())
				g.Expect(podSetCountByCPU(g, remW2)).To(gomega.Equal(map[string]int32{"500m": 2}))

				remoteDep := &appsv1.Deployment{}
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, client.ObjectKeyFromObject(dep), remoteDep)).To(gomega.Succeed())
				g.Expect(remoteDep.Spec.Replicas).To(gomega.Equal(new(int32(2))))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			mgrWls := &kueue.WorkloadList{}
			gomega.Expect(managerTestCluster.client.List(managerTestCluster.ctx, mgrWls, client.InNamespace(f.managerNs.Name))).To(gomega.Succeed())
			gomega.Expect(mgrWls.Items).To(gomega.HaveLen(2))

			w1Wls := &kueue.WorkloadList{}
			gomega.Expect(worker1TestCluster.client.List(worker1TestCluster.ctx, w1Wls, client.InNamespace(f.managerNs.Name))).To(gomega.Succeed())
			gomega.Expect(w1Wls.Items).To(gomega.HaveLen(2))
			expectWorker2Empty(gomega.Default)
		})
	})

	ginkgo.It("MK03: should sync an image-only rolling update without creating a new Workload slice", func() {
		dep := makeElasticDeployment("web", "app:v1", "500m", 2)
		w1Key, _, _ := admitInitialOnWorker1(dep, multikueueTestFlavor)

		remoteDepBefore := &appsv1.Deployment{}
		gomega.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, client.ObjectKeyFromObject(dep), remoteDepBefore)).To(gomega.Succeed())

		ginkgo.By("updating only the container image on the manager Deployment (app:v1 -> app:v2)", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				fresh := &appsv1.Deployment{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, client.ObjectKeyFromObject(dep), fresh)).To(gomega.Succeed())
				fresh.Spec.Template.Spec.Containers[0].Image = "app:v2"
				g.Expect(managerTestCluster.client.Update(managerTestCluster.ctx, fresh)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("verifying remote Deployment promptly updates to app:v2 under the same Workload slice", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				remoteDep := &appsv1.Deployment{}
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, client.ObjectKeyFromObject(dep), remoteDep)).To(gomega.Succeed())
				g.Expect(remoteDep.UID).To(gomega.Equal(remoteDepBefore.UID))
				g.Expect(remoteDep.Spec.Template.Spec.Containers[0].Image).To(gomega.Equal("app:v2"))
				g.Expect(jobframework.PrebuiltWorkloadNameFor(remoteDep)).To(gomega.Equal(w1Key.Name))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("verifying no new Workload slice is created and worker1 Workload stays Admitted (not OutOfSync)", func() {
			gomega.Consistently(func(g gomega.Gomega) {
				mgrWls := &kueue.WorkloadList{}
				g.Expect(managerTestCluster.client.List(managerTestCluster.ctx, mgrWls, client.InNamespace(f.managerNs.Name))).To(gomega.Succeed())
				g.Expect(mgrWls.Items).To(gomega.HaveLen(1))
				g.Expect(mgrWls.Items[0].Name).To(gomega.Equal(w1Key.Name))
				g.Expect(workload.IsFinished(&mgrWls.Items[0])).To(gomega.BeFalse())

				w1Wls := &kueue.WorkloadList{}
				g.Expect(worker1TestCluster.client.List(worker1TestCluster.ctx, w1Wls, client.InNamespace(f.managerNs.Name))).To(gomega.Succeed())
				g.Expect(w1Wls.Items).To(gomega.HaveLen(1))
				g.Expect(w1Wls.Items[0].Name).To(gomega.Equal(w1Key.Name))
				g.Expect(workload.IsAdmitted(&w1Wls.Items[0])).To(gomega.BeTrue())
				g.Expect(workload.IsFinished(&w1Wls.Items[0])).To(gomega.BeFalse())

				expectWorker2Empty(g)
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("MK04: should sync a shape-changing rolling update (500m -> 600m) when worker1 fits", func() {
		dep := makeElasticDeployment("web", "app:v1", "500m", 4)
		w1Key, _, sliceName := admitInitialOnWorker1(dep, multikueueTestFlavor)

		ginkgo.By("updating container CPU request from 500m to 600m and image to app:v2 on manager", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				fresh := &appsv1.Deployment{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, client.ObjectKeyFromObject(dep), fresh)).To(gomega.Succeed())
				fresh.Spec.Template.Spec.Containers[0].Image = "app:v2"
				fresh.Spec.Template.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU] = resource.MustParse("600m")
				g.Expect(managerTestCluster.client.Update(managerTestCluster.ctx, fresh)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		w2 := waitForManagerWorkload(map[string]int32{"500m": 0, "600m": 4}, sliceName, sets.New(w1Key.Name))
		w2Key := client.ObjectKeyFromObject(w2)
		gomega.Expect(workloadslicing.ReplacementForKey(w2)).To(gomega.Equal(new(workload.NewReference(w1Key.Namespace, w1Key.Name))))

		ginkgo.By("promoting replacement slice on manager pinned to worker1", func() {
			promoteReplacementOnManager(w1Key, w2Key, w2)
		})

		ginkgo.By("verifying replacement slice is dispatched only to worker1 and remote Deployment keeps 500m while pending", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				remoteW2 := &kueue.Workload{}
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, w2Key, remoteW2)).To(gomega.Succeed())
				behavioral.ExpectRemoteWorkloadSpec(g, remoteW2, w2)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			gomega.Consistently(func(g gomega.Gomega) {
				expectWorker2Empty(g)
				remoteDep := &appsv1.Deployment{}
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, client.ObjectKeyFromObject(dep), remoteDep)).To(gomega.Succeed())
				g.Expect(remoteDep.Spec.Template.Spec.Containers[0].Resources.Requests.Cpu().String()).To(gomega.Equal("500m"))
				g.Expect(remoteDep.Spec.Template.Spec.Containers[0].Image).To(gomega.Equal("app:v1"))
				g.Expect(jobframework.PrebuiltWorkloadNameFor(remoteDep)).To(gomega.Equal(w1Key.Name))
			}, behavioral.ShortConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.By("admitting replacement slice on worker1 and verifying remote Deployment updates to 600m", func() {
			admitReplacementOnWorker1(w1Key, w2Key, w2, multikueueTestFlavor)
			behavioral.ExpectAdmissionCheckStateWithMessage(
				managerTestCluster.ctx, managerTestCluster.client, w2Key,
				f.multiKueueAC.Name,
				kueue.CheckStateReady,
				`The workload was admitted on "worker1"`,
			)
			gomega.Eventually(func(g gomega.Gomega) {
				remoteDep := &appsv1.Deployment{}
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, client.ObjectKeyFromObject(dep), remoteDep)).To(gomega.Succeed())
				g.Expect(remoteDep.Spec.Template.Spec.Containers[0].Resources.Requests.Cpu().String()).To(gomega.Equal("600m"))
				g.Expect(remoteDep.Spec.Template.Spec.Containers[0].Image).To(gomega.Equal("app:v2"))
				g.Expect(jobframework.PrebuiltWorkloadNameFor(remoteDep)).To(gomega.Equal(w2Key.Name))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			remoteW2 := &kueue.Workload{}
			gomega.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, w2Key, remoteW2)).To(gomega.Succeed())
			behavioral.ExpectWorkloadsToBeAdmitted(worker1TestCluster.ctx, worker1TestCluster.client, remoteW2)
			expectWorker2Empty(gomega.Default)
		})
	})

	ginkgo.It("MK05: should keep old slice and remote Deployment stable when shape-changing rollout cannot fit on worker1", func() {
		dep := makeElasticDeployment("web", "app:v1", "500m", 4)
		w1Key, _, sliceName := admitInitialOnWorker1(dep, multikueueTestFlavor)

		ginkgo.By("updating container CPU request from 500m to 600m on manager", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				fresh := &appsv1.Deployment{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, client.ObjectKeyFromObject(dep), fresh)).To(gomega.Succeed())
				fresh.Spec.Template.Spec.Containers[0].Image = "app:v2"
				fresh.Spec.Template.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU] = resource.MustParse("600m")
				g.Expect(managerTestCluster.client.Update(managerTestCluster.ctx, fresh)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		w2 := waitForManagerWorkload(map[string]int32{"500m": 0, "600m": 4}, sliceName, sets.New(w1Key.Name))
		w2Key := client.ObjectKeyFromObject(w2)

		ginkgo.By("promoting replacement slice on manager pinned to worker1", func() {
			promoteReplacementOnManager(w1Key, w2Key, w2)
		})

		ginkgo.By("leaving replacement slice inadmissible on worker1 (insufficient quota)", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				remoteW2 := &kueue.Workload{}
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, w2Key, remoteW2)).To(gomega.Succeed())
				apimeta.SetStatusCondition(&remoteW2.Status.Conditions, metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  "Pending",
					Message: "couldn't assign flavors to pod set: insufficient quota for cpu",
				})
				g.Expect(worker1TestCluster.client.Status().Update(worker1TestCluster.ctx, remoteW2)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("verifying old slice remains admitted, remote Deployment stays on 500m/app:v1, and worker2 is untouched", func() {
			gomega.Consistently(func(g gomega.Gomega) {
				remoteW1 := &kueue.Workload{}
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, w1Key, remoteW1)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(remoteW1)).To(gomega.BeTrue())
				g.Expect(workload.IsFinished(remoteW1)).To(gomega.BeFalse())

				remoteW2 := &kueue.Workload{}
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, w2Key, remoteW2)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(remoteW2)).To(gomega.BeFalse())

				remoteDep := &appsv1.Deployment{}
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, client.ObjectKeyFromObject(dep), remoteDep)).To(gomega.Succeed())
				g.Expect(remoteDep.Spec.Template.Spec.Containers[0].Resources.Requests.Cpu().String()).To(gomega.Equal("500m"))
				g.Expect(remoteDep.Spec.Template.Spec.Containers[0].Image).To(gomega.Equal("app:v1"))
				g.Expect(remoteDep.Spec.Replicas).To(gomega.Equal(new(int32(4))))
				g.Expect(jobframework.PrebuiltWorkloadNameFor(remoteDep)).To(gomega.Equal(w1Key.Name))

				expectWorker2Empty(g)
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("MK06: should gate and ungate Pods on worker1 with manager-consistent slice name while manager stays paused", func() {
		worker1LabeledFlavor := utiltestingapi.MakeResourceFlavor("worker1-labeled-rf").
			NodeLabel("worker-zone", "worker1").
			Obj()
		behavioral.MustCreate(worker1TestCluster.ctx, worker1TestCluster.client, worker1LabeledFlavor)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(worker1TestCluster.ctx, worker1TestCluster.client, worker1LabeledFlavor, true)
		})

		dep := makeElasticDeployment("web", "app:v1", "500m", 2)
		w1Key, _, sliceName := admitInitialOnWorker1(dep, kueue.ResourceFlavorReference(worker1LabeledFlavor.Name))

		gomega.Expect(dep.Spec.Paused).To(gomega.BeTrue())
		remoteDep := &appsv1.Deployment{}
		gomega.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, client.ObjectKeyFromObject(dep), remoteDep)).To(gomega.Succeed())
		gomega.Expect(remoteDep.Spec.Paused).To(gomega.BeFalse())
		gomega.Expect(remoteDep.UID).NotTo(gomega.Equal(dep.UID))
		gomega.Expect(remoteDep.Spec.Template.Annotations[deploymentconstants.NativeElasticPodAnnotation]).To(gomega.Equal("true"))

		createRSAndPods := func(ctx context.Context, c client.Client, ownerDep *appsv1.Deployment, rsName string, podNames []string) *appsv1.ReplicaSet {
			ginkgo.GinkgoHelper()
			rs := &appsv1.ReplicaSet{
				Name:        rsName,
				Namespace:   ownerDep.Namespace,
				Annotations: map[string]string{"deployment.kubernetes.io/revision": "1"},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: appsv1.SchemeGroupVersion.String(),
					Kind:       "Deployment",
					Name:       ownerDep.Name,
					UID:        ownerDep.UID,
					Controller: new(true),
				}},
				Spec: appsv1.ReplicaSetSpec{
					Replicas: new(int32(len(podNames))),
					Selector: ownerDep.Spec.Selector.DeepCopy(),
					Template: *ownerDep.Spec.Template.DeepCopy(),
				},
			}
			behavioral.MustCreate(ctx, c, rs)
			gomega.Expect(c.Get(ctx, client.ObjectKeyFromObject(rs), rs)).To(gomega.Succeed())

			for _, podName := range podNames {
				gomega.Eventually(func(g gomega.Gomega) {
					p := &corev1.Pod{
						Name:        podName,
						Namespace:   ownerDep.Namespace,
						Labels:      maps.Clone(ownerDep.Spec.Template.Labels),
						Annotations: maps.Clone(ownerDep.Spec.Template.Annotations),
						OwnerReferences: []metav1.OwnerReference{{
							APIVersion: appsv1.SchemeGroupVersion.String(),
							Kind:       "ReplicaSet",
							Name:       rs.Name,
							UID:        rs.UID,
							Controller: new(true),
						}},
						Spec: *ownerDep.Spec.Template.Spec.DeepCopy(),
					}
					g.Expect(c.Create(ctx, p)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			}
			return rs
		}

		ginkgo.By("creating ReplicaSet and 3 Pods on worker1", func() {
			createRSAndPods(worker1TestCluster.ctx, worker1TestCluster.client, remoteDep, "web-rs-w1", []string{"w1-pod-0", "w1-pod-1", "w1-pod-2"})
		})

		ginkgo.By("verifying gated worker Pod omits PodSetLabel while ElasticJobUngater ungates 2 of 3 Pods with PodSetLabel and flavor nodeSelector", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				ungated := 0
				gated := 0
				for _, name := range []string{"w1-pod-0", "w1-pod-1", "w1-pod-2"} {
					p := &corev1.Pod{}
					g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, types.NamespacedName{Namespace: f.managerNs.Name, Name: name}, p)).To(gomega.Succeed())
					g.Expect(p.Annotations[kueue.WorkloadSliceNameAnnotation]).To(gomega.Equal(sliceName))
					g.Expect(p.Annotations[deploymentconstants.NativeElasticPodAnnotation]).To(gomega.Equal("true"))
					if utilpod.HasGate(p, kueue.ElasticJobSchedulingGate) {
						gated++
						g.Expect(p.Labels).NotTo(gomega.HaveKey(constants.PodSetLabel))
					} else {
						ungated++
						g.Expect(p.Labels[constants.PodSetLabel]).To(gomega.Equal(string(kueue.DefaultPodSetName)))
						g.Expect(p.Spec.NodeSelector).To(gomega.HaveKeyWithValue("worker-zone", "worker1"))
					}
				}
				g.Expect(ungated).To(gomega.Equal(2))
				g.Expect(gated).To(gomega.Equal(1))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("scaling manager Deployment 2 -> 3 and verifying worker1 ungates the 3rd Pod", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				fresh := &appsv1.Deployment{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, client.ObjectKeyFromObject(dep), fresh)).To(gomega.Succeed())
				fresh.Spec.Replicas = new(int32(3))
				g.Expect(managerTestCluster.client.Update(managerTestCluster.ctx, fresh)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			w2 := waitForManagerWorkload(map[string]int32{"500m": 3}, sliceName, sets.New(w1Key.Name))
			w2Key := client.ObjectKeyFromObject(w2)
			promoteReplacementOnManager(w1Key, w2Key, w2)
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, w2Key, &kueue.Workload{})).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			admitReplacementOnWorker1(w1Key, w2Key, w2, kueue.ResourceFlavorReference(worker1LabeledFlavor.Name))

			gomega.Eventually(func(g gomega.Gomega) {
				for _, name := range []string{"w1-pod-0", "w1-pod-1", "w1-pod-2"} {
					p := &corev1.Pod{}
					g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, types.NamespacedName{Namespace: f.managerNs.Name, Name: name}, p)).To(gomega.Succeed())
					g.Expect(utilpod.HasGate(p, kueue.ElasticJobSchedulingGate)).To(gomega.BeFalse())
					g.Expect(p.Labels[constants.PodSetLabel]).To(gomega.Equal(string(kueue.DefaultPodSetName)))
					g.Expect(p.Spec.NodeSelector).To(gomega.HaveKeyWithValue("worker-zone", "worker1"))
				}
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("MK07: should delete remote Deployment and clean up Workloads when manager Deployment is deleted", func() {
		dep := makeElasticDeployment("web", "app:v1", "500m", 2)
		w1Key, _, _ := admitInitialOnWorker1(dep, multikueueTestFlavor)

		ginkgo.By("deleting the manager Deployment", func() {
			gomega.Expect(managerTestCluster.client.Delete(managerTestCluster.ctx, dep)).To(gomega.Succeed())
		})

		ginkgo.By("verifying manager Workload is finished and remote Deployment + remote Workload are deleted on worker1", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				mgrWl := &kueue.Workload{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, w1Key, mgrWl)).To(gomega.Succeed())
				g.Expect(workload.IsFinished(mgrWl)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, client.ObjectKeyFromObject(dep), &appsv1.Deployment{})).To(utiltesting.BeNotFoundError())
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, w1Key, &kueue.Workload{})).To(utiltesting.BeNotFoundError())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			expectWorker2Empty(gomega.Default)
		})
	})

	ginkgo.It("MK08: should handle MultiKueue rollover and rollback over an unadmitted pending replacement without leaking Workloads", func() {
		dep := makeElasticDeployment("web", "app:v1", "500m", 4)
		w1Key, _, sliceName := admitInitialOnWorker1(dep, multikueueTestFlavor)

		remoteDepInitial := &appsv1.Deployment{}
		gomega.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, client.ObjectKeyFromObject(dep), remoteDepInitial)).To(gomega.Succeed())

		updateManagerTemplate := func(image, cpu string) {
			ginkgo.GinkgoHelper()
			gomega.Eventually(func(g gomega.Gomega) {
				fresh := &appsv1.Deployment{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, client.ObjectKeyFromObject(dep), fresh)).To(gomega.Succeed())
				fresh.Spec.Template.Spec.Containers[0].Image = image
				fresh.Spec.Template.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU] = resource.MustParse(cpu)
				g.Expect(managerTestCluster.client.Update(managerTestCluster.ctx, fresh)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		}

		ginkgo.By("updating to unfit 1000m and verifying pending replacement leaves remote Deployment stable at 500m", func() {
			updateManagerTemplate("app:v2", "1")
			w2Pending := waitForManagerWorkload(map[string]int32{"500m": 0, "1": 4}, sliceName, sets.New(w1Key.Name))
			gomega.Expect(workloadslicing.ReplacementForKey(w2Pending)).To(gomega.Equal(new(workload.NewReference(w1Key.Namespace, w1Key.Name))))

			gomega.Consistently(func(g gomega.Gomega) {
				expectWorker2Empty(g)
				remoteDep := &appsv1.Deployment{}
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, client.ObjectKeyFromObject(dep), remoteDep)).To(gomega.Succeed())
				g.Expect(remoteDep.UID).To(gomega.Equal(remoteDepInitial.UID))
				g.Expect(remoteDep.Spec.Template.Spec.Containers[0].Resources.Requests.Cpu().String()).To(gomega.Equal("500m"))
				g.Expect(remoteDep.Spec.Template.Spec.Containers[0].Image).To(gomega.Equal("app:v1"))
				g.Expect(jobframework.PrebuiltWorkloadNameFor(remoteDep)).To(gomega.Equal(w1Key.Name))
			}, behavioral.ShortConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.By("rolling back to 500m and verifying pending replacement is withdrawn without touching remote Deployment on worker1", func() {
			updateManagerTemplate("app:v1", "500m")
			gomega.Eventually(func(g gomega.Gomega) {
				mgrWls := &kueue.WorkloadList{}
				g.Expect(managerTestCluster.client.List(managerTestCluster.ctx, mgrWls, client.InNamespace(f.managerNs.Name))).To(gomega.Succeed())
				g.Expect(mgrWls.Items).To(gomega.HaveLen(1))
				g.Expect(mgrWls.Items[0].Name).To(gomega.Equal(w1Key.Name))
				g.Expect(workload.IsFinished(&mgrWls.Items[0])).To(gomega.BeFalse())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			gomega.Consistently(func(g gomega.Gomega) {
				expectWorker2Empty(g)
				remoteDep := &appsv1.Deployment{}
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, client.ObjectKeyFromObject(dep), remoteDep)).To(gomega.Succeed())
				g.Expect(remoteDep.UID).To(gomega.Equal(remoteDepInitial.UID))
				g.Expect(remoteDep.Spec.Template.Spec.Containers[0].Resources.Requests.Cpu().String()).To(gomega.Equal("500m"))
				g.Expect(remoteDep.Spec.Template.Spec.Containers[0].Image).To(gomega.Equal("app:v1"))
				g.Expect(jobframework.PrebuiltWorkloadNameFor(remoteDep)).To(gomega.Equal(w1Key.Name))

				w1Wls := &kueue.WorkloadList{}
				g.Expect(worker1TestCluster.client.List(worker1TestCluster.ctx, w1Wls, client.InNamespace(f.managerNs.Name))).To(gomega.Succeed())
				g.Expect(w1Wls.Items).To(gomega.HaveLen(1))
				g.Expect(w1Wls.Items[0].Name).To(gomega.Equal(w1Key.Name))
				g.Expect(workload.IsAdmitted(&w1Wls.Items[0])).To(gomega.BeTrue())
			}, behavioral.ShortConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		var w2Rollover *kueue.Workload
		var w2Key types.NamespacedName
		ginkgo.By("updating to unfit 1000m then rolling over to fitting 600m (in-place mutation of pending replacement)", func() {
			updateManagerTemplate("app:v2", "1")
			w2Unfit := waitForManagerWorkload(map[string]int32{"500m": 0, "1": 4}, sliceName, sets.New(w1Key.Name))
			w2Key = client.ObjectKeyFromObject(w2Unfit)

			updateManagerTemplate("app:v3", "600m")
			w2Rollover = waitForManagerWorkload(map[string]int32{"500m": 0, "600m": 4}, sliceName, sets.New(w1Key.Name))
			gomega.Expect(w2Rollover.Name).To(gomega.Equal(w2Key.Name), "pending replacement slice should be mutated in place")
			gomega.Expect(workloadslicing.ReplacementForKey(w2Rollover)).To(gomega.Equal(new(workload.NewReference(w1Key.Namespace, w1Key.Name))))
		})

		ginkgo.By("promoting mutated replacement slice to worker1, admitting it, and verifying clean 600m update with zero leaked Workloads", func() {
			promoteReplacementOnManager(w1Key, w2Key, w2Rollover)

			gomega.Eventually(func(g gomega.Gomega) {
				remoteW2 := &kueue.Workload{}
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, w2Key, remoteW2)).To(gomega.Succeed())
				behavioral.ExpectRemoteWorkloadSpec(g, remoteW2, w2Rollover)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			// While remoteW2 is still unadmitted on worker1, remoteDep stays at 500m.
			gomega.Consistently(func(g gomega.Gomega) {
				expectWorker2Empty(g)
				remoteDep := &appsv1.Deployment{}
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, client.ObjectKeyFromObject(dep), remoteDep)).To(gomega.Succeed())
				g.Expect(remoteDep.Spec.Template.Spec.Containers[0].Resources.Requests.Cpu().String()).To(gomega.Equal("500m"))
				g.Expect(jobframework.PrebuiltWorkloadNameFor(remoteDep)).To(gomega.Equal(w1Key.Name))
			}, behavioral.ShortConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

			admitReplacementOnWorker1(w1Key, w2Key, w2Rollover, multikueueTestFlavor)
			behavioral.ExpectAdmissionCheckStateWithMessage(
				managerTestCluster.ctx, managerTestCluster.client, w2Key,
				f.multiKueueAC.Name,
				kueue.CheckStateReady,
				`The workload was admitted on "worker1"`,
			)

			gomega.Eventually(func(g gomega.Gomega) {
				remoteDep := &appsv1.Deployment{}
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, client.ObjectKeyFromObject(dep), remoteDep)).To(gomega.Succeed())
				g.Expect(remoteDep.UID).To(gomega.Equal(remoteDepInitial.UID))
				g.Expect(remoteDep.Spec.Template.Spec.Containers[0].Resources.Requests.Cpu().String()).To(gomega.Equal("600m"))
				g.Expect(remoteDep.Spec.Template.Spec.Containers[0].Image).To(gomega.Equal("app:v3"))
				g.Expect(remoteDep.Spec.Replicas).To(gomega.Equal(new(int32(4))))
				g.Expect(jobframework.PrebuiltWorkloadNameFor(remoteDep)).To(gomega.Equal(w2Key.Name))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			mgrWls := &kueue.WorkloadList{}
			gomega.Expect(managerTestCluster.client.List(managerTestCluster.ctx, mgrWls, client.InNamespace(f.managerNs.Name))).To(gomega.Succeed())
			gomega.Expect(mgrWls.Items).To(gomega.HaveLen(2))

			w1Wls := &kueue.WorkloadList{}
			gomega.Expect(worker1TestCluster.client.List(worker1TestCluster.ctx, w1Wls, client.InNamespace(f.managerNs.Name))).To(gomega.Succeed())
			gomega.Expect(w1Wls.Items).To(gomega.HaveLen(2))
			expectWorker2Empty(gomega.Default)
		})
	})

	ginkgo.It("MK09: should sync worker status into manager annotation without bumping generation and clear it on eviction", func() {
		dep := makeElasticDeployment("web", "app:v1", "500m", 2)
		w1Key, _, _ := admitInitialOnWorker1(dep, multikueueTestFlavor)
		depKey := client.ObjectKeyFromObject(dep)

		mgrDepBefore := &appsv1.Deployment{}
		gomega.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, depKey, mgrDepBefore)).To(gomega.Succeed())
		genBefore := mgrDepBefore.Generation

		ginkgo.By("updating worker1 Deployment status and checking manager annotation and generation", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				remoteDep := &appsv1.Deployment{}
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, depKey, remoteDep)).To(gomega.Succeed())
				remoteDep.Status = appsv1.DeploymentStatus{
					Replicas:          2,
					UpdatedReplicas:   2,
					ReadyReplicas:     2,
					AvailableReplicas: 2,
				}
				g.Expect(worker1TestCluster.client.Status().Update(worker1TestCluster.ctx, remoteDep)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			wantStatus := deploymentconstants.WorkerStatus{
				Replicas:          2,
				UpdatedReplicas:   2,
				ReadyReplicas:     2,
				AvailableReplicas: 2,
			}
			gomega.Eventually(func(g gomega.Gomega) {
				mgrDep := &appsv1.Deployment{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, depKey, mgrDep)).To(gomega.Succeed())
				raw, ok := mgrDep.Annotations[deploymentconstants.WorkerStatusAnnotation]
				g.Expect(ok).To(gomega.BeTrue(), "expected worker-status annotation on manager Deployment")
				var got deploymentconstants.WorkerStatus
				g.Expect(json.Unmarshal([]byte(raw), &got)).To(gomega.Succeed())
				g.Expect(got).To(gomega.Equal(wantStatus))
				g.Expect(mgrDep.Generation).To(gomega.Equal(genBefore), "status annotation update must not bump metadata.generation")
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("evicting the Workload on worker1 and verifying worker-status annotation is cleared without bumping generation", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				workerWl := &kueue.Workload{}
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, w1Key, workerWl)).To(gomega.Succeed())
				g.Expect(workload.SetConditionAndUpdate(
					worker1TestCluster.ctx, worker1TestCluster.client, workerWl,
					kueue.WorkloadEvicted, metav1.ConditionTrue,
					kueue.WorkloadEvictedByPreemption, "By test", "evict", behavioral.RealClock,
				)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				mgrWl := &kueue.Workload{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, w1Key, mgrWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(mgrWl)).To(gomega.BeFalse())

				mgrDep := &appsv1.Deployment{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, depKey, mgrDep)).To(gomega.Succeed())
				g.Expect(mgrDep.Annotations).NotTo(gomega.HaveKey(deploymentconstants.WorkerStatusAnnotation))
				g.Expect(mgrDep.Generation).To(gomega.Equal(genBefore), "clearing status annotation must not bump metadata.generation")
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("MK11: should keep and update worker-status annotation while a scale-up replacement slice stays pending", func() {
		dep := makeElasticDeployment("web", "app:v1", "500m", 2)
		w1Key, _, sliceName := admitInitialOnWorker1(dep, multikueueTestFlavor)
		depKey := client.ObjectKeyFromObject(dep)

		setWorkerStatus := func(st appsv1.DeploymentStatus) {
			gomega.Eventually(func(g gomega.Gomega) {
				remoteDep := &appsv1.Deployment{}
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, depKey, remoteDep)).To(gomega.Succeed())
				remoteDep.Status = st
				g.Expect(worker1TestCluster.client.Status().Update(worker1TestCluster.ctx, remoteDep)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		}

		expectManagerWorkerStatus := func(g gomega.Gomega, want deploymentconstants.WorkerStatus) {
			mgrDep := &appsv1.Deployment{}
			g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, depKey, mgrDep)).To(gomega.Succeed())
			raw, ok := mgrDep.Annotations[deploymentconstants.WorkerStatusAnnotation]
			g.Expect(ok).To(gomega.BeTrue(), "expected worker-status annotation on manager Deployment")
			var got deploymentconstants.WorkerStatus
			g.Expect(json.Unmarshal([]byte(raw), &got)).To(gomega.Succeed())
			g.Expect(got).To(gomega.Equal(want))
		}

		initialStatus := deploymentconstants.WorkerStatus{
			Replicas:          2,
			UpdatedReplicas:   2,
			ReadyReplicas:     2,
			AvailableReplicas: 2,
		}
		ginkgo.By("syncing initial worker status onto the manager Deployment", func() {
			setWorkerStatus(appsv1.DeploymentStatus{
				Replicas:          initialStatus.Replicas,
				UpdatedReplicas:   initialStatus.UpdatedReplicas,
				ReadyReplicas:     initialStatus.ReadyReplicas,
				AvailableReplicas: initialStatus.AvailableReplicas,
			})
			gomega.Eventually(func(g gomega.Gomega) {
				expectManagerWorkerStatus(g, initialStatus)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		var w2 *kueue.Workload
		var w2Key types.NamespacedName
		ginkgo.By("scaling up to create a pending replacement slice and verifying manager status still follows worker1", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				fresh := &appsv1.Deployment{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, depKey, fresh)).To(gomega.Succeed())
				fresh.Spec.Replicas = new(int32(4))
				g.Expect(managerTestCluster.client.Update(managerTestCluster.ctx, fresh)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			w2 = waitForManagerWorkload(map[string]int32{"500m": 4}, sliceName, sets.New(w1Key.Name))
			w2Key = client.ObjectKeyFromObject(w2)

			updatedStatus := deploymentconstants.WorkerStatus{
				Replicas:          2,
				UpdatedReplicas:   2,
				ReadyReplicas:     1,
				AvailableReplicas: 1,
			}
			setWorkerStatus(appsv1.DeploymentStatus{
				Replicas:          updatedStatus.Replicas,
				UpdatedReplicas:   updatedStatus.UpdatedReplicas,
				ReadyReplicas:     updatedStatus.ReadyReplicas,
				AvailableReplicas: updatedStatus.AvailableReplicas,
			})
			gomega.Eventually(func(g gomega.Gomega) {
				expectManagerWorkerStatus(g, updatedStatus)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			// Promote the replacement slice on the manager while leaving it pending
			// on worker1: MultiKueue step 6c calls ResetLocalStatus, which must keep
			// the annotation while the Deployment has an active slice.
			promoteReplacementOnManager(w1Key, w2Key, w2)
			gomega.Eventually(func(g gomega.Gomega) {
				remoteW2 := &kueue.Workload{}
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, w2Key, remoteW2)).To(gomega.Succeed())
				behavioral.ExpectRemoteWorkloadSpec(g, remoteW2, w2)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			gomega.Consistently(func(g gomega.Gomega) {
				expectManagerWorkerStatus(g, updatedStatus)
			}, behavioral.ShortConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})
	})
})

var _ = ginkgo.Describe("MultiKueue Elastic Deployment with WaitForPodsReady", ginkgo.Label("area:multikueue", "feature:multikueue"), ginkgo.Ordered, ginkgo.ContinueOnFailure, func() {
	var f *multiKueueFixture

	depGVK := appsv1.SchemeGroupVersion.WithKind("Deployment")

	ginkgo.BeforeAll(func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ElasticDeployments, true)
		managerTestCluster.fwk.StartManagerForSpec(managerTestCluster.ctx, managerTestCluster.cfg, func(ctx context.Context, mgr manager.Manager) {
			ctx = context.WithValue(ctx, managerSetupOptionsKey{}, managerSetupOptions{
				waitForPodsReady: &config.WaitForPodsReady{
					Timeout: metav1.Duration{Duration: 3 * time.Second},
				},
			})
			enabledIntegrations := defaultEnabledIntegrations.Union(sets.New(workloaddeployment.FrameworkName))
			managerAndMultiKueueSetup(ctx, mgr, 2*time.Second, enabledIntegrations, config.MultiKueueDispatcherModeAllAtOnce,
				multikueue.WithWorkerLostTimeout(time.Minute))
		})
	})

	ginkgo.BeforeEach(func() {
		f = setupMultiKueueFixture()
	})

	ginkgo.AfterEach(func() {
		f.teardown()
	})

	admitDeploymentOnWorker1 := func(name string) (types.NamespacedName, types.NamespacedName) {
		ginkgo.GinkgoHelper()
		dep := utiltestingdeployment.MakeDeployment(name, f.managerNs.Name).
			Queue(f.managerLq.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Image("app:v1", nil).
			Request(corev1.ResourceCPU, "500m").
			Replicas(2).
			Obj()
		behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, dep)
		depKey := client.ObjectKeyFromObject(dep)
		gomega.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, depKey, dep)).To(gomega.Succeed())
		gomega.Expect(dep.Spec.Paused).To(gomega.BeTrue())

		sliceName := jobframework.GetWorkloadNameForOwnerWithGVK(dep.Name, dep.UID, depGVK)
		var wl *kueue.Workload
		gomega.Eventually(func(g gomega.Gomega) {
			list := &kueue.WorkloadList{}
			g.Expect(managerTestCluster.client.List(managerTestCluster.ctx, list, client.InNamespace(f.managerNs.Name))).To(gomega.Succeed())
			g.Expect(list.Items).To(gomega.HaveLen(1))
			g.Expect(list.Items[0].Annotations[kueue.WorkloadSliceNameAnnotation]).To(gomega.Equal(sliceName))
			wl = list.Items[0].DeepCopy()
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		wlKey := client.ObjectKeyFromObject(wl)

		makeAdmission := func(cqName string) *kueue.Admission {
			return utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cqName)).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Flavor(corev1.ResourceCPU, multikueueTestFlavor).
					Count(2).
					Obj()).
				Obj()
		}

		integration.SetQuotaReservation(managerTestCluster.ctx, managerTestCluster.client, wlKey, makeAdmission(f.managerCq.Name))
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, wlKey, &kueue.Workload{})).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		integration.SetQuotaReservation(worker1TestCluster.ctx, worker1TestCluster.client, wlKey, makeAdmission(f.worker1Cq.Name))

		behavioral.ExpectAdmissionCheckStateWithMessage(
			managerTestCluster.ctx, managerTestCluster.client, wlKey,
			f.multiKueueAC.Name,
			kueue.CheckStateReady,
			`The workload was admitted on "worker1"`,
		)
		return depKey, wlKey
	}

	ginkgo.It("MK10: should keep manager Workload admitted past waitForPodsReady timeout when worker reports ready replicas", func() {
		depKey, wlKey := admitDeploymentOnWorker1("web")

		ginkgo.By("reporting ready replicas on worker1 and verifying manager Workload becomes PodsReady", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				remoteDep := &appsv1.Deployment{}
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, depKey, remoteDep)).To(gomega.Succeed())
				remoteDep.Status = appsv1.DeploymentStatus{
					Replicas:          2,
					UpdatedReplicas:   2,
					ReadyReplicas:     2,
					AvailableReplicas: 2,
				}
				g.Expect(worker1TestCluster.client.Status().Update(worker1TestCluster.ctx, remoteDep)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				mgrWl := &kueue.Workload{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, wlKey, mgrWl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(mgrWl)).To(gomega.BeTrue())
				g.Expect(apimeta.IsStatusConditionTrue(mgrWl.Status.Conditions, kueue.WorkloadPodsReady)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("verifying manager Workload remains admitted and not evicted past the waitForPodsReady timeout", func() {
			gomega.Consistently(func(g gomega.Gomega) {
				mgrWl := &kueue.Workload{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, wlKey, mgrWl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(mgrWl)).To(gomega.BeTrue())
				g.Expect(workload.IsEvicted(mgrWl)).To(gomega.BeFalse())
				g.Expect(apimeta.IsStatusConditionTrue(mgrWl.Status.Conditions, kueue.WorkloadPodsReady)).To(gomega.BeTrue())
			}, 4500*time.Millisecond, behavioral.ShortInterval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("MK10: should evict manager Workload after waitForPodsReady timeout when worker never becomes ready", func() {
		depKey, wlKey := admitDeploymentOnWorker1("web-unready")

		ginkgo.By("leaving worker1 Deployment unready and verifying manager Workload is evicted by PodsReadyTimeout", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				mgrWl := &kueue.Workload{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, wlKey, mgrWl)).To(gomega.Succeed())
				evicted := apimeta.FindStatusCondition(mgrWl.Status.Conditions, kueue.WorkloadEvicted)
				g.Expect(evicted).NotTo(gomega.BeNil())
				g.Expect(evicted.Status).To(gomega.Equal(metav1.ConditionTrue))
				g.Expect(evicted.Reason).To(gomega.Equal(kueue.WorkloadEvictedByPodsReadyTimeout))
				g.Expect(workload.HasQuotaReservation(mgrWl)).To(gomega.BeFalse())
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				mgrDep := &appsv1.Deployment{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, depKey, mgrDep)).To(gomega.Succeed())
				g.Expect(mgrDep.Annotations).NotTo(gomega.HaveKey(deploymentconstants.WorkerStatusAnnotation))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})
})
