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

package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	cremav1alpha1 "github.com/kubebottle/crema/api/v1alpha1"
	"github.com/kubebottle/crema/internal/agent"
)

const (
	workspaceFinalizer     = "crema.kubebottle.io/finalizer"
	defaultRegistryName    = "default"
	condTypeReady          = "Ready"
	condTypeSnapshotReady  = "SnapshotReady"
	condTypeTemplateValid  = "TemplateValid"
	condTypeDegraded       = "Degraded"
	requeueAfterDeleteWait = 1 * time.Second
)

// GPUWorkspaceReconciler reconciles a GPUWorkspace object by orchestrating Pods
// and node-local WorkspaceSnapshot CRs (async stop-then-commit).
type GPUWorkspaceReconciler struct {
	client.Client
	APIReader client.Reader
	Scheme    *runtime.Scheme
	Recorder  record.EventRecorder
}

// +kubebuilder:rbac:groups=crema.kubebottle.io,resources=gpuworkspaces,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=crema.kubebottle.io,resources=gpuworkspaces/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=crema.kubebottle.io,resources=gpuworkspaces/finalizers,verbs=update
// +kubebuilder:rbac:groups=crema.kubebottle.io,resources=workspacesnapshots,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=crema.kubebottle.io,resources=workspacesnapshots/status,verbs=get
// +kubebuilder:rbac:groups=crema.kubebottle.io,resources=snapshotregistries,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// Reconcile drives GPUWorkspace transitions via watch-driven WorkspaceSnapshot CRs.
func (r *GPUWorkspaceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var ws cremav1alpha1.GPUWorkspace
	if err := r.Get(ctx, req.NamespacedName, &ws); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if !ws.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, &ws)
	}
	if !controllerutil.ContainsFinalizer(&ws, workspaceFinalizer) {
		controllerutil.AddFinalizer(&ws, workspaceFinalizer)
		if err := r.Update(ctx, &ws); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	// Always drive an in-flight WorkspaceSnapshot to completion before validating
	// subsequent spec edits so user mutations cannot wedge active operations.
	if ws.Status.ActiveSnapshot != "" {
		return r.reconcileActiveSnapshot(ctx, &ws)
	}

	if done, err := r.validateAndEnsureStorage(ctx, &ws); done {
		return ctrl.Result{}, err
	}

	templateHash, err := ComputeTemplateHash(ws.Spec.Template)
	if err != nil {
		return ctrl.Result{}, err
	}

	pods, err := r.getWorkspacePods(ctx, &ws)
	if err != nil {
		return ctrl.Result{}, err
	}
	pod := selectPrimaryPod(&ws, pods)

	if desiredState(&ws) == cremav1alpha1.StateStopped {
		return r.reconcileStopped(ctx, &ws, pod, pods, templateHash)
	}
	return r.reconcileRunning(ctx, &ws, pod, pods, templateHash)
}

func desiredState(ws *cremav1alpha1.GPUWorkspace) cremav1alpha1.WorkspaceState {
	if ws.Spec.State == cremav1alpha1.StateStopped {
		return cremav1alpha1.StateStopped
	}
	return cremav1alpha1.StateRunning
}

func (r *GPUWorkspaceReconciler) validateAndEnsureStorage(
	ctx context.Context, ws *cremav1alpha1.GPUWorkspace,
) (bool, error) {
	log := logf.FromContext(ctx)
	if len(ws.Spec.Template.Spec.Containers) == 0 {
		setCondition(ws, condTypeTemplateValid, metav1.ConditionFalse, "MissingContainer",
			"spec.template.spec.containers must contain at least one container")
		setCondition(ws, condTypeReady, metav1.ConditionFalse, "InvalidTemplate",
			"spec.template.spec.containers is empty")
		_ = r.Status().Update(ctx, ws)
		return true, nil
	}

	desiredBase := ws.Spec.Template.Spec.Containers[0].Image
	if ws.Status.BaseImage == "" {
		ws.Status.BaseImage = desiredBase
		ws.Status.CurrentImage = desiredBase
	}
	if desiredBase != ws.Status.BaseImage {
		msg := fmt.Sprintf("changing containers[0].image from %q to %q after initialization is not supported",
			ws.Status.BaseImage, desiredBase)
		setCondition(ws, condTypeTemplateValid, metav1.ConditionFalse, "BaseImageImmutable", msg)
		setCondition(ws, condTypeReady, metav1.ConditionFalse, "InvalidTemplate",
			"base image cannot be modified after initialization")
		return true, r.Status().Update(ctx, ws)
	}
	setCondition(ws, condTypeTemplateValid, metav1.ConditionTrue, "Valid", "workspace template is valid")

	if err := r.ensurePVCs(ctx, ws); err != nil {
		log.Error(err, "failed to ensure PVCs")
		setCondition(ws, condTypeDegraded, metav1.ConditionTrue, "PVCError", err.Error())
		_ = r.Status().Update(ctx, ws)
		return true, err
	}
	return false, nil
}

