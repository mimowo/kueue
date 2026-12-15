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

package scheduler

import (
	"fmt"
	"math/rand"
	"testing"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	"sigs.k8s.io/kueue/pkg/workload"
)

// setCountsModeDuringTest selects the mode with the feature gates, and sets the
// test switches of the counts, for the duration of the test.
func setCountsModeDuringTest(t *testing.T, mode countsModeType, verify, eager bool) {
	features.SetFeatureGateDuringTest(t, features.TASIncrementalCounts, mode == countsModeOn)
	oldVerify, oldEager := verifyCounts, eagerCounts
	verifyCounts, eagerCounts = verify, eager
	t.Cleanup(func() { verifyCounts, eagerCounts = oldVerify, oldEager })
}

// newCountsTestSnapshot returns the snapshot and node evaluator of an empty
// cluster of 320 nodes in racks of 8 and blocks of 5 racks.
func newCountsTestSnapshot(t *testing.T) (*TASFlavorSnapshot, simulator.NodeFeasibilityEvaluator) {
	ctx, log := utiltesting.ContextWithLog(t)
	nodes := buildBenchNodes(benchTopology{nodes: 320, nodesPerRack: 8, racksPerBlock: 5})
	tasCache := NewTASCache(nil, resources.NewResourceFormatter())
	for i := range nodes {
		tasCache.SyncNode(&nodes[i])
	}
	flavorCache := tasCache.NewTASFlavorCache(
		topologyInformation{Levels: []string{benchBlockLabel, benchRackLabel, benchHostLabel}},
		flavorInformation{TopologyName: "default"},
	)
	nodesSnapshot := tasCache.nodesCache.snapshot()
	snapshot, err := flavorCache.snapshot(ctx, log, nodesSnapshot, nil)
	if err != nil {
		t.Fatalf("TASFlavorSnapshot creation failed: %v", err)
	}
	return snapshot, newNativeNodeEvaluator(nodesSnapshot)
}

// TestCountsMatchFullComputation asks about a set of PodSets, of different
// shapes, pod sizes and node filters, between random changes of the usage on
// the leaves. With verifyCounts set, every answer that does not come from the
// full computation is compared against it, and a difference panics.
func TestCountsMatchFullComputation(t *testing.T) {
	for _, eager := range []bool{false, true} {
		for _, preferredAffinity := range []bool{false, true} {
			t.Run(fmt.Sprintf("eager=%v/preferredAffinity=%v", eager, preferredAffinity), func(t *testing.T) {
				features.SetFeatureGateDuringTest(t, features.TASRespectNodeAffinityPreferred, preferredAffinity)
				askWithChangingUsage(t, countsModeOn, eager)
			})
		}
	}
}

