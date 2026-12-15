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
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
)

// Shared pod counts.
//
// How many pods fit on a leaf depends on the request of a single pod and on
// the capacity left on the leaf, not on the PodSet asking: PodSets of different
// workloads, of different slice shapes and with different node filters all read
// the same number. The snapshot therefore keeps, in two layers:
//
//   - one table per distinct pod request, holding the pod count of the leaves
//     some PodSet asked about;
//   - under each table, one set of per-domain sums per distinct set of leaves
//     that PodSets can run on. The sets are told apart by the node filters
//     of the PodSets (see matchConditionKey): PodSets with the same filters
//     share the sums; "every leaf" is one such set.
//
// Both are kept current by recomputing the leaves whose usage changed. A
// PodSet reads the sums of its set of leaves as they are, and only computes
// the numbers that depend on its slice shape, for the domains at its slice
// level and above.

const (
	// maxSharedCounts bounds the number of tables, and maxLeafSets the number
	// of leaf sets under one table. A PodSet that would need one more falls
	// back to its own computation.
	maxSharedCounts = 8
	maxLeafSets     = 32
	// maxUsageLog bounds the usage log; reaching it drops everything kept.
	maxUsageLog = 1 << 22
)

// sharedCounts is the table for one pod request.
type sharedCounts struct {
	requests resources.Requests
	// empty marks the table answering what would fit if no TAS workload were
	// admitted. It only depends on the free capacity, which does not change
	// once the snapshot is in use.
	empty bool

	// known tells, by leafIdx, whether the leaf was computed: only the leaves
	// of the leaf sets in use are.
	known []bool
	// leafPods is, by leafIdx, the number of pods that fit on the leaf.
	leafPods []int32
	// limiting is, by leafIdx, the resource keeping the leaf from holding one
	// pod.
	limiting []corev1.ResourceName

	// sets holds the per-domain sums per set of leaves.
	sets []*leafSetCounts

	// logPos is the length of the usage log when the table was current.
	logPos int
}

// leafSetCounts holds the sums of a table over one set of leaves.
type leafSetCounts struct {
	match *leafMatch
	// domainPods is, by domain.idx, the sum of leafPods over the leaves of the
	// set below the domain.
	domainPods []int32
	// domainScores is, by domain.idx, the preferred-affinity score of each
	// domain: a matching leaf's own score on the leaf, and for non-leaf domains
	// the sum of scores over matching leaves below it that have podCount > 0.
	// Nil when match.leafScores is nil.
	domainScores []int64
	// resources counts the leaves of the set per resource keeping them from
	// holding one pod.
	resources map[corev1.ResourceName]int
}

// leafMatch is a set of leaves PodSets can run on. There is one per distinct
// set, so PodSets with the same node filters hold the same pointer.
type leafMatch struct {
	// matching tells, by leafIdx, whether the leaf is in the set.
	matching []bool
	// leaves lists the leafIdx of the leaves in the set.
	leaves []int32
	// leafScores holds, by leafIdx, the preferred-affinity score of each
	// matching leaf, or nil when every leaf has a zero score.
	leafScores []int64
}

func sharedCountsKey(requests resources.Requests, empty bool) string {
	parts := make([]string, 0, requests.Len()+1)
	requests.ForEach(func(name corev1.ResourceName, val resources.Amount) {
		parts = append(parts, string(name)+"="+val.String())
	})
	slices.Sort(parts)
	if empty {
		parts = append(parts, "empty")
	}
	return strings.Join(parts, ";")
}

