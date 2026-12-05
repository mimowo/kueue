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

// Scenario expectation tables for SC01-SC16.
//
// ModeToday entries are verified against the Pod-based Deployment integration on
// this commit. ModeOptionA, ModeOptionAC ("A+"), and ModeOptionB entries are
// unverified predictions entered from the scenario brief before either prototype
// exists; the prototype workers will confirm or update them.

func depOut(avail int32, running, gated, notReady, updated int, byFlavor map[string]int, minAvail int32) DeploymentOutcome {
	if byFlavor == nil {
		byFlavor = map[string]int{}
	}
	return DeploymentOutcome{
		Available:       avail,
		Running:         running,
		Gated:           gated,
		NotReady:        notReady,
		Updated:         updated,
		RunningByFlavor: byFlavor,
		MinAvailable:    minAvail,
	}
}

func f1Only(count int) map[string]int {
	if count == 0 {
		return map[string]int{}
	}
	return map[string]int{"f1": count}
}

func res1(f1 int64) map[string]int64 {
	return map[string]int64{"f1": f1}
}

func res2(f1, f2 int64) map[string]int64 {
	return map[string]int64{"f1": f1, "f2": f2}
}

func webOutcome(web DeploymentOutcome, reserved map[string]int64, jobs ...string) Outcome {
	return Outcome{
		Deployments:      map[string]DeploymentOutcome{"web": web},
		ReservedMilliCPU: reserved,
		UnsuspendedJobs:  jobs,
	}
}

func webOtherOutcome(web, other DeploymentOutcome, reserved map[string]int64) Outcome {
	return Outcome{
		Deployments: map[string]DeploymentOutcome{
			"web":   web,
			"other": other,
		},
		ReservedMilliCPU: reserved,
	}
}

func allModes(o Outcome) map[Mode]Outcome {
	return map[Mode]Outcome{
		ModeToday:    o,
		ModeOptionA:  o,
		ModeOptionAC: o,
		ModeOptionB:  o,
	}
}

