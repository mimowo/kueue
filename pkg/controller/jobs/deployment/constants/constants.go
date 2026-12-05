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
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

// FrameworkName lives here so the pod integration can recognize Deployment-owned
// Pods without importing the deployment package and creating an import cycle.
const FrameworkName = "deployment"

// ReplicaSetGVK identifies apps/v1 ReplicaSet objects managed internally by the
// elastic Deployment integration.
var ReplicaSetGVK = appsv1.SchemeGroupVersion.WithKind("ReplicaSet")

// IsElasticDeployment reports whether obj has opted into native elastic Deployment
// management while the ElasticDeployments feature gate is enabled.
func IsElasticDeployment(obj metav1.Object) bool {
	return features.Enabled(features.ElasticDeployments) && workloadslicing.Enabled(obj)
}
