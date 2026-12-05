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
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

// Mode identifies which Deployment integration mode a scenario runs in.
type Mode string

const (
	ModeToday    Mode = "today" // no opt-in annotation: one Workload per Pod
	ModeOptionA  Mode = "A"     // native, Workload per ReplicaSet, as the KEP describes it
	ModeOptionAC Mode = "A+"    // Option A plus coordination between a Deployment's Workloads
	ModeOptionB  Mode = "B"     // native, Workload per Deployment
)

// MinAvailableAny is the sentinel value used in DeploymentOutcome.MinAvailable:
// in observed outcomes it indicates no AvailabilityTracker was attached to that
// Deployment; in expectations it marks MinAvailable as "any" (ignored during
// comparison when the dip depends on timing).
const MinAvailableAny int32 = -1

// UpdatedAny is the sentinel value used in DeploymentOutcome.Updated in
// expectations to mark Updated as "any" (ignored during comparison when the
// updated replica count depends on a race).
const UpdatedAny int = -1

// FlavorRef maps a logical short flavor name (such as "f1" or "f2") used in
// Outcome keys to the spec's actual cluster-scoped ResourceFlavor name and its
// node labels.
type FlavorRef struct {
	ShortName  string
	ActualName string
	NodeLabels map[string]string
}

// DeploymentOutcome captures the complete steady-state view of one Deployment
// at a scenario checkpoint.
type DeploymentOutcome struct {
	Available       int32          `json:"available"`
	Running         int            `json:"running"`
	Gated           int            `json:"gated"`
	NotReady        int            `json:"notReady"`
	Updated         int            `json:"updated"`
	RunningByFlavor map[string]int `json:"runningByFlavor"`
	MinAvailable    int32          `json:"minAvailable"`
}

// Outcome is the complete, strictly comparable state captured at a checkpoint.
type Outcome struct {
	Deployments      map[string]DeploymentOutcome `json:"deployments"`
	ReservedMilliCPU map[string]int64             `json:"reservedMilliCPU"`
	// UnsuspendedJobs lists active (not Complete/Failed) batch/v1 Jobs in the
	// scenario namespace with spec.suspend == false, sorted by name.
	UnsuspendedJobs []string `json:"unsuspendedJobs,omitempty"`
	// RecordOnly, when set on an expectation entry, makes AssertCheckpoint log
	// KEP6334-OUTCOME and KEP6334-RECORD-ONLY and skip comparison. Use only for
	// race-dependent non-deterministic outcomes agreed with the coordinator.
	RecordOnly bool `json:"-"`
}

func (o Outcome) deepCopy() Outcome {
	cp := Outcome{
		Deployments:      make(map[string]DeploymentOutcome, len(o.Deployments)),
		ReservedMilliCPU: maps.Clone(o.ReservedMilliCPU),
		UnsuspendedJobs:  slices.Clone(o.UnsuspendedJobs),
		RecordOnly:       o.RecordOnly,
	}
	for k, v := range o.Deployments {
		v.RunningByFlavor = maps.Clone(v.RunningByFlavor)
		cp.Deployments[k] = v
	}
	return cp
}

// AvailabilityTracker watches a Deployment and records the lowest
// status.availableReplicas observed since it started or was last reset.
type AvailabilityTracker struct {
	client kubernetes.Interface
	ns     string
	name   string

	mu           sync.Mutex
	minAvailable int32
	current      int32
	started      bool
	cancel       context.CancelFunc
	wg           sync.WaitGroup
}

// NewAvailabilityTracker constructs a tracker for the named Deployment.
func NewAvailabilityTracker(client kubernetes.Interface, namespace, name string) *AvailabilityTracker {
	return &AvailabilityTracker{
		client:       client,
		ns:           namespace,
		name:         name,
		minAvailable: MinAvailableAny,
	}
}

// Start seeds the tracker from the Deployment's current status and starts an
// API watch from its ResourceVersion so no status update is missed.
func (t *AvailabilityTracker) Start(ctx context.Context) error {
	t.mu.Lock()
	if t.started {
		t.mu.Unlock()
		return nil
	}
	dep, err := t.client.AppsV1().Deployments(t.ns).Get(ctx, t.name, metav1.GetOptions{})
	if err != nil {
		t.mu.Unlock()
		return fmt.Errorf("get Deployment %s/%s for availability tracker: %w", t.ns, t.name, err)
	}
	t.current = dep.Status.AvailableReplicas
	t.minAvailable = dep.Status.AvailableReplicas

	runCtx, cancel := context.WithCancel(ctx)
	t.cancel = cancel
	t.started = true
	rv := dep.ResourceVersion
	t.mu.Unlock()

	t.wg.Go(func() {
		t.watchLoop(runCtx, rv)
	})
	return nil
}

