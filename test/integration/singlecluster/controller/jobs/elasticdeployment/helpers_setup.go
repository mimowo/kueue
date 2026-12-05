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
	"maps"
	"slices"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

const (
	defaultContainerName = "app"
	defaultImage         = "app:v1"
)

// FlavorSpec describes one flavor in a ClusterQueue for CreateClusterQueue.
type FlavorSpec struct {
	Name        string
	NodeLabels  map[string]string
	Tolerations []corev1.Toleration
	Quotas      corev1.ResourceList
}

// DefaultPreemption returns the preemption policy used across KEP-6334 scenarios
// (withinClusterQueue: LowerPriority).
func DefaultPreemption() kueue.ClusterQueuePreemption {
	return kueue.ClusterQueuePreemption{
		WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
	}
}

// CreateResourceFlavor creates a ResourceFlavor with the given node labels and
// optional tolerations.
func CreateResourceFlavor(
	ctx context.Context,
	c client.Client,
	name string,
	nodeLabels map[string]string,
	tolerations ...corev1.Toleration,
) *kueue.ResourceFlavor {
	ginkgo.GinkgoHelper()
	w := utiltestingapi.MakeResourceFlavor(name)
	for _, k := range slices.Sorted(maps.Keys(nodeLabels)) {
		w.NodeLabel(k, nodeLabels[k])
	}
	for _, t := range tolerations {
		w.Toleration(t)
	}
	rf := w.Obj()
	behavioral.MustCreate(ctx, c, rf)
	return rf
}

// CreateClusterQueue creates a ClusterQueue with one ResourceGroup covering all
// resources declared across flavors and waits until it becomes Active.
// Referenced ResourceFlavors should already exist (use CreateResourceFlavor).
func CreateClusterQueue(
	ctx context.Context,
	c client.Client,
	name string,
	preemption kueue.ClusterQueuePreemption,
	flavors ...FlavorSpec,
) *kueue.ClusterQueue {
	ginkgo.GinkgoHelper()
	resourceSet := sets.New[corev1.ResourceName]()
	for _, f := range flavors {
		for r := range f.Quotas {
			resourceSet.Insert(r)
		}
	}
	covered := slices.Sorted(maps.Keys(resourceSet))

	flavorQuotas := make([]kueue.FlavorQuotas, 0, len(flavors))
	for _, f := range flavors {
		resQuotas := make([]kueue.ResourceQuota, 0, len(covered))
		for _, resName := range covered {
			qty := f.Quotas[resName]
			resQuotas = append(resQuotas, kueue.ResourceQuota{
				Name:         resName,
				NominalQuota: qty,
			})
		}
		flavorQuotas = append(flavorQuotas, kueue.FlavorQuotas{
			Name:      kueue.ResourceFlavorReference(f.Name),
			Resources: resQuotas,
		})
	}

	cq := utiltestingapi.MakeClusterQueue(name).
		ResourceGroup(flavorQuotas...).
		Preemption(preemption).
		Obj()
	behavioral.CreateClusterQueuesAndWaitForActive(ctx, c, cq)
	return cq
}

// CreateLocalQueue creates a LocalQueue pointing at clusterQueue and waits
// until it becomes Active.
func CreateLocalQueue(ctx context.Context, c client.Client, name, namespace, clusterQueue string) *kueue.LocalQueue {
	ginkgo.GinkgoHelper()
	lq := utiltestingapi.MakeLocalQueue(name, namespace).ClusterQueue(clusterQueue).Obj()
	behavioral.CreateLocalQueuesAndWaitForActive(ctx, c, lq)
	return lq
}

// CreateWorkloadPriorityClass creates a WorkloadPriorityClass with the given value.
func CreateWorkloadPriorityClass(ctx context.Context, c client.Client, name string, value int32) *kueue.WorkloadPriorityClass {
	ginkgo.GinkgoHelper()
	wpc := utiltestingapi.MakeWorkloadPriorityClass(name).PriorityValue(value).Obj()
	behavioral.MustCreate(ctx, c, wpc)
	return wpc
}

// DeploymentBuilder constructs apps/v1 Deployments for integration tests.
type DeploymentBuilder struct {
	dep appsv1.Deployment
}