func (r *GPUWorkspaceReconciler) reconcileDelete(
	ctx context.Context, ws *cremav1alpha1.GPUWorkspace,
) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(ws, workspaceFinalizer) {
		return ctrl.Result{}, nil
	}
	pods, err := r.getWorkspacePods(ctx, ws)
	if err != nil {
		return ctrl.Result{}, err
	}
	if len(pods) > 0 {
		if err := r.deletePodsWithUID(ctx, pods); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: requeueAfterDeleteWait}, nil
	}
	workspaceSnapshotSeq.DeleteLabelValues(ws.Namespace, ws.Name)
	controllerutil.RemoveFinalizer(ws, workspaceFinalizer)
	return ctrl.Result{}, r.Update(ctx, ws)
}

func (r *GPUWorkspaceReconciler) reconcileStopped(
	ctx context.Context, ws *cremav1alpha1.GPUWorkspace, pod *corev1.Pod, pods []*corev1.Pod, templateHash string,
) (ctrl.Result, error) {
	if len(pods) == 0 {
		setPhase(ws, cremav1alpha1.PhaseStopped)
		ws.Status.PodName = ""
		ws.Status.ReadyReplicas = 0
		ws.Status.AppliedTemplateHash = templateHash
		ws.Status.ObservedGeneration = ws.Generation
		r.markQuotaReleased(ws, "workspace is stopped and GPU resources are released")
		setCondition(ws, condTypeReady, metav1.ConditionFalse, "Stopped",
			"workspace is stopped and GPU resources are released")
		return ctrl.Result{}, r.Status().Update(ctx, ws)
	}

	if pod != nil {
		mainName := ws.Spec.Template.Spec.Containers[0].Name
		if status, ok := mainContainerStatus(pod, mainName); ok && status.ContainerID != "" && pod.Spec.NodeName != "" {
			return r.startSnapshot(ctx, ws, pod, mainName, status.ContainerID, cremav1alpha1.SnapshotReasonStop)
		}
	}

	if err := r.deletePodsWithUID(ctx, pods); err != nil {
		return ctrl.Result{}, err
	}
	r.markQuotaReleased(ws, "deleted workspace Pods while stopping")
	setPhase(ws, cremav1alpha1.PhaseSnapshotting)
	return ctrl.Result{RequeueAfter: requeueAfterDeleteWait}, r.Status().Update(ctx, ws)
}

