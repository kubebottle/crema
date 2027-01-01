/*
Copyright 2026 kubebottle.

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

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// SnapshotPhase represents the lifecycle phase of a WorkspaceSnapshot operation.
// +kubebuilder:validation:Enum=Pending;Capturing;Captured;Succeeded;Failed
type SnapshotPhase string

const (
	SnapshotPhasePending   SnapshotPhase = "Pending"
	SnapshotPhaseCapturing SnapshotPhase = "Capturing"
	SnapshotPhaseCaptured  SnapshotPhase = "Captured"
	SnapshotPhaseSucceeded SnapshotPhase = "Succeeded"
	SnapshotPhaseFailed    SnapshotPhase = "Failed"

	// LabelNodeName labels a WorkspaceSnapshot with the node hosting the target container
	// so each node-level crema-agent watches only snapshots assigned to its node.
	LabelNodeName = "crema.kubebottle.io/node"

	// SnapshotReasonStop indicates a user-requested spec.state=Stopped snapshot.
	SnapshotReasonStop = "Stop"
	// SnapshotReasonCrashRecovery indicates an automatic salvage snapshot after container exit/crash.
	SnapshotReasonCrashRecovery = "CrashRecovery"
)

// WorkspaceSnapshotSpec defines a single node-local stop-then-commit snapshot request.
// The node-level crema-agent independently verifies ownership and derives the target repository
// from the SnapshotRegistry and GPUWorkspace rather than trusting request-supplied targets.
type WorkspaceSnapshotSpec struct {
	// WorkspaceName is the name of the owning GPUWorkspace in the same namespace.
	// +kubebuilder:validation:Required
	WorkspaceName string `json:"workspaceName"`

	// WorkspaceUID is the UID of the owning GPUWorkspace.
	// +kubebuilder:validation:Required
	WorkspaceUID types.UID `json:"workspaceUID"`

	// PodName is the name of the target workspace Pod.
	// +kubebuilder:validation:Required
	PodName string `json:"podName"`

	// PodUID is the UID of the target workspace Pod.
	// +kubebuilder:validation:Required
	PodUID types.UID `json:"podUID"`

	// ContainerName is the locked name of the primary container to commit.
	// +kubebuilder:validation:Required
	ContainerName string `json:"containerName"`

	// ContainerID is the containerd container ID (with or without containerd:// prefix).
	// +kubebuilder:validation:Required
	ContainerID string `json:"containerID"`

	// NodeName is the Kubernetes node hosting the target container.
	// +kubebuilder:validation:Required
	NodeName string `json:"nodeName"`

	// ParentImageRef is the immutable or base image reference the container started from.
	// +optional
	ParentImageRef string `json:"parentImageRef,omitempty"`

	// BaseImageRef is the original base image reference used when Rebase is true.
	// +optional
	BaseImageRef string `json:"baseImageRef,omitempty"`

	// BaseChainID is the containerd snapshot ChainID of the original base image.
	// +optional
	BaseChainID string `json:"baseChainID,omitempty"`

	// Rebase requests a cumulative diff against BaseChainID when available locally.
	// +optional
	Rebase bool `json:"rebase,omitempty"`

	// TargetSeq is the monotonic revision sequence assigned to this snapshot.
	// +kubebuilder:validation:Minimum=1
	TargetSeq int64 `json:"targetSeq"`

	// RegistryRef references the cluster-scoped SnapshotRegistry to push into.
	// +optional
	RegistryRef *corev1.LocalObjectReference `json:"registryRef,omitempty"`

	// Compression selects the delta layer compression codec ("zstd" or "gzip").
	// +kubebuilder:default=zstd
	// +optional
	Compression string `json:"compression,omitempty"`

	// Reason records why this snapshot was triggered ("Stop" or "CrashRecovery").
	// +optional
	Reason string `json:"reason,omitempty"`

	// GracePeriodSeconds bounds graceful SIGTERM waiting before SIGKILL when stopping a running container.
	// +optional
	GracePeriodSeconds *int64 `json:"gracePeriodSeconds,omitempty"`

	// CheckpointMode specifies the requested checkpoint mode ("Filesystem", "CUDACheckpoint", or "Auto").
	// +optional
	CheckpointMode string `json:"checkpointMode,omitempty"`
}

// WorkspaceSnapshotStatus records the progress and immutable result of a snapshot request.
type WorkspaceSnapshotStatus struct {
	// Phase is the current phase of the snapshot job.
	Phase SnapshotPhase `json:"phase,omitempty"`

	// CheckpointMethod records the actual method executed ("Filesystem" or "CUDACheckpoint").
	CheckpointMethod string `json:"checkpointMethod,omitempty"`

	// Attempts counts how many times the node agent has attempted this snapshot.
	Attempts int32 `json:"attempts,omitempty"`

	// ImageRef is the immutable digest-pinned OCI image reference after push.
	ImageRef string `json:"imageRef,omitempty"`

	// ImageDigest is the OCI manifest digest (sha256:...).
	ImageDigest string `json:"imageDigest,omitempty"`

	// LayerDigest is the compressed delta layer digest (sha256:...).
	LayerDigest string `json:"layerDigest,omitempty"`

	// LayerSizeBytes is the compressed delta layer size in bytes.
	LayerSizeBytes int64 `json:"layerSizeBytes,omitempty"`

	// DiffSummary summarizes added/modified/deleted entries in the delta layer.
	DiffSummary string `json:"diffSummary,omitempty"`

	// StagingPath holds the node-local staged delta layer path written during Phase 1 (Capture).
	StagingPath string `json:"stagingPath,omitempty"`

	// BaseChainID reports the observed initial base image snapshot ChainID.
	BaseChainID string `json:"baseChainID,omitempty"`

	// Rebased reports whether this snapshot was computed against the base snapshot instead of its parent layer.
	Rebased bool `json:"rebased,omitempty"`

	// Message holds human-readable progress or error details.
	Message string `json:"message,omitempty"`

	// StartedAt records when the agent started the most recent attempt.
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// CompletedAt records when the snapshot reached Succeeded or terminal Failed.
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=wsnap
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Node",type=string,JSONPath=`.spec.nodeName`
// +kubebuilder:printcolumn:name="Attempts",type=integer,JSONPath=`.status.attempts`
// +kubebuilder:printcolumn:name="ImageDigest",type=string,JSONPath=`.status.imageDigest`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// WorkspaceSnapshot represents a node-local snapshot operation for a GPUWorkspace Pod.
type WorkspaceSnapshot struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   WorkspaceSnapshotSpec   `json:"spec,omitempty"`
	Status WorkspaceSnapshotStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// WorkspaceSnapshotList contains a list of WorkspaceSnapshot.
type WorkspaceSnapshotList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []WorkspaceSnapshot `json:"items"`
}

func init() {
	SchemeBuilder.Register(&WorkspaceSnapshot{}, &WorkspaceSnapshotList{})
}
