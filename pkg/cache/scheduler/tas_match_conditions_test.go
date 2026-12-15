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
	"k8s.io/apimachinery/pkg/types"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/podset"
	"sigs.k8s.io/kueue/pkg/resources"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	"sigs.k8s.io/kueue/pkg/workload"
)

func TestMatchConditionKey(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.TASRespectNodeAffinityPreferred, true)
	term := func(key, value string) corev1.NodeSelectorTerm {
		return corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: key, Operator: corev1.NodeSelectorOpIn, Values: []string{value}}}}
	}
	required := func(key, value string) *corev1.Affinity {
		return &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{term(key, value)}},
		}}
	}
	preferred := func(weight int32) *corev1.Affinity {
		return &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
			PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{{Weight: weight, Preference: term("pool", "a")}},
		}}
	}
	toleration := corev1.Toleration{Key: "example.com/gpu", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}
	base := podset.PodSetInfo{NodeSelector: map[string]string{"pool": "a", "zone": "z"}}

	cases := map[string]struct {
		a, b            podset.PodSetInfo
		aTols, bTols    []corev1.Toleration
		wantSame        bool
		otherEvaluator  bool
		wantUnshareable bool
	}{
		"same filters": {
			a: base, b: podset.PodSetInfo{NodeSelector: map[string]string{"zone": "z", "pool": "a"}},
			aTols: []corev1.Toleration{toleration}, bTols: []corev1.Toleration{toleration},
			wantSame: true,
		},
		"different node selector value": {
			a: base, b: podset.PodSetInfo{NodeSelector: map[string]string{"pool": "b", "zone": "z"}},
		},
		"selector key and value are not confused": {
			a: podset.PodSetInfo{NodeSelector: map[string]string{"a": "b,c"}},
			b: podset.PodSetInfo{NodeSelector: map[string]string{"a": "b", "c": ""}},
		},
		"different tolerations": {
			a: base, b: base,
			aTols: []corev1.Toleration{toleration},
		},
		"different required affinity": {
			a: podset.PodSetInfo{Affinity: required("pool", "a")},
			b: podset.PodSetInfo{Affinity: required("pool", "b")},
		},
		"required affinity against none": {
			a: podset.PodSetInfo{Affinity: required("pool", "a")},
			b: podset.PodSetInfo{},
		},
		"different preferred weight": {
			a: podset.PodSetInfo{Affinity: preferred(1)},
			b: podset.PodSetInfo{Affinity: preferred(2)},
		},
		"empty affinity is no affinity": {
			a: podset.PodSetInfo{Affinity: &corev1.Affinity{}}, b: podset.PodSetInfo{},
			wantSame: true,
		},
		"another evaluator": {
			a: base, b: base,
			otherEvaluator:  true,
			wantUnshareable: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := &TASFlavorSnapshot{}
			var evaluator simulator.NodeFeasibilityEvaluator = &nativeNodeEvaluator{}
			if tc.otherEvaluator {
				evaluator = nil
			}
			key := func(info podset.PodSetInfo, tolerations []corev1.Toleration) (string, bool) {
				return s.matchConditionKey(&topologyAssignmentPodRequirements{
					matchInfo:       &info,
					podRequirements: simulator.PodRequirements{Tolerations: tolerations},
				}, evaluator)
			}
			keyA, okA := key(tc.a, tc.aTols)
			keyB, okB := key(tc.b, tc.bTols)
			if okA == tc.wantUnshareable || okB == tc.wantUnshareable {
				t.Fatalf("shareable = %v, %v, want %v", okA, okB, !tc.wantUnshareable)
			}
			if tc.wantUnshareable {
				return
			}
			if (keyA == keyB) != tc.wantSame {
				t.Errorf("keys equal = %v, want %v\n%q\n%q", keyA == keyB, tc.wantSame, keyA, keyB)
			}
		})
	}
}

// askPreferringRack places a PodSet of the named workload that must fit in one
// rack and prefers the nodes of the given rack.
func askPreferringRack(t *testing.T, snapshot *TASFlavorSnapshot, evaluator simulator.NodeFeasibilityEvaluator, name, rack string) TASAssignmentsResult {
	ctx, _ := utiltesting.ContextWithLog(t)
	wl := &workload.Info{Obj: &kueue.Workload{Name: name, Namespace: "default", UID: types.UID(name)}}
	return snapshot.FindTopologyAssignmentsForFlavor(ctx, FlavorTASRequests{{
		PodSet: &kueue.PodSet{
			Name:            "ps",
			Count:           4,
			TopologyRequest: &kueue.PodSetTopologyRequest{Required: new(benchRackLabel)},
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
				PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{{
					Weight: 10,
					Preference: corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{
						{Key: benchRackLabel, Operator: corev1.NodeSelectorOpIn, Values: []string{rack}},
					}},
				}},
			}}}},
		},
		SinglePodRequests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 8000}),
		Count:             4,
	}}, WithWorkloadInfo(wl), WithNodeFeasibilityEvaluator(evaluator))
}

// corruptSharedMatching drops the scores of the node matchings shared between
// PodSets: a PodSet taking one would no longer be drawn to the preferred rack.
func corruptSharedMatching(snapshot *TASFlavorSnapshot) {
	for _, shared := range snapshot.counts.matchesByCondition {
		clear(shared.scores)
		if shared.match != nil {
			clear(shared.match.leafScores)
		}
	}
	for _, table := range snapshot.counts.shared {
		for _, set := range table.sets {
			clear(set.domainScores)
		}
	}
}

// TestMatchingModes checks what each mode does once the node matching shared
// between PodSets with the same node filters is wrong: only the mode that
// relies on it is affected.
func TestMatchingModes(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.TASRespectNodeAffinityPreferred, true)
	cases := map[string]struct {
		mode       countsModeType
		wantShared bool
	}{
		"Off does not share the matching":     {mode: countsModeOff},
		"On answers with the shared matching": {mode: countsModeOn, wantShared: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			setCountsModeDuringTest(t, countsModeOff, false, false)
			offSnapshot, offEvaluator := newCountsTestSnapshot(t)
			want := askPreferringRack(t, offSnapshot, offEvaluator, "b", "rack-3")

			setCountsModeDuringTest(t, tc.mode, false, false)
			snapshot, evaluator := newCountsTestSnapshot(t)
			askPreferringRack(t, snapshot, evaluator, "a", "rack-3")
			if shared := len(snapshot.counts.matchesByCondition) > 0; shared != tc.wantShared {
				t.Fatalf("matching shared: %v, in mode %s", shared, tc.mode)
			}
			corruptSharedMatching(snapshot)
			got := askPreferringRack(t, snapshot, evaluator, "b", "rack-3")
			if diff := cmp.Diff(want, got); (diff != "") != tc.wantShared {
				t.Errorf("placement after corrupting the shared matching, mode %s (-want,+got):\n%s", tc.mode, diff)
			}
		})
	}
}