func (r *GPUWorkspaceReconciler) reconcileRunning(
	ctx context.Context, ws *cremav1alpha1.GPUWorkspace, pod *corev1.Pod, pods []*corev1.Pod, templateHash string,
) (ctrl.Result, error) {
	replicas := effectiveReplicas(ws)
	if replicas > 1 {
		if err := r.ensureHeadlessService(ctx, ws); err != nil {
			setCondition(ws, condTypeDegraded, metav1.ConditionTrue, "ServiceError", err.Error())
			_ = r.Status().Update(ctx, ws)
			return ctrl.Result{}, err
		}
	}

	if len(pods) == 0 {
		return r.createPodsAndUpdateStatus(ctx, ws, templateHash, nil)
	}

	created, err := r.ensureMissingReplicaPods(ctx, ws, templateHash, pods)
	if err != nil {
		setCondition(ws, condTypeDegraded, metav1.ConditionTrue, "PodCreateFailed", err.Error())
		_ = r.Status().Update(ctx, ws)
		return ctrl.Result{}, err
	}

	ws.Status.QuotaState = cremav1alpha1.QuotaStateActive
	ws.Status.ReadyReplicas = countReadyPods(pods)
	if pod != nil {
		ws.Status.PodName = pod.Name
		if pod.Spec.NodeName != "" {
			ws.Status.NodeName = pod.Spec.NodeName
		}
	}

	mainName := ws.Spec.Template.Spec.Containers[0].Name
	status, hasStatus := mainContainerStatus(pod, mainName)
	if ws.Status.BaseImageDigest == "" && hasStatus && strings.Contains(status.ImageID, "@sha256:") {
		ws.Status.BaseImageDigest = status.ImageID
	}

	// Automatic crash/OOM salvage: RestartPolicyNever preserves the exited container's
	// writable layer so we snapshot and recreate instead of silently losing state.
	if pod != nil && hasStatus && status.State.Terminated != nil && status.ContainerID != "" && pod.Spec.NodeName != "" {
		r.recordEvent(ws, corev1.EventTypeWarning, "CrashDetected",
			fmt.Sprintf("container %q exited (code=%d reason=%s); salvaging rootfs",
				mainName, status.State.Terminated.ExitCode, status.State.Terminated.Reason))
		return r.startSnapshot(ctx, ws, pod, mainName, status.ContainerID, cremav1alpha1.SnapshotReasonCrashRecovery)
	}

	if ws.Status.AppliedTemplateHash != "" && ws.Status.AppliedTemplateHash != templateHash {
		if hasStatus && status.ContainerID != "" {
			setCondition(ws, condTypeTemplateValid, metav1.ConditionFalse, "MustStopBeforeUpdate",
				"cannot modify spec.template while workspace is active; set spec.state=Stopped first")
			return ctrl.Result{}, r.Status().Update(ctx, ws)
		}
		if err := r.deletePodsWithUID(ctx, pods); err != nil {
			return ctrl.Result{}, err
		}
		setPhase(ws, cremav1alpha1.PhaseStarting)
		return ctrl.Result{RequeueAfter: requeueAfterDeleteWait}, r.Status().Update(ctx, ws)
	}

	if !created && ws.Status.ReadyReplicas >= replicas {
		setPhase(ws, cremav1alpha1.PhaseRunning)
		ws.Status.AppliedTemplateHash = templateHash
		ws.Status.ObservedGeneration = ws.Generation
		setCondition(ws, condTypeReady, metav1.ConditionTrue, "PodReady", "workspace Pod is Ready")
		setCondition(ws, condTypeDegraded, metav1.ConditionFalse, "Healthy", "workspace is healthy")
	} else {
		if ws.Status.Phase == "" {
			setPhase(ws, cremav1alpha1.PhasePending)
		}
		if replicas > 1 {
			setCondition(ws, condTypeReady, metav1.ConditionFalse, "PodNotReady",
				fmt.Sprintf("%d/%d replica Pods are Ready", ws.Status.ReadyReplicas, replicas))
		} else if pod != nil {
			setCondition(ws, condTypeReady, metav1.ConditionFalse, "PodNotReady",
				fmt.Sprintf("Pod phase is %s", pod.Status.Phase))
		}
	}
	return ctrl.Result{}, r.Status().Update(ctx, ws)
}

func (r *GPUWorkspaceReconciler) createPodsAndUpdateStatus(
	ctx context.Context, ws *cremav1alpha1.GPUWorkspace, templateHash string, existing []*corev1.Pod,
) (ctrl.Result, error) {
	if ws.Status.Phase == cremav1alpha1.PhaseStopped || ws.Status.Phase == cremav1alpha1.PhaseStarting {
		setPhase(ws, cremav1alpha1.PhaseStarting)
	} else {
		setPhase(ws, cremav1alpha1.PhasePending)
	}
	if _, err := r.ensureMissingReplicaPods(ctx, ws, templateHash, existing); err != nil {
		setCondition(ws, condTypeDegraded, metav1.ConditionTrue, "PodCreateFailed", err.Error())
		_ = r.Status().Update(ctx, ws)
		return ctrl.Result{}, err
	}
	replicas := effectiveReplicas(ws)
	ws.Status.PodName = WorkspacePodNameForRank(ws.Name, replicas, 0)
	ws.Status.QuotaState = cremav1alpha1.QuotaStateActive
	ws.Status.ReadyReplicas = 0
	ws.Status.AppliedTemplateHash = templateHash
	ws.Status.ObservedGeneration = ws.Generation
	setCondition(ws, condTypeReady, metav1.ConditionFalse, "PodCreating", "waiting for workspace Pod to become Ready")
	setCondition(ws, condTypeDegraded, metav1.ConditionFalse, "Healthy", "no errors")
	return ctrl.Result{}, r.Status().Update(ctx, ws)
}

