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

package deployment

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/component-base/featuregate"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	kueueconstants "sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	deploymentconstants "sigs.k8s.io/kueue/pkg/controller/jobs/deployment/constants"
	workloadjob "sigs.k8s.io/kueue/pkg/controller/jobs/job"
	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingdeployment "sigs.k8s.io/kueue/pkg/util/testingjobs/deployment"
	"sigs.k8s.io/kueue/pkg/util/webhook"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

var (
	admissionGatedByAnnotationsPath = field.NewPath("metadata", "annotations").Key(kueueconstants.AdmissionGatedByAnnotation)
)

func TestDefault(t *testing.T) {
	const (
		staleWFPR = `{"timeoutSeconds":60,"recoveryTimeoutSeconds":40}`
		validWFPR = `{"timeoutSeconds":20,"recoveryTimeoutSeconds":20}`
	)
	testCases := map[string]struct {
		oldDeployment   *appsv1.Deployment
		deployment      *appsv1.Deployment
		defaultLqExist  bool
		defaultWPCExist bool
		want            *appsv1.Deployment
		featureGates    map[featuregate.Feature]bool
	}{
		"deployment without queue": {
			deployment: testingdeployment.MakeDeployment("test-pod", "").Obj(),
			want:       testingdeployment.MakeDeployment("test-pod", "").Obj(),
		},
		"deployment with queue": {
			deployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Obj(),
			want: testingdeployment.MakeDeployment("test-pod", "").
				PodTemplateSpecManagedByKueue().
				Queue("test-queue").
				PodTemplateSpecQueue("test-queue").
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
				Obj(),
		},
		"deployment with queue and pod template spec queue": {
			deployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("new-test-queue").
				PodTemplateSpecQueue("test-queue").
				Obj(),
			want: testingdeployment.MakeDeployment("test-pod", "").
				PodTemplateSpecManagedByKueue().
				Queue("new-test-queue").
				PodTemplateSpecQueue("new-test-queue").
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
				Obj(),
		},
		"deployment without queue with pod template spec queue": {
			deployment: testingdeployment.MakeDeployment("test-pod", "").PodTemplateSpecQueue("test-queue").Obj(),
			want:       testingdeployment.MakeDeployment("test-pod", "").PodTemplateSpecQueue("test-queue").Obj(),
		},
		"default lq is created, job doesn't have queue label": {
			defaultLqExist: true,
			deployment:     testingdeployment.MakeDeployment("test-pod", "default").Obj(),
			want: testingdeployment.MakeDeployment("test-pod", "default").
				PodTemplateSpecManagedByKueue().
				Queue("default").
				PodTemplateSpecQueue("default").
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
				Obj(),
		},
		"default lq is created, job has queue label": {
			defaultLqExist: true,
			deployment:     testingdeployment.MakeDeployment("test-pod", "").Queue("test-queue").Obj(),
			want: testingdeployment.MakeDeployment("test-pod", "").
				PodTemplateSpecManagedByKueue().
				Queue("test-queue").
				PodTemplateSpecQueue("test-queue").
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
				Obj(),
		},
		"default lq isn't created, job doesn't have queue label": {
			defaultLqExist: false,
			deployment:     testingdeployment.MakeDeployment("test-pod", "").Obj(),
			want: testingdeployment.MakeDeployment("test-pod", "").
				Obj(),
		},
		"update of a not ready deployment sets the default LocalQueue": {
			defaultLqExist: true,
			oldDeployment:  testingdeployment.MakeDeployment("test-pod", "default").Obj(),
			deployment:     testingdeployment.MakeDeployment("test-pod", "default").Obj(),
			want: testingdeployment.MakeDeployment("test-pod", "default").
				PodTemplateSpecManagedByKueue().
				Queue("default").
				PodTemplateSpecQueue("default").
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
				Obj(),
		},
		"update of a ready deployment without the queue-name label does not set the default LocalQueue": {
			defaultLqExist: true,
			oldDeployment:  testingdeployment.MakeDeployment("test-pod", "default").ReadyReplicas(1).Obj(),
			deployment:     testingdeployment.MakeDeployment("test-pod", "default").ReadyReplicas(1).Obj(),
			want:           testingdeployment.MakeDeployment("test-pod", "default").ReadyReplicas(1).Obj(),
		},
		"update of a ready deployment without the queue-name label and an annotation update does not set the default LocalQueue": {
			defaultLqExist: true,
			oldDeployment:  testingdeployment.MakeDeployment("test-pod", "default").ReadyReplicas(1).Obj(),
			deployment: testingdeployment.MakeDeployment("test-pod", "default").
				SetAnnotation("example.com/touched", "true").
				ReadyReplicas(1).
				Obj(),
			want: testingdeployment.MakeDeployment("test-pod", "default").
				SetAnnotation("example.com/touched", "true").
				ReadyReplicas(1).
				Obj(),
		},
		"update of a ready deployment that drops a non-default queue-name label does not set the default LocalQueue": {
			defaultLqExist: true,
			oldDeployment:  testingdeployment.MakeDeployment("test-pod", "default").Queue("foo").ReadyReplicas(1).Obj(),
			deployment:     testingdeployment.MakeDeployment("test-pod", "default").ReadyReplicas(1).Obj(),
			want:           testingdeployment.MakeDeployment("test-pod", "default").ReadyReplicas(1).Obj(),
		},
		"update of a ready deployment that drops the default queue-name label sets the default LocalQueue": {
			defaultLqExist: true,
			oldDeployment:  testingdeployment.MakeDeployment("test-pod", "default").Queue("default").ReadyReplicas(1).Obj(),
			deployment:     testingdeployment.MakeDeployment("test-pod", "default").ReadyReplicas(1).Obj(),
			want: testingdeployment.MakeDeployment("test-pod", "default").
				PodTemplateSpecManagedByKueue().
				Queue("default").
				PodTemplateSpecQueue("default").
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
				ReadyReplicas(1).
				Obj(),
		},
		"create sets the default WorkloadPriorityClass": {
			defaultWPCExist: true,
			deployment:      testingdeployment.MakeDeployment("test-pod", "").Obj(),
			want: testingdeployment.MakeDeployment("test-pod", "").
				Label(constants.WorkloadPriorityClassLabel, constants.DefaultWorkloadPriorityClassName).
				Obj(),
		},
		"update of a not ready deployment sets the default WorkloadPriorityClass": {
			defaultWPCExist: true,
			oldDeployment:   testingdeployment.MakeDeployment("test-pod", "").Obj(),
			deployment:      testingdeployment.MakeDeployment("test-pod", "").Obj(),
			want: testingdeployment.MakeDeployment("test-pod", "").
				Label(constants.WorkloadPriorityClassLabel, constants.DefaultWorkloadPriorityClassName).
				Obj(),
		},
		"update of a ready deployment without the priority class label does not set the default WorkloadPriorityClass": {
			defaultWPCExist: true,
			oldDeployment:   testingdeployment.MakeDeployment("test-pod", "").ReadyReplicas(1).Obj(),
			deployment:      testingdeployment.MakeDeployment("test-pod", "").ReadyReplicas(1).Obj(),
			want:            testingdeployment.MakeDeployment("test-pod", "").ReadyReplicas(1).Obj(),
		},
		"update that marks a ready deployment as not ready does not set the default WorkloadPriorityClass": {
			defaultWPCExist: true,
			oldDeployment:   testingdeployment.MakeDeployment("test-pod", "").ReadyReplicas(1).Obj(),
			deployment:      testingdeployment.MakeDeployment("test-pod", "").Obj(),
			want:            testingdeployment.MakeDeployment("test-pod", "").Obj(),
		},
		"update of a ready deployment that drops the priority class label sets the default WorkloadPriorityClass": {
			defaultWPCExist: true,
			oldDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Label(constants.WorkloadPriorityClassLabel, constants.DefaultWorkloadPriorityClassName).
				ReadyReplicas(1).
				Obj(),
			deployment: testingdeployment.MakeDeployment("test-pod", "").ReadyReplicas(1).Obj(),
			want: testingdeployment.MakeDeployment("test-pod", "").
				Label(constants.WorkloadPriorityClassLabel, constants.DefaultWorkloadPriorityClassName).
				ReadyReplicas(1).
				Obj(),
		},
		"deployment with queue and priority class": {
			deployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Label(constants.WorkloadPriorityClassLabel, "test").
				Obj(),
			want: testingdeployment.MakeDeployment("test-pod", "").
				PodTemplateSpecManagedByKueue().
				Queue("test-queue").
				Label(constants.WorkloadPriorityClassLabel, "test").
				PodTemplateSpecQueue("test-queue").
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
				PodTemplateSpecLabel(constants.WorkloadPriorityClassLabel, "test").
				Obj(),
		},
		"deployment with queue, priority class and pod template spec queue, priority class": {
			deployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("new-test-queue").
				Label(constants.WorkloadPriorityClassLabel, "new-test").
				PodTemplateSpecQueue("test-queue").
				PodTemplateSpecLabel(constants.WorkloadPriorityClassLabel, "test").
				Obj(),
			want: testingdeployment.MakeDeployment("test-pod", "").
				PodTemplateSpecManagedByKueue().
				Queue("new-test-queue").
				Label(constants.WorkloadPriorityClassLabel, "new-test").
				PodTemplateSpecQueue("new-test-queue").
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
				PodTemplateSpecLabel(constants.WorkloadPriorityClassLabel, "new-test").
				Obj(),
		},
		"deployment without queue with pod template spec queue and priority class": {
			deployment: testingdeployment.MakeDeployment("test-pod", "").
				PodTemplateSpecQueue("test-queue").
				PodTemplateSpecLabel(constants.WorkloadPriorityClassLabel, "test").
				Obj(),
			want: testingdeployment.MakeDeployment("test-pod", "").
				PodTemplateSpecQueue("test-queue").
				PodTemplateSpecLabel(constants.WorkloadPriorityClassLabel, "test").
				Obj(),
		},
		"shouldn't propagate top-level annotation when no queue is set": {
			deployment: testingdeployment.MakeDeployment("test-pod", "").
				SetAnnotation(constants.WaitForPodsReadyAnnotation, staleWFPR).
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: true},
			want: testingdeployment.MakeDeployment("test-pod", "").
				SetAnnotation(constants.WaitForPodsReadyAnnotation, staleWFPR).
				Obj(),
		},
		"removes template-only annotation": {
			deployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				PodTemplateAnnotation(constants.WaitForPodsReadyAnnotation, staleWFPR).
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: true},
			want: testingdeployment.MakeDeployment("test-pod", "").
				PodTemplateSpecManagedByKueue().
				Queue("test-queue").
				PodTemplateSpecQueue("test-queue").
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
				Obj(),
		},
		"syncs stale template annotation to updated top-level value": {
			deployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				SetAnnotation(constants.WaitForPodsReadyAnnotation, validWFPR).
				PodTemplateAnnotation(constants.WaitForPodsReadyAnnotation, staleWFPR).
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: true},
			want: testingdeployment.MakeDeployment("test-pod", "").
				PodTemplateSpecManagedByKueue().
				Queue("test-queue").
				SetAnnotation(constants.WaitForPodsReadyAnnotation, validWFPR).
				PodTemplateSpecQueue("test-queue").
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
				PodTemplateAnnotation(constants.WaitForPodsReadyAnnotation, validWFPR).
				Obj(),
		},
		"native elastic deployment stamps marker annotation without copying queue or priority to pod template": {
			deployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Label(constants.WorkloadPriorityClassLabel, "high").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			featureGates: map[featuregate.Feature]bool{
				features.ElasticDeployments:           true,
				features.ElasticJobsViaWorkloadSlices: true,
			},
			want: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Label(constants.WorkloadPriorityClassLabel, "high").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				PodTemplateAnnotation(deploymentconstants.NativeElasticPodAnnotation, "true").
				Obj(),
		},
		"native elastic deployment queue-name update leaves pod template unchanged": {
			oldDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("old-queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				PodTemplateAnnotation(deploymentconstants.NativeElasticPodAnnotation, "true").
				Obj(),
			deployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("new-queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				PodTemplateAnnotation(deploymentconstants.NativeElasticPodAnnotation, "true").
				Obj(),
			featureGates: map[featuregate.Feature]bool{
				features.ElasticDeployments:           true,
				features.ElasticJobsViaWorkloadSlices: true,
			},
			want: testingdeployment.MakeDeployment("test-pod", "").
				Queue("new-queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				PodTemplateAnnotation(deploymentconstants.NativeElasticPodAnnotation, "true").
				Obj(),
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			ctx, _ := utiltesting.ContextWithLog(t)
			if tc.oldDeployment != nil {
				ctx = utiltesting.ContextWithUpdateRequest(ctx, t, tc.oldDeployment)
			}
			integrationManager := newTestIntegrationManager(t)
			t.Cleanup(integrationManager.EnableIntegrationsForTest(t, "pod"))
			builder := utiltesting.NewClientBuilder()
			if tc.defaultWPCExist {
				builder = builder.WithObjects(utiltestingapi.MakeWorkloadPriorityClass(constants.DefaultWorkloadPriorityClassName).PriorityValue(100).Obj())
			}
			client := builder.Build()
			cqCache := schdcache.New(client)
			queueManager := qcache.NewManagerForUnitTests(client, cqCache)
			if tc.defaultLqExist {
				if err := queueManager.AddLocalQueue(ctx, utiltestingapi.MakeLocalQueue("default", "default").
					ClusterQueue("cluster-queue").
					Obj()); err != nil {
					t.Fatalf("failed to create default local queue: %s", err)
				}
			}
			w := &Webhook{
				integrationManager: integrationManager,
				client:             client,
				queues:             queueManager,
			}

			if err := w.Default(ctx, tc.deployment); err != nil {
				t.Errorf("failed to set defaults for v1/deployment: %s", err)
			}
			if diff := cmp.Diff(tc.want, tc.deployment); len(diff) != 0 {
				t.Errorf("Default() mismatch (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestValidateCreate(t *testing.T) {
	testCases := map[string]struct {
		deployment   *appsv1.Deployment
		wantErr      error
		wantWarns    admission.Warnings
		featureGates map[featuregate.Feature]bool
	}{
		"without queue": {
			deployment: testingdeployment.MakeDeployment("test-pod", "").Obj(),
		},
		"valid queue name": {
			deployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Obj(),
		},
		"invalid queue name": {
			deployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test/queue").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.labels[kueue.x-k8s.io/queue-name]",
				},
			}.ToAggregate(),
		},
		"AdmissionGatedBy annotation - single gate": {
			deployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller").
				Obj(),
			wantErr: nil,
		},
		"AdmissionGatedBy annotation - trailing space": {
			deployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/gate ").
				Obj(),
			wantErr: nil,
		},
		"AdmissionGatedBy annotation - space before comma": {
			deployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/gate ,example.com/gate2").
				Obj(),
			wantErr: nil,
		},
		"AdmissionGatedBy annotation - space after comma": {
			deployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/gate, example.com/gate2").
				Obj(),
			wantErr: nil,
		},
		"AdmissionGatedBy annotation - leading space": {
			deployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, " example.com/gate").
				Obj(),
			wantErr: nil,
		},
		"AdmissionGatedBy annotation - multiple gates": {
			deployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/a,not.example.com/b").
				Obj(),
			wantErr: nil,
		},
		"invalid AdmissionGatedBy annotation - not in subdomain/path format": {
			deployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "this is an invalid value").
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(admissionGatedByAnnotationsPath, "this is an invalid value", `must be a domain-prefixed path (such as "acme.io/foo")`),
			}.ToAggregate(),
		},
		"invalid AdmissionGatedBy annotation - duplicate gates": {
			deployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "duplicates.are/invalid,duplicates.are/invalid").
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(admissionGatedByAnnotationsPath, "duplicates.are/invalid,duplicates.are/invalid", "duplicate gate name: duplicates.are/invalid"),
			}.ToAggregate(),
		},
		"invalid AdmissionGatedBy annotation - gate name too long": {
			deployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "cannot.be.too.long/"+strings.Repeat("but-this-is-too-long", 20)).
				Obj(),
			wantErr: field.ErrorList{
				field.TooLong(admissionGatedByAnnotationsPath, "", webhook.MaxGateNameLengthForAdmissionGatedBy),
			}.ToAggregate(),
		},
		"invalid AdmissionGatedBy annotation - space in path component": {
			deployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/gate name").
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(admissionGatedByAnnotationsPath, "gate name", utiltesting.InvalidPathMessage),
			}.ToAggregate(),
		},
		"invalid AdmissionGatedBy annotation - space in domain component": {
			deployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example .com/gate").
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(admissionGatedByAnnotationsPath, "example .com", utiltesting.InvalidRFC1123Message),
			}.ToAggregate(),
		},
		"invalid AdmissionGatedBy annotation - multiple gates with one containing space": {
			deployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "valid.com/gate,invalid gate.com/controller").
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(admissionGatedByAnnotationsPath, "invalid gate.com", utiltesting.InvalidRFC1123Message),
			}.ToAggregate(),
		},
		"AdmissionGatedBy annotation with feature gate disabled - valid value": {
			deployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/gate").
				Obj(),
			wantErr:      nil,
			featureGates: map[featuregate.Feature]bool{features.AdmissionGatedBy: false},
		},
		"AdmissionGatedBy annotation with feature gate disabled - invalid value": {
			deployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "this is an invalid value").
				Obj(),
			wantErr:      nil,
			featureGates: map[featuregate.Feature]bool{features.AdmissionGatedBy: false},
		},
		"AdmissionGatedBy annotation with feature gate enabled - empty string": {
			deployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "").
				Obj(),
			wantErr: nil,
		},
		"elastic job annotation is rejected on create": {
			deployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeForbidden,
					Field: "metadata.annotations[" + workloadslicing.EnabledAnnotationKey + "]",
				},
			}.ToAggregate(),
		},
		"elastic job annotation is allowed on create with ElasticDeployments enabled": {
			deployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			featureGates: map[featuregate.Feature]bool{
				features.ElasticDeployments:           true,
				features.ElasticJobsViaWorkloadSlices: true,
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			builder := utiltesting.NewClientBuilder()
			client := builder.Build()

			w := &Webhook{client: client}

			ctx, _ := utiltesting.ContextWithLog(t)

			warns, err := w.ValidateCreate(ctx, tc.deployment)
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.IgnoreFields(field.Error{}, "BadValue", "Detail")); diff != "" {
				t.Errorf("Unexpected error (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(warns, tc.wantWarns); diff != "" {
				t.Errorf("Expected different list of warnings (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestValidateUpdate(t *testing.T) {
	testCases := map[string]struct {
		oldDeployment *appsv1.Deployment
		newDeployment *appsv1.Deployment
		wantErr       error
		wantWarns     admission.Warnings
		featureGates  map[featuregate.Feature]bool
	}{
		"without queue (no changes)": {
			oldDeployment: testingdeployment.MakeDeployment("test-pod", "").Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-pod", "").Obj(),
		},
		"without queue": {
			oldDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-pod", "").Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.labels[kueue.x-k8s.io/queue-name]",
				},
			}.ToAggregate(),
		},
		"with queue (no changes)": {
			oldDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Obj(),
		},
		"with queue": {
			oldDeployment: testingdeployment.MakeDeployment("test-pod", "").Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Obj(),
		},
		"with queue (invalid)": {
			oldDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test/queue").
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test/queue").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.labels[kueue.x-k8s.io/queue-name]",
				},
			}.ToAggregate(),
		},
		"change queue (ready replicas)": {
			oldDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				ReadyReplicas(1).
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue-new").
				ReadyReplicas(1).
				Obj(),
		},
		"add queue (ready replicas)": {
			oldDeployment: testingdeployment.MakeDeployment("test-pod", "").
				ReadyReplicas(1).
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				ReadyReplicas(1).
				Obj(),
		},
		"delete queue (ready replicas)": {
			oldDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				ReadyReplicas(1).
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-pod", "").
				ReadyReplicas(1).
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.labels[kueue.x-k8s.io/queue-name]",
				},
			}.ToAggregate(),
		},
		"update priority-class when suspended": {
			oldDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Label(constants.WorkloadPriorityClassLabel, "test").
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Label(constants.WorkloadPriorityClassLabel, "new-test").
				Obj(),
		},
		"set priority-class when replicas ready": {
			oldDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				ReadyReplicas(int32(1)).
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Label(constants.WorkloadPriorityClassLabel, "test").
				ReadyReplicas(int32(1)).
				Obj(),
		},
		"update priority-class when replicas ready": {
			oldDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Label(constants.WorkloadPriorityClassLabel, "test").
				ReadyReplicas(int32(1)).
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Label(constants.WorkloadPriorityClassLabel, "new-test").
				ReadyReplicas(int32(1)).
				Obj(),
			wantErr: field.ErrorList{}.ToAggregate(),
		},
		"delete priority-class when replicas ready": {
			oldDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				ReadyReplicas(int32(1)).
				Label(constants.WorkloadPriorityClassLabel, "test").
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				ReadyReplicas(int32(1)).
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.labels[kueue.x-k8s.io/priority-class]",
				},
			}.ToAggregate(),
		},
		"set priority-class when replicas not ready": {
			oldDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Label(constants.WorkloadPriorityClassLabel, "test").
				Obj(),
			wantErr: field.ErrorList{}.ToAggregate(),
		},
		"update priority-class when replicas not ready": {
			oldDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Label(constants.WorkloadPriorityClassLabel, "test").
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Label(constants.WorkloadPriorityClassLabel, "new-test").
				Obj(),
			wantErr: field.ErrorList{}.ToAggregate(),
		},
		"delete priority-class when replicas not ready": {
			oldDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Label(constants.WorkloadPriorityClassLabel, "test").
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.labels[kueue.x-k8s.io/priority-class]",
				},
			}.ToAggregate(),
		},
		"reject adding AdmissionGatedBy annotation after Deployment creation": {
			oldDeployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
				Obj(),
			wantErr: field.ErrorList{
				field.Forbidden(admissionGatedByAnnotationsPath, "cannot add admission gate after creation"),
			}.ToAggregate(),
		},
		"allow removing AdmissionGatedBy annotation with single gate": {
			oldDeployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				Obj(),
			wantErr: nil,
		},
		"allow removing AdmissionGatedBy annotation with multiple gates": {
			oldDeployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1,example.com/controller2").
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				Obj(),
			wantErr: nil,
		},
		"allow removing one gate from AdmissionGatedBy annotation": {
			oldDeployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1,example.com/controller2").
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller2").
				Obj(),
			wantErr: nil,
		},
		"reject injecting new gate in AdmissionGatedBy annotation": {
			oldDeployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1,example.com/controller2").
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller3").
				Obj(),
			wantErr: field.ErrorList{
				field.Forbidden(admissionGatedByAnnotationsPath, "can only remove gates, not add new ones"),
			}.ToAggregate(),
		},
		"allow reordering gates in AdmissionGatedBy annotation": {
			oldDeployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1,example.com/controller2").
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller2,example.com/controller1").
				Obj(),
			wantErr: nil,
		},
		"elastic job annotation is rejected on update": {
			oldDeployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeForbidden,
					Field: "metadata.annotations[" + workloadslicing.EnabledAnnotationKey + "]",
				},
			}.ToAggregate(),
		},
		"adding elastic job annotation on update is rejected with ElasticDeployments enabled": {
			oldDeployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			featureGates: map[featuregate.Feature]bool{
				features.ElasticDeployments:           true,
				features.ElasticJobsViaWorkloadSlices: true,
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.annotations[" + workloadslicing.EnabledAnnotationKey + "]",
				},
			}.ToAggregate(),
		},
		"removing elastic job annotation on update is rejected with ElasticDeployments enabled": {
			oldDeployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				Obj(),
			featureGates: map[featuregate.Feature]bool{
				features.ElasticDeployments:           true,
				features.ElasticJobsViaWorkloadSlices: true,
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.annotations[" + workloadslicing.EnabledAnnotationKey + "]",
				},
			}.ToAggregate(),
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			builder := utiltesting.NewClientBuilder()
			client := builder.Build()

			w := &Webhook{client: client}

			ctx, _ := utiltesting.ContextWithLog(t)

			warns, err := w.ValidateUpdate(ctx, tc.oldDeployment, tc.newDeployment)
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.IgnoreFields(field.Error{}, "BadValue", "Detail")); diff != "" {
				t.Errorf("Unexpected error (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(warns, tc.wantWarns); diff != "" {
				t.Errorf("Expected different list of warnings (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestMultiKueuePausedDefaultAndValidate(t *testing.T) {
	features.SetFeatureGatesDuringTest(t, map[featuregate.Feature]bool{
		features.ElasticDeployments:           true,
		features.ElasticJobsViaWorkloadSlices: true,
	})

	ctx, log := utiltesting.ContextWithLog(t)
	cli := utiltesting.NewClientBuilder().Build()
	cqCache := schdcache.New(cli)
	queueManager := qcache.NewManagerForUnitTests(cli, cqCache)
	integrationManager := newTestIntegrationManager(t)
	t.Cleanup(integrationManager.EnableIntegrationsForTest(t, "pod"))

	mkAC := utiltestingapi.MakeAdmissionCheck("mk-ac").
		ControllerName(kueue.MultiKueueControllerName).
		Obj()
	cqCache.AddOrUpdateAdmissionCheck(log, mkAC)

	mkCQ := utiltestingapi.MakeClusterQueue("mk-cq").AdmissionChecks("mk-ac").Obj()
	if err := cqCache.AddClusterQueue(ctx, mkCQ); err != nil {
		t.Fatalf("AddClusterQueue(mk-cq) error = %v", err)
	}
	mkLQ := utiltestingapi.MakeLocalQueue("mk-lq", "default").ClusterQueue("mk-cq").Obj()
	if err := cqCache.AddLocalQueue(mkLQ); err != nil {
		t.Fatalf("AddLocalQueue(mk-lq) error = %v", err)
	}

	localCQ := utiltestingapi.MakeClusterQueue("local-cq").Obj()
	if err := cqCache.AddClusterQueue(ctx, localCQ); err != nil {
		t.Fatalf("AddClusterQueue(local-cq) error = %v", err)
	}
	localLQ := utiltestingapi.MakeLocalQueue("local-lq", "default").ClusterQueue("local-cq").Obj()
	if err := cqCache.AddLocalQueue(localLQ); err != nil {
		t.Fatalf("AddLocalQueue(local-lq) error = %v", err)
	}

	wh := &Webhook{
		integrationManager: integrationManager,
		client:             cli,
		queues:             queueManager,
		cache:              cqCache,
	}

	makeElasticDep := func(lq string, paused bool) *appsv1.Deployment {
		d := testingdeployment.MakeDeployment("web", "default").
			Queue(lq).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Obj()
		d.Spec.Paused = paused
		return d
	}

	t.Run("Default pauses elastic Deployment created in MultiKueue queue", func(t *testing.T) {
		dep := makeElasticDep("mk-lq", false)
		if err := wh.Default(ctx, dep); err != nil {
			t.Fatalf("Default() error = %v", err)
		}
		if !dep.Spec.Paused {
			t.Errorf("Default() Spec.Paused = false, want true")
		}
		if dep.Spec.Template.Annotations[deploymentconstants.NativeElasticPodAnnotation] != "true" {
			t.Errorf("expected NativeElasticPodAnnotation on template")
		}
	})

	t.Run("Default leaves worker copy unpaused when MultiKueueOriginLabel is set", func(t *testing.T) {
		dep := makeElasticDep("mk-lq", false)
		dep.Labels[kueue.MultiKueueOriginLabel] = "manager"
		if err := wh.Default(ctx, dep); err != nil {
			t.Fatalf("Default() error = %v", err)
		}
		if dep.Spec.Paused {
			t.Errorf("Default() paused worker copy with MultiKueueOriginLabel")
		}
	})

	t.Run("Default leaves local-queue elastic Deployment unpaused", func(t *testing.T) {
		dep := makeElasticDep("local-lq", false)
		if err := wh.Default(ctx, dep); err != nil {
			t.Fatalf("Default() error = %v", err)
		}
		if dep.Spec.Paused {
			t.Errorf("Default() paused local-queue Deployment")
		}
	})

	t.Run("Default with nil cache leaves elastic Deployment unpaused", func(t *testing.T) {
		whNilCache := &Webhook{
			integrationManager: integrationManager,
			client:             cli,
			queues:             queueManager,
		}
		dep := makeElasticDep("mk-lq", false)
		if err := whNilCache.Default(ctx, dep); err != nil {
			t.Fatalf("Default() error = %v", err)
		}
		if dep.Spec.Paused {
			t.Errorf("Default() with nil cache paused Deployment")
		}
	})

	t.Run("Default does not re-pause on update so ValidateUpdate rejects unpausing", func(t *testing.T) {
		oldDep := makeElasticDep("mk-lq", true)
		newDep := makeElasticDep("mk-lq", false)
		updCtx := utiltesting.ContextWithUpdateRequest(ctx, t, oldDep)
		if err := wh.Default(updCtx, newDep); err != nil {
			t.Fatalf("Default() error = %v", err)
		}
		if newDep.Spec.Paused {
			t.Errorf("Default() on update must not overwrite Spec.Paused back to true")
		}
	})

	t.Run("ValidateCreate requires paused=true for MultiKueue management copy", func(t *testing.T) {
		if _, err := wh.ValidateCreate(ctx, makeElasticDep("mk-lq", true)); err != nil {
			t.Errorf("ValidateCreate(paused=true) unexpected error = %v", err)
		}
		if _, err := wh.ValidateCreate(ctx, makeElasticDep("mk-lq", false)); err == nil {
			t.Errorf("ValidateCreate(paused=false) error = nil, want spec.paused error")
		}
		workerDep := makeElasticDep("mk-lq", false)
		workerDep.Labels[kueue.MultiKueueOriginLabel] = "manager"
		if _, err := wh.ValidateCreate(ctx, workerDep); err != nil {
			t.Errorf("ValidateCreate(worker copy paused=false) unexpected error = %v", err)
		}
	})

	t.Run("ValidateUpdate rejects unpausing or moving unpaused Deployment into MultiKueue queue", func(t *testing.T) {
		if _, err := wh.ValidateUpdate(ctx, makeElasticDep("mk-lq", true), makeElasticDep("mk-lq", true)); err != nil {
			t.Errorf("ValidateUpdate(paused->paused) unexpected error = %v", err)
		}
		if _, err := wh.ValidateUpdate(ctx, makeElasticDep("mk-lq", true), makeElasticDep("mk-lq", false)); err == nil {
			t.Errorf("ValidateUpdate(unpause) error = nil, want spec.paused error")
		}
		if _, err := wh.ValidateUpdate(ctx, makeElasticDep("local-lq", false), makeElasticDep("mk-lq", false)); err == nil {
			t.Errorf("ValidateUpdate(move unpaused into mk-lq, unpaused) error = nil, want error")
		}
		if _, err := wh.ValidateUpdate(ctx, makeElasticDep("local-lq", false), makeElasticDep("mk-lq", true)); err == nil {
			t.Errorf("ValidateUpdate(move unpaused into mk-lq while pausing) error = nil, want queue-name error")
		}
		if _, err := wh.ValidateUpdate(ctx, makeElasticDep("local-lq", true), makeElasticDep("mk-lq", true)); err != nil {
			t.Errorf("ValidateUpdate(move already-paused into mk-lq) unexpected error = %v", err)
		}
	})

	t.Run("unmanaged namespace is neither paused nor rejected", func(t *testing.T) {
		managedNS := &corev1.Namespace{
			Name:   "managed-ns",
			Labels: map[string]string{"kueue-managed": "true"},
		}
		unmanagedNS := &corev1.Namespace{
			Name: "unmanaged-ns",
		}
		nsCli := utiltesting.NewClientBuilder().WithObjects(managedNS, unmanagedNS).Build()
		nsCache := schdcache.New(nsCli)
		nsQueues := qcache.NewManagerForUnitTests(nsCli, nsCache)
		nsCache.AddOrUpdateAdmissionCheck(log, mkAC)
		if err := nsCache.AddClusterQueue(ctx, mkCQ); err != nil {
			t.Fatalf("AddClusterQueue() error = %v", err)
		}
		for _, ns := range []string{"managed-ns", "unmanaged-ns"} {
			if err := nsCache.AddLocalQueue(utiltestingapi.MakeLocalQueue("mk-lq", ns).ClusterQueue("mk-cq").Obj()); err != nil {
				t.Fatalf("AddLocalQueue(%s) error = %v", ns, err)
			}
		}

		nsWh := &Webhook{
			integrationManager:           integrationManager,
			client:                       nsCli,
			queues:                       nsQueues,
			cache:                        nsCache,
			managedJobsNamespaceSelector: labels.SelectorFromSet(map[string]string{"kueue-managed": "true"}),
		}

		unmanagedDep := testingdeployment.MakeDeployment("web", "unmanaged-ns").
			Queue("mk-lq").
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Obj()
		if err := nsWh.Default(ctx, unmanagedDep); err != nil {
			t.Fatalf("Default(unmanaged-ns) error = %v", err)
		}
		if unmanagedDep.Spec.Paused {
			t.Errorf("Default(unmanaged-ns) paused Deployment in unmanaged namespace")
		}
		if _, err := nsWh.ValidateCreate(ctx, unmanagedDep); err != nil {
			t.Errorf("ValidateCreate(unmanaged-ns) unexpected error = %v", err)
		}
		if _, err := nsWh.ValidateUpdate(ctx, unmanagedDep, unmanagedDep); err != nil {
			t.Errorf("ValidateUpdate(unmanaged-ns) unexpected error = %v", err)
		}

		managedDep := testingdeployment.MakeDeployment("web", "managed-ns").
			Queue("mk-lq").
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Obj()
		if _, err := nsWh.ValidateCreate(ctx, managedDep); err == nil {
			t.Errorf("ValidateCreate(managed-ns, paused=false) error = nil, want spec.paused error")
		}
		if err := nsWh.Default(ctx, managedDep); err != nil {
			t.Fatalf("Default(managed-ns) error = %v", err)
		}
		if !managedDep.Spec.Paused {
			t.Errorf("Default(managed-ns) did not pause Deployment in managed namespace")
		}
	})

	t.Run("Deployment with a Kueue-managed ancestor is neither paused nor rejected", func(t *testing.T) {
		parentJob := &batchv1.Job{
			Name:      "parent-job",
			Namespace: "default",
			UID:       "parent-job-uid",
			Labels:    map[string]string{constants.QueueLabel: "local-lq"},
		}
		ancCli := utiltesting.NewClientBuilder().WithObjects(parentJob).Build()
		ancIM := newTestIntegrationManager(t)
		if err := workloadjob.RegisterIntegration(ancIM); err != nil {
			t.Fatalf("workloadjob.RegisterIntegration() error = %v", err)
		}
		t.Cleanup(ancIM.EnableIntegrationsForTest(t, "pod", workloadjob.FrameworkName))

		ancWh := &Webhook{
			integrationManager: ancIM,
			client:             ancCli,
			queues:             queueManager,
			cache:              cqCache,
		}

		childDep := makeElasticDep("mk-lq", false)
		childDep.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: batchv1.SchemeGroupVersion.String(),
			Kind:       "Job",
			Name:       parentJob.Name,
			UID:        parentJob.UID,
			Controller: new(true),
		}}

		if err := ancWh.Default(ctx, childDep); err != nil {
			t.Fatalf("Default(managed ancestor) error = %v", err)
		}
		if childDep.Spec.Paused {
			t.Errorf("Default(managed ancestor) paused Deployment owned by managed ancestor")
		}
		if _, err := ancWh.ValidateCreate(ctx, childDep); err != nil {
			t.Errorf("ValidateCreate(managed ancestor) unexpected error = %v", err)
		}
		if _, err := ancWh.ValidateUpdate(ctx, childDep, childDep); err != nil {
			t.Errorf("ValidateUpdate(managed ancestor) unexpected error = %v", err)
		}
	})
}

func newTestIntegrationManager(t *testing.T) *jobframework.IntegrationManager {
	t.Helper()
	manager := jobframework.NewIntegrationManager()
	if err := RegisterIntegration(manager); err != nil {
		t.Fatalf("RegisterIntegration() error = %v", err)
	}
	return manager
}