func (t *AvailabilityTracker) watchLoop(ctx context.Context, startRV string) {
	rv := startRV
	selector := fields.OneTermEqualSelector("metadata.name", t.name).String()

	for ctx.Err() == nil {
		w, err := t.client.AppsV1().Deployments(t.ns).Watch(ctx, metav1.ListOptions{
			FieldSelector:   selector,
			ResourceVersion: rv,
		})
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			rv = t.refresh(ctx)
			continue
		}

		watchBroken := false
		for !watchBroken {
			select {
			case <-ctx.Done():
				w.Stop()
				return
			case evt, ok := <-w.ResultChan():
				if !ok {
					watchBroken = true
					continue
				}
				if evt.Type == watch.Error {
					watchBroken = true
					continue
				}
				if evt.Type != watch.Added && evt.Type != watch.Modified {
					continue
				}
				dep, ok := evt.Object.(*appsv1.Deployment)
				if !ok {
					continue
				}
				rv = dep.ResourceVersion
				t.record(dep.Status.AvailableReplicas)
			}
		}
		w.Stop()
		if ctx.Err() == nil {
			rv = t.refresh(ctx)
		}
	}
}

func (t *AvailabilityTracker) refresh(ctx context.Context) string {
	dep, err := t.client.AppsV1().Deployments(t.ns).Get(ctx, t.name, metav1.GetOptions{})
	if err != nil {
		return ""
	}
	t.record(dep.Status.AvailableReplicas)
	return dep.ResourceVersion
}

func (t *AvailabilityTracker) record(avail int32) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.current = avail
	if avail < t.minAvailable {
		t.minAvailable = avail
	}
}

// Reset resets the recorded minimum to the Deployment's current availableReplicas.
func (t *AvailabilityTracker) Reset(ctx context.Context) error {
	dep, err := t.client.AppsV1().Deployments(t.ns).Get(ctx, t.name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	t.mu.Lock()
	t.current = dep.Status.AvailableReplicas
	t.minAvailable = dep.Status.AvailableReplicas
	t.mu.Unlock()
	return nil
}

// Min returns the lowest status.availableReplicas observed since Start or Reset.
func (t *AvailabilityTracker) Min() int32 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.minAvailable
}

// Stop stops the Deployment watch goroutine. Safe to call multiple times.
func (t *AvailabilityTracker) Stop() {
	t.mu.Lock()
	if !t.started {
		t.mu.Unlock()
		return
	}
	cancel := t.cancel
	t.started = false
	t.mu.Unlock()

	cancel()
	t.wg.Wait()
}

// ObserveOutcome captures a point-in-time Outcome for the named Deployments,
// the ClusterQueue's reserved CPU per flavor, and active unsuspended batch/v1 Jobs.
// The second return value is false if any Deployment's status has not yet caught
// up to its latest spec generation or still has terminating Pods.
func ObserveOutcome(
	ctx context.Context,
	c client.Client,
	namespace string,
	cqName string,
	depNames []string,
	flavors []FlavorRef,
	trackers map[string]*AvailabilityTracker,
) (Outcome, bool, error) {
	outcome := Outcome{
		Deployments:      make(map[string]DeploymentOutcome, len(depNames)),
		ReservedMilliCPU: make(map[string]int64, len(flavors)),
	}
	settled := true

	for _, name := range depNames {
		var dep appsv1.Deployment
		if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &dep); err != nil {
			return Outcome{}, false, err
		}
		if dep.Status.ObservedGeneration < dep.Generation {
			settled = false
		}

		rss, err := ListDeploymentReplicaSets(ctx, c, &dep)
		if err != nil {
			return Outcome{}, false, err
		}
		pods, err := ObserveDeploymentPods(ctx, c, &dep)
		if err != nil {
			return Outcome{}, false, err
		}
		if pods.Counts.Terminating > 0 {
			settled = false
		}

		updated := 0
		if len(rss) > 0 {
			newestRS := rss[len(rss)-1]
			updated = pods.CountsByRS[newestRS.Name].RunningAndReady
		}

		runningByFlavor := make(map[string]int)
		for _, p := range pods.ByState[PodStateRunningAndReady] {
			if short := matchFlavorShortName(p.NodeSelector, flavors); short != "" {
				runningByFlavor[short]++
			}
		}

		minAvail := MinAvailableAny
		if tr, ok := trackers[name]; ok && tr != nil {
			minAvail = tr.Min()
		}

		outcome.Deployments[name] = DeploymentOutcome{
			Available:       dep.Status.AvailableReplicas,
			Running:         pods.Counts.RunningAndReady,
			Gated:           pods.Counts.Gated,
			NotReady:        pods.Counts.NotReady,
			Updated:         updated,
			RunningByFlavor: runningByFlavor,
			MinAvailable:    minAvail,
		}
	}

	quota, err := ObserveClusterQueueQuota(ctx, c, cqName)
	if err != nil {
		return Outcome{}, false, err
	}
	for _, f := range flavors {
		qty := quota.ReservedQty(kueue.ResourceFlavorReference(f.ActualName), corev1.ResourceCPU)
		outcome.ReservedMilliCPU[f.ShortName] = qty.MilliValue()
	}

	var jobList batchv1.JobList
	if err := c.List(ctx, &jobList, client.InNamespace(namespace)); err != nil {
		return Outcome{}, false, err
	}
	for i := range jobList.Items {
		j := &jobList.Items[i]
		if j.Spec.Suspend != nil && !*j.Spec.Suspend && !isBatchJobFinished(j) {
			outcome.UnsuspendedJobs = append(outcome.UnsuspendedJobs, j.Name)
		}
	}
	slices.Sort(outcome.UnsuspendedJobs)

	return outcome, settled, nil
}