func (r *GPUWorkspaceReconciler) ensureMissingReplicaPods(
	ctx context.Context, ws *cremav1alpha1.GPUWorkspace, templateHash string, existing []*corev1.Pod,
) (bool, error) {
	existingByName := make(map[string]bool, len(existing))
	for _, p := range existing {
		existingByName[p.Name] = true
	}
	replicas := effectiveReplicas(ws)
	pullSecret := r.resolvePullSecretName(ctx, ws)
	created := false
	for rank := int32(0); rank < replicas; rank++ {
		name := WorkspacePodNameForRank(ws.Name, replicas, rank)
		if existingByName[name] {
			continue
		}
		pod := BuildWorkspacePodForRank(ws, ws.Status.CurrentImage, templateHash, pullSecret, rank)
		if err := controllerutil.SetControllerReference(ws, pod, r.Scheme); err != nil {
			return created, err
		}
		if err := r.Create(ctx, pod); err != nil && !apierrors.IsAlreadyExists(err) {
			return created, err
		}
		created = true
		r.recordEvent(ws, corev1.EventTypeNormal, "PodCreated",
			fmt.Sprintf("created workspace Pod %s with image %s", pod.Name, ws.Status.CurrentImage))
	}
	return created, nil
}

func (r *GPUWorkspaceReconciler) startSnapshot(
	ctx context.Context,
	ws *cremav1alpha1.GPUWorkspace,
	pod *corev1.Pod,
	containerName, containerID, reason string,
) (ctrl.Result, error) {
	nextSeq := ws.Status.SnapshotSeq + 1
	snapName := WorkspaceSnapshotName(ws.Name, nextSeq)

	sourceImage := ws.Status.CurrentImage
	for _, c := range pod.Spec.Containers {
		if c.Name == containerName && c.Image != "" {
			sourceImage = c.Image
			break
		}
	}

	var existing cremav1alpha1.WorkspaceSnapshot
	err := r.Get(ctx, types.NamespacedName{Namespace: ws.Namespace, Name: snapName}, &existing)
	if apierrors.IsNotFound(err) {
		shouldRebase := ws.Spec.RebaseInterval > 0 &&
			ws.Status.BaseChainID != "" &&
			nextSeq%int64(ws.Spec.RebaseInterval) == 0
		checkpointMode := ""
		if ws.Spec.Checkpoint != nil {
			checkpointMode = string(ws.Spec.Checkpoint.Mode)
		}
		snap := &cremav1alpha1.WorkspaceSnapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      snapName,
				Namespace: ws.Namespace,
				Labels: map[string]string{
					labelWorkspaceName:          ws.Name,
					cremav1alpha1.LabelNodeName: pod.Spec.NodeName,
				},
			},
			Spec: cremav1alpha1.WorkspaceSnapshotSpec{
				WorkspaceName:      ws.Name,
				WorkspaceUID:       ws.UID,
				PodName:            pod.Name,
				PodUID:             pod.UID,
				ContainerName:      containerName,
				ContainerID:        containerID,
				NodeName:           pod.Spec.NodeName,
				ParentImageRef:     sourceImage,
				BaseImageRef:       ws.Status.BaseImage,
				BaseChainID:        ws.Status.BaseChainID,
				Rebase:             shouldRebase,
				TargetSeq:          nextSeq,
				RegistryRef:        ws.Spec.RegistryRef,
				Compression:        agent.CompressionZstd,
				Reason:             reason,
				GracePeriodSeconds: pod.Spec.TerminationGracePeriodSeconds,
				CheckpointMode:     checkpointMode,
			},
		}
		if err := controllerutil.SetControllerReference(ws, snap, r.Scheme); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.Create(ctx, snap); err != nil && !apierrors.IsAlreadyExists(err) {
			return ctrl.Result{}, err
		}
	} else if err != nil {
		return ctrl.Result{}, err
	}

	setPhase(ws, cremav1alpha1.PhaseSnapshotting)
	ws.Status.ActiveSnapshot = snapName
	setCondition(ws, condTypeReady, metav1.ConditionFalse, "Snapshotting",
		fmt.Sprintf("waiting for WorkspaceSnapshot %s (%s)", snapName, reason))
	return ctrl.Result{}, r.Status().Update(ctx, ws)
}