// sharedCountsForPodSet returns the table to derive the counts of the PodSet
// from, or nil when the PodSet has to use its own computation: a delegated
// request is counted differently per leaf, DRA device limits cap leaves per
// PodSet, and multi-layer slices round the pod count of the inner domains.
func (s *TASFlavorSnapshot) sharedCountsForPodSet(
	ctx context.Context,
	r *topologyAssignmentPodRequirements,
	state *findTopologyAssignmentState,
	nodesEvaluator simulator.NodeFeasibilityEvaluator,
) (*sharedCounts, error) {
	if r.delegation != nil || len(state.sliceSizeAtLevel) > 0 {
		return nil, nil
	}
	match, condition, _, err := s.leafMatchFor(ctx, r, nodesEvaluator)
	if err != nil {
		return nil, err
	}
	if condition == nil || condition.hasBoundedDeviceLimit() {
		return nil, nil
	}
	table := s.sharedCountsFor(r)
	if table == nil {
		return nil, nil
	}
	if s.leafSetCountsFor(table, match, false) == nil {
		return nil, nil
	}
	return table, nil
}

// sharedCountsFor returns the up-to-date table for the pod request, creating
// it on first use. It returns nil when the tables are full.
func (s *TASFlavorSnapshot) sharedCountsFor(r *topologyAssignmentPodRequirements) *sharedCounts {
	if len(s.counts.usageLog) > maxUsageLog {
		s.forgetCounts()
	}
	key := sharedCountsKey(r.requests, r.podRequirements.SimulateEmpty)
	table := s.counts.shared[key]
	if table == nil {
		if len(s.counts.shared) >= maxSharedCounts {
			return nil
		}
		if s.counts.shared == nil {
			s.counts.shared = make(map[string]*sharedCounts)
		}
		table = &sharedCounts{
			requests: r.requests,
			empty:    r.podRequirements.SimulateEmpty,
			known:    make([]bool, len(s.leafCapacities)),
			leafPods: make([]int32, len(s.leafCapacities)),
			limiting: make([]corev1.ResourceName, len(s.leafCapacities)),
			logPos:   len(s.counts.usageLog),
		}
		s.counts.shared[key] = table
		return table
	}
	s.syncSharedCounts(table)
	return table
}

// countLeaf computes how many pods of the table's request fit on the leaf, and
// the resource keeping it from holding one.
func (s *TASFlavorSnapshot) countLeaf(table *sharedCounts, leafIdx int32, cachingRemainingResourcesEnabled bool) (int32, corev1.ResourceName) {
	remaining := s.remainingCapacityForLeaf(s.leafCandidates[leafIdx].leaf, table.empty, cachingRemainingResourcesEnabled)
	pods, limiting := table.requests.CountInWithLimitingResource(remaining.Get())
	if pods != 0 {
		limiting = ""
	}
	return pods, limiting
}

// leafSetCountsFor returns the sums of the table over the set of leaves,
// building them on first use. The table has to be current. Unless forced, it
// returns nil when the table holds as many sets as it may.
func (s *TASFlavorSnapshot) leafSetCountsFor(table *sharedCounts, match *leafMatch, force bool) *leafSetCounts {
	for _, set := range table.sets {
		if set.match == match {
			return set
		}
	}
	if !force && len(table.sets) >= maxLeafSets {
		return nil
	}
	set := &leafSetCounts{match: match, domainPods: make([]int32, s.domainCount)}
	if match.leafScores != nil {
		set.domainScores = make([]int64, s.domainCount)
	}
	cachingRemainingResourcesEnabled := features.Enabled(features.TASCachingRemainingResources)
	for _, leafIdx := range match.leaves {
		if !table.known[leafIdx] {
			table.leafPods[leafIdx], table.limiting[leafIdx] = s.countLeaf(table, leafIdx, cachingRemainingResourcesEnabled)
			table.known[leafIdx] = true
		}
		leaf := s.leafCandidates[leafIdx].leaf
		pods := table.leafPods[leafIdx]
		if set.domainScores != nil {
			if score := match.leafScores[leafIdx]; score != 0 {
				set.domainScores[leaf.idx] = score
				if pods > 0 {
					for d := leaf.parent; d != nil; d = d.parent {
						set.domainScores[d.idx] += score
					}
				}
			}
		}
		if pods != 0 {
			for d := &leaf.domain; d != nil; d = d.parent {
				set.domainPods[d.idx] += pods
			}
		} else if limiting := table.limiting[leafIdx]; limiting != "" {
			if set.resources == nil {
				set.resources = make(map[corev1.ResourceName]int)
			}
			set.resources[limiting]++
		}
	}
	table.sets = append(table.sets, set)
	return set
}

