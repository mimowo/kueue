# Kueue deprecation policy

This policy says how long a deprecated part of Kueue keeps working, and how users find out.

## Maturity levels

- **Alpha** is anything behind an alpha feature gate, in a `v1alpha*` API version, or documented as
  alpha or experimental.
- **Beta** is the default: `v1beta*` API versions, features behind a beta gate, and anything
  documented without a maturity label.
- **GA** is only what is marked as GA: an API version such as `v1`, a feature whose gate has
  graduated, or anything documented as stable.

An API field has the maturity of its API version, or of its feature if that is lower.

For [deprecation windows](#deprecation-windows), a beta item is in *early beta* during its first 4
minor releases as beta, and *established* after that. An item that became beta in v0.22 is
established from v0.26.

- A rename, or a move to a new API version, does not restart the count.
- A field, label, annotation or condition is established from the start if other software must
  release before users can migrate.

## Deprecation process

Every deprecation of a beta or GA item:

- has a public tracking issue;
- is announced in the release notes of a minor release, with migration steps and the first release
  in which the item may stop working;
- names a replacement of the same or higher maturity, or says how to stop using the item;
- is marked in the reference documentation and listed on the deprecations page until the item is
  removed.

Kueue also warns at run time when a deprecated API version or feature gate is used. Every change
that needs action at upgrade is listed in the release notes under
*Actions Required Before Upgrading*.

## Deprecation windows

The table sets how long each kind of deprecated item keeps working.

- `N` is the minor release that announces the deprecation. If the replacement ships later, `N` is
  the release that contains it. A major release counts as a minor release.
- Each cell starts with the earliest release in which the item may stop working. The releases
  before it, starting with `N`, are the item's *window*.
- The [maturity level](#maturity-levels) of the item in `N` decides the column.
- When one deprecation covers items in two rows, such as a feature and its configuration, both
  keep working for the longer window.

| Deprecated item | Alpha | Early beta | Established beta | GA |
| --- | --- | --- | --- | --- |
| API version, such as `v1beta2` | any minor release | not served in `N+4`, removed in `N+8` | not served in `N+6`, removed in `N+10` | only in a major release; details to be decided |
| Field of an API version | any minor release | ignored in `N+2`, removed in `N+4` | ignored in `N+4`, removed in `N+6` | ignored 12 months after `N` ships, removed 24 months after `N` ships |
| Feature, label, annotation, condition, field value or field default | any minor release | `N+2` | `N+4` | 12 months after `N` ships |
| Configuration, flag, Helm value, metric | any minor release | `N+2` | `N+2` | `N+3` |

## APIs

This covers the `kueue.x-k8s.io` and `visibility.kueue.x-k8s.io` APIs.

**Versions.** A version is deprecated only when a version of the same or higher maturity replaces
it, or, at beta, when its kind is withdrawn together with its feature. While two versions are
served, objects convert between them in both directions without loss. A new version becomes the
storage version one minor release after it is first served, or later, so a rollback by one minor
release works. A version that is no longer served stays in the CRDs until it is removed.

**Fields, labels, annotations and conditions.** They can be dropped or renamed without a new API
version. After its window, Kueue may reject a deprecated value when it is newly set. Objects that
already hold a field or value that Kueue no longer accepts stay updatable. A new field, label or
annotation never gets the name of a removed one.

A dropped or renamed field goes through three stages:

1. **Deprecated.** During a rename, Kueue accepts either field, or both with the same value.
2. **Ignored.** The field stays in the schema but has no effect. If ignoring it would weaken a
   limit that the user set, Kueue can reject new objects that set it instead.
3. **Removed** from the schema. Stored values are dropped.

## Features and feature gates

This covers feature gates and documented behavior outside the API, such as scheduling, preemption,
defaults and the built-in job integrations.

A changed default outside the API, or a change of what an existing setting does, follows the
configuration row of the table. It can ship earlier if a switch, such as a feature gate, restores
the old behavior during the window.

- **The gate of a deprecated beta feature** may be off by default already in `N`. Users can turn it
  back on until the feature is removed.
- **The gate of a graduated feature** is locked on at graduation, without earlier notice: Kueue
  refuses to start when it is set to `false`. Setting it to `true` still works in the graduation
  release and the next one. The release after that may remove the gate.
- **A guard gate** lets users turn off a risky bug fix. The fix is on by default from the first
  `vX.Y.0` release that contains it. The gate stays in that minor release and the next one. The
  release after that may remove the gate. In a release line that gets the fix in a patch release,
  the fix is off by default.

Kueue refuses to start when a removed gate is set.

## Configuration, flags and Helm

This covers the `config.kueue.x-k8s.io` Configuration file, the flags of `kueue-controller-manager`,
Helm chart values, and the defaults of the published manifests. The versions and fields of the
Configuration file follow the configuration row of the table, not the API rows. Once an item is
removed, Kueue refuses to start on a Configuration field or flag that it no longer knows.

## Metrics, logs and Events

The metrics on the [metrics reference page](https://kueue.sigs.k8s.io/docs/reference/metrics/) are
beta, unless they are marked alpha or stable (GA). Removing or renaming a metric or a label, or
changing the type, unit, buckets or meaning of a metric, counts as a removal. Until the removal,
Kueue exports the old series next to any new ones.

Logs and Events have no window. A change of a log key, a verbosity level, or an Event reason or
type is listed under *Actions Required Before Upgrading*.

## Bug fixes

A bug fix is not a deprecation: it needs no window and can ship in any release, also when it
renames or removes something. The maintainers, the `kueue-approvers` in
[`OWNERS_ALIASES`](OWNERS_ALIASES), decide what is a bug when they approve the fix. Examples are a
metric that reports wrong values, a misnamed metric label, and a field value that never worked. A
risky fix, one that could break workloads that work today, ships behind a
[guard gate](#features-and-feature-gates).

## Patch releases

[`RELEASE.md`](RELEASE.md#patch-releases) says which fixes are backported. In a patch release:

- nothing that is beta or GA is deprecated or graduated;
- only a bug fix may remove or rename something that is beta or GA, rename an Event reason or a log
  key, or change an API schema in an incompatible way;
- only a bug fix or an [exception](#exceptions) may change a default;
- only an exception may add a feature gate that is on by default.

## Out of scope

These have no window:

- **Go packages**, including `pkg/controller/jobframework`.
- **Separate tools**: `kueuectl`, KueueViz, the importer and the experimental components under
  `cmd/experimental`.
- **Undocumented behavior**, and output for people, such as error messages.
- **Supported versions of Kubernetes and job frameworks**: see the
  [installation guide](https://kueue.sigs.k8s.io/docs/getting-started/installation/#before-you-begin)
  and the [dependency policy](DEPENDENCY_LIFECYCLE.md#kubernetes-version-alignment).

## Exceptions

The maintainers decide cases that this policy does not cover.

- **Extending** a window takes 1 maintainer.
- **Shortening** a window, or a patch release change that this policy does not allow, takes 2
  maintainers and a public issue open for comments for at least 7 calendar days.
- **In an emergency**, 1 maintainer can act at once. A second maintainer reviews the decision
  afterwards.