func (r *GPUWorkspaceReconciler) reconcileActiveSnapshot(
	ctx context.Context, ws *cremav1alpha1.GPUWorkspace,
) (ctrl.Result, error) {
	snapKey := types.NamespacedName{Namespace: ws.Namespace, Name: ws.Status.ActiveSnapshot}
	var snap cremav1alpha1.WorkspaceSnapshot
	if err := r.Get(ctx, snapKey, &snap); err != nil {
		if apierrors.IsNotFound(err) {
			ws.Status.ActiveSnapshot = ""
			return ctrl.Result{}, r.Status().Update(ctx, ws)
		}
		return ctrl.Result{}, err
	}

	pods, err := r.getWorkspacePods(ctx, ws)
	if err != nil {
		return ctrl.Result{}, err
	}
	pod := selectPrimaryPod(ws, pods)

	switch snap.Status.Phase {
	case cremav1alpha1.SnapshotPhaseCaptured:
		// Two-phase commit: once the delta is durably staged on disk, delete all replica Pods
		// immediately to release GPUs and gang queue quota while Phase 2 finishes publishing.
		baseChainChanged := false
		if ws.Status.BaseChainID == "" && snap.Status.BaseChainID != "" {
			ws.Status.BaseChainID = snap.Status.BaseChainID
			baseChainChanged = true
		}
		deletedAny := false
		for _, p := range pods {
			if p.DeletionTimestamp.IsZero() {
				if err := r.deletePodWithUID(ctx, p); err != nil {
					return ctrl.Result{}, err
				}
				deletedAny = true
			}
		}
		if deletedAny {
			r.recordEvent(ws, corev1.EventTypeNormal, "PodReleasedAfterCapture",
				fmt.Sprintf("released %d workspace Pod(s) after local delta capture; publishing %s", len(pods), snap.Name))
		}
		quotaChanged := false
		if desiredState(ws) == cremav1alpha1.StateStopped && (deletedAny || len(pods) == 0) {
			quotaChanged = ws.Status.QuotaState != cremav1alpha1.QuotaStateReleased
			r.markQuotaReleased(ws, fmt.Sprintf("released gang/workspace quota after capture %s", snap.Name))
		}
		if deletedAny || baseChainChanged || quotaChanged {
			return ctrl.Result{}, r.Status().Update(ctx, ws)
		}
		return ctrl.Result{}, nil
	case cremav1alpha1.SnapshotPhaseSucceeded:
		return r.finalizeSucceededSnapshot(ctx, ws, &snap, pods)
	case cremav1alpha1.SnapshotPhaseFailed:
		return r.handleFailedSnapshot(ctx, ws, &snap, pod)
	default:
		// Allow cancelling a pending user-initiated stop before the agent starts signaling the container.
		if snap.Status.Phase == "" || snap.Status.Phase == cremav1alpha1.SnapshotPhasePending {
			if desiredState(ws) == cremav1alpha1.StateRunning &&
				snap.Spec.Reason == cremav1alpha1.SnapshotReasonStop &&
				isContainerStillRunning(pod, snap.Spec.ContainerName) {
				if err := r.Delete(ctx, &snap); err != nil && !apierrors.IsNotFound(err) {
					return ctrl.Result{}, err
				}
				ws.Status.ActiveSnapshot = ""
				setPhase(ws, cremav1alpha1.PhaseRunning)
				recordSnapshotResult(snap.Spec.Reason, snapshotResultCancelled)
				setCondition(ws, condTypeReady, metav1.ConditionTrue, "StopCancelled", "stop cancelled before commit began")
				return ctrl.Result{}, r.Status().Update(ctx, ws)
			}
		}
		if pod == nil || pod.UID != snap.Spec.PodUID {
			r.recordEvent(ws, corev1.EventTypeWarning, "SourcePodLost",
				fmt.Sprintf("source Pod disappeared before snapshot %s succeeded", snap.Name))
			_ = r.Delete(ctx, &snap)
			ws.Status.ActiveSnapshot = ""
			ws.Status.PodName = ""
			recordSnapshotResult(snap.Spec.Reason, snapshotResultPodLost)
			setCondition(ws, condTypeSnapshotReady, metav1.ConditionFalse, "SourcePodLost",
				"source Pod disappeared before snapshot completed")
			if desiredState(ws) == cremav1alpha1.StateStopped {
				setPhase(ws, cremav1alpha1.PhaseStopped)
			} else {
				setPhase(ws, cremav1alpha1.PhaseStarting)
			}
			return ctrl.Result{}, r.Status().Update(ctx, ws)
		}
		return ctrl.Result{}, nil
	}
}

