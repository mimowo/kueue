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
	"maps"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/component-base/featuregate"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/features"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

func activeModes() []Mode {
	modes := []Mode{ModeToday}
	if NativeOption != "" {
		modes = append(modes, NativeOption)
	}
	return modes
}

type scenarioEnv struct {
	mode    Mode
	ns      *corev1.Namespace
	flavors []FlavorRef
	cq      *kueue.ClusterQueue
	lq      *kueue.LocalQueue
}

type flavorQuotaSpec struct {
	shortName string
	cpu       string
}

func setupScenario(mode Mode, flavorQuotas []flavorQuotaSpec, extraGates map[featuregate.Feature]bool) *scenarioEnv {
	ginkgo.GinkgoHelper()

	gates := map[featuregate.Feature]bool{
		features.ElasticDeployments: true,
	}
	maps.Copy(gates, extraGates)
	features.SetFeatureGatesDuringTest(ginkgo.GinkgoTB(), gates)

	fakeKubelet.Reset()
	fwk.StartManagerForSpec(ctx, cfg, managerSetup(nil, nil))

	ns := behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "kep6334-")

	flavors := make([]FlavorRef, 0, len(flavorQuotas))
	cqSpecs := make([]FlavorSpec, 0, len(flavorQuotas))
	rfs := make([]*kueue.ResourceFlavor, 0, len(flavorQuotas))
	for _, fq := range flavorQuotas {
		actualName := fmt.Sprintf("%s-%s", fq.shortName, ns.Name)
		nodeLabels := map[string]string{"pool": fq.shortName}
		rf := CreateResourceFlavor(ctx, k8sClient, actualName, nodeLabels)
		rfs = append(rfs, rf)
		flavors = append(flavors, FlavorRef{
			ShortName:  fq.shortName,
			ActualName: actualName,
			NodeLabels: nodeLabels,
		})
		cqSpecs = append(cqSpecs, FlavorSpec{
			Name: actualName,
			Quotas: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse(fq.cpu),
			},
		})
	}

	cq := CreateClusterQueue(ctx, k8sClient, "cq-"+ns.Name, DefaultPreemption(), cqSpecs...)
	lq := CreateLocalQueue(ctx, k8sClient, "lq", ns.Name, cq.Name)

	// DeferCleanup runs LIFO after StartManagerForSpec's StopManager cleanup:
	// namespace cleanup runs first, then CQ, then RFs, then StopManager.
	ginkgo.DeferCleanup(func() {
		for _, rf := range rfs {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, rf, true)
		}
	})
	ginkgo.DeferCleanup(func() {
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
	})
	ginkgo.DeferCleanup(func() {
		fakeKubelet.Reset()
		CleanupNamespace(ctx, k8sClient, ns)
	})

	return &scenarioEnv{
		mode:    mode,
		ns:      ns,
		flavors: flavors,
		cq:      cq,
		lq:      lq,
	}
}

func (e *scenarioEnv) newWeb() *DeploymentBuilder {
	b := NewDeployment("web", e.ns.Name).
		Replicas(4).
		CPU("500m").
		Image("app:v1").
		RollingUpdate(0, 1).
		Queue(e.lq.Name)
	if e.mode != ModeToday {
		b.Annotation(constants.ElasticJobAnnotation, "true")
	}
	return b
}

func (e *scenarioEnv) newCompeting(name string, replicas int32, cpu string) *DeploymentBuilder {
	return NewDeployment(name, e.ns.Name).
		Replicas(replicas).
		CPU(cpu).
		Image("other:v1").
		Queue(e.lq.Name)
}

func (e *scenarioEnv) createWPC(shortName string, value int32) *kueue.WorkloadPriorityClass {
	ginkgo.GinkgoHelper()
	wpc := CreateWorkloadPriorityClass(ctx, k8sClient, fmt.Sprintf("%s-%s", shortName, e.ns.Name), value)
	ginkgo.DeferCleanup(func() {
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wpc, true)
	})
	return wpc
}