func matchFlavorShortName(nodeSelector map[string]string, flavors []FlavorRef) string {
	for _, f := range flavors {
		if len(f.NodeLabels) == 0 {
			continue
		}
		matched := true
		for k, v := range f.NodeLabels {
			if nodeSelector[k] != v {
				matched = false
				break
			}
		}
		if matched {
			return f.ShortName
		}
	}
	return ""
}

func isBatchJobFinished(job *batchv1.Job) bool {
	return slices.ContainsFunc(job.Status.Conditions, func(c batchv1.JobCondition) bool {
		return (c.Type == batchv1.JobComplete || c.Type == batchv1.JobFailed) && c.Status == corev1.ConditionTrue
	})
}

// SteadyOutcomeOptions tunes polling and stability thresholds for SteadyOutcome.
type SteadyOutcomeOptions struct {
	PollInterval    time.Duration
	StabilityWindow time.Duration
	Timeout         time.Duration
}

const (
	defaultSteadyPollInterval    = 200 * time.Millisecond
	defaultSteadyStabilityWindow = 5 * time.Second
	defaultSteadyTimeout         = 60 * time.Second
)

// SteadyOutcome polls ObserveOutcome until the observed Outcome is settled and
// unchanged for StabilityWindow (default 5s), failing after Timeout (default 60s).
func SteadyOutcome(
	ctx context.Context,
	c client.Client,
	namespace string,
	cqName string,
	depNames []string,
	flavors []FlavorRef,
	trackers map[string]*AvailabilityTracker,
	opts ...SteadyOutcomeOptions,
) Outcome {
	ginkgo.GinkgoHelper()

	cfg := SteadyOutcomeOptions{
		PollInterval:    defaultSteadyPollInterval,
		StabilityWindow: defaultSteadyStabilityWindow,
		Timeout:         defaultSteadyTimeout,
	}
	if len(opts) > 0 {
		o := opts[0]
		if o.PollInterval > 0 {
			cfg.PollInterval = o.PollInterval
		}
		if o.StabilityWindow > 0 {
			cfg.StabilityWindow = o.StabilityWindow
		}
		if o.Timeout > 0 {
			cfg.Timeout = o.Timeout
		}
	}

	deadline := time.Now().Add(cfg.Timeout)
	var (
		hasLast     bool
		last        Outcome
		stableSince time.Time
		lastErr     error
	)

	ticker := time.NewTicker(cfg.PollInterval)
	defer ticker.Stop()

	for {
		curr, settled, err := ObserveOutcome(ctx, c, namespace, cqName, depNames, flavors, trackers)
		now := time.Now()
		if err != nil || !settled {
			lastErr = err
			hasLast = false
			stableSince = time.Time{}
		} else {
			lastErr = nil
			if !hasLast || !reflect.DeepEqual(curr, last) {
				last = curr
				hasLast = true
				stableSince = now
			} else if now.Sub(stableSince) >= cfg.StabilityWindow {
				return curr
			}
		}

		if now.After(deadline) {
			raw, _ := json.Marshal(last)
			ginkgo.Fail(fmt.Sprintf(
				"SteadyOutcome timed out after %s (last settled=%v err=%v last=%s)",
				cfg.Timeout, hasLast, lastErr, string(raw),
			))
		}

		select {
		case <-ctx.Done():
			ginkgo.Fail(fmt.Sprintf("SteadyOutcome cancelled: %v", ctx.Err()))
		case <-ticker.C:
		}
	}
}

