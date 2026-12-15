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
	"fmt"

	corev1 "k8s.io/api/core/v1"

	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	"sigs.k8s.io/kueue/pkg/features"
)

// Incremental per-domain counts.
//
// fillInCounts answers, for one PodSet, how many pods and slices fit in every
// domain of the topology. A preemption search asks that question for the same
// PodSet many times, each time after adding or removing the usage of a few
// workloads. Instead of recomputing every leaf and rolling everything up again,
// the snapshot keeps the answer of a PodSet and, on the next question, recomputes
// only the leaves whose usage changed since then, and their ancestors.
//
// The kept answer never outlives the snapshot, and everything that the full
// computation reads besides leaf usage either makes the request ineligible
// (see incrementalCountsApply) or drops the kept answers (forgetCounts).
//
// All of this is behind the TASIncrementalCounts feature gate. With the gate
// off, nothing is kept, and the hooks called from tas_flavor_snapshot.go
// (recordLeafUsageChange, forgetCounts, recordLeafLimiting, skipSubtree)
// do nothing.

const (
	// maxCountsCacheEntries bounds the memory held by kept answers. Each kept
	// answer is one domainState per domain.
	maxCountsCacheEntries = 32
)

var (
	// verifyCounts recomputes everything after each answer that did not come
	// from the full computation, and panics on any difference. It is only set
	// by tests.
	verifyCounts = false
	// eagerCounts keeps the answer from the first question on, so that small
	// tests exercise the incremental path. It is only set by tests.
	eagerCounts = false
)

// countsModeType selects how fillInCounts gets the per-domain counts.
type countsModeType string

const (
	// countsModeOff always runs the full computation.
	countsModeOff countsModeType = "Off"
	// countsModeOn answers with the incremental and shared computation.
	countsModeOn countsModeType = "On"
)

// currentCountsMode returns the mode selected by the TASIncrementalCounts
// feature gate.
func currentCountsMode() countsModeType {
	if features.Enabled(features.TASIncrementalCounts) {
		return countsModeOn
	}
	return countsModeOff
}

// tasCountsCache is what a TASFlavorSnapshot keeps in order not to recompute
// the per-domain counts from every leaf. The zero value is ready to use, and
// stays empty while the mode is countsModeOff.
type tasCountsCache struct {
	// perPodSet keeps, per PodSet, the per-domain counts computed by
	// fillInCounts, so that the next computation only has to redo the leaves
	// whose usage changed.
	perPodSet map[podSetMatchKey]*countsCacheEntry
	// kept is the number of perPodSet entries holding an answer.
	kept int
	// usageLog lists, by leafIdx, the leaves whose remaining capacity changed
	// while any answer was kept.
	usageLog []int32

	// dirty marks, by domain.idx, the domains to recompute during an
	// incremental update: those stamped with the current generation. dirtyIdx
	// lists them.
	dirty      []uint32
	dirtyIdx   []int
	generation uint32
	// dirtyOnly makes fillInCountsHelper descend only into marked domains.
	dirtyOnly bool
	// aboveSliceOnly makes fillInCountsHelper stop at the slice level, below
	// which the pod counts are already in place.
	aboveSliceOnly bool

	// leafLimiting, when set, receives by leafIdx the resource that keeps a
	// leaf visited by fillLeafCounts from holding a single pod, or "" when it
	// can hold one.
	leafLimiting []corev1.ResourceName
	// overlayLimiting is scratch space for overlayAssumedUsage, by leafIdx.
	overlayLimiting []corev1.ResourceName
	// comparedStates is scratch space for countsDifferenceFromFull.
	comparedStates []domainState

	// shared holds one table of pod counts per distinct pod request, shared by
	// every PodSet. See tas_shared_counts.go.
	shared map[string]*sharedCounts
	// sharedSeen marks, by leafIdx, the leaves already refreshed in the current
	// sync of a shared table: those stamped with sharedGeneration.
	sharedSeen       []uint32
	sharedGeneration uint32

	// matchesByCondition holds what the evaluator answered per distinct set of
	// node filters (see matchConditionKey), so that PodSets with the same
	// filters share one pass over the nodes and one set of leaves. See
	// tas_match_conditions.go.
	matchesByCondition map[string]*conditionMatch
	// matchNodesSnapshot is the nodesSnapshot that matchesByCondition was
	// built against.
	matchNodesSnapshot *nodesSnapshot

	// stats counts how the answers were obtained. It is read by tests.
	stats countsCacheStats
}