// syncSharedCounts recomputes the leaves whose usage changed since the table
// was current, and carries the change into the sums of the sets they are in.
func (s *TASFlavorSnapshot) syncSharedCounts(table *sharedCounts) {
	changed := s.counts.usageLog[table.logPos:]
	if table.empty || len(changed) == 0 {
		table.logPos = len(s.counts.usageLog)
		return
	}
	// A preemption search takes the same workloads out and puts them back many
	// times, so the log names the same leaves over and over: visit each once.
	if len(s.counts.sharedSeen) < len(s.leafCapacities) {
		s.counts.sharedSeen = make([]uint32, len(s.leafCapacities))
	}
	s.counts.sharedGeneration++
	cachingRemainingResourcesEnabled := features.Enabled(features.TASCachingRemainingResources)
	for _, leafIdx := range changed {
		if s.counts.sharedSeen[leafIdx] == s.counts.sharedGeneration {
			continue
		}
		s.counts.sharedSeen[leafIdx] = s.counts.sharedGeneration
		if !table.known[leafIdx] {
			continue
		}
		pods, limiting := s.countLeaf(table, leafIdx, cachingRemainingResourcesEnabled)
		oldPods := table.leafPods[leafIdx]
		before, delta := table.limiting[leafIdx], pods-oldPods
		if before == limiting && delta == 0 {
			continue
		}
		table.limiting[leafIdx], table.leafPods[leafIdx] = limiting, pods
		scoreSign := int64(0)
		if oldPods == 0 && pods > 0 {
			scoreSign = 1
		} else if oldPods > 0 && pods == 0 {
			scoreSign = -1
		}
		leaf := s.leafCandidates[leafIdx].leaf
		for _, set := range table.sets {
			if !set.match.matching[leafIdx] {
				continue
			}
			if before != limiting {
				if before != "" {
					if set.resources[before]--; set.resources[before] == 0 {
						delete(set.resources, before)
					}
				}
				if limiting != "" {
					if set.resources == nil {
						set.resources = make(map[corev1.ResourceName]int)
					}
					set.resources[limiting]++
				}
			}
			if delta != 0 {
				for d := &leaf.domain; d != nil; d = d.parent {
					set.domainPods[d.idx] += delta
				}
			}
			if scoreSign != 0 && set.domainScores != nil {
				if scoreDelta := scoreSign * set.match.leafScores[leafIdx]; scoreDelta != 0 {
					for d := leaf.parent; d != nil; d = d.parent {
						set.domainScores[d.idx] += scoreDelta
					}
				}
			}
		}
	}
	table.logPos = len(s.counts.usageLog)
}

// leafMatchFor returns the set of leaves the PodSet can run on. PodSets with
// the same node filters get the same set, and so share the per-domain sums.
func (s *TASFlavorSnapshot) leafMatchFor(
	ctx context.Context,
	requirements *topologyAssignmentPodRequirements,
	nodesEvaluator simulator.NodeFeasibilityEvaluator,
) (*leafMatch, *conditionMatch, *tasExclusionStats, error) {
	leaves, stats, err := s.getMatchingLeaves(ctx, requirements, nodesEvaluator)
	if err != nil {
		return nil, nil, nil, err
	}
	condition := s.matchingLeavesCache[*requirements.matchKey].condition
	if condition == nil {
		return nil, nil, stats, nil
	}
	if condition.match == nil {
		match := &leafMatch{matching: make([]bool, len(s.leafCapacities)), leaves: make([]int32, 0, len(leaves))}
		if condition.scores != nil {
			match.leafScores = make([]int64, len(s.leafCapacities))
		}
		for i, leaf := range leaves {
			leafIdx := s.leaves[leaf.GetID()].leafIdx
			match.matching[leafIdx] = true
			if match.leafScores != nil {
				match.leafScores[leafIdx] = condition.scores[i]
			}
		}
		for leafIdx, matching := range match.matching {
			if matching {
				match.leaves = append(match.leaves, int32(leafIdx))
			}
		}
		condition.match = match
	}
	return condition.match, condition, stats, nil
}

