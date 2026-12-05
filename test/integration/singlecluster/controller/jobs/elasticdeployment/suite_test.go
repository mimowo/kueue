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
	"sync"
	"testing"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/informers"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	k8sdeployment "k8s.io/kubernetes/pkg/controller/deployment"
	k8sreplicaset "k8s.io/kubernetes/pkg/controller/replicaset"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/core"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/controller/elasticjobs"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	jobcontrollers "sigs.k8s.io/kueue/pkg/controller/jobs"
	deploymentcontroller "sigs.k8s.io/kueue/pkg/controller/jobs/deployment"
	batchjob "sigs.k8s.io/kueue/pkg/controller/jobs/job"
	podcontroller "sigs.k8s.io/kueue/pkg/controller/jobs/pod"
	"sigs.k8s.io/kueue/pkg/controller/unscheduledpods"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/scheduler"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
	"sigs.k8s.io/kueue/pkg/util/kubeversion"
	"sigs.k8s.io/kueue/pkg/util/waitforpodsready"
	"sigs.k8s.io/kueue/pkg/webhooks"
	"sigs.k8s.io/kueue/test/integration/framework"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var (
	cfg                 *rest.Config
	k8sClient           client.Client
	kubeClient          clientset.Interface
	ctx                 context.Context
	fwk                 *framework.Framework
	fakeKubelet         *FakeKubelet
	stopKubeControllers func()
)

// defaultEnabledFrameworks lists the Kueue job integrations enabled by this suite.
// Enabling deployment, pod, and batch/job mirrors production wiring for KEP-6334
// scenarios (including higher-priority batch/v1 Jobs preempting Deployments).
var defaultEnabledFrameworks = []string{
	deploymentcontroller.FrameworkName,
	podcontroller.FrameworkName,
	batchjob.FrameworkName,
}

func TestAPIs(t *testing.T) {
	behavioral.RunSuite(t, "Elastic Deployment Controller Suite")
}

var _ = ginkgo.BeforeSuite(func() {
	fwk = &framework.Framework{
		WebhookPath: behavioral.WebhookPath,
	}
	cfg = fwk.Init()
	ctx, k8sClient = fwk.SetupClient(cfg)

	stopKubeControllers = startKubeControllers(ctx, cfg)

	fkCfg := rest.CopyConfig(cfg)
	fkCfg.QPS = 100
	fkCfg.Burst = 200
	kubeClient = clientset.NewForConfigOrDie(rest.AddUserAgent(fkCfg, "elasticdeployment-test"))
	fkClient := clientset.NewForConfigOrDie(rest.AddUserAgent(fkCfg, "fake-kubelet"))
	fakeKubelet = NewFakeKubelet(fkClient)
	gomega.Expect(fakeKubelet.Start(ctx)).To(gomega.Succeed())
})

var _ = ginkgo.AfterSuite(func() {
	if fakeKubelet != nil {
		fakeKubelet.Stop()
	}
	if stopKubeControllers != nil {
		stopKubeControllers()
	}
	fwk.Teardown()
})