// NewDeployment creates a DeploymentBuilder with 1 replica, a single container
// named "app" using image "app:v1", and a matching app=<name> selector.
func NewDeployment(name, namespace string) *DeploymentBuilder {
	return &DeploymentBuilder{
		dep: appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
			},
			Spec: appsv1.DeploymentSpec{
				Replicas: new(int32(1)),
				Selector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"app": name},
				},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{"app": name},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  defaultContainerName,
								Image: defaultImage,
							},
						},
					},
				},
			},
		},
	}
}

func (b *DeploymentBuilder) Replicas(n int32) *DeploymentBuilder {
	b.dep.Spec.Replicas = new(n)
	return b
}

func (b *DeploymentBuilder) CPU(qty string) *DeploymentBuilder {
	return b.Request(corev1.ResourceCPU, qty)
}

func (b *DeploymentBuilder) Request(res corev1.ResourceName, qty string) *DeploymentBuilder {
	c := &b.dep.Spec.Template.Spec.Containers[0]
	if c.Resources.Requests == nil {
		c.Resources.Requests = corev1.ResourceList{}
	}
	c.Resources.Requests[res] = resource.MustParse(qty)
	return b
}

func (b *DeploymentBuilder) Image(image string) *DeploymentBuilder {
	b.dep.Spec.Template.Spec.Containers[0].Image = image
	return b
}

func (b *DeploymentBuilder) RollingUpdate(maxSurge, maxUnavailable int32) *DeploymentBuilder {
	b.dep.Spec.Strategy = appsv1.DeploymentStrategy{
		Type: appsv1.RollingUpdateDeploymentStrategyType,
		RollingUpdate: &appsv1.RollingUpdateDeployment{
			MaxSurge:       new(intstr.FromInt32(maxSurge)),
			MaxUnavailable: new(intstr.FromInt32(maxUnavailable)),
		},
	}
	return b
}

func (b *DeploymentBuilder) Recreate() *DeploymentBuilder {
	b.dep.Spec.Strategy = appsv1.DeploymentStrategy{
		Type: appsv1.RecreateDeploymentStrategyType,
	}
	return b
}

func (b *DeploymentBuilder) Queue(localQueue string) *DeploymentBuilder {
	return b.Label(controllerconstants.QueueLabel, localQueue)
}

func (b *DeploymentBuilder) PriorityClass(wpcName string) *DeploymentBuilder {
	return b.Label(controllerconstants.WorkloadPriorityClassLabel, wpcName)
}

func (b *DeploymentBuilder) Label(k, v string) *DeploymentBuilder {
	if b.dep.Labels == nil {
		b.dep.Labels = make(map[string]string)
	}
	b.dep.Labels[k] = v
	return b
}

func (b *DeploymentBuilder) Annotation(k, v string) *DeploymentBuilder {
	if b.dep.Annotations == nil {
		b.dep.Annotations = make(map[string]string)
	}
	b.dep.Annotations[k] = v
	return b
}

func (b *DeploymentBuilder) NodeSelector(sel map[string]string) *DeploymentBuilder {
	b.dep.Spec.Template.Spec.NodeSelector = maps.Clone(sel)
	return b
}

func (b *DeploymentBuilder) PodLabel(k, v string) *DeploymentBuilder {
	if b.dep.Spec.Template.Labels == nil {
		b.dep.Spec.Template.Labels = make(map[string]string)
	}
	b.dep.Spec.Template.Labels[k] = v
	return b
}

func (b *DeploymentBuilder) PodAnnotation(k, v string) *DeploymentBuilder {
	if b.dep.Spec.Template.Annotations == nil {
		b.dep.Spec.Template.Annotations = make(map[string]string)
	}
	b.dep.Spec.Template.Annotations[k] = v
	return b
}

func (b *DeploymentBuilder) Obj() *appsv1.Deployment {
	return b.dep.DeepCopy()
}

// UpdateDeployment fetches the latest Deployment, applies mutate, and updates it,
// retrying on conflicts until the update succeeds.
func UpdateDeployment(
	ctx context.Context,
	c client.Client,
	key types.NamespacedName,
	mutate func(*appsv1.Deployment),
) *appsv1.Deployment {
	ginkgo.GinkgoHelper()
	var updated appsv1.Deployment
	gomega.Eventually(func(g gomega.Gomega) {
		g.Expect(c.Get(ctx, key, &updated)).To(gomega.Succeed())
		mutate(&updated)
		g.Expect(c.Update(ctx, &updated)).To(gomega.Succeed())
	}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed(), behavioral.AssertMsg("Failed to update Deployment", &updated))
	return &updated
}

