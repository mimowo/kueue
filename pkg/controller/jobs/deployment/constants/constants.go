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

package constants

import (
	"cmp"
	"strconv"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/types"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
)

// FrameworkName lives here so the pod integration can recognize Deployment-owned
// Pods without importing the deployment package and creating an import cycle.
const FrameworkName = "deployment"

// NativeElasticPodAnnotation marks Pod templates of native elastic Deployments
// so the Pod webhook fails closed if its cached ancestor lookup cannot resolve
// the owning elastic Deployment instead of falling back to standalone Pod
// Workload management.
const NativeElasticPodAnnotation = "kueue.x-k8s.io/elastic-deployment-pod"

// DeploymentRevisionAnnotation is the standard Kubernetes annotation recording
// a ReplicaSet's rollout revision.
const DeploymentRevisionAnnotation = "deployment.kubernetes.io/revision"

// WorkerStatusAnnotation stores the JSON-encoded WorkerStatus copied from the
// MultiKueue worker Deployment onto the paused management copy. It is patched
// through the status subresource so writing it does not bump metadata.generation.
const WorkerStatusAnnotation = "kueue.x-k8s.io/multikueue-worker-status"

// WorkerStatus holds the replica counts reported from a MultiKueue worker
// Deployment into WorkerStatusAnnotation on the management copy.
type WorkerStatus struct {
	Replicas          int32 `json:"replicas"`
	UpdatedReplicas   int32 `json:"updatedReplicas"`
	ReadyReplicas     int32 `json:"readyReplicas"`
	AvailableReplicas int32 `json:"availableReplicas"`
}

// OwnerUID returns the manager Deployment's UID when dep is a MultiKueue remote
// copy carrying MultiKueueOriginUIDAnnotation, or dep.UID otherwise. Both the
// Deployment controller and Pod webhook use it so the Workload slice chain name
// matches across manager and worker clusters.
func OwnerUID(dep *appsv1.Deployment) types.UID {
	if _, isMultiKueueRemote := dep.Labels[kueue.MultiKueueOriginLabel]; isMultiKueueRemote {
		if originUID, ok := dep.Annotations[kueue.MultiKueueOriginUIDAnnotation]; ok && originUID != "" {
			return types.UID(originUID)
		}
	}
	return dep.UID
}

// CompareReplicaSetsNewestFirst orders ReplicaSets by rollout revision
// descending, then CreationTimestamp descending. Callers add their own tie
// breaker (such as ReplicaSet name or Pod name). A nil ReplicaSet sorts after
// a non-nil one.
func CompareReplicaSetsNewestFirst(a, b *appsv1.ReplicaSet) int {
	if a == nil && b == nil {
		return 0
	}
	if a == nil {
		return 1
	}
	if b == nil {
		return -1
	}
	if c := cmp.Compare(replicaSetRevision(b), replicaSetRevision(a)); c != 0 {
		return c
	}
	if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
		if b.CreationTimestamp.After(a.CreationTimestamp.Time) {
			return 1
		}
		return -1
	}
	return 0
}

func replicaSetRevision(rs *appsv1.ReplicaSet) int64 {
	revStr := rs.Annotations[DeploymentRevisionAnnotation]
	if revStr == "" {
		return 0
	}
	rev, err := strconv.ParseInt(revStr, 10, 64)
	if err != nil {
		return 0
	}
	return rev
}