func (e *scenarioEnv) startWebTracker() *AvailabilityTracker {
	ginkgo.GinkgoHelper()
	tr := NewAvailabilityTracker(kubeClient, e.ns.Name, "web")
	gomega.Expect(tr.Start(ctx)).To(gomega.Succeed())
	ginkgo.DeferCleanup(tr.Stop)
	return tr
}

func (e *scenarioEnv) checkpoint(
	scenarioID string,
	checkpoint string,
	depNames []string,
	tracker *AvailabilityTracker,
	expectations map[Mode]Outcome,
) Outcome {
	ginkgo.GinkgoHelper()
	var trackers map[string]*AvailabilityTracker
	if tracker != nil {
		trackers = map[string]*AvailabilityTracker{"web": tracker}
	}
	observed := SteadyOutcome(ctx, k8sClient, e.ns.Name, e.cq.Name, depNames, e.flavors, trackers)
	AssertCheckpoint(scenarioID, checkpoint, e.mode, observed, expectations)
	if tracker != nil {
		gomega.Expect(tracker.Reset(ctx)).To(gomega.Succeed())
	}
	return observed
}

// waitPendingWorkloadsAndNextSecond waits until dep has wantCount pending
// Workloads and then sleeps until the next wall-clock second after the newest
// one's CreationTimestamp so FIFO order is deterministic.
func waitPendingWorkloadsAndNextSecond(depKey types.NamespacedName, wantCount int) {
	ginkgo.GinkgoHelper()
	var fresh appsv1.Deployment
	gomega.Expect(k8sClient.Get(ctx, depKey, &fresh)).To(gomega.Succeed())

	var newest *kueue.Workload
	gomega.Eventually(func(g gomega.Gomega) {
		wls, err := ListDeploymentWorkloads(ctx, k8sClient, &fresh)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		g.Expect(wls).To(gomega.HaveLen(wantCount))
		for _, wl := range wls {
			g.Expect(wl.Pending).To(gomega.BeTrue())
		}
		wlCopy := wls[len(wls)-1].Workload
		newest = &wlCopy
	}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

	behavioral.WaitForNextSecondAfterCreation(newest)
}

var _ = ginkgo.Describe("KEP-6334 Scenarios", ginkgo.Label("job:pod", "area:jobs", "kep6334"), func() {
	for _, mode := range activeModes() {
		specName := func(id, desc string) string {
			return fmt.Sprintf("%s [%s] %s", id, mode, desc)
		}
		defaultF1 := func(cpu string) []flavorQuotaSpec {
			return []flavorQuotaSpec{{shortName: "f1", cpu: cpu}}
		}

		ginkgo.It(specName("SC01", "create web in 2 CPU ClusterQueue"), func() {
			env := setupScenario(mode, defaultF1("2"), nil)
			behavioral.MustCreate(ctx, k8sClient, env.newWeb().Obj())
			env.checkpoint("SC01", "final", []string{"web"}, nil, expectSC01Final)
		})

		ginkgo.It(specName("SC02", "create web in 1 CPU ClusterQueue"), func() {
			env := setupScenario(mode, defaultF1("1"), nil)
			behavioral.MustCreate(ctx, k8sClient, env.newWeb().Obj())
			env.checkpoint("SC02", "final", []string{"web"}, nil, expectSC02Final)
		})

		ginkgo.It(specName("SC03", "scale web 2 -> 4 -> 6 -> 4"), func() {
			env := setupScenario(mode, defaultF1("2"), nil)
			web := env.newWeb().Replicas(2).Obj()
			behavioral.MustCreate(ctx, k8sClient, web)
			webKey := client.ObjectKeyFromObject(web)

			env.checkpoint("SC03", "a", []string{"web"}, nil, expectSC03A)
			tracker := env.startWebTracker()

			ScaleDeployment(ctx, k8sClient, webKey, 4)
			env.checkpoint("SC03", "b", []string{"web"}, tracker, expectSC03B)

			ScaleDeployment(ctx, k8sClient, webKey, 6)
			env.checkpoint("SC03", "c", []string{"web"}, tracker, expectSC03C)

			ScaleDeployment(ctx, k8sClient, webKey, 4)
			env.checkpoint("SC03", "d", []string{"web"}, tracker, expectSC03D)
		})

		ginkgo.It(specName("SC04", "scale web down releases quota to competing Deployment"), func() {
			env := setupScenario(mode, defaultF1("2"), nil)
			web := env.newWeb().Obj()
			behavioral.MustCreate(ctx, k8sClient, web)
			webKey := client.ObjectKeyFromObject(web)

			ExpectRolloutComplete(ctx, k8sClient, webKey)
			tracker := env.startWebTracker()

			behavioral.MustCreate(ctx, k8sClient, env.newCompeting("other", 2, "500m").Obj())
			env.checkpoint("SC04", "a", []string{"web", "other"}, tracker, expectSC04A)

			ScaleDeployment(ctx, k8sClient, webKey, 2)
			env.checkpoint("SC04", "b", []string{"web", "other"}, tracker, expectSC04B)
		})

		ginkgo.It(specName("SC05", "scale web to zero and back to 4"), func() {
			env := setupScenario(mode, defaultF1("2"), nil)
			web := env.newWeb().Obj()
			behavioral.MustCreate(ctx, k8sClient, web)
			webKey := client.ObjectKeyFromObject(web)

			ExpectRolloutComplete(ctx, k8sClient, webKey)
			tracker := env.startWebTracker()

			ScaleDeployment(ctx, k8sClient, webKey, 0)
			env.checkpoint("SC05", "a", []string{"web"}, tracker, expectSC05A)

			ScaleDeployment(ctx, k8sClient, webKey, 4)
			env.checkpoint("SC05", "b", []string{"web"}, tracker, expectSC05B)
		})

		ginkgo.It(specName("SC06", "image-only rollout with maxSurge 0, maxUnavailable 1"), func() {
			env := setupScenario(mode, defaultF1("2"), nil)
			web := env.newWeb().Obj()
			behavioral.MustCreate(ctx, k8sClient, web)
			webKey := client.ObjectKeyFromObject(web)

			ExpectRolloutComplete(ctx, k8sClient, webKey)
			tracker := env.startWebTracker()

			SetDeploymentImage(ctx, k8sClient, webKey, "app:v2")
			env.checkpoint("SC06", "final", []string{"web"}, tracker, expectSC06Final)
		})

		ginkgo.It(specName("SC07", "image-only rollout with maxSurge 1, maxUnavailable 0 in 2.5 CPU ClusterQueue"), func() {
			env := setupScenario(mode, defaultF1("2500m"), nil)
			web := env.newWeb().RollingUpdate(1, 0).Obj()
			behavioral.MustCreate(ctx, k8sClient, web)
			webKey := client.ObjectKeyFromObject(web)

			ExpectRolloutComplete(ctx, k8sClient, webKey)
			tracker := env.startWebTracker()

			SetDeploymentImage(ctx, k8sClient, webKey, "app:v2")
			env.checkpoint("SC07", "final", []string{"web"}, tracker, expectSC07Final)
		})

		ginkgo.It(specName("SC08", "image-only rollout with maxSurge 1, maxUnavailable 0 in 2 CPU ClusterQueue"), func() {
			env := setupScenario(mode, defaultF1("2"), nil)
			web := env.newWeb().RollingUpdate(1, 0).Obj()
			behavioral.MustCreate(ctx, k8sClient, web)
			webKey := client.ObjectKeyFromObject(web)

			ExpectRolloutComplete(ctx, k8sClient, webKey)
			tracker := env.startWebTracker()

			SetDeploymentImage(ctx, k8sClient, webKey, "app:v2")
			env.checkpoint("SC08", "final", []string{"web"}, tracker, expectSC08Final)
		})

		ginkgo.It(specName("SC09", "KEP Scenario 1: image-only rollout with a competing pending Deployment"), func() {
			env := setupScenario(mode, defaultF1("2"), nil)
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

			SetDeploymentImage(ctx, k8sClient, webKey, "app:v2")
			env.checkpoint("SC09", "final", []string{"web", "other"}, tracker, expectSC09Final)
		})

		ginkgo.It(specName("SC10", "KEP Scenario 2: CPU-increasing rollout with a competing pending Deployment"), func() {
			env := setupScenario(mode, defaultF1("1600m"), nil)
			web := env.newWeb().Replicas(3).Obj()
			behavioral.MustCreate(ctx, k8sClient, web)
			webKey := client.ObjectKeyFromObject(web)

			ExpectRolloutComplete(ctx, k8sClient, webKey)
			tracker := env.startWebTracker()

			other := env.newCompeting("other", 1, "400m").Obj()
			behavioral.MustCreate(ctx, k8sClient, other)
			otherKey := client.ObjectKeyFromObject(other)
			ExpectDeploymentPodCounts(ctx, k8sClient, otherKey, 0, 1)
			waitPendingWorkloadsAndNextSecond(otherKey, 1)

			SetDeploymentCPU(ctx, k8sClient, webKey, "600m")
			env.checkpoint("SC10", "final", []string{"web", "other"}, tracker, expectSC10Final)
		})

		ginkgo.It(specName("SC11", "higher-priority Job preempts web and web recovers after Job finishes"), func() {
			env := setupScenario(mode, defaultF1("2"), nil)
			web := env.newWeb().Obj()
			behavioral.MustCreate(ctx, k8sClient, web)
			webKey := client.ObjectKeyFromObject(web)

			ExpectRolloutComplete(ctx, k8sClient, webKey)
			tracker := env.startWebTracker()

			highWPC := env.createWPC("high", 1000)
			job := testingjob.MakeJob("batch", env.ns.Name).
				Queue(kueue.LocalQueueName(env.lq.Name)).
				WorkloadPriorityClass(highWPC.Name).
				Parallelism(4).
				Completions(4).
				Request(corev1.ResourceCPU, "500m").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)
			jobKey := client.ObjectKeyFromObject(job)

			env.checkpoint("SC11", "a", []string{"web"}, tracker, expectSC11A)

			FinishJob(ctx, k8sClient, jobKey)
			env.checkpoint("SC11", "b", []string{"web"}, tracker, expectSC11B)
		})

		ginkgo.It(specName("SC12", "PartialPreemption: higher-priority Job preempts half of web"), func() {
			env := setupScenario(mode, defaultF1("2"), map[featuregate.Feature]bool{
				features.PartialPreemption: true,
			})
			webBuilder := env.newWeb()
			if mode != ModeToday {
				webBuilder.
					Annotation(constants.PartialPreemptionAnnotation, "true").
					Annotation(constants.PodSetPartialPreemptionMinRetainedCountAnnotation, "2")
			}
			web := webBuilder.Obj()
			behavioral.MustCreate(ctx, k8sClient, web)
			webKey := client.ObjectKeyFromObject(web)

			ExpectRolloutComplete(ctx, k8sClient, webKey)
			tracker := env.startWebTracker()

			highWPC := env.createWPC("high", 1000)
			job := testingjob.MakeJob("batch", env.ns.Name).
				Queue(kueue.LocalQueueName(env.lq.Name)).
				WorkloadPriorityClass(highWPC.Name).
				Parallelism(2).
				Completions(2).
				Request(corev1.ResourceCPU, "500m").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)
			jobKey := client.ObjectKeyFromObject(job)

			env.checkpoint("SC12", "a", []string{"web"}, tracker, expectSC12A)

			FinishJob(ctx, k8sClient, jobKey)
			env.checkpoint("SC12", "b", []string{"web"}, tracker, expectSC12B)
		})

		ginkgo.It(specName("SC13", "rollout with maxSurge 1 changing image and priority low -> high"), func() {
			env := setupScenario(mode, defaultF1("2"), nil)
			lowWPC := env.createWPC("low", 100)
			highWPC := env.createWPC("high", 1000)

			web := env.newWeb().
				RollingUpdate(1, 0).
				PriorityClass(lowWPC.Name).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, web)
			webKey := client.ObjectKeyFromObject(web)

			ExpectRolloutComplete(ctx, k8sClient, webKey)
			tracker := env.startWebTracker()

			UpdateDeployment(ctx, k8sClient, webKey, func(d *appsv1.Deployment) {
				d.Spec.Template.Spec.Containers[0].Image = "app:v2"
				if d.Labels == nil {
					d.Labels = map[string]string{}
				}
				d.Labels[controllerconstants.WorkloadPriorityClassLabel] = highWPC.Name
			})
			env.checkpoint("SC13", "final", []string{"web"}, tracker, expectSC13Final)
		})

		ginkgo.It(specName("SC14", "two flavors: rollout with maxSurge 1, maxUnavailable 0 when f1 is full"), func() {
			env := setupScenario(mode, []flavorQuotaSpec{
				{shortName: "f1", cpu: "2"},
				{shortName: "f2", cpu: "2"},
			}, nil)
			web := env.newWeb().RollingUpdate(1, 0).Obj()
			behavioral.MustCreate(ctx, k8sClient, web)
			webKey := client.ObjectKeyFromObject(web)

			ExpectRolloutComplete(ctx, k8sClient, webKey)
			ExpectClusterQueueUsedQuota(ctx, k8sClient, env.cq.Name, kueue.ResourceFlavorReference(env.flavors[0].ActualName), corev1.ResourceCPU, "2")
			tracker := env.startWebTracker()

			SetDeploymentImage(ctx, k8sClient, webKey, "app:v2")
			env.checkpoint("SC14", "final", []string{"web"}, tracker, expectSC14Final)
		})

		ginkgo.It(specName("SC15", "two flavors: web on fallback f2 increases CPU after f1 frees up"), func() {
			env := setupScenario(mode, []flavorQuotaSpec{
				{shortName: "f1", cpu: "1"},
				{shortName: "f2", cpu: "2400m"},
			}, nil)

			blocker := env.newCompeting("blocker", 2, "500m").Obj()
			behavioral.MustCreate(ctx, k8sClient, blocker)
			blockerKey := client.ObjectKeyFromObject(blocker)
			ExpectRolloutComplete(ctx, k8sClient, blockerKey)
			ExpectClusterQueueUsedQuota(ctx, k8sClient, env.cq.Name, kueue.ResourceFlavorReference(env.flavors[0].ActualName), corev1.ResourceCPU, "1")

			web := env.newWeb().Obj()
			behavioral.MustCreate(ctx, k8sClient, web)
			webKey := client.ObjectKeyFromObject(web)
			ExpectRolloutComplete(ctx, k8sClient, webKey)
			ExpectClusterQueueUsedQuota(ctx, k8sClient, env.cq.Name, kueue.ResourceFlavorReference(env.flavors[1].ActualName), corev1.ResourceCPU, "2")
			tracker := env.startWebTracker()

			DeleteDeployment(ctx, k8sClient, blockerKey)
			ExpectClusterQueueUsedQuota(ctx, k8sClient, env.cq.Name, kueue.ResourceFlavorReference(env.flavors[0].ActualName), corev1.ResourceCPU, "0")

			SetDeploymentCPU(ctx, k8sClient, webKey, "600m")
			env.checkpoint("SC15", "final", []string{"web"}, tracker, expectSC15Final)
		})

		ginkgo.It(specName("SC16", "broken rollout held back by fake kubelet, then rolled back"), func() {
			env := setupScenario(mode, defaultF1("2"), nil)
			web := env.newWeb().Obj()
			behavioral.MustCreate(ctx, k8sClient, web)
			webKey := client.ObjectKeyFromObject(web)

			ExpectRolloutComplete(ctx, k8sClient, webKey)
			tracker := env.startWebTracker()

			release := fakeKubelet.HoldBack(HasImage("app:broken"))
			ginkgo.DeferCleanup(release)

			SetDeploymentImage(ctx, k8sClient, webKey, "app:broken")
			env.checkpoint("SC16", "a", []string{"web"}, tracker, expectSC16A)

			RollbackDeployment(ctx, k8sClient, webKey)
			env.checkpoint("SC16", "b", []string{"web"}, tracker, expectSC16B)

			var freshWeb appsv1.Deployment
			gomega.Expect(k8sClient.Get(ctx, webKey, &freshWeb)).To(gomega.Succeed())
			pods, err := ObserveDeploymentPods(ctx, k8sClient, &freshWeb)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(pods.All).To(gomega.HaveLen(4))
			for _, p := range pods.All {
				gomega.Expect(p.Image).To(gomega.Equal("app:v1"))
			}
		})
	}
})