// AssertCheckpoint prints the KEP6334-OUTCOME line for observed and then compares
// observed strictly against expectations[mode], masking MinAvailable or Updated
// only where the expectation sets MinAvailableAny (-1) or UpdatedAny (-1).
// When expectations[mode].RecordOnly is true, AssertCheckpoint logs a
// KEP6334-RECORD-ONLY line and skips the comparison.
func AssertCheckpoint(
	scenarioID string,
	checkpoint string,
	mode Mode,
	observed Outcome,
	expectations map[Mode]Outcome,
) {
	ginkgo.GinkgoHelper()

	raw, err := json.Marshal(observed)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	fmt.Fprintf(
		ginkgo.GinkgoWriter,
		"KEP6334-OUTCOME scenario=%s checkpoint=%s mode=%s outcome=%s\n",
		scenarioID, checkpoint, mode, string(raw),
	)

	expected, ok := expectations[mode]
	gomega.Expect(ok).To(gomega.BeTrue(), "missing expectation for scenario=%s checkpoint=%s mode=%s", scenarioID, checkpoint, mode)

	if expected.RecordOnly {
		fmt.Fprintf(
			ginkgo.GinkgoWriter,
			"KEP6334-RECORD-ONLY scenario=%s checkpoint=%s mode=%s\n",
			scenarioID, checkpoint, mode,
		)
		return
	}

	got := observed.deepCopy()
	for name, expDep := range expected.Deployments {
		gotDep, exists := got.Deployments[name]
		if !exists {
			continue
		}
		changed := false
		if expDep.MinAvailable == MinAvailableAny {
			gotDep.MinAvailable = MinAvailableAny
			changed = true
		}
		if expDep.Updated == UpdatedAny {
			gotDep.Updated = UpdatedAny
			changed = true
		}
		if changed {
			got.Deployments[name] = gotDep
		}
	}
	gomega.Expect(got).To(gomega.Equal(expected),
		"outcome mismatch for scenario=%s checkpoint=%s mode=%s", scenarioID, checkpoint, mode)
}

// FinishJob marks a batch/v1 Job as Complete through its status subresource
// (the same pattern Kueue's job controller integration tests use when no
// kube-controller-manager JobController is running) and waits until its
// Kueue Workload is marked Finished.
func FinishJob(ctx context.Context, c client.Client, key types.NamespacedName) {
	ginkgo.GinkgoHelper()

	var jobUID types.UID
	gomega.Eventually(func(g gomega.Gomega) {
		var job batchv1.Job
		g.Expect(c.Get(ctx, key, &job)).To(gomega.Succeed())
		jobUID = job.UID
		if isBatchJobFinished(&job) {
			return
		}
		now := metav1.Now()
		if job.Status.StartTime == nil {
			job.Status.StartTime = new(now)
		}
		job.Status.CompletionTime = new(now)
		job.Status.Conditions = append(job.Status.Conditions,
			batchv1.JobCondition{
				Type:               batchv1.JobSuccessCriteriaMet,
				Status:             corev1.ConditionTrue,
				LastProbeTime:      now,
				LastTransitionTime: now,
			},
			batchv1.JobCondition{
				Type:               batchv1.JobComplete,
				Status:             corev1.ConditionTrue,
				LastProbeTime:      now,
				LastTransitionTime: now,
			},
		)
		g.Expect(c.Status().Update(ctx, &job)).To(gomega.Succeed())
	}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

	gomega.Eventually(func(g gomega.Gomega) {
		var wlList kueue.WorkloadList
		g.Expect(c.List(ctx, &wlList, client.InNamespace(key.Namespace))).To(gomega.Succeed())
		found := false
		for i := range wlList.Items {
			wl := &wlList.Items[i]
			if isOwnedByUID(wl, jobUID) {
				found = true
				g.Expect(workload.IsFinished(wl)).To(gomega.BeTrue(), "expected Job %s Workload %s to finish", key, wl.Name)
			}
		}
		g.Expect(found).To(gomega.BeTrue(), "expected Workload owned by Job %s", key)
	}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
}