// deriveCounts fills the snapshot's domain states for the PodSet from the
// shared table, without visiting the leaves it can run on.
func (s *TASFlavorSnapshot) deriveCounts(
	ctx context.Context,
	table *sharedCounts,
	requirements *topologyAssignmentPodRequirements,
	state *findTopologyAssignmentState,
	nodesEvaluator simulator.NodeFeasibilityEvaluator,
) (*leafMatch, error) {
	match, _, matchStats, err := s.leafMatchFor(ctx, requirements, nodesEvaluator)
	if err != nil {
		return nil, err
	}
	state.stats.add(matchStats)
	set := s.leafSetCountsFor(table, match, true)

	s.domainStates = s.domainStates[:s.domainCount]
	clear(s.domainStates)
	for idx, pods := range set.domainPods {
		s.domainStates[idx].podCount[obligationNone] = pods
	}
	if set.domainScores != nil {
		for idx, score := range set.domainScores {
			s.domainStates[idx].affinityScore = score
		}
		s.counts.stats.sharedScored++
	}

	// Only the domains at the slice level and above carry numbers that depend
	// on the slice shape; below it a domain only has its pod count.
	s.counts.aboveSliceOnly = true
	for _, root := range s.roots {
		s.fillInCountsHelper(root, state.shape(), state.sliceLevelIdx, 0, state.sliceSizeAtLevel, false)
	}
	s.counts.aboveSliceOnly = false

	set.addResourcesTo(state.stats)
	return match, nil
}

// addResourcesTo adds the per-resource exclusion counts of the set to stats.
func (set *leafSetCounts) addResourcesTo(stats *tasExclusionStats) {
	for res, count := range set.resources {
		if stats.Resources == nil {
			stats.Resources = make(map[corev1.ResourceName]int)
		}
		stats.Resources[res] += count
	}
}

// updateCountsFromShared brings the kept answer of a PodSet up to date by
// reading the changed leaves from the shared table.
func (s *TASFlavorSnapshot) updateCountsFromShared(
	ctx context.Context,
	table *sharedCounts,
	entry *countsCacheEntry,
	requirements *topologyAssignmentPodRequirements,
	state *findTopologyAssignmentState,
	nodesEvaluator simulator.NodeFeasibilityEvaluator,
) (*leafMatch, error) {
	match, _, matchStats, err := s.leafMatchFor(ctx, requirements, nodesEvaluator)
	if err != nil {
		return nil, err
	}
	state.stats.add(matchStats)
	set := s.leafSetCountsFor(table, match, true)

	s.domainStates = s.domainStates[:s.domainCount]
	copy(s.domainStates, entry.states)

	generation, dirty := s.startDirtyMarking()
	for _, leafIdx := range s.counts.usageLog[entry.logPos:] {
		if !match.matching[leafIdx] {
			continue
		}
		leaf := s.leafCandidates[leafIdx].leaf
		if s.counts.dirty[leaf.idx] == generation {
			continue
		}
		s.domainStates[leaf.idx].podCount[obligationNone] = table.leafPods[leafIdx]
		dirty = s.markDirty(leaf, generation, dirty)
	}
	entry.logPos = len(s.counts.usageLog)
	s.rollUpDirty(entry, state, generation, dirty)

	set.addResourcesTo(state.stats)
	return match, nil
}
