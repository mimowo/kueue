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
	"testing"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"

	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
)

// askPreferringRacks places, in the given mode, a sequence of PodSets with a
// preferred node affinity: new PodSets with new and with known node filters,
// PodSets asked about again, and evaluations across nodes filling up and
// freeing space so that room-gated affinity scores change. It returns the
// placements and the number of evaluations answered from the shared counts
// with affinity scores. With verify set, any difference from the full
// computation panics.
func askPreferringRacks(t *testing.T, mode countsModeType) ([]TASAssignmentsResult, int) {
	features.SetFeatureGateDuringTest(t, features.TASRespectNodeAffinityPreferred, true)
	setCountsModeDuringTest(t, mode, true, false)
	sequence := []struct{ name, rack string }{
		{"a", "rack-3"},
		{"b", "rack-7"},
		{"c", "rack-3"},
		{"a", "rack-3"},
		{"d", "rack-7"},
		{"b", "rack-7"},
	}
	snapshot, evaluator := newCountsTestSnapshot(t)
	results := make([]TASAssignmentsResult, 0, len(sequence)+2)
	for _, step := range sequence {
		result := askPreferringRack(t, snapshot, evaluator, step.name, step.rack)
		if failure := result.Failure(); failure != nil {
			t.Fatalf("PodSet %s does not fit in the empty cluster: %s", step.name, failure.Reason)
		}
		results = append(results, result)
	}

	// Fill all leaves of rack-3 so they drop to zero available pods (and thus
	// contribute zero affinity score to rack-3), then ask again, then free them
	// and ask again.
	fullNode := resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 96000, corev1.ResourcePods: 1})
	var rack3Leaves []*leafDomain
	for i := range snapshot.leafCandidates {
		leaf := snapshot.leafCandidates[i].leaf
		if len(leaf.levelValues) >= 2 && leaf.levelValues[1] == "rack-3" {
			rack3Leaves = append(rack3Leaves, leaf)
			snapshot.addTASUsage(leaf.id, fullNode)
		}
	}
	results = append(results, askPreferringRack(t, snapshot, evaluator, "e", "rack-3"))
	results = append(results, askPreferringRack(t, snapshot, evaluator, "a", "rack-3"))
	for _, leaf := range rack3Leaves {
		snapshot.removeTASUsage(leaf.id, fullNode)
	}
	results = append(results, askPreferringRack(t, snapshot, evaluator, "f", "rack-3"))
	results = append(results, askPreferringRack(t, snapshot, evaluator, "a", "rack-3"))

	return results, snapshot.counts.stats.sharedScored
}

// TestSharedCountsUseAffinityScores checks that PodSets with a preferred node
// affinity are placed identically to the full computation across first
// evaluations, repeated evaluations, and capacity transitions between zero and
// non-zero room.
func TestSharedCountsUseAffinityScores(t *testing.T) {
	want, _ := askPreferringRacks(t, countsModeOff)
	if diff := cmp.Diff(want[0], want[1]); diff == "" {
		t.Fatal("the preferred rack does not change the placement, so the scores are not exercised")
	}
	got, scored := askPreferringRacks(t, countsModeOn)
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("placements differ from the Off mode (-want,+got):\n%s", diff)
	}
	if scored == 0 {
		t.Error("no evaluation was answered from the shared counts with affinity scores")
	}
}
