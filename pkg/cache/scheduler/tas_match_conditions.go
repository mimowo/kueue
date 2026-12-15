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
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	"sigs.k8s.io/kueue/pkg/features"
)

// The node filters of a PodSet (node selector, tolerations, node affinity) decide
// which leaves it can run on. matchingLeavesCache remembers the answer per PodSet,
// so every PodSet pays for one pass over all the nodes, even when a PodSet with
// the same filters was matched a moment ago. conditionMatch remembers the answer
// per distinct set of filters instead, for the lifetime of the same cache.
//
// The pass has a side effect: it writes the preferred-affinity score of every
// matching leaf into the snapshot. A PodSet that takes the answer of another one
// gets the same scores written back, so the snapshot ends up exactly as if the
// pass had run.

// conditionMatch is what the evaluator answered for one set of node filters.
type conditionMatch struct {
	leaves []simulator.MatchedCandidate
	stats  *tasExclusionStats
	// scores holds the affinity score of each leaf in leaves. It is nil when
	// every leaf has a zero score.
	scores []int64
	// devicePodLimits holds the device check's limits of each leaf in leaves,
	// or nil when KueueDRADeviceFeasibility is off.
	devicePodLimits []devicePodLimit
	// match is the same set indexed by leaf, filled on first use.
	match *leafMatch
}

func (m *conditionMatch) hasBoundedDeviceLimit() bool {
	for _, limit := range m.devicePodLimits {
		if limit.bounded {
			return true
		}
	}
	return false
}

// matchConditionKey renders the node filters of the request as a string that is
// equal for two requests exactly when the native evaluator is given the same
// filters for both. It reports false when the answers cannot be shared: another
// evaluator may read more of the Pod template than these filters.
func (s *TASFlavorSnapshot) matchConditionKey(r *topologyAssignmentPodRequirements, nodesEvaluator simulator.NodeFeasibilityEvaluator) (string, bool) {
	if r.matchInfo == nil {
		return "", false
	}
	if _, ok := nodesEvaluator.(*nativeNodeEvaluator); !ok {
		return "", false
	}
	var b strings.Builder
	keys := make([]string, 0, len(r.matchInfo.NodeSelector))
	for k := range r.matchInfo.NodeSelector {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		b.WriteString(strconv.Quote(k))
		b.WriteByte('=')
		b.WriteString(strconv.Quote(r.matchInfo.NodeSelector[k]))
		b.WriteByte(',')
	}
	b.WriteByte('|')
	// The tolerations already include those of the flavor.
	for i := range r.podRequirements.Tolerations {
		t := &r.podRequirements.Tolerations[i]
		b.WriteString(strconv.Quote(t.Key))
		b.WriteByte(' ')
		b.WriteString(strconv.Quote(string(t.Operator)))
		b.WriteByte(' ')
		b.WriteString(strconv.Quote(t.Value))
		b.WriteByte(' ')
		b.WriteString(strconv.Quote(string(t.Effect)))
		if t.TolerationSeconds != nil {
			b.WriteByte(' ')
			b.WriteString(strconv.FormatInt(*t.TolerationSeconds, 10))
		}
		b.WriteByte(',')
	}
	b.WriteByte('|')
	if affinity := r.matchInfo.Affinity; affinity != nil && affinity.NodeAffinity != nil {
		if required := affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution; required != nil {
			raw, err := json.Marshal(required)
			if err != nil {
				return "", false
			}
			b.Write(raw)
		}
		b.WriteByte('|')
		if preferred := affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution; len(preferred) > 0 && features.Enabled(features.TASRespectNodeAffinityPreferred) {
			raw, err := json.Marshal(preferred)
			if err != nil {
				return "", false
			}
			b.Write(raw)
		}
	} else {
		b.WriteByte('|')
	}
	return b.String(), true
}

// getSharedMatchingLeaves is the part of getMatchingLeaves that asks the
// evaluator, for the modes other than countsModeOff: it takes the answer given
// earlier for the same node filters when there is one, and remembers the
// answer for the PodSet like getMatchingLeaves does.
func (s *TASFlavorSnapshot) getSharedMatchingLeaves(
	ctx context.Context,
	requirements *topologyAssignmentPodRequirements,
	nodesEvaluator simulator.NodeFeasibilityEvaluator,
) ([]simulator.MatchedCandidate, *tasExclusionStats, error) {
	found, err := s.findMatchingLeaves(ctx, requirements, nodesEvaluator)
	if err != nil {
		return nil, nil, err
	}
	if requirements.matchKey != nil {
		s.storeMatchingLeaves(*requirements.matchKey, found.leaves, found.scores, found.devicePodLimits, found.stats)
		s.matchingLeavesCache[*requirements.matchKey].condition = found
	}
	return found.leaves, found.stats, nil
}

