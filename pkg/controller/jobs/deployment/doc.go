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

// Package deployment integrates apps/v1 Deployments with Kueue.
//
// When the ElasticDeployments feature gate and the workload-slicing annotation
// are enabled on a Deployment, Kueue manages it through one elastic Workload
// slice chain per Deployment instead of creating a Workload per Pod.
//
// Shapes and PodSets: ReplicaSets with the same Kueue scheduling shape
// (compared via constants.SameSchedulingShape) share one PodSet. PodSets are
// named sequentially ("main", "shape-2", "shape-3", ...) oldest ReplicaSet
// first, and any shape already present in the active Workload keeps its name.
//
// Count rule: each shape needs at least what its ReplicaSets ask for and at
// least the admitted quota still held by its released (including terminating)
// Pods. When any shape needs more than its admitted count, the reconciler
// requests a replacement Workload slice with those exact needs. Otherwise the
// active slice updates in place, holding up to desired replicas (plus maxSurge
// while the Deployment is not paused and multiple ReplicaSets have replicas)
// without exceeding admitted counts.
//
// Gating and release: the Deployment webhook stamps NativeElasticPodAnnotation
// on the Pod template, the Pod webhook adds Kueue's elastic scheduling gate
// and slice-name annotation to every created Pod, and ElasticJobUngater
// removes the gate newest ReplicaSet first once quota is admitted, stamping
// the resolved PodSet label and flavor nodeSelector/tolerations. When quota is
// lost, Stop evicts running Pods so recreated Pods stay gated.
//
// MultiKueue: the management Deployment is paused from creation so no local
// ReplicaSets or Pods exist; its Workload is built from Deployment.Spec. The
// MultiKueue adapter runs an unpaused copy on the worker cluster and reports
// worker replica counts in WorkerStatusAnnotation rather than Deployment.Status
// because the management cluster's Deployment controller owns status and
// overwrites it even when spec.paused is true. The annotation is patched
// through the status subresource because writing an annotation on the main
// resource bumps metadata.generation, whereas /status does not (and matches
// Kueue's deployments/status RBAC); manager-side PodsReady reads it when
// spec.paused is true.
package deployment