// countsCacheStats counts the answers of fillInCounts that did not come from
// the full computation.
type countsCacheStats struct {
	// incremental counts the answers brought up to date from a kept answer.
	incremental int
	// withAssumedUsage counts the answers completed with the usage assumed for
	// the PodSets placed earlier in the same call.
	withAssumedUsage int
	// derived counts the answers derived from a shared table.
	derived int
	// sharedScored counts the answers derived from a shared table with
	// preferred-affinity scores maintained on top.
	sharedScored int
	// matchReused counts the node matchings taken from a PodSet with the same
	// node filters.
	matchReused int
}

// recordLeafLimiting notes the resource that keeps the leaf from holding a
// single pod, when the caller of fillLeafCounts asked for it.
func (c *tasCountsCache) recordLeafLimiting(leaf *leafDomain, podCount int32, limiting corev1.ResourceName) {
	if c.leafLimiting == nil {
		return
	}
	if podCount != 0 {
		limiting = ""
	}
	c.leafLimiting[leaf.leafIdx] = limiting
}

// skipSubtree reports whether fillInCountsHelper leaves the state of the child
// domain as it is: during an incremental update the state of an unmarked child
// is already up to date, and below the slice level the counts derived from a
// shared table are already in place.
func (c *tasCountsCache) skipSubtree(child *domain, childLevel, sliceLevelIdx int) bool {
	return (c.dirtyOnly && c.dirty[child.idx] != c.generation) ||
		(c.aboveSliceOnly && childLevel > sliceLevelIdx)
}

// countsParams are the inputs of the roll-up that depend on the request rather
// than on the PodSet, so a kept answer is only reused when they are unchanged.
type countsParams struct {
	shape         sliceShape
	sliceLevelIdx int
	// sliceSizes is the printed form of the multi-layer slice sizes, empty when
	// there are none.
	sliceSizes string
}

func countsParamsOf(state *findTopologyAssignmentState) countsParams {
	params := countsParams{shape: state.shape(), sliceLevelIdx: state.sliceLevelIdx}
	if len(state.sliceSizeAtLevel) > 0 {
		params.sliceSizes = fmt.Sprint(state.sliceSizeAtLevel)
	}
	return params
}

// countsCacheEntry is what the snapshot remembers about one PodSet.
type countsCacheEntry struct {
	params countsParams

	// states is the answer as of logPos, indexed by domain.idx. Nil until the
	// PodSet has been asked about twice: a PodSet evaluated once pays nothing.
	states []domainState
	// logPos is the length of the snapshot's usage log when states was current.
	logPos int

	// matching tells, by leafIdx, the leaves the PodSet can run on.
	matching []bool
	// limiting holds, by leafIdx, the resource that keeps a matching leaf from
	// holding a single pod, and resources counts the leaves per such resource.
	// Together they reproduce the exclusion statistics of the full computation.
	limiting  []corev1.ResourceName
	resources map[corev1.ResourceName]int
}

// incrementalCountsApply reports whether the full computation for this request
// reads nothing but the leaf usage and the cached set of matching leaves.
func (s *TASFlavorSnapshot) incrementalCountsApply(r *topologyAssignmentPodRequirements, state *findTopologyAssignmentState) bool {
	switch {
	case r.matchKey == nil, !features.Enabled(features.TASCacheNodeMatchResults):
		// Without the cached leaf set there is nothing to key the answer on.
		return false
	case r.leader != nil, state.leaderCount > 0, state.leaderFeasibleLeaves != nil:
		return false
	case s.virtualHostname, !s.leafIsNode():
		// Usage is then also tracked per domain, outside the leaves.
		return false
	case r.requiredReplacementDomain != "", state.spreadCounts != nil:
		return false
	}
	return true
}

// recordLeafUsageChange notes that the capacity left on a leaf changed.
func (s *TASFlavorSnapshot) recordLeafUsageChange(leaf *leafDomain) {
	if s.counts.kept > 0 || len(s.counts.shared) > 0 {
		s.counts.usageLog = append(s.counts.usageLog, int32(leaf.leafIdx))
	}
}