func (r *GPUWorkspaceReconciler) finalizeSucceededSnapshot(
	ctx context.Context,
	ws *cremav1alpha1.GPUWorkspace,
	snap *cremav1alpha1.WorkspaceSnapshot,
	pods []*corev1.Pod,
) (ctrl.Result, error) {
	if snap.Spec.TargetSeq > ws.Status.SnapshotSeq {
		ws.Status.SnapshotSeq = snap.Spec.TargetSeq
		ws.Status.CurrentImage = snap.Status.ImageRef
		if ws.Status.BaseChainID == "" && snap.Status.BaseChainID != "" {
			ws.Status.BaseChainID = snap.Status.BaseChainID
		}
		workspaceSnapshotSeq.WithLabelValues(ws.Namespace, ws.Name).Set(float64(snap.Spec.TargetSeq))
		recordSnapshotResult(snap.Spec.Reason, snapshotResultSucceeded)
		if snap.Status.Rebased {
			workspaceRebasesTotal.Inc()
		}
		setCondition(ws, condTypeSnapshotReady, metav1.ConditionTrue, "Committed",
			fmt.Sprintf("committed %s (%s)", snap.Status.ImageDigest, snap.Status.DiffSummary))
		setCondition(ws, condTypeDegraded, metav1.ConditionFalse, "Healthy", "snapshot committed")
		r.recordEvent(ws, corev1.EventTypeNormal, "SnapshotSucceeded",
			fmt.Sprintf("snapshot %s published %s", snap.Name, snap.Status.ImageDigest))
	}

	if len(pods) > 0 {
		if err := r.deletePodsWithUID(ctx, pods); err != nil {
			return ctrl.Result{}, err
		}
		if desiredState(ws) == cremav1alpha1.StateStopped {
			r.markQuotaReleased(ws, fmt.Sprintf("released quota after snapshot %s", snap.Name))
		}
		if err := r.Status().Update(ctx, ws); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: requeueAfterDeleteWait}, nil
	}

	templateHash, _ := ComputeTemplateHash(ws.Spec.Template)
	ws.Status.ActiveSnapshot = ""
	ws.Status.PodName = ""
	ws.Status.ReadyReplicas = 0
	ws.Status.AppliedTemplateHash = templateHash
	ws.Status.ObservedGeneration = ws.Generation
	if desiredState(ws) == cremav1alpha1.StateStopped {
		setPhase(ws, cremav1alpha1.PhaseStopped)
		r.markQuotaReleased(ws, "workspace stopped after snapshot")
		setCondition(ws, condTypeReady, metav1.ConditionFalse, "Stopped", "workspace stopped after snapshot")
	} else {
		setPhase(ws, cremav1alpha1.PhaseStarting)
		setCondition(ws, condTypeReady, metav1.ConditionFalse, "Starting", "recreating workspace Pod from snapshot")
	}
	return ctrl.Result{}, r.Status().Update(ctx, ws)
}