// askWithChangingUsage runs the sequence of TestCountsMatchFullComputation in
// the given mode, and fails unless every way of getting an answer was used.
func askWithChangingUsage(t *testing.T, mode countsModeType, eager bool) {
	setCountsModeDuringTest(t, mode, true, eager)
	ctx, _ := utiltesting.ContextWithLog(t)
	snapshot, evaluator := newCountsTestSnapshot(t)

	type podSetCase struct {
		name  string
		cpu   int64
		count int32
		topo  kueue.PodSetTopologyRequest
		spec  corev1.PodSpec
	}
	notInRacks := func(racks ...string) corev1.PodSpec {
		return corev1.PodSpec{Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
				MatchExpressions: []corev1.NodeSelectorRequirement{{Key: benchRackLabel, Operator: corev1.NodeSelectorOpNotIn, Values: racks}},
			}}},
		}}}
	}
	cases := []podSetCase{
		{name: "required-rack", cpu: 8000, count: 40, topo: kueue.PodSetTopologyRequest{Required: new(benchRackLabel)}},
		{name: "preferred-rack", cpu: 8000, count: 200, topo: kueue.PodSetTopologyRequest{Preferred: new(benchRackLabel)}},
		{name: "unconstrained", cpu: 16000, count: 64, topo: kueue.PodSetTopologyRequest{Unconstrained: new(true)}},
		{name: "slices-of-racks", cpu: 8000, count: 192, topo: kueue.PodSetTopologyRequest{
			Required: new(benchBlockLabel), PodSetSliceRequiredTopology: new(benchRackLabel), PodSetSliceSize: new(int32(96)),
		}},
		{name: "slices-of-hosts", cpu: 8000, count: 96, topo: kueue.PodSetTopologyRequest{
			Preferred: new(benchBlockLabel), PodSetSliceRequiredTopology: new(benchHostLabel), PodSetSliceSize: new(int32(12)),
		}},
		{name: "slices-with-tail", cpu: 8000, count: 100, topo: kueue.PodSetTopologyRequest{
			Preferred: new(benchBlockLabel), PodSetSliceRequiredTopology: new(benchHostLabel), PodSetSliceSize: new(int32(12)),
		}},
		{name: "few-racks-excluded", cpu: 8000, count: 40, topo: kueue.PodSetTopologyRequest{Required: new(benchRackLabel)}, spec: notInRacks("rack-1", "rack-7")},
		{name: "one-block-only", cpu: 4000, count: 24, topo: kueue.PodSetTopologyRequest{Preferred: new(benchRackLabel)},
			spec: corev1.PodSpec{NodeSelector: map[string]string{benchBlockLabel: "block-2"}}},
		{name: "preferred-affinity", cpu: 8000, count: 40, topo: kueue.PodSetTopologyRequest{Required: new(benchRackLabel)},
			spec: corev1.PodSpec{Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
				PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{{
					Weight: 10,
					Preference: corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{
						{Key: benchRackLabel, Operator: corev1.NodeSelectorOpIn, Values: []string{"rack-3"}},
					}},
				}},
			}}}},
	}
	// ask places the PodSets of the given cases as one workload, so that
	// each PodSet after the first is placed around the ones before it.
	ask := func(simulateEmpty bool, indexes ...int) {
		name := fmt.Sprint(indexes)
		wl := &workload.Info{Obj: &kueue.Workload{Name: name, Namespace: "default", UID: types.UID(name)}}
		var requests FlavorTASRequests
		for n, i := range indexes {
			tc := cases[i]
			requests = append(requests, TASPodSetRequests{
				PodSet: &kueue.PodSet{
					Name:            kueue.PodSetReference(fmt.Sprintf("ps%d", n)),
					Count:           tc.count,
					TopologyRequest: &tc.topo,
					Template:        corev1.PodTemplateSpec{Spec: tc.spec},
				},
				SinglePodRequests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: tc.cpu}),
				Count:             tc.count,
			})
		}
		// A failure to place is as good an answer as a placement here.
		snapshot.FindTopologyAssignmentsForFlavor(ctx, requests, WithWorkloadInfo(wl), WithSimulateEmpty(simulateEmpty), WithNodeFeasibilityEvaluator(evaluator))
	}

	rng := rand.New(rand.NewSource(1))
	used := make([]int64, len(snapshot.leafCandidates))
	changeUsage := func() {
		leafIdx := rng.Intn(len(used))
		id := snapshot.leafCandidates[leafIdx].leaf.id
		if used[leafIdx] > 0 && rng.Intn(2) == 0 {
			snapshot.removeTASUsage(id, resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: used[leafIdx], corev1.ResourcePods: 1}))
			used[leafIdx] = 0
			return
		}
		if used[leafIdx] == 0 {
			used[leafIdx] = int64(1+rng.Intn(12)) * 8000
			snapshot.addTASUsage(id, resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: used[leafIdx], corev1.ResourcePods: 1}))
		}
	}

	for step := range 3000 {
		// Mostly a few changes between two questions, as in a preemption
		// search, and now and then a change of most of the cluster.
		changes := rng.Intn(4)
		if step%500 == 499 {
			changes = len(used)
		}
		for range changes {
			changeUsage()
		}
		switch rng.Intn(5) {
		case 0:
			ask(false, rng.Intn(len(cases)), rng.Intn(len(cases)), rng.Intn(len(cases)))
		case 1:
			// The same PodSets again and again, as in a preemption search.
			ask(false, 0, 3, 6)
		default:
			ask(rng.Intn(10) == 0, rng.Intn(len(cases)))
		}
	}
	if snapshot.counts.stats.withAssumedUsage == 0 {
		t.Error("no answer was completed with the usage assumed for earlier PodSets")
	}
	if snapshot.counts.stats.incremental == 0 {
		t.Error("no answer was computed incrementally")
	}
	if snapshot.counts.stats.derived == 0 {
		t.Error("no answer was derived from a shared table")
	}
}

// askRequiringRack places a PodSet of 40 pods that must fit in one rack.
func askRequiringRack(t *testing.T, snapshot *TASFlavorSnapshot, evaluator simulator.NodeFeasibilityEvaluator) TASAssignmentsResult {
	ctx, _ := utiltesting.ContextWithLog(t)
	wl := &workload.Info{Obj: &kueue.Workload{Name: "wl", Namespace: "default", UID: "wl"}}
	return snapshot.FindTopologyAssignmentsForFlavor(ctx, FlavorTASRequests{{
		PodSet: &kueue.PodSet{
			Name:            "ps",
			Count:           40,
			TopologyRequest: &kueue.PodSetTopologyRequest{Required: new(benchRackLabel)},
		},
		SinglePodRequests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 8000}),
		Count:             40,
	}}, WithWorkloadInfo(wl), WithNodeFeasibilityEvaluator(evaluator))
}

// corruptKeptCounts zeroes the answers kept per PodSet, and returns how many
// domain states it zeroed.
func corruptKeptCounts(snapshot *TASFlavorSnapshot) int {
	corrupted := 0
	for _, entry := range snapshot.counts.perPodSet {
		for i := range entry.states {
			entry.states[i] = domainState{}
			corrupted++
		}
	}
	return corrupted
}

// TestCountsModes checks what each mode answers once the answers kept in the
// snapshot are wrong: only the mode that relies on them is affected.
func TestCountsModes(t *testing.T) {
	cases := map[string]struct {
		mode          countsModeType
		wantCorrupted bool
	}{
		"Off never looks at the kept answers": {mode: countsModeOff},
		"On answers with the kept answers":    {mode: countsModeOn, wantCorrupted: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			setCountsModeDuringTest(t, tc.mode, false, true)
			snapshot, evaluator := newCountsTestSnapshot(t)
			var want TASAssignmentsResult
			for range 3 {
				want = askRequiringRack(t, snapshot, evaluator)
			}
			if failure := want.Failure(); failure != nil {
				t.Fatalf("the PodSet does not fit in the empty cluster: %s", failure.Reason)
			}
			if kept := corruptKeptCounts(snapshot) > 0; kept != (tc.mode != countsModeOff) {
				t.Fatalf("answers kept in the snapshot: %v, in mode %s", kept, tc.mode)
			}
			got := askRequiringRack(t, snapshot, evaluator)
			if diff := cmp.Diff(want, got); (diff != "") != tc.wantCorrupted {
				t.Errorf("answer after corrupting the kept answers, corrupted=%v (-want,+got):\n%s", tc.wantCorrupted, diff)
			}
		})
	}
}
