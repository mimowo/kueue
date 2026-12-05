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

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
)

// PodPredicate returns true if a Pod matches a condition (for example, to hold
// it back in FakeKubelet).
type PodPredicate func(*corev1.Pod) bool

// HasImage matches any Pod that has a container with the given image.
func HasImage(image string) PodPredicate {
	return func(pod *corev1.Pod) bool {
		return slices.ContainsFunc(pod.Spec.Containers, func(c corev1.Container) bool {
			return c.Image == image
		})
	}
}

// InNamespace matches any Pod in the given namespace.
func InNamespace(namespace string) PodPredicate {
	return func(pod *corev1.Pod) bool {
		return pod.Namespace == namespace
	}
}

// FakeKubelet watches Pods and transitions non-terminating Pods with no
// scheduling gates to Running and Ready so the real Deployment and ReplicaSet
// controllers observe them as available.
//
// FakeKubelet intentionally never sets spec.nodeName. Without a node binding
// (and without finalizers), kube-apiserver completes Pod deletion immediately
// instead of waiting for a real kubelet termination handshake. One consequence:
// helpers that check pod.Spec.NodeName != "" (such as pkg/util/pod.IsScheduled)
// report false unless a test binds the Pod itself.
type FakeKubelet struct {
	client          kubernetes.Interface
	informerFactory informers.SharedInformerFactory
	podLister       corev1listers.PodLister
	queue           workqueue.TypedRateLimitingInterface[types.NamespacedName]

	mu         sync.Mutex
	paused     bool
	nextRuleID uint64
	holdBacks  map[uint64]PodPredicate
	cancel     context.CancelFunc
	wg         sync.WaitGroup
	started    bool
}

// NewFakeKubelet constructs a FakeKubelet backed by the given clientset.
func NewFakeKubelet(client kubernetes.Interface) *FakeKubelet {
	return &FakeKubelet{
		client:    client,
		holdBacks: make(map[uint64]PodPredicate),
	}
}

// Start begins watching Pods and driving ungated Pods to Running/Ready.
// Call Stop to shut down workers and informers cleanly.
func (f *FakeKubelet) Start(ctx context.Context) error {
	f.mu.Lock()
	if f.started {
		f.mu.Unlock()
		return nil
	}
	runCtx, cancel := context.WithCancel(ctx)
	f.cancel = cancel
	f.informerFactory = informers.NewSharedInformerFactory(f.client, 0)
	podInformer := f.informerFactory.Core().V1().Pods()
	f.podLister = podInformer.Lister()
	f.queue = workqueue.NewTypedRateLimitingQueueWithConfig(
		workqueue.DefaultTypedControllerRateLimiter[types.NamespacedName](),
		workqueue.TypedRateLimitingQueueConfig[types.NamespacedName]{Name: "fake-kubelet"},
	)

	enqueue := func(obj any) {
		pod, ok := obj.(*corev1.Pod)
		if !ok {
			if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
				pod, ok = tombstone.Obj.(*corev1.Pod)
				if !ok {
					return
				}
			} else {
				return
			}
		}
		f.queue.Add(types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name})
	}

	if _, err := podInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: enqueue,
		UpdateFunc: func(_, newObj any) {
			enqueue(newObj)
		},
	}); err != nil {
		cancel()
		f.mu.Unlock()
		return fmt.Errorf("register fake kubelet event handler: %w", err)
	}

	f.informerFactory.Start(runCtx.Done())
	f.started = true
	f.mu.Unlock()

	if !cache.WaitForCacheSync(runCtx.Done(), podInformer.Informer().HasSynced) {
		f.Stop()
		return fmt.Errorf("wait for fake kubelet pod cache sync: %w", runCtx.Err())
	}

	for range 2 {
		f.wg.Go(func() {
			f.runWorker(runCtx)
		})
	}
	return nil
}

// Stop stops the FakeKubelet workers and informer factory. Safe to call multiple times.
func (f *FakeKubelet) Stop() {
	f.mu.Lock()
	if !f.started {
		f.mu.Unlock()
		return
	}
	cancel := f.cancel
	queue := f.queue
	factory := f.informerFactory
	f.started = false
	f.mu.Unlock()

	cancel()
	queue.ShutDown()
	f.wg.Wait()
	factory.Shutdown()
}

