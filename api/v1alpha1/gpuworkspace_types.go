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
)

// WorkspaceState defines the desired runtime state of a GPUWorkspace.
// +kubebuilder:validation:Enum=Running;Stopped
type WorkspaceState string

const (
	StateRunning WorkspaceState = "Running"
	StateStopped WorkspaceState = "Stopped"
)

// Phase represents the lifecycle phase of a GPUWorkspace.
// +kubebuilder:validation:Enum=Pending;Running;Snapshotting;Stopped;Starting;Failed
type Phase string

const (
	PhasePending      Phase = "Pending"
	PhaseRunning      Phase = "Running"
	PhaseSnapshotting Phase = "Snapshotting"
	PhaseStopped      Phase = "Stopped"
	PhaseStarting     Phase = "Starting"
	PhaseFailed       Phase = "Failed"

	// QuotaStateActive indicates workspace Pods currently hold scheduler/queue quota.
	QuotaStateActive = "Active"
	// QuotaStateReleased indicates workspace Pods have been deleted and quota is released.
	QuotaStateReleased = "Released"
)

// CheckpointMode selects how container state is captured on stop/recovery.
// +kubebuilder:validation:Enum=Filesystem;CUDACheckpoint;Auto
type CheckpointMode string

const (
	CheckpointModeFilesystem     CheckpointMode = "Filesystem"
	CheckpointModeCUDACheckpoint CheckpointMode = "CUDACheckpoint"
	CheckpointModeAuto           CheckpointMode = "Auto"
)

// SchedulingBackend selects the Kubernetes batch/AI scheduler integration.
// +kubebuilder:validation:Enum=Default;Kueue;KAI;Volcano
type SchedulingBackend string

const (
	SchedulingBackendDefault SchedulingBackend = "Default"
	SchedulingBackendKueue   SchedulingBackend = "Kueue"
	SchedulingBackendKAI     SchedulingBackend = "KAI"
	SchedulingBackendVolcano SchedulingBackend = "Volcano"
)

// CheckpointSpec configures pluggable process/GPU checkpointing via cuda-checkpoint and CRIU.
type CheckpointSpec struct {
	// Mode selects the checkpointing strategy: Filesystem (default), CUDACheckpoint, or Auto.
	// Auto probes cuda-checkpoint and CRIU availability and falls back to Filesystem when unavailable.
	// +kubebuilder:default=Filesystem
	// +optional
	Mode CheckpointMode `json:"mode,omitempty"`

	// CUDACheckpointBin overrides the path or binary name for NVIDIA cuda-checkpoint.
	// +optional
	CUDACheckpointBin string `json:"cudaCheckpointBin,omitempty"`

	// CRIUBin overrides the path or binary name for CRIU.
	// +optional
	CRIUBin string `json:"criuBin,omitempty"`

	// FallbackToFilesystem allows falling back to OCI rootfs delta capture when
	// cuda-checkpoint/CRIU is unavailable on the hosting node. Defaults to true.
	// +kubebuilder:default=true
	// +optional
	FallbackToFilesystem *bool `json:"fallbackToFilesystem,omitempty"`

	// StoragePath sets the node-local directory used to store CRIU checkpoint images.
	// +optional
	StoragePath string `json:"storagePath,omitempty"`
}

// GangSchedulingSpec configures gang / pod-group scheduling for multi-replica workspaces.
type GangSchedulingSpec struct {
	// Enabled turns on pod-group gang scheduling metadata injection.
	// +optional
	Enabled bool `json:"enabled,omitempty"`

	// MinMember specifies the minimum number of Pods required to admit the gang.
	// Defaults to the workspace replica count when unset.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MinMember int32 `json:"minMember,omitempty"`

	// PodGroupName overrides the generated pod-group name (defaults to workspace name).
	// +optional
	PodGroupName string `json:"podGroupName,omitempty"`
}