// ScaleDeployment updates spec.replicas on the named Deployment.
func ScaleDeployment(ctx context.Context, c client.Client, key types.NamespacedName, replicas int32) *appsv1.Deployment {
	ginkgo.GinkgoHelper()
	return UpdateDeployment(ctx, c, key, func(d *appsv1.Deployment) {
		d.Spec.Replicas = new(replicas)
	})
}

// SetDeploymentImage updates the first container's image on the named Deployment.
func SetDeploymentImage(ctx context.Context, c client.Client, key types.NamespacedName, image string) *appsv1.Deployment {
	ginkgo.GinkgoHelper()
	return UpdateDeployment(ctx, c, key, func(d *appsv1.Deployment) {
		d.Spec.Template.Spec.Containers[0].Image = image
	})
}

// SetDeploymentCPU updates the first container's CPU request on the named Deployment.
func SetDeploymentCPU(ctx context.Context, c client.Client, key types.NamespacedName, cpu string) *appsv1.Deployment {
	ginkgo.GinkgoHelper()
	qty := resource.MustParse(cpu)
	return UpdateDeployment(ctx, c, key, func(d *appsv1.Deployment) {
		if d.Spec.Template.Spec.Containers[0].Resources.Requests == nil {
			d.Spec.Template.Spec.Containers[0].Resources.Requests = corev1.ResourceList{}
		}
		d.Spec.Template.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU] = qty
	})
}

// SetDeploymentNodeSelector replaces spec.template.spec.nodeSelector on the named Deployment.
func SetDeploymentNodeSelector(ctx context.Context, c client.Client, key types.NamespacedName, selector map[string]string) *appsv1.Deployment {
	ginkgo.GinkgoHelper()
	return UpdateDeployment(ctx, c, key, func(d *appsv1.Deployment) {
		d.Spec.Template.Spec.NodeSelector = maps.Clone(selector)
	})
}

// RollbackDeployment restores the Pod template of the highest ReplicaSet revision
// strictly lower than the current revision, matching kubectl rollout undo.
func RollbackDeployment(ctx context.Context, c client.Client, key types.NamespacedName) *appsv1.Deployment {
	ginkgo.GinkgoHelper()
	var dep appsv1.Deployment
	gomega.Expect(c.Get(ctx, key, &dep)).To(gomega.Succeed())

	rss, err := ListDeploymentReplicaSets(ctx, c, &dep)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	gomega.Expect(len(rss)).To(gomega.BeNumerically(">=", 2), "need at least two ReplicaSet revisions to roll back %s", key)

	prev := rss[len(rss)-2]
	return RollbackDeploymentToRevision(ctx, c, key, prev.Revision)
}

// RollbackDeploymentToRevision restores the Pod template from the ReplicaSet with
// the given deployment.kubernetes.io/revision number.
func RollbackDeploymentToRevision(ctx context.Context, c client.Client, key types.NamespacedName, targetRevision int64) *appsv1.Deployment {
	ginkgo.GinkgoHelper()
	var dep appsv1.Deployment
	gomega.Expect(c.Get(ctx, key, &dep)).To(gomega.Succeed())

	rss, err := ListDeploymentReplicaSets(ctx, c, &dep)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	var target *appsv1.ReplicaSet
	for i := range rss {
		if rss[i].Revision == targetRevision {
			target = &rss[i].ReplicaSet
			break
		}
	}
	gomega.Expect(target).NotTo(gomega.BeNil(), "ReplicaSet revision %d not found for Deployment %s", targetRevision, key)

	restored := target.Spec.Template.DeepCopy()
	delete(restored.Labels, appsv1.DefaultDeploymentUniqueLabelKey)

	return UpdateDeployment(ctx, c, key, func(d *appsv1.Deployment) {
		d.Spec.Template = *restored.DeepCopy()
	})
}