func (r *GPUWorkspaceReconciler) handleFailedSnapshot(
	ctx context.Context,
	ws *cremav1alpha1.GPUWorkspace,
	snap *cremav1alpha1.WorkspaceSnapshot,
	pod *corev1.Pod,
) (ctrl.Result, error) {
	if snap.Status.Attempts < agent.MaxSnapshotAttempts {
		return ctrl.Result{}, nil
	}
	alreadyFailed := ws.Status.Phase == cremav1alpha1.PhaseFailed
	setPhase(ws, cremav1alpha1.PhaseFailed)
	if !alreadyFailed {
		recordSnapshotResult(snap.Spec.Reason, snapshotResultFailed)
	}
	setCondition(ws, condTypeSnapshotReady, metav1.ConditionFalse, "CommitFailed", snap.Status.Message)
	setCondition(ws, condTypeDegraded, metav1.ConditionTrue, "SnapshotFailed", snap.Status.Message)
	r.recordEvent(ws, corev1.EventTypeWarning, "SnapshotFailed", snap.Status.Message)

	if desiredState(ws) == cremav1alpha1.StateRunning &&
		snap.Spec.Reason == cremav1alpha1.SnapshotReasonStop &&
		isContainerStillRunning(pod, snap.Spec.ContainerName) {
		ws.Status.ActiveSnapshot = ""
		setPhase(ws, cremav1alpha1.PhaseRunning)
		setCondition(ws, condTypeReady, metav1.ConditionTrue, "StopAborted", "aborted failed stop after state returned to Running")
	}
	return ctrl.Result{}, r.Status().Update(ctx, ws)
}

func (r *GPUWorkspaceReconciler) resolvePullSecretName(ctx context.Context, ws *cremav1alpha1.GPUWorkspace) string {
	regName := defaultRegistryName
	if ws.Spec.RegistryRef != nil && ws.Spec.RegistryRef.Name != "" {
		regName = ws.Spec.RegistryRef.Name
	}
	var sreg cremav1alpha1.SnapshotRegistry
	if err := r.Get(ctx, types.NamespacedName{Name: regName}, &sreg); err != nil {
		return ""
	}
	if sreg.Spec.SecretRef == nil || sreg.Spec.SecretRef.Name == "" {
		return ""
	}
	if sreg.Spec.SecretRef.Namespace == "" || sreg.Spec.SecretRef.Namespace == ws.Namespace {
		return sreg.Spec.SecretRef.Name
	}
	return ""
}

func (r *GPUWorkspaceReconciler) ensurePVCs(ctx context.Context, ws *cremav1alpha1.GPUWorkspace) error {
	for _, vct := range ws.Spec.VolumeClaimTemplates {
		pvcName := WorkspacePVCName(ws.Name, vct.Metadata.Name)
		var existing corev1.PersistentVolumeClaim
		err := r.Get(ctx, types.NamespacedName{Namespace: ws.Namespace, Name: pvcName}, &existing)
		if err == nil {
			continue
		}
		if !apierrors.IsNotFound(err) {
			return err
		}
		labels := make(map[string]string, len(vct.Metadata.Labels)+1)
		for k, v := range vct.Metadata.Labels {
			labels[k] = v
		}
		labels[labelWorkspaceName] = ws.Name
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:        pvcName,
				Namespace:   ws.Namespace,
				Labels:      labels,
				Annotations: vct.Metadata.Annotations,
			},
			Spec: *vct.Spec.DeepCopy(),
		}
		if err := r.Create(ctx, pvc); err != nil && !apierrors.IsAlreadyExists(err) {
			return err
		}
	}
	return nil
}

func (r *GPUWorkspaceReconciler) ensureHeadlessService(ctx context.Context, ws *cremav1alpha1.GPUWorkspace) error {
	svcName := WorkspaceHeadlessServiceName(ws.Name)
	var existing corev1.Service
	err := r.Get(ctx, types.NamespacedName{Namespace: ws.Namespace, Name: svcName}, &existing)
	if err == nil {
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return err
	}
	svc := buildHeadlessService(ws)
	if err := controllerutil.SetControllerReference(ws, svc, r.Scheme); err != nil {
		return err
	}
	if err := r.Create(ctx, svc); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	return nil
}