// forgetCounts drops every kept answer.
func (s *TASFlavorSnapshot) forgetCounts() {
	if len(s.counts.perPodSet) == 0 && len(s.counts.shared) == 0 && len(s.counts.usageLog) == 0 {
		return
	}
	clear(s.counts.perPodSet)
	clear(s.counts.shared)
	s.counts.kept = 0
	s.counts.usageLog = s.counts.usageLog[:0]
}

// countsLeafData is what the answer loaded for a PodSet knows about the leaves:
// which ones the PodSet can run on, and the resource keeping each of them from
// holding a pod. Both are indexed by leafIdx.
type countsLeafData struct {
	matching []bool
	limiting []corev1.ResourceName
}

// fillInCountsCached is fillInCounts for countsModeOn. It loads the counts
// from the answers kept in the snapshot where it can, and from the full
// computation otherwise.
func (s *TASFlavorSnapshot) fillInCountsCached(
	ctx context.Context,
	requirements *topologyAssignmentPodRequirements,
	state *findTopologyAssignmentState,
	nodesEvaluator simulator.NodeFeasibilityEvaluator,
) error {
	if !s.incrementalCountsApply(requirements, state) {
		return s.fillInCountsFull(ctx, requirements, state, nodesEvaluator)
	}
	if requirements.assumedUsage == nil || len(requirements.assumedUsage.perDomain) == 0 {
		_, err := s.fillInCountsFromKept(ctx, requirements, state, false, nodesEvaluator)
		return err
	}
	// The PodSets of the workload placed earlier in this call took capacity
	// that the snapshot does not know of. That usage is specific to the call,
	// so the kept answer is computed without it, and the leaves it touches are
	// recomputed on top, without being kept.
	withoutAssumed := *requirements
	withoutAssumed.assumedUsage = &assumedUsage{}
	leafData, err := s.fillInCountsFromKept(ctx, &withoutAssumed, state, true, nodesEvaluator)
	if err != nil {
		return err
	}
	if leafData == nil {
		return s.fillInCountsFull(ctx, requirements, state, nodesEvaluator)
	}
	s.overlayAssumedUsage(requirements, state, leafData)
	s.counts.stats.withAssumedUsage++
	return s.checkCounts(ctx, requirements, state, nodesEvaluator)
}