var (
	// SC01: Create web (4x500m) in 2 CPU CQ.
	expectSC01Final = allModes(webOutcome(
		depOut(4, 4, 0, 0, 4, f1Only(4), MinAvailableAny),
		res1(2000),
	))

	// SC02: Create web (4x500m) in 1 CPU CQ.
	expectSC02Final = map[Mode]Outcome{
		ModeToday: webOutcome(
			depOut(2, 2, 2, 0, 2, f1Only(2), MinAvailableAny),
			res1(1000),
		),
		ModeOptionA: webOutcome(
			depOut(0, 0, 4, 0, 0, nil, MinAvailableAny),
			res1(0),
		),
		ModeOptionAC: webOutcome(
			depOut(0, 0, 4, 0, 0, nil, MinAvailableAny),
			res1(0),
		),
		ModeOptionB: webOutcome(
			depOut(0, 0, 4, 0, 0, nil, MinAvailableAny),
			res1(0),
		),
	}

	// SC03: Scale web 2 -> 4 -> 6 -> 4 in 2 CPU CQ.
	expectSC03A = allModes(webOutcome(
		depOut(2, 2, 0, 0, 2, f1Only(2), MinAvailableAny),
		res1(1000),
	))
	expectSC03B = allModes(webOutcome(
		depOut(4, 4, 0, 0, 4, f1Only(4), 2),
		res1(2000),
	))
	expectSC03C = allModes(webOutcome(
		depOut(4, 4, 2, 0, 4, f1Only(4), 4),
		res1(2000),
	))
	expectSC03D = allModes(webOutcome(
		depOut(4, 4, 0, 0, 4, f1Only(4), 4),
		res1(2000),
	))

	// SC04: Create web (4x500m) and other (2x500m), then scale web to 2.
	expectSC04A = allModes(webOtherOutcome(
		depOut(4, 4, 0, 0, 4, f1Only(4), 4),
		depOut(0, 0, 2, 0, 0, nil, MinAvailableAny),
		res1(2000),
	))
	expectSC04B = allModes(webOtherOutcome(
		depOut(2, 2, 0, 0, 2, f1Only(2), 2),
		depOut(2, 2, 0, 0, 2, f1Only(2), MinAvailableAny),
		res1(2000),
	))

	// SC05: Scale web 4 -> 0 -> 4 in 2 CPU CQ.
	expectSC05A = allModes(webOutcome(
		depOut(0, 0, 0, 0, 0, nil, 0),
		res1(0),
	))
	expectSC05B = allModes(webOutcome(
		depOut(4, 4, 0, 0, 4, f1Only(4), 0),
		res1(2000),
	))

	// SC06: Image-only rollout with maxSurge=0, maxUnavailable=1 in 2 CPU CQ.
	expectSC06Final = allModes(webOutcome(
		depOut(4, 4, 0, 0, 4, f1Only(4), 3),
		res1(2000),
	))

	// SC07: Image-only rollout with maxSurge=1, maxUnavailable=0 in 2.5 CPU CQ.
	expectSC07Final = allModes(webOutcome(
		depOut(4, 4, 0, 0, 4, f1Only(4), 4),
		res1(2000),
	))

	// SC08: Image-only rollout with maxSurge=1, maxUnavailable=0 in 2 CPU CQ (no surge room).
	expectSC08Final = allModes(webOutcome(
		depOut(4, 4, 1, 0, 0, f1Only(4), 4),
		res1(2000),
	))

	// SC09: KEP Scenario 1 — image-only rollout with a competing pending Deployment.
	expectSC09Today = webOtherOutcome(
		depOut(3, 3, 1, 0, 0, f1Only(3), 3),
		depOut(1, 1, 1, 0, 1, f1Only(1), MinAvailableAny),
		res1(2000),
	)
	// Under Option A, every rollout step releases 500m into BestEffortFIFO and races
	// old-RS shrink vs new-RS slice creation vs the 100ms InadmissibleWorkloadRequeuer
	// batch timer, producing both stalled (3/3/1/0/{0..3} + other 1/1/1/0/1) and
	// completed (4/4/0/0/4 + other 0/0/2/0/0) end states. Marked RecordOnly per
	// coordinator decision; measured distribution is reported in reports/opt-a.md.
	expectSC09A      = Outcome{RecordOnly: true}
	expectSC09BAndAC = webOtherOutcome(
		depOut(4, 4, 0, 0, 4, f1Only(4), 3),
		depOut(0, 0, 2, 0, 0, nil, MinAvailableAny),
		res1(2000),
	)
	expectSC09Final = map[Mode]Outcome{
		ModeToday:    expectSC09Today,
		ModeOptionA:  expectSC09A,
		ModeOptionAC: expectSC09BAndAC,
		ModeOptionB:  expectSC09BAndAC,
	}

	// SC10: KEP Scenario 2 — rollout that increases CPU request (500m -> 600m) in 1.6 CPU CQ
	// with a competing 400m Deployment.
	// Record-only in today mode (agreed with coordinator): both
	// (web 2/2/1/0/1, other 1/1/0/0/1, res f1=1500) and
	// (web 2/2/1/0/0, other 1/1/0/0/1, res f1=1400) were observed. Under
	// BestEffortFIFO + SchedulingEquivalenceHashing, other (400m) sits in
	// inadmissibleWorkloads waiting for the 100ms InadmissibleWorkloadRequeuer
	// batch window while web's new 600m Pod has a different scheduling hash and
	// enters the active heap directly; if web's first 600m replacement arrives
	// before the batch fires it takes 600m (1500m final), and under host load
	// when it arrives after the batch fires other takes 400m first (1400m final).
	expectSC10Today = Outcome{RecordOnly: true}
	// Record-only in Option A (agreed with coordinator): both 1500m (updated=1) and
	// 1400m (updated=0) were observed across 20 runs via the same 100ms requeuer race
	// as today mode. Measured distribution is reported in reports/opt-a.md.
	expectSC10A      = Outcome{RecordOnly: true}
	expectSC10BAndAC = webOtherOutcome(
		depOut(2, 2, 1, 0, 1, f1Only(2), 2),
		depOut(0, 0, 1, 0, 0, nil, MinAvailableAny),
		res1(1600),
	)
	expectSC10Final = map[Mode]Outcome{
		ModeToday:    expectSC10Today,
		ModeOptionA:  expectSC10A,
		ModeOptionAC: expectSC10BAndAC,
		ModeOptionB:  expectSC10BAndAC,
	}

	// SC11: Higher-priority batch/v1 Job (4x500m) preempts web, then finishes.
	expectSC11A = allModes(webOutcome(
		depOut(0, 0, 4, 0, 0, nil, 0),
		res1(2000),
		"batch",
	))
	expectSC11B = allModes(webOutcome(
		depOut(4, 4, 0, 0, 4, f1Only(4), 0),
		res1(2000),
	))

	// SC12: PartialPreemption enabled; higher-priority batch/v1 Job (2x500m) preempts half of web, then finishes.
	// PartialPreemption is Stretch (after Stage 2 is reported), so Stage 1 (A) and Stage 2 (A+) preempt web whole.
	expectSC12APartial = webOutcome(
		depOut(2, 2, 2, 0, 2, f1Only(2), 2),
		res1(2000),
		"batch",
	)
	expectSC12AWhole = webOutcome(
		depOut(0, 0, 4, 0, 0, nil, 0),
		res1(1000),
		"batch",
	)
	expectSC12A = map[Mode]Outcome{
		ModeToday:    expectSC12APartial,
		ModeOptionA:  expectSC12AWhole,
		ModeOptionAC: expectSC12AWhole,
		ModeOptionB:  expectSC12APartial,
	}
	expectSC12BPartial = webOutcome(
		depOut(4, 4, 0, 0, 4, f1Only(4), 2),
		res1(2000),
	)
	expectSC12BWhole = webOutcome(
		depOut(4, 4, 0, 0, 4, f1Only(4), 0),
		res1(2000),
	)
	expectSC12B = map[Mode]Outcome{
		ModeToday:    expectSC12BPartial,
		ModeOptionA:  expectSC12BWhole,
		ModeOptionAC: expectSC12BWhole,
		ModeOptionB:  expectSC12BPartial,
	}

	// SC13: Rollout with maxSurge=1, maxUnavailable=0 changing image and priority (low -> high) together.
	// MinAvailable is MinAvailableAny in today because preemption and Pod recreation race.
	// In Option A, the new RS Workload preempts the old RS Workload (full outage, MinAvailable=0),
	// then jobframework updates the old RS Workload's WorkloadPriorityClass to high in place,
	// canceling preemption so the old RS re-admits all 4 Pods while the new RS stays gated.
	expectSC13BAndAC = webOutcome(
		depOut(4, 4, 1, 0, 0, f1Only(4), 4),
		res1(2000),
	)
	expectSC13Final = map[Mode]Outcome{
		ModeToday: webOutcome(
			depOut(4, 4, 0, 0, 4, f1Only(4), MinAvailableAny),
			res1(2000),
		),
		ModeOptionA: webOutcome(
			depOut(4, 4, 1, 0, 0, f1Only(4), 0),
			res1(2000),
		),
		ModeOptionAC: expectSC13BAndAC,
		ModeOptionB:  expectSC13BAndAC,
	}

	// SC14: Two flavors (f1: 2 CPU, f2: 2 CPU); web fills f1, then rolls out with maxSurge=1, maxUnavailable=0.
	expectSC14A = webOutcome(
		depOut(4, 4, 0, 0, 4, map[string]int{"f2": 4}, 4),
		res2(0, 2000),
	)
	expectSC14Final = map[Mode]Outcome{
		ModeToday: webOutcome(
			depOut(4, 4, 0, 0, 4, map[string]int{"f1": 3, "f2": 1}, 4),
			res2(1500, 500),
		),
		ModeOptionA:  expectSC14A,
		ModeOptionAC: expectSC14A,
		ModeOptionB: webOutcome(
			depOut(4, 4, 1, 0, 0, map[string]int{"f1": 4}, 4),
			res2(2000, 0),
		),
	}

	// SC15: Two flavors (f1: 1 CPU, f2: 2.4 CPU); blocker fills f1 so web lands on f2;
	// blocker is deleted and web increases CPU request 500m -> 600m.
	expectSC15A = webOutcome(
		depOut(3, 3, 1, 0, 1, map[string]int{"f1": 1, "f2": 2}, 3),
		res2(600, 1000),
	)
	expectSC15BAndAC = webOutcome(
		depOut(3, 3, 1, 0, 1, map[string]int{"f1": 1, "f2": 2}, 3),
		res2(600, 1500),
	)
	expectSC15Final = map[Mode]Outcome{
		ModeToday: webOutcome(
			depOut(4, 4, 0, 0, 4, map[string]int{"f1": 1, "f2": 3}, 3),
			res2(600, 1800),
		),
		ModeOptionA:  expectSC15A,
		ModeOptionAC: expectSC15BAndAC,
		ModeOptionB:  expectSC15BAndAC,
	}

	// SC16: Rollout to broken image held back by fake kubelet, then rollback to app:v1.
	expectSC16A = allModes(webOutcome(
		depOut(3, 3, 0, 1, 0, f1Only(3), 3),
		res1(2000),
	))
	expectSC16B = allModes(webOutcome(
		depOut(4, 4, 0, 0, 4, f1Only(4), 3),
		res1(2000),
	))
)
