# Maturity of API fields

This page adds examples to the [Kueue deprecation policy](DEPRECATION_POLICY.md): how to find the
maturity level of an API field, and how contributors mark it.

The level selects the column in the
[table of deprecation windows](DEPRECATION_POLICY.md#deprecation-windows). The item selects the
row:

- a field: "Field of an API version";
- a label, annotation, condition or field value: the row that starts with "Feature";
- a Configuration API field: its own row.

## Read the level

Part of a `Workload`, with the level of each field:

```yaml
apiVersion: kueue.x-k8s.io/v1beta2   # beta API version
kind: Workload
spec:
  queueName: team-a                  # beta: no mark, as the API version
  priorityBoost: 10                  # alpha: marked
  podSets:                           # beta: no mark, as the API version
  - name: main                       # beta: no mark, as the API version
    partialPreemption:               # alpha: marked
      minRetainedCount: 4            # alpha: no mark, inside an alpha field
```

A **mark** in the description of a field names a level and the feature gate:

> This field is alpha-level, and is ignored by Kueue when the PartialPreemption feature gate is
> disabled.

Read it in the [API reference](https://kueue.sigs.k8s.io/docs/reference/kueue.v1beta2/) or with
`kubectl explain workload.spec.podSets.partialPreemption`.

**The level of a field is the lowest of four: its API version, its feature gate, its mark, and any
field that contains it.**

- The default is the level of the API version: beta in `v1beta2`, alpha in `v1alpha1`.
- A field inside a marked field can be lower, with its own feature gate and mark, but never higher.
- The level depends on the place: `resourceGroups` is beta in `ClusterQueue.spec`, and alpha inside
  `ClusterQueue.status.effectiveQuotas`, which is marked alpha.

## References between levels

A reference is a field that names another object. Its level covers the field itself: its name, its
shape, and how Kueue reads it. The object keeps its own level. When one side changes or is
deprecated, only that side's level counts.

### An alpha field names a beta kind

```yaml
apiVersion: kueue.x-k8s.io/v1alpha1
kind: CapacityProvider           # alpha kind
spec:
  orchestratedFlavors:
  - name: on-demand              # alpha field that names a ResourceFlavor, a beta kind
```

`CapacityProvider` can change or be removed in any minor release. `ResourceFlavor` keeps the beta
window.

### A beta field names an alpha kind

```yaml
apiVersion: kueue.x-k8s.io/v1beta2
kind: AdmissionCheck             # beta kind
spec:
  parameters:                    # beta field
    apiGroup: kueue.x-k8s.io
    kind: CapacityBufferConfig   # alpha kind, served as v1alpha1
    name: example
```

The beta field `spec.parameters` stays. But `CapacityBufferConfig` can change or be removed in any
minor release. Then this `AdmissionCheck` stops working, although nothing beta was deprecated.

### A beta field with a fixed list of kinds

`Workload.spec.priorityClassRef` accepts two kinds: `WorkloadPriorityClass` and the Kubernetes
`PriorityClass`. A third kind behind an alpha gate would be an alpha value: Kueue could remove it in
any minor release, but not the beta field.

## Scenarios

**The feature of a field graduates.** The field stays beta, as its API version `v1beta2`. Only a GA
API version, such as `v1`, has GA fields.

**The mark and the feature gate disagree**, for example a beta gate with an alpha mark, or an alpha
gate with no mark. The comment is wrong: please report it. Until it is fixed, the lower level
counts.

**A beta condition has an alpha reason.** The `Preempted` condition is beta. Its reason
`ConfigurablePreemption` is alpha: the documentation of its feature says so. Kueue can rename or
remove the reason in any minor release, but not the condition.

**An annotation is alpha**, such as `kueue.x-k8s.io/podset-topology-spreading`. The documentation of
its feature says so. Annotations use the row that starts with "Feature": any minor release while
alpha, and `N+4` once beta.

**A beta feature and its beta field are deprecated together in v0.30.** Two rows apply: `N+4` for
the feature and `N+6` for the field. Both keep working for the longer window, from v0.30 to v0.35.
Kueue can remove the feature and ignore the field in v0.36, and remove the field from the schema in
v0.38.

## For contributors: write the mark

The Go comment of a field becomes its description. Put the mark in a paragraph of its own.

```go
// partialPreemption configures partial preemption of this PodSet.
//
// This field is alpha-level, and is ignored by Kueue when the
// PartialPreemption feature gate is disabled.
PartialPreemption *PodSetPartialPreemption `json:"partialPreemption,omitempty"`
```

Labels, annotations, conditions and field values are marked in the comment of their Go constant:

```go
// This annotation is alpha-level for the TASTopologySpreading feature gate.
PodSetTopologySpreadingAnnotation = "kueue.x-k8s.io/podset-topology-spreading"
```

Keep the mark in step with the feature gate:

- **A new field behind a feature gate:** add the mark, with the level and the gate name.
- **The gate becomes beta:** change the mark to `beta-level` in the same pull request.
- **The feature graduates:** remove the mark.

### The `Deprecated:` paragraph

A deprecated field has a `Deprecated:` paragraph in its Go comment. It names the replacement, or
says how to stop using the field. For a beta field, it also names the releases from the table. Here
`N` is v0.21, so the [three stages](DEPRECATION_POLICY.md#apis) of a `kueue.x-k8s.io` field give
v0.27 (`N+6`) and v0.29 (`N+8`):

```go
// oldField names the flavor.
//
// Deprecated: since v0.21, use newField instead. Kueue can ignore this field
// from v0.27 and remove it from v0.29.
OldField *string `json:"oldField,omitempty"`
```

For a beta Configuration API field, name one release: the removal in `N+6`.