func (r *GPUWorkspaceReconciler) getWorkspacePods(
	ctx context.Context, ws *cremav1alpha1.GPUWorkspace,
) ([]*corev1.Pod, error) {
	var list corev1.PodList
	if err := r.List(ctx, &list,
		client.InNamespace(ws.Namespace),
		client.MatchingLabels{labelWorkspaceName: ws.Name},
	); err != nil {
		return nil, err
	}
	pods := make([]*corev1.Pod, 0, len(list.Items))
	for i := range list.Items {
		p := &list.Items[i]
		if metav1.IsControlledBy(p, ws) {
			pods = append(pods, p)
		}
	}
	return pods, nil
}

func selectPrimaryPod(ws *cremav1alpha1.GPUWorkspace, pods []*corev1.Pod) *corev1.Pod {
	if len(pods) == 0 {
		return nil
	}
	target := WorkspacePodNameForRank(ws.Name, effectiveReplicas(ws), 0)
	for _, p := range pods {
		if p.Name == target {
			return p
		}
	}
	return pods[0]
}

func countReadyPods(pods []*corev1.Pod) int32 {
	var ready int32
	for _, p := range pods {
		if isPodReady(p) {
			ready++
		}
	}
	return ready
}

func (r *GPUWorkspaceReconciler) deletePodsWithUID(ctx context.Context, pods []*corev1.Pod) error {
	for _, p := range pods {
		if err := r.deletePodWithUID(ctx, p); err != nil {
			return err
		}
	}
	return nil
}

func (r *GPUWorkspaceReconciler) deletePodWithUID(ctx context.Context, pod *corev1.Pod) error {
	if !pod.DeletionTimestamp.IsZero() {
		return nil
	}
	err := r.Delete(ctx, pod, &client.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &pod.UID},
	})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func (r *GPUWorkspaceReconciler) markQuotaReleased(ws *cremav1alpha1.GPUWorkspace, msg string) {
	if ws.Status.QuotaState != cremav1alpha1.QuotaStateReleased {
		ws.Status.QuotaState = cremav1alpha1.QuotaStateReleased
		r.recordEvent(ws, corev1.EventTypeNormal, "QuotaReleased", msg)
	}
}

func (r *GPUWorkspaceReconciler) recordEvent(ws *cremav1alpha1.GPUWorkspace, eventType, reason, message string) {
	if r.Recorder != nil {
		r.Recorder.Event(ws, eventType, reason, message)
	}
}

func mainContainerStatus(pod *corev1.Pod, containerName string) (corev1.ContainerStatus, bool) {
	if pod == nil {
		return corev1.ContainerStatus{}, false
	}
	for _, st := range pod.Status.ContainerStatuses {
		if st.Name == containerName {
			return st, true
		}
	}
	return corev1.ContainerStatus{}, false
}

func isContainerStillRunning(pod *corev1.Pod, containerName string) bool {
	st, ok := mainContainerStatus(pod, containerName)
	return ok && st.State.Running != nil
}

func isPodReady(pod *corev1.Pod) bool {
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodReady {
			return cond.Status == corev1.ConditionTrue
		}
	}
	return false
}

func setCondition(ws *cremav1alpha1.GPUWorkspace, condType string, status metav1.ConditionStatus, reason, msg string) {
	meta.SetStatusCondition(&ws.Status.Conditions, metav1.Condition{
		Type:               condType,
		Status:             status,
		Reason:             reason,
		Message:            msg,
		ObservedGeneration: ws.Generation,
	})
}

// SetupWithManager sets up the controller with the Manager.
func (r *GPUWorkspaceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&cremav1alpha1.GPUWorkspace{}).
		Owns(&corev1.Pod{}).
		Owns(&corev1.Service{}).
		Owns(&cremav1alpha1.WorkspaceSnapshot{}).
		WithOptions(controller.Options{MaxConcurrentReconciles: 4}).
		Named("gpuworkspace").
		Complete(r)
}