// WorkspaceSchedulingSpec configures unified scheduler integration (Kueue, KAI, or Volcano).
type WorkspaceSchedulingSpec struct {
	// Backend selects the scheduling backend ("Default", "Kueue", "KAI", or "Volcano").
	// +kubebuilder:default=Default
	// +optional
	Backend SchedulingBackend `json:"backend,omitempty"`

	// QueueName sets the target scheduler queue name.
	// +optional
	QueueName string `json:"queueName,omitempty"`

	// SchedulerName overrides spec.template.spec.schedulerName.
	// Auto-defaults to "kai-scheduler" for KAI and "volcano" for Volcano.
	// +optional
	SchedulerName string `json:"schedulerName,omitempty"`

	// PriorityClassName sets spec.template.spec.priorityClassName.
	// +optional
	PriorityClassName string `json:"priorityClassName,omitempty"`

	// Gang configures gang / pod-group admission metadata.
	// +optional
	Gang *GangSchedulingSpec `json:"gang,omitempty"`
}

// RDMASpec configures InfiniBand / RDMA device allocation and NCCL networking defaults.
type RDMASpec struct {
	// Enabled activates RDMA resource requests, security capabilities, and optional NCCL env vars.
	// +optional
	Enabled bool `json:"enabled,omitempty"`

	// ResourceName specifies the RDMA extended resource key.
	// +kubebuilder:default="rdma/rdma_shared_device_a"
	// +optional
	ResourceName string `json:"resourceName,omitempty"`

	// Count specifies how many RDMA resources to request and limit per Pod.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	// +optional
	Count int32 `json:"count,omitempty"`

	// IPCLock adds the IPC_LOCK Linux capability to containers[0]. Defaults to true.
	// +kubebuilder:default=true
	// +optional
	IPCLock *bool `json:"ipcLock,omitempty"`

	// HostIPC enables spec.hostIPC on workspace Pods for shared memory RDMA transports.
	// +optional
	HostIPC bool `json:"hostIPC,omitempty"`

	// NetworkAttachment sets the Multus k8s.v1.cni.cncf.io/networks annotation value.
	// +optional
	NetworkAttachment string `json:"networkAttachment,omitempty"`

	// NCCLSocketIfname sets NCCL_SOCKET_IFNAME when InjectNCCLEnv is true.
	// +optional
	NCCLSocketIfname string `json:"ncclSocketIfname,omitempty"`

	// InjectNCCLEnv injects non-overwriting NCCL/UCX InfiniBand environment variables.
	// +optional
	InjectNCCLEnv bool `json:"injectNCCLEnv,omitempty"`
}

// WorkspaceNetworkSpec configures high-speed interconnect settings for workspace Pods.
type WorkspaceNetworkSpec struct {
	// RDMA configures InfiniBand / RoCE RDMA device access.
	// +optional
	RDMA *RDMASpec `json:"rdma,omitempty"`
}

// VolumeClaimMetadata defines metadata for an operator-managed PVC template.
type VolumeClaimMetadata struct {
	// Name of the volume claim template; the created PVC is named <workspace>-<name>.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// +optional
	Labels map[string]string `json:"labels,omitempty"`

	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`
}

// VolumeClaimTemplate defines a PVC created and retained by the workspace lifecycle.
type VolumeClaimTemplate struct {
	Metadata VolumeClaimMetadata              `json:"metadata"`
	Spec     corev1.PersistentVolumeClaimSpec `json:"spec"`
}

// GPUWorkspaceSpec defines the desired state of GPUWorkspace.
type GPUWorkspaceSpec struct {
	// Template defines the Pod used to run the workspace (LWS / AIBrix pattern).
	// Rootfs snapshotting and restoration always target template.spec.containers[0].
	// +kubebuilder:validation:Required
	Template corev1.PodTemplateSpec `json:"template"`

	// VolumeClaimTemplates optionally defines PVCs created and retained by the
	// workspace lifecycle (following StatefulSet / LWS conventions).
	// +optional
	VolumeClaimTemplates []VolumeClaimTemplate `json:"volumeClaimTemplates,omitempty"`

	// State expresses the desired lifecycle state ("Running" or "Stopped").
	// Setting State to "Stopped" gracefully stops the container, commits its rootfs
	// delta as an immutable OCI image, and deletes the Pod to release GPUs.
	// On snapshot failure, the source Pod is retained rather than entering Stopped.
	// +kubebuilder:default=Running
	// +optional
	State WorkspaceState `json:"state,omitempty"`

	// RegistryRef references a cluster-scoped SnapshotRegistry by name.
	// Defaults to "default" when omitted.
	// +optional
	RegistryRef *corev1.LocalObjectReference `json:"registryRef,omitempty"`

	// RebaseInterval optionally triggers a cumulative diff against the original base
	// snapshot every N revisions (when the base snapshot exists locally), keeping the
	// OCI layer chain bounded at base + 1. Set to 0 to disable periodic rebasing.
	// +kubebuilder:validation:Minimum=0
	// +optional
	RebaseInterval int32 `json:"rebaseInterval,omitempty"`

	// Replicas specifies the number of gang-scheduled workspace Pods.
	// Defaults to 1 (single Pod named <workspace>-ws for full backward compatibility).
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=64
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`

	// Checkpoint optionally configures pluggable CUDA-checkpoint/CRIU process checkpointing.
	// +optional
	Checkpoint *CheckpointSpec `json:"checkpoint,omitempty"`

	// Scheduling optionally configures Kueue, KAI Scheduler, or Volcano queue & gang scheduling.
	// +optional
	Scheduling *WorkspaceSchedulingSpec `json:"scheduling,omitempty"`

	// Network optionally configures InfiniBand / RDMA resources and NCCL environment defaults.
	// +optional
	Network *WorkspaceNetworkSpec `json:"network,omitempty"`
}

