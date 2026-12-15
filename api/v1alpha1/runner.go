// Copyright 2026 The Atlas Operator Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// LabelRunnerAllowed is the label a namespace admin sets to "true" on a
	// ServiceAccount to allow runner pods to run under it.
	LabelRunnerAllowed = "atlasgo.io/runner"
	// RunnerAllowedValue is the value of LabelRunnerAllowed that allows a ServiceAccount.
	RunnerAllowedValue = "allowed"
)

type (
	// RunnerSpec configures the pod that runs the Atlas CLI for a resource when the
	// operator runs in pod execution mode. The pod runs in the namespace of the
	// resource. It is ignored when the operator runs the Atlas CLI in-process.
	RunnerSpec struct {
		// ServiceAccountName is the ServiceAccount the runner pod runs as, for example
		// one bound to a cloud IAM role used to connect to the database. The
		// ServiceAccount must carry the label "atlasgo.io/runner: allowed". If not set,
		// the "default" ServiceAccount of the namespace is used.
		// +optional
		ServiceAccountName string `json:"serviceAccountName,omitempty"`
		// AutomountServiceAccountToken mounts the Kubernetes API token of the
		// ServiceAccount in the runner pod. The Atlas CLI does not need it, and cloud
		// workload identities (IRSA, EKS Pod Identity, GKE and Azure Workload Identity)
		// work without it. Defaults to false.
		// +optional
		AutomountServiceAccountToken *bool `json:"automountServiceAccountToken,omitempty"`
		// ActiveDeadlineSeconds bounds the duration of a run. Defaults to 3600.
		// +kubebuilder:validation:Minimum=1
		// +optional
		ActiveDeadlineSeconds *int64 `json:"activeDeadlineSeconds,omitempty"`
		// ResyncInterval starts a new run after this interval even when the inputs of
		// the resource did not change, for example to revert manual changes made to the
		// database. Each resync starts a pod, so the interval is at least 1m. By
		// default, a run starts only when the inputs change or a failed run is retried.
		// +optional
		ResyncInterval *metav1.Duration `json:"resyncInterval,omitempty"`
		// HomeVolumeClaim is the name of a PersistentVolumeClaim in the namespace of
		// the resource, mounted as the HOME of the Atlas CLI. Each resource uses its own
		// sub-path of the volume. Use it to keep the Atlas Cloud offline grant between
		// runs, so runs keep working while Atlas Cloud is unreachable. A claim shared by
		// resources whose runs may overlap must support the ReadWriteMany access mode.
		// By default, the HOME is an empty directory that lives as long as the run.
		// +optional
		HomeVolumeClaim string `json:"homeVolumeClaim,omitempty"`
		// Metadata contains labels and annotations added to the runner pod, for
		// example the annotations a cloud workload identity webhook requires.
		// +optional
		Metadata *RunnerMetadata `json:"metadata,omitempty"`
		// Resources sets the compute resources of the runner container.
		// +optional
		Resources *corev1.ResourceRequirements `json:"resources,omitempty"`
		// NodeSelector constrains the nodes the runner pod is scheduled on.
		// +optional
		NodeSelector map[string]string `json:"nodeSelector,omitempty"`
		// Tolerations of the runner pod.
		// +optional
		Tolerations []corev1.Toleration `json:"tolerations,omitempty"`
	}
	// RunnerMetadata contains labels and annotations of the runner pod.
	RunnerMetadata struct {
		// Labels are additional labels of the runner pod. Labels set by the operator
		// take precedence.
		// +optional
		Labels map[string]string `json:"labels,omitempty"`
		// Annotations are additional annotations of the runner pod.
		// +optional
		Annotations map[string]string `json:"annotations,omitempty"`
	}
	// RunnerStatus is the state of the runs of a resource in pod execution mode.
	RunnerStatus struct {
		// Job is the name of the Job of the run in progress. It is empty when no run is
		// in progress.
		// +optional
		Job string `json:"job,omitempty"`
		// Fingerprint identifies the inputs of the last run. A new run starts when the
		// inputs of the resource no longer match it.
		// +optional
		Fingerprint string `json:"fingerprint,omitempty"`
		// LastRunTime is when the last run started.
		// +optional
		LastRunTime *metav1.Time `json:"lastRunTime,omitempty"`
		// RetryAt is when the last run asked to run again, for example to retry a
		// failure or to check a schema plan waiting for approval.
		// +optional
		RetryAt *metav1.Time `json:"retryAt,omitempty"`
	}
)
