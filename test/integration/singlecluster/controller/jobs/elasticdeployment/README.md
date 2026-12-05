# Elastic Deployment Integration Test Harness

Shared envtest integration suite for validating native Deployment support prototypes
(KEP-6334) against the real Kubernetes `DeploymentController` and `ReplicaSetController`.

## Running the suite

`suite_test.go` imports `k8s.io/kubernetes/pkg/controller/deployment` and
`k8s.io/kubernetes/pkg/controller/replicaset`, which are vendored in this worktree so
the suite builds and runs in the repository's default vendor mode:

```bash
make test-integration INTEGRATION_TARGET=./test/integration/singlecluster/controller/jobs/elasticdeployment/...
```

To focus a specific scenario or mode:

```bash
make test-integration \
  INTEGRATION_TARGET=./test/integration/singlecluster/controller/jobs/elasticdeployment/... \
  INTEGRATION_FILTERS='--focus="SC09"'
```

All helper files (`fake_kubelet.go`, `helpers_setup.go`, `helpers_observe.go`,
`outcome.go`) can be imported directly by other test packages as well.

## Wiring prototype controllers

`managerSetup` in `suite_test.go` wires Kueue like `cmd/kueue/app/server.go`:

- Core indexers (`indexer.Setup`) and generic integration indexers (`integrationManager.SetupIndexes`)
- Core controllers (`core.SetupControllers`), `ElasticJobUngater` (`elasticjobs.SetupWithManager`),
  and generic job integrations (`integrationManager.SetupControllers`) with
  `deployment`, `pod`, and `batch/job` enabled by default
- Core Kueue webhooks (`webhooks.Setup`) and the Kueue `scheduler`

Prototypes that register their reconcilers, indexers, or webhooks through
`pkg/controller/jobs` (`IntegrationCallbacks`, including `NewAdditionalReconcilers`) are
picked up automatically with no harness edits.

If a prototype needs additional controllers or indexers outside `IntegrationCallbacks`,
pass an `extraSetup` callback to `managerSetup(cfg, extraSetup)` or add them at the
`PROTOTYPE EXTENSION POINT` marker in `suite_test.go`.

## Shared comparison scenarios (SC01-SC16)

`scenarios_test.go` defines 16 executable scenarios (`SC01` through `SC16`) designed to
compare Option A, Option A+, and Option B against today's Pod-based integration on the
exact same steps and checkpoints.

### Modes and switching `NativeOption`

`outcome.go` defines four `Mode` values:

- `ModeToday` (`"today"`): Pod-based Deployment integration (no opt-in annotation on `web`).
- `ModeOptionA` (`"A"`): native Workload per ReplicaSet as described in the KEP.
- `ModeOptionAC` (`"A+"`): Option A plus coordination between a Deployment's Workloads.
- `ModeOptionB` (`"B"`): native Workload per Deployment.

`scenarios_mode_test.go` contains only:

```go
const NativeOption Mode = ""
```

Every scenario always runs in `ModeToday` (with the `ElasticDeployments` feature gate
enabled, verifying that Deployments without the opt-in annotation are unaffected), and
also runs in `NativeOption` whenever it is non-empty. A prototype worker enables its
native mode by changing that single constant in `scenarios_mode_test.go` (e.g.
`const NativeOption Mode = ModeOptionA`). In a native mode, only `web` carries
`kueue.x-k8s.io/elastic-job: "true"` (and, in SC12, the partial-preemption annotations);
competing Deployments (`other`, `blocker`) remain Pod-based in every mode.

### `Outcome`, `AvailabilityTracker`, `SteadyOutcome`, and `FinishJob`

- **`Outcome` / `DeploymentOutcome` (`outcome.go`):** Captures the complete state at a
  checkpoint:
  - Per-Deployment `Available` (`status.availableReplicas`), `Running` (Running & Ready
    Pods), `Gated` (Pods with any scheduling gate), `NotReady` (ungated non-Ready Pods),
    `Updated` (Running & Ready Pods belonging to the highest-revision ReplicaSet),
    `RunningByFlavor` (matched by each flavor's node labels in `pod.Spec.NodeSelector`,
    keyed by logical short names `"f1"`, `"f2"`), and `MinAvailable` (lowest
    `status.availableReplicas` seen since tracking started or last reset; `-1` when
    untracked).
  - `ReservedMilliCPU`: per-flavor reserved CPU in milli-cores from
    `ClusterQueue.status.flavorsReservation`, keyed by `"f1"`, `"f2"`.
  - `UnsuspendedJobs`: sorted names of active (not `Complete`/`Failed`) `batch/v1` Jobs
    in the namespace with `spec.suspend == false`.