// startKubeControllers runs the real Kubernetes DeploymentController and
// ReplicaSetController in-process against the envtest API server.
func startKubeControllers(parentCtx context.Context, restCfg *rest.Config) func() {
	ginkgo.GinkgoHelper()
	ctrlCtx, cancel := context.WithCancel(parentCtx)

	config := rest.CopyConfig(restCfg)
	config.QPS = 100
	config.Burst = 200

	informerClient := clientset.NewForConfigOrDie(rest.AddUserAgent(config, "kube-controllers-informers"))
	informerFactory := informers.NewSharedInformerFactory(informerClient, 12*time.Hour)

	dc, err := k8sdeployment.NewDeploymentController(
		ctrlCtx,
		informerFactory.Apps().V1().Deployments(),
		informerFactory.Apps().V1().ReplicaSets(),
		informerFactory.Core().V1().Pods(),
		clientset.NewForConfigOrDie(rest.AddUserAgent(config, "deployment-controller")),
	)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	rs := k8sreplicaset.NewReplicaSetController(
		ctrlCtx,
		informerFactory.Apps().V1().ReplicaSets(),
		informerFactory.Core().V1().Pods(),
		clientset.NewForConfigOrDie(rest.AddUserAgent(config, "replicaset-controller")),
		k8sreplicaset.BurstReplicas,
	)

	informerFactory.Start(ctrlCtx.Done())
	informerFactory.WaitForCacheSync(ctrlCtx.Done())

	var wg sync.WaitGroup
	wg.Go(func() {
		dc.Run(ctrlCtx, 2)
	})
	wg.Go(func() {
		rs.Run(ctrlCtx, 2)
	})

	return func() {
		cancel()
		wg.Wait()
		informerFactory.Shutdown()
	}
}