// fillInCountsFromKept loads the counts of the PodSet into the domain states,
// from the kept answer when there is one. With needLeafData it returns the
// per-leaf data behind the answer, or nil, with nothing computed, when the
// answer would have to come from the plain full computation.
func (s *TASFlavorSnapshot) fillInCountsFromKept(
	ctx context.Context,
	requirements *topologyAssignmentPodRequirements,
	state *findTopologyAssignmentState,
	needLeafData bool,
	nodesEvaluator simulator.NodeFeasibilityEvaluator,
) (*countsLeafData, error) {
	key := *requirements.matchKey
	_, matched := s.matchingLeavesCache[key]
	table, err := s.sharedCountsForPodSet(ctx, requirements, state, nodesEvaluator)
	if err != nil {
		return nil, err
	}
	if requirements.podRequirements.SimulateEmpty {
		// The answer for the empty cluster is not kept per PodSet: deriving it
		// from the shared table is already cheap, and it never changes.
		if table == nil {
			if needLeafData {
				return nil, nil
			}
			return nil, s.fillInCountsFull(ctx, requirements, state, nodesEvaluator)
		}
		return s.deriveAndVerify(ctx, table, requirements, state, nodesEvaluator)
	}
	params := countsParamsOf(state)
	entry := s.counts.perPodSet[key]
	if entry == nil || entry.params != params {
		if s.counts.perPodSet == nil {
			s.counts.perPodSet = make(map[podSetMatchKey]*countsCacheEntry)
		}
		if entry == nil && len(s.counts.perPodSet) >= maxCountsCacheEntries {
			s.forgetCounts()
			if table != nil {
				table = s.sharedCountsFor(requirements)
			}
		}
		if entry != nil && entry.states != nil {
			s.counts.kept--
		}
		entry = &countsCacheEntry{params: params}
		s.counts.perPodSet[key] = entry
		// A PodSet asked about once is not worth keeping an answer for, unless
		// the caller needs the per-leaf data that comes with it; and an answer
		// is only kept once the matching leaves come from the cache.
		if !matched || (!eagerCounts && !needLeafData) {
			if table != nil {
				return s.deriveAndVerify(ctx, table, requirements, state, nodesEvaluator)
			}
			if needLeafData {
				return nil, nil
			}
			return nil, s.fillInCountsFull(ctx, requirements, state, nodesEvaluator)
		}
	}
	// With a table, deriving the answer again is cheaper than updating it once
	// many leaves changed. Without one there is no such point: the update
	// visits each changed leaf once, so at worst it costs what the full
	// computation costs.
	manyChanges := table != nil && len(s.counts.usageLog)-entry.logPos > len(s.leafCapacities)/4
	if entry.states == nil || manyChanges || (table == nil && entry.limiting == nil) {
		// Asked for the second time: from now on the answer is worth keeping.
		if table == nil {
			if err := s.fillInCountsAndKeep(ctx, entry, requirements, state, nodesEvaluator); err != nil {
				return nil, err
			}
			return entry.leafData(), nil
		}
		leafData, err := s.deriveAndVerify(ctx, table, requirements, state, nodesEvaluator)
		if err != nil {
			return nil, err
		}
		s.keepCounts(entry)
		// The per-leaf exclusion data is only maintained by the per-PodSet path.
		entry.limiting, entry.matching, entry.resources = nil, nil, nil
		return leafData, nil
	}
	leafData := entry.leafData()
	if table != nil {
		entry.limiting, entry.matching, entry.resources = nil, nil, nil
		match, err := s.updateCountsFromShared(ctx, table, entry, requirements, state, nodesEvaluator)
		if err != nil {
			return nil, err
		}
		leafData = &countsLeafData{matching: match.matching, limiting: table.limiting}
	} else if err := s.updateCounts(ctx, entry, requirements, state, nodesEvaluator); err != nil {
		return nil, err
	}
	s.counts.stats.incremental++
	if err := s.checkCounts(ctx, requirements, state, nodesEvaluator); err != nil {
		return nil, err
	}
	return leafData, nil
}

// deriveAndVerify loads the counts of the PodSet from the shared table.
func (s *TASFlavorSnapshot) deriveAndVerify(
	ctx context.Context,
	table *sharedCounts,
	requirements *topologyAssignmentPodRequirements,
	state *findTopologyAssignmentState,
	nodesEvaluator simulator.NodeFeasibilityEvaluator,
) (*countsLeafData, error) {
	match, err := s.deriveCounts(ctx, table, requirements, state, nodesEvaluator)
	if err != nil {
		return nil, err
	}
	s.counts.stats.derived++
	if err := s.checkCounts(ctx, requirements, state, nodesEvaluator); err != nil {
		return nil, err
	}
	return &countsLeafData{matching: match.matching, limiting: table.limiting}, nil
}

// keepCounts stores the domain states just computed as the answer of entry.
func (s *TASFlavorSnapshot) keepCounts(entry *countsCacheEntry) {
	if entry.states == nil {
		s.counts.kept++
	}
	entry.states = append(entry.states[:0], s.domainStates[:s.domainCount]...)
	entry.logPos = len(s.counts.usageLog)
}

func (e *countsCacheEntry) leafData() *countsLeafData {
	return &countsLeafData{matching: e.matching, limiting: e.limiting}
}