// GPUWorkspaceStatus defines the observed state of GPUWorkspace.
type GPUWorkspaceStatus struct {
	// Phase is the current high-level lifecycle phase.
	Phase Phase `json:"phase,omitempty"`

	// Conditions represent the latest available observations of the workspace state.
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// ObservedGeneration is the most recent Spec generation processed by the controller.
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// BaseImage is the initial base image recorded from spec.template.spec.containers[0].image.
	BaseImage string `json:"baseImage,omitempty"`

	// BaseImageDigest is the resolved immutable reference for the initial base image.
	BaseImageDigest string `json:"baseImageDigest,omitempty"`

	// BaseChainID stores the containerd snapshot ChainID of the initial base image,
	// enabling periodic rebases back to base + 1 when present on the hosting node.
	BaseChainID string `json:"baseChainID,omitempty"`

	// CurrentImage is the active immutable OCI image reference (base image or latest snapshot).
	CurrentImage string `json:"currentImage,omitempty"`

	// SnapshotSeq is a monotonic counter used to generate unique OCI tags (rev-1-<uid>, ...).
	SnapshotSeq int64 `json:"snapshotSeq,omitempty"`

	// AppliedTemplateHash is the hash of spec.template currently running or last applied.
	AppliedTemplateHash string `json:"appliedTemplateHash,omitempty"`

	// PodName is the name of the currently active workspace Pod (rank 0 for multi-replica).
	PodName string `json:"podName,omitempty"`

	// NodeName is the node hosting the current (or last) workspace Pod, used for soft affinity.
	NodeName string `json:"nodeName,omitempty"`

	// ActiveSnapshot names the in-flight WorkspaceSnapshot CR for the current stop or crash recovery.
	ActiveSnapshot string `json:"activeSnapshot,omitempty"`

	// QuotaState tracks scheduler/queue quota consumption ("Active" or "Released").
	QuotaState string `json:"quotaState,omitempty"`

	// ReadyReplicas reports the number of Ready workspace Pods.
	ReadyReplicas int32 `json:"readyReplicas,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=gws
// +kubebuilder:printcolumn:name="State",type=string,JSONPath=`.spec.state`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Seq",type=integer,JSONPath=`.status.snapshotSeq`
// +kubebuilder:printcolumn:name="Node",type=string,JSONPath=`.status.nodeName`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// GPUWorkspace is the Schema for the gpuworkspaces API.
type GPUWorkspace struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   GPUWorkspaceSpec   `json:"spec,omitempty"`
	Status GPUWorkspaceStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// GPUWorkspaceList contains a list of GPUWorkspace.
type GPUWorkspaceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []GPUWorkspace `json:"items"`
}

func init() {
	SchemeBuilder.Register(&GPUWorkspace{}, &GPUWorkspaceList{})
}