// managerSetup wires Kueue's core controllers, generic job-framework integrations,
// elastic-job ungater, webhooks, and scheduler in the same order as
// cmd/kueue/app/server.go. Any prototype reconciler or webhook registered through
// pkg/controller/jobs (IntegrationCallbacks, including NewAdditionalReconcilers)
// is picked up automatically.
//
// If a prototype needs extra controllers or indexers that do not fit
// IntegrationCallbacks, register them in the PROTOTYPE EXTENSION POINT below
// or pass an extraSetup callback.
func managerSetup(
	configuration *configapi.Configuration,
	extraSetup func(context.Context, manager.Manager, []jobframework.Option),
	opts ...jobframework.Option,
) framework.ManagerSetup {
	ginkgo.GinkgoHelper()
	return func(ctx context.Context, mgr manager.Manager) {
		cfgCopy := &configapi.Configuration{}
		if configuration != nil {
			configuration.DeepCopyInto(cfgCopy)
		}
		if cfgCopy.Integrations == nil {
			cfgCopy.Integrations = &configapi.Integrations{}
		}
		if len(cfgCopy.Integrations.Frameworks) == 0 {
			cfgCopy.Integrations.Frameworks = append([]string(nil), defaultEnabledFrameworks...)
		}
		mgr.GetScheme().Default(cfgCopy)

		integrationManager := jobcontrollers.NewIntegrationManager()

		var indexerOpts []indexer.Option
		if waitforpodsready.PodsScheduledTrackingEnabled(cfgCopy.WaitForPodsReady) {
			indexerOpts = append(indexerOpts, indexer.WithPodWorkloadSliceNameIndex())
		}
		gomega.Expect(indexer.Setup(ctx, mgr.GetFieldIndexer(), indexerOpts...)).To(gomega.Succeed())
		gomega.Expect(integrationManager.SetupIndexes(
			ctx,
			mgr.GetFieldIndexer(),
			jobframework.WithIntegrationManager(integrationManager),
			jobframework.WithEnabledFrameworks(cfgCopy.Integrations.Frameworks),
		)).To(gomega.Succeed())

		discoveryClient, err := discovery.NewDiscoveryClientForConfig(mgr.GetConfig())
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		serverVersionFetcher := kubeversion.NewServerVersionFetcher(discoveryClient)
		gomega.Expect(mgr.Add(serverVersionFetcher)).To(gomega.Succeed())
		gomega.Expect(serverVersionFetcher.FetchServerVersion()).To(gomega.Succeed())

		lqMetrics, err := metrics.NewLocalQueueMetricsConfig(cfgCopy.Metrics.LocalQueueMetrics)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		customLabels := metrics.NewCustomLabels(cfgCopy.Metrics.CustomLabels)
		preemptionExpectations := preemptexpectations.New()

		cCache := schdcache.New(
			mgr.GetClient(),
			schdcache.WithLocalQueueMetrics(lqMetrics),
			schdcache.WithCustomLabels(customLabels),
		)
		queues := integration.NewManager(
			ctx,
			mgr.GetClient(),
			cCache,
			qcache.WithPreemptionExpectations(preemptionExpectations),
			qcache.WithLocalQueueMetrics(lqMetrics),
			qcache.WithCustomLabels(customLabels),
		)

		failedCtrl, err := core.SetupControllers(
			mgr,
			queues,
			cCache,
			cfgCopy,
			core.SetupControllersOpts{
				PreemptionExpectations: preemptionExpectations,
				CustomLabels:           customLabels,
			},
		)
		gomega.Expect(err).ToNot(gomega.HaveOccurred(), "controller", failedCtrl)

		if features.Enabled(features.ElasticJobsViaWorkloadSlices) {
			failedCtrl, err = elasticjobs.SetupWithManager(mgr, cfgCopy, nil, customLabels)
			gomega.Expect(err).ToNot(gomega.HaveOccurred(), "ElasticJobUngater controller", failedCtrl)
		}

		if waitforpodsready.PodsScheduledTrackingEnabled(cfgCopy.WaitForPodsReady) {
			failedCtrl, err = unscheduledpods.NewTracker(mgr.GetClient(), nil, cfgCopy.WaitForPodsReady).SetupWithManager(mgr, cfgCopy)
			gomega.Expect(err).ToNot(gomega.HaveOccurred(), "controller", failedCtrl)
		}

		labelKeysToCopy, annotationsToCopy := jobframework.KeysToCopy(ginkgo.GinkgoLogr, cfgCopy)
		nsSelector, err := metav1.LabelSelectorAsSelector(cfgCopy.ManagedJobsNamespaceSelector)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		jfOpts := []jobframework.Option{
			jobframework.WithIntegrationManager(integrationManager),
			jobframework.WithManageJobsWithoutQueueName(cfgCopy.ManageJobsWithoutQueueName),
			jobframework.WithWaitForPodsReady(cfgCopy.WaitForPodsReady),
			jobframework.WithKubeServerVersion(serverVersionFetcher),
			jobframework.WithEnabledFrameworks(cfgCopy.Integrations.Frameworks),
			jobframework.WithEnabledExternalFrameworks(cfgCopy.Integrations.ExternalFrameworks),
			jobframework.WithManagerName(constants.KueueName),
			jobframework.WithLabelKeysToCopy(labelKeysToCopy),
			jobframework.WithAnnotationsToCopy(annotationsToCopy),
			jobframework.WithCache(cCache),
			jobframework.WithQueues(queues),
			jobframework.WithObjectRetentionPolicies(cfgCopy.ObjectRetentionPolicies),
			jobframework.WithCustomLabels(customLabels),
			jobframework.WithManagedJobsNamespaceSelector(nsSelector),
		}
		jfOpts = append(jfOpts, opts...)

		gomega.Expect(integrationManager.SetupControllers(ctx, mgr, ginkgo.GinkgoLogr, jfOpts...)).To(gomega.Succeed())

		// PROTOTYPE EXTENSION POINT:
		// Reconcilers and webhooks registered via pkg/controller/jobs
		// IntegrationCallbacks (including NewAdditionalReconcilers) are already
		// wired above. Prototypes that need additional controllers or indexers
		// outside IntegrationCallbacks can register them here or via extraSetup.
		if extraSetup != nil {
			extraSetup(ctx, mgr, jfOpts)
		}

		failedWebhook, err := webhooks.Setup(mgr, nil)
		gomega.Expect(err).ToNot(gomega.HaveOccurred(), "webhook", failedWebhook)

		sched := scheduler.New(
			queues,
			cCache,
			mgr.GetClient(),
			mgr.GetEventRecorder(constants.AdmissionName),
			scheduler.WithPreemptionExpectations(preemptionExpectations),
			scheduler.WithCustomLabels(customLabels),
		)
		gomega.Expect(mgr.Add(sched)).To(gomega.Succeed())
	}
}