- **`AvailabilityTracker` (`outcome.go`):** Uses a **real Kubernetes API watch**
  (`AppsV1().Deployments(ns).Watch` seeded from the Deployment's `ResourceVersion`) so no
  `status.availableReplicas` dip is missed between polls. Started on `web` once `web`
  reaches its initial steady state and reset after each checkpoint.
- **`SteadyOutcome` (`outcome.go`):** Polls `ObserveOutcome` every `200ms` (requiring
  `ObservedGeneration >= Generation` and zero terminating Pods) until the full `Outcome`
  is unchanged for `5s` (failing after `60s`), then returns the settled `Outcome`.
- **`FinishJob` (`outcome.go`):** Because envtest runs no `JobController`, `FinishJob`
  marks a `batch/v1` Job complete through its `status` subresource (`StartTime`,
  `CompletionTime`, `JobSuccessCriteriaMet=True`, `JobComplete=True` — the same pattern
  used in Kueue's Job integration tests) and waits until its Kueue Workload is marked
  `Finished`.

### Expectation tables (`scenarios_expectations_test.go`)

Each scenario checkpoint has a `map[Mode]Outcome` table in `scenarios_expectations_test.go`:

- `ModeToday` entries record the observed behavior on the base commit.
- `ModeOptionA`, `ModeOptionAC`, and `ModeOptionB` entries are unverified predictions
  entered before either prototype exists.
- `AssertCheckpoint` compares the entire `Outcome` strictly with `gomega.Equal`, with two
  narrow sentinels: `MinAvailable: MinAvailableAny` (`-1`) for a timing-dependent dip
  (e.g. SC13 in `today`/`A`) or an untracked Deployment, and `Updated: UpdatedAny` (`-1`)
  when the updated replica count depends on a race; in both cases the raw observed value
  is still logged.
- An expectation may set `RecordOnly: true` for outcomes that a race makes non-deterministic,
  which requires the coordinator's agreement (`AssertCheckpoint` logs `KEP6334-OUTCOME` plus
  `KEP6334-RECORD-ONLY` and skips comparison).

### Reading `KEP6334-OUTCOME` log lines

Before comparing against the expectation table, `AssertCheckpoint` writes one machine-readable
line to `ginkgo.GinkgoWriter`:

```text
KEP6334-OUTCOME scenario=SC09 checkpoint=final mode=today outcome={"deployments":{"other":{"available":1,"running":1,"gated":1,"notReady":0,"updated":1,"runningByFlavor":{"f1":1},"minAvailable":-1},"web":{"available":3,"running":3,"gated":1,"notReady":0,"updated":0,"runningByFlavor":{"f1":3},"minAvailable":3}},"reservedMilliCPU":{"f1":2000}}
```

Because the line is emitted before `Expect`, it appears even when an assertion fails.
Extract all outcomes from a run log with `grep 'KEP6334-OUTCOME' <logfile> | sort`.

## Helper API

All helpers are exported from package `elasticdeployment` (`fake_kubelet.go`,
`helpers_setup.go`, `helpers_observe.go`, `outcome.go`) and do not assume Option A or
Option B.

- **Queue setup:** `FlavorSpec`, `DefaultPreemption`, `CreateResourceFlavor`,
  `CreateClusterQueue`, `CreateLocalQueue`, `CreateWorkloadPriorityClass`.
- **Deployment builder & mutations:** `NewDeployment(name, ns)` (`.Replicas`, `.CPU`,
  `.Request`, `.Image`, `.RollingUpdate`, `.Recreate`, `.Queue`, `.PriorityClass`,
  `.Label`, `.Annotation`, `.NodeSelector`, `.PodLabel`, `.PodAnnotation`, `.Obj`),
  `UpdateDeployment`, `ScaleDeployment`, `SetDeploymentImage`, `SetDeploymentCPU`,
  `SetDeploymentNodeSelector`, `RollbackDeployment`, `RollbackDeploymentToRevision`.
- **Teardown (no GC in envtest):** `DeleteDeployment` (deletes Deployment -> ReplicaSets ->
  Pods top-down), `CleanupNamespace`.
- **Fake kubelet (`FakeKubelet`):** `Pause()`, `Resume()`, `HoldBack(pred)` (returns a
  `release()` func), `Reset()`, and predicate helpers `HasImage(img)` / `InNamespace(ns)`.
- **Observation & assertions:** `ListDeploymentReplicaSets`, `ObserveDeploymentPods`,
  `ListDeploymentWorkloads`, `ObserveClusterQueueQuota`, `ExpectDeploymentRunningPods`,
  `ExpectDeploymentPodCounts`, `ExpectDeploymentAvailableReplicas`, `ExpectRolloutComplete`,
  `ConsistentlyDeploymentAvailableReplicas`, `ConsistentlyDeploymentRunningPods`,
  `ExpectClusterQueueUsedQuota`.
- **Scenario checkpointing:** `Mode`, `FlavorRef`, `DeploymentOutcome`, `Outcome`,
  `AvailabilityTracker`, `ObserveOutcome`, `SteadyOutcome`, `AssertCheckpoint`, `FinishJob`.

### Example

```go
rf := CreateResourceFlavor(ctx, k8sClient, "rf", map[string]string{"pool": "a"})
cq := CreateClusterQueue(ctx, k8sClient, "cq", DefaultPreemption(), FlavorSpec{
    Name:   rf.Name,
    Quotas: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
})
lq := CreateLocalQueue(ctx, k8sClient, "lq", ns.Name, cq.Name)

dep := NewDeployment("web", ns.Name).
    Replicas(4).CPU("500m").Image("app:v1").
    RollingUpdate(0, 1).Queue(lq.Name).Obj()
behavioral.MustCreate(ctx, k8sClient, dep)
depKey := client.ObjectKeyFromObject(dep)

ExpectRolloutComplete(ctx, k8sClient, depKey)

release := fakeKubelet.HoldBack(HasImage("app:v2"))
SetDeploymentImage(ctx, k8sClient, depKey, "app:v2")
ExpectDeploymentAvailableReplicas(ctx, k8sClient, depKey, 3)
ConsistentlyDeploymentAvailableReplicas(ctx, k8sClient, depKey, 3, behavioral.LongConsistentDuration)

release()
ExpectRolloutComplete(ctx, k8sClient, depKey)
```

## Known limits

- **What is real:** `kube-apiserver` and `etcd` (envtest), Kueue webhooks, core controllers,
  scheduler, `ElasticJobUngater`, `deployment`/`pod`/`batch/job` integrations, and the real
  upstream Kubernetes `DeploymentController` and `ReplicaSetController` running in-process.
- **What is faked:** `FakeKubelet` watches Pods and sets `status.phase=Running` and
  `PodReady=True` (plus `PodInitialized`/`ContainersReady`) on any non-terminating Pod with
  empty `spec.schedulingGates` unless paused or held back. It **never sets `spec.nodeName`**,
  so Pod deletion completes immediately in `kube-apiserver` without needing a kubelet
  termination handshake. As a result, `pkg/util/pod.IsScheduled(pod)` (which checks
  `pod.Spec.NodeName != ""`) returns `false` unless a test binds the Pod itself, and
  deleted Pods free quota immediately (which interacts with `InadmissibleWorkloadRequeuer`'s
  batch period in SC10).
- **What is missing:**
  - **No kube-scheduler:** Node selectors and tolerations on Pods are never matched against
    real `Node` objects. Tests inspect `PodInfo.NodeSelector`, `PodInfo.Tolerations`, and
    `DeploymentOutcome.RunningByFlavor`.
  - **No garbage collector:** Owner-reference cascading deletion does not run. Use
    `DeleteDeployment` (and `CleanupNamespace` in teardown) to tear down Deployments,
    ReplicaSets, and Pods top-down.
  - **No PodDisruptionBudget (`DisruptionController`) or `JobController`:** Creating a PDB
    will not populate `status.disruptionsAllowed` automatically (tests exercising PDB
    eviction refusal must update PDB status or start the disruption controller themselves),
    and `batch/v1` Jobs will not automatically create Pods (use `FinishJob` to complete a
    Job via its status).