// forgetSharedMatching drops the answers kept per set of node filters.
func (s *TASFlavorSnapshot) forgetSharedMatching() {
	clear(s.counts.matchesByCondition)
	s.counts.matchNodesSnapshot = nil
}

// findMatchingLeaves asks the evaluator which leaves suit the request, or takes
// the answer given earlier for the same node filters.
func (s *TASFlavorSnapshot) findMatchingLeaves(
	ctx context.Context,
	requirements *topologyAssignmentPodRequirements,
	nodesEvaluator simulator.NodeFeasibilityEvaluator,
) (*conditionMatch, error) {
	key, shareable := s.matchConditionKey(requirements, nodesEvaluator)
	if shareable {
		nativeEval := nodesEvaluator.(*nativeNodeEvaluator)
		if s.counts.matchNodesSnapshot != nativeEval.nodesSnapshot {
			clear(s.counts.matchesByCondition)
			s.counts.matchNodesSnapshot = nativeEval.nodesSnapshot
		}
		if cached := s.counts.matchesByCondition[key]; cached != nil {
			if verifyCounts {
				found, err := s.runMatching(ctx, requirements, nodesEvaluator)
				if err != nil {
					return nil, err
				}
				if difference := conditionMatchDifference(cached, found); difference != "" {
					panic("TAS node matching differs from the shared answer: " + difference)
				}
			}
			// Leave the scores as the pass over the nodes would have.
			for i, leaf := range cached.leaves {
				score := int64(0)
				if cached.scores != nil {
					score = cached.scores[i]
				}
				leaf.SetAffinityScore(score)
			}
			s.counts.stats.matchReused++
			return cached, nil
		}
	}

	found, err := s.runMatching(ctx, requirements, nodesEvaluator)
	if err != nil {
		return nil, err
	}
	if shareable {
		if s.counts.matchesByCondition == nil {
			s.counts.matchesByCondition = make(map[string]*conditionMatch)
		}
		s.counts.matchesByCondition[key] = found
	}
	return found, nil
}

// runMatching makes the pass over the nodes and records what it found.
func (s *TASFlavorSnapshot) runMatching(
	ctx context.Context,
	requirements *topologyAssignmentPodRequirements,
	nodesEvaluator simulator.NodeFeasibilityEvaluator,
) (*conditionMatch, error) {
	stats := newTASExclusionStats()
	leaves, err := nodesEvaluator.FindFeasibleNodes(ctx, simulator.AsCandidates(s.candidates()), &requirements.podRequirements, &stats.NodeExclusionStats)
	if err != nil {
		return nil, err
	}
	found := &conditionMatch{
		leaves:          leaves,
		stats:           stats,
		devicePodLimits: s.devicePodLimitsOf(leaves),
	}
	for i, leaf := range leaves {
		if score := leaf.GetAffinityScore(); score != 0 {
			if found.scores == nil {
				found.scores = make([]int64, len(leaves))
			}
			found.scores[i] = score
		}
	}
	return found, nil
}

// conditionMatchDifference describes the first difference between a shared
// answer and the matching it stands for, or returns "" when they agree.
func conditionMatchDifference(shared, found *conditionMatch) string {
	if len(found.leaves) != len(shared.leaves) {
		return fmt.Sprintf("%d leaves from the shared answer, %d from the evaluator", len(shared.leaves), len(found.leaves))
	}
	score := func(m *conditionMatch, i int) int64 {
		if m.scores == nil {
			return 0
		}
		return m.scores[i]
	}
	for i, leaf := range found.leaves {
		if leaf.GetID() != shared.leaves[i].GetID() {
			return fmt.Sprintf("leaf %d is %q in the shared answer and %q from the evaluator", i, shared.leaves[i].GetID(), leaf.GetID())
		}
		if want, got := score(shared, i), score(found, i); got != want {
			return fmt.Sprintf("leaf %q has score %d in the shared answer and %d from the evaluator", leaf.GetID(), want, got)
		}
	}
	if !reflect.DeepEqual(found.stats.NodeExclusionStats, shared.stats.NodeExclusionStats) {
		return fmt.Sprintf("stats differ: shared %+v, evaluator %+v", shared.stats.NodeExclusionStats, found.stats.NodeExclusionStats)
	}
	return ""
}