// overlayAssumedUsage recomputes, on top of the counts loaded without it, the
// leaves holding usage assumed within this call, and their ancestors.
func (s *TASFlavorSnapshot) overlayAssumedUsage(requirements *topologyAssignmentPodRequirements, state *findTopologyAssignmentState, leafData *countsLeafData) {
	generation, dirty := s.startDirtyMarking()
	if len(s.counts.overlayLimiting) < len(s.leafCapacities) {
		s.counts.overlayLimiting = make([]corev1.ResourceName, len(s.leafCapacities))
	}
	leafState := *state
	leafState.stats = newTASExclusionStats()
	s.counts.leafLimiting = s.counts.overlayLimiting
	defer func() { s.counts.leafLimiting = nil }()
	cachingRemainingResourcesEnabled := features.Enabled(features.TASCachingRemainingResources)
	for domainID := range requirements.assumedUsage.perDomain {
		leaf := s.leaves[domainID]
		if leaf == nil || !leafData.matching[leaf.leafIdx] {
			continue
		}
		s.fillLeafCounts(leaf, requirements, &leafState, cachingRemainingResourcesEnabled)
		before, after := leafData.limiting[leaf.leafIdx], s.counts.overlayLimiting[leaf.leafIdx]
		if before != after {
			if state.stats.Resources == nil {
				state.stats.Resources = make(map[corev1.ResourceName]int)
			}
			if before != "" {
				if state.stats.Resources[before]--; state.stats.Resources[before] == 0 {
					delete(state.stats.Resources, before)
				}
			}
			if after != "" {
				state.stats.Resources[after]++
			}
		}
		dirty = s.markDirty(leaf, generation, dirty)
	}
	s.rollUpDirty(nil, state, generation, dirty)
}

// fillInCountsAndKeep runs the full computation and keeps its answer in entry.
func (s *TASFlavorSnapshot) fillInCountsAndKeep(
	ctx context.Context,
	entry *countsCacheEntry,
	requirements *topologyAssignmentPodRequirements,
	state *findTopologyAssignmentState,
	nodesEvaluator simulator.NodeFeasibilityEvaluator,
) error {
	if entry.limiting == nil {
		entry.limiting = make([]corev1.ResourceName, len(s.leafCapacities))
	} else {
		clear(entry.limiting)
	}
	s.counts.leafLimiting = entry.limiting
	err := s.fillInCountsFull(ctx, requirements, state, nodesEvaluator)
	s.counts.leafLimiting = nil
	if err != nil {
		return err
	}
	if entry.matching == nil {
		leaves, _, err := s.getMatchingLeaves(ctx, requirements, nodesEvaluator)
		if err != nil {
			return err
		}
		entry.matching = make([]bool, len(s.leafCapacities))
		for _, leaf := range leaves {
			entry.matching[s.leaves[leaf.GetID()].leafIdx] = true
		}
	}
	entry.resources = make(map[corev1.ResourceName]int)
	for _, res := range entry.limiting {
		if res != "" {
			entry.resources[res]++
		}
	}
	s.keepCounts(entry)
	return nil
}

// updateCounts brings the kept answer up to date with the usage changes made
// since it was computed, and loads it into the snapshot's domain states.
func (s *TASFlavorSnapshot) updateCounts(
	ctx context.Context,
	entry *countsCacheEntry,
	requirements *topologyAssignmentPodRequirements,
	state *findTopologyAssignmentState,
	nodesEvaluator simulator.NodeFeasibilityEvaluator,
) error {
	_, matchStats, err := s.getMatchingLeaves(ctx, requirements, nodesEvaluator)
	if err != nil {
		return err
	}
	state.stats.add(matchStats)

	s.domainStates = s.domainStates[:s.domainCount]
	copy(s.domainStates, entry.states)

	generation, dirty := s.startDirtyMarking()

	// The exclusion statistics of the changed leaves are diverted, and folded
	// into the kept per-resource counts instead.
	leafState := *state
	leafState.stats = newTASExclusionStats()
	s.counts.leafLimiting = entry.limiting
	cachingRemainingResourcesEnabled := features.Enabled(features.TASCachingRemainingResources)
	for _, leafIdx := range s.counts.usageLog[entry.logPos:] {
		if !entry.matching[leafIdx] {
			continue
		}
		leaf := s.leafCandidates[leafIdx].leaf
		if s.counts.dirty[leaf.idx] == generation {
			continue
		}
		before := entry.limiting[leafIdx]
		s.fillLeafCounts(leaf, requirements, &leafState, cachingRemainingResourcesEnabled)
		if after := entry.limiting[leafIdx]; after != before {
			if before != "" {
				if entry.resources[before]--; entry.resources[before] == 0 {
					delete(entry.resources, before)
				}
			}
			if after != "" {
				entry.resources[after]++
			}
		}
		dirty = s.markDirty(leaf, generation, dirty)
	}
	s.counts.leafLimiting = nil
	entry.logPos = len(s.counts.usageLog)
	s.rollUpDirty(entry, state, generation, dirty)
	for res, count := range entry.resources {
		if state.stats.Resources == nil {
			state.stats.Resources = make(map[corev1.ResourceName]int)
		}
		state.stats.Resources[res] += count
	}
	return nil
}