// Pause stops FakeKubelet from marking any further Pods Running/Ready until Resume or Reset is called.
func (f *FakeKubelet) Pause() {
	f.mu.Lock()
	f.paused = true
	f.mu.Unlock()
}

// Resume unpauses FakeKubelet and re-evaluates all currently known Pods.
func (f *FakeKubelet) Resume() {
	f.mu.Lock()
	f.paused = false
	f.mu.Unlock()
	f.requeueAll()
}

// HoldBack prevents Pods matching pred from being marked Running/Ready until the
// returned release function (or Reset) is called. Calling release removes the
// predicate and re-evaluates all currently known Pods.
func (f *FakeKubelet) HoldBack(pred PodPredicate) func() {
	f.mu.Lock()
	f.nextRuleID++
	id := f.nextRuleID
	f.holdBacks[id] = pred
	f.mu.Unlock()

	return func() {
		f.mu.Lock()
		delete(f.holdBacks, id)
		f.mu.Unlock()
		f.requeueAll()
	}
}

// Reset unpauses FakeKubelet, clears all hold-back predicates, and re-evaluates all Pods.
func (f *FakeKubelet) Reset() {
	f.mu.Lock()
	f.paused = false
	clear(f.holdBacks)
	f.mu.Unlock()
	f.requeueAll()
}

func (f *FakeKubelet) requeueAll() {
	f.mu.Lock()
	started := f.started
	lister := f.podLister
	queue := f.queue
	f.mu.Unlock()
	if !started || lister == nil || queue == nil {
		return
	}
	pods, err := lister.List(labels.Everything())
	if err != nil {
		return
	}
	for _, pod := range pods {
		queue.Add(types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name})
	}
}

func (f *FakeKubelet) runWorker(ctx context.Context) {
	for {
		key, shutdown := f.queue.Get()
		if shutdown {
			return
		}
		err := f.reconcile(ctx, key)
		if err != nil && ctx.Err() == nil {
			f.queue.AddRateLimited(key)
		} else {
			f.queue.Forget(key)
		}
		f.queue.Done(key)
	}
}

func (f *FakeKubelet) shouldHoldBack(pod *corev1.Pod) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.paused {
		return true
	}
	for _, pred := range f.holdBacks {
		if pred(pod) {
			return true
		}
	}
	return false
}

func (f *FakeKubelet) reconcile(ctx context.Context, key types.NamespacedName) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	pod, err := f.podLister.Pods(key.Namespace).Get(key.Name)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}

	if !pod.DeletionTimestamp.IsZero() {
		return nil
	}
	if len(pod.Spec.SchedulingGates) > 0 {
		return nil
	}
	if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		return nil
	}
	if isPodRunningAndReady(pod) {
		return nil
	}
	if f.shouldHoldBack(pod) {
		return nil
	}

	now := metav1.Now()
	podCopy := pod.DeepCopy()
	podCopy.Status.Phase = corev1.PodRunning
	setPodCondition(&podCopy.Status, corev1.PodCondition{
		Type:               corev1.PodInitialized,
		Status:             corev1.ConditionTrue,
		LastTransitionTime: now,
	})
	setPodCondition(&podCopy.Status, corev1.PodCondition{
		Type:               corev1.PodReady,
		Status:             corev1.ConditionTrue,
		LastTransitionTime: now,
	})
	setPodCondition(&podCopy.Status, corev1.PodCondition{
		Type:               corev1.ContainersReady,
		Status:             corev1.ConditionTrue,
		LastTransitionTime: now,
	})

	if _, err := f.client.CoreV1().Pods(pod.Namespace).UpdateStatus(ctx, podCopy, metav1.UpdateOptions{}); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	return nil
}

func isPodRunningAndReady(pod *corev1.Pod) bool {
	if pod.Status.Phase != corev1.PodRunning {
		return false
	}
	return isPodReady(pod)
}

func isPodReady(pod *corev1.Pod) bool {
	return slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	})
}

func setPodCondition(status *corev1.PodStatus, cond corev1.PodCondition) {
	for i := range status.Conditions {
		if status.Conditions[i].Type == cond.Type {
			status.Conditions[i] = cond
			return
		}
	}
	status.Conditions = append(status.Conditions, cond)
}