// DeleteDeployment deletes a Deployment along with its owned ReplicaSets and Pods,
// standing in for Kubernetes owner-reference garbage collection in envtest.
// Objects are deleted top-down (Deployment -> ReplicaSets -> Pods) so the
// in-process Deployment and ReplicaSet controllers do not recreate children.
func DeleteDeployment(ctx context.Context, c client.Client, key types.NamespacedName) {
	ginkgo.GinkgoHelper()
	var dep appsv1.Deployment
	err := c.Get(ctx, key, &dep)
	if apierrors.IsNotFound(err) {
		return
	}
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	depUID := dep.UID
	rsUIDs := sets.New[types.UID]()

	// Record existing ReplicaSets before deleting the Deployment.
	var initialRSList appsv1.ReplicaSetList
	gomega.Expect(c.List(ctx, &initialRSList, client.InNamespace(key.Namespace))).To(gomega.Succeed())
	for i := range initialRSList.Items {
		if isOwnedByUID(&initialRSList.Items[i], depUID) {
			rsUIDs.Insert(initialRSList.Items[i].UID)
		}
	}

	gomega.Expect(client.IgnoreNotFound(c.Delete(ctx, &dep))).To(gomega.Succeed())
	gomega.Eventually(func(g gomega.Gomega) {
		g.Expect(c.Get(ctx, key, &appsv1.Deployment{})).To(utiltesting.BeNotFoundError())
	}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

	// Delete ReplicaSets owned by this Deployment and wait until none remain.
	gomega.Eventually(func(g gomega.Gomega) {
		var rsList appsv1.ReplicaSetList
		g.Expect(c.List(ctx, &rsList, client.InNamespace(key.Namespace))).To(gomega.Succeed())
		remaining := 0
		for i := range rsList.Items {
			rs := &rsList.Items[i]
			if !isOwnedByUID(rs, depUID) {
				continue
			}
			rsUIDs.Insert(rs.UID)
			remaining++
			g.Expect(client.IgnoreNotFound(c.Delete(ctx, rs))).To(gomega.Succeed())
		}
		g.Expect(remaining).To(gomega.Equal(0))
	}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

	// Delete Pods owned by any of those ReplicaSets and wait until none remain.
	gomega.Eventually(func(g gomega.Gomega) {
		var podList corev1.PodList
		g.Expect(c.List(ctx, &podList, client.InNamespace(key.Namespace))).To(gomega.Succeed())
		remaining := 0
		for i := range podList.Items {
			pod := &podList.Items[i]
			if !isOwnedByAnyUID(pod, rsUIDs) {
				continue
			}
			remaining++
			if controllerutil.RemoveFinalizer(pod, podconstants.PodFinalizer) {
				g.Expect(client.IgnoreNotFound(c.Update(ctx, pod))).To(gomega.Succeed())
			}
			g.Expect(client.IgnoreNotFound(c.Delete(ctx, pod))).To(gomega.Succeed())
		}
		g.Expect(remaining).To(gomega.Equal(0))
	}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
}

// CleanupNamespace removes Deployments and ReplicaSets top-down before calling
// behavioral.DeleteNamespace so the in-process controllers stop reconciling
// before the namespace terminates.
func CleanupNamespace(ctx context.Context, c client.Client, ns *corev1.Namespace) {
	ginkgo.GinkgoHelper()
	if ns == nil {
		return
	}

	gomega.Eventually(func(g gomega.Gomega) {
		g.Expect(client.IgnoreNotFound(c.DeleteAllOf(ctx, &appsv1.Deployment{}, client.InNamespace(ns.Name)))).To(gomega.Succeed())
		var list appsv1.DeploymentList
		g.Expect(c.List(ctx, &list, client.InNamespace(ns.Name))).To(gomega.Succeed())
		g.Expect(list.Items).To(gomega.BeEmpty())
	}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

	gomega.Eventually(func(g gomega.Gomega) {
		g.Expect(client.IgnoreNotFound(c.DeleteAllOf(ctx, &appsv1.ReplicaSet{}, client.InNamespace(ns.Name)))).To(gomega.Succeed())
		var list appsv1.ReplicaSetList
		g.Expect(c.List(ctx, &list, client.InNamespace(ns.Name))).To(gomega.Succeed())
		g.Expect(list.Items).To(gomega.BeEmpty())
	}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

	gomega.Expect(behavioral.DeleteNamespace(ctx, c, ns)).To(gomega.Succeed())
}

func isOwnedByUID(obj metav1.Object, uid types.UID) bool {
	return slices.ContainsFunc(obj.GetOwnerReferences(), func(ref metav1.OwnerReference) bool {
		return ref.UID == uid
	})
}

func isOwnedByAnyUID(obj metav1.Object, uids sets.Set[types.UID]) bool {
	return slices.ContainsFunc(obj.GetOwnerReferences(), func(ref metav1.OwnerReference) bool {
		return uids.Has(ref.UID)
	})
}