// startDirtyMarking opens a new round of marking domains to recompute.
func (s *TASFlavorSnapshot) startDirtyMarking() (uint32, []int) {
	if len(s.counts.dirty) < s.domainCount {
		s.counts.dirty = make([]uint32, s.domainCount)
	}
	s.counts.generation++
	return s.counts.generation, s.counts.dirtyIdx[:0]
}

// markDirty marks the leaf and its ancestors for recomputation.
func (s *TASFlavorSnapshot) markDirty(leaf *leafDomain, generation uint32, dirty []int) []int {
	for d := &leaf.domain; d != nil && s.counts.dirty[d.idx] != generation; d = d.parent {
		s.counts.dirty[d.idx] = generation
		dirty = append(dirty, d.idx)
	}
	return dirty
}

// rollUpDirty recomputes the marked domains from their children and stores
// their new state in the kept answer, if one is given.
func (s *TASFlavorSnapshot) rollUpDirty(entry *countsCacheEntry, state *findTopologyAssignmentState, generation uint32, dirty []int) {
	s.counts.dirtyIdx = dirty
	if len(dirty) == 0 {
		return
	}
	s.counts.dirtyOnly = true
	for _, root := range s.roots {
		if s.counts.dirty[root.idx] == generation {
			s.fillInCountsHelper(root, state.shape(), state.sliceLevelIdx, 0, state.sliceSizeAtLevel, false)
		}
	}
	s.counts.dirtyOnly = false
	if entry == nil {
		return
	}
	for _, idx := range dirty {
		entry.states[idx] = s.domainStates[idx]
	}
}

// checkCounts is called wherever the counts loaded in the domain states did
// not come from the full computation.
func (s *TASFlavorSnapshot) checkCounts(
	ctx context.Context,
	requirements *topologyAssignmentPodRequirements,
	state *findTopologyAssignmentState,
	nodesEvaluator simulator.NodeFeasibilityEvaluator,
) error {
	if !verifyCounts {
		return nil
	}
	difference, _, err := s.countsDifferenceFromFull(ctx, requirements, state, nodesEvaluator)
	if err != nil {
		return err
	}
	if difference != "" {
		panic("TAS counts differ from the full computation: " + difference)
	}
	return nil
}

// countsDifferenceFromFull runs the full computation and describes the first
// difference from the domain states and exclusion statistics currently loaded,
// or returns "" when they agree. It leaves the domain states of the full
// computation loaded, and returns its exclusion statistics.
func (s *TASFlavorSnapshot) countsDifferenceFromFull(
	ctx context.Context,
	requirements *topologyAssignmentPodRequirements,
	state *findTopologyAssignmentState,
	nodesEvaluator simulator.NodeFeasibilityEvaluator,
) (string, *tasExclusionStats, error) {
	s.counts.comparedStates = append(s.counts.comparedStates[:0], s.domainStates[:s.domainCount]...)
	got := s.counts.comparedStates
	full := *state
	full.stats = newTASExclusionStats()
	if err := s.fillInCountsFull(ctx, requirements, &full, nodesEvaluator); err != nil {
		return "", nil, err
	}
	for i := range got {
		if got[i] != s.domainStates[i] {
			return fmt.Sprintf("domain %d: got %+v, full computation %+v", i, got[i], s.domainStates[i]), full.stats, nil
		}
	}
	gotStats := fmt.Sprintf("%d: %s", state.stats.TotalNodes, state.stats.formatReasons())
	fullStats := fmt.Sprintf("%d: %s", full.stats.TotalNodes, full.stats.formatReasons())
	if gotStats != fullStats {
		return fmt.Sprintf("exclusion stats: got %q, full computation %q", gotStats, fullStats), full.stats, nil
	}
	return "", full.stats, nil
}
