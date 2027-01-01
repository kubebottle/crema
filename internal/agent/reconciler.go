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

package agent

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	cremav1alpha1 "github.com/kubebottle/crema/api/v1alpha1"
	"github.com/kubebottle/crema/internal/agent/checkpoint"
)

const (
	// MaxSnapshotAttempts caps node-local commit retries before marking terminal failure.
	MaxSnapshotAttempts = 5
	defaultRegistryName = "default"
)

// Committer defines the two-phase containerd commit interface used by WorkspaceSnapshotReconciler.
type Committer interface {
	CaptureContainer(ctx context.Context, p CommitParams) (CaptureOutcome, error)
	PublishStaged(ctx context.Context, p CommitParams, stagingPath string) (CommitOutcome, error)
}

// WorkspaceSnapshotReconciler watches WorkspaceSnapshot CRs assigned to NodeName
// and executes two-phase stop-then-commit snapshots without any inbound network port.
type WorkspaceSnapshotReconciler struct {
	client.Client
	APIReader    client.Reader
	Committer    Committer
	Checkpointer checkpoint.ProcessCheckpointer
	NodeName     string
}

// Reconcile drives a WorkspaceSnapshot through Phase 1 (Capture -> Captured, freeing GPU early)
// and Phase 2 (PublishStaged -> Succeeded) with RetryOnConflict status updates.
func (r *WorkspaceSnapshotReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var snap cremav1alpha1.WorkspaceSnapshot
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	if err := reader.Get(ctx, req.NamespacedName, &snap); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	if !snap.DeletionTimestamp.IsZero() || snap.Spec.NodeName != r.NodeName {
		return ctrl.Result{}, nil
	}
	if snap.Status.Phase == cremav1alpha1.SnapshotPhaseSucceeded {
		return ctrl.Result{}, nil
	}
	if snap.Status.Phase == cremav1alpha1.SnapshotPhaseFailed && snap.Status.Attempts >= MaxSnapshotAttempts {
		return ctrl.Result{}, nil
	}

	// Phase 1: capture & stage locally if no durable delta exists yet.
	stagingPath := snap.Status.StagingPath
	if stagingPath == "" {
		params, err := r.verifyAndBuildParams(ctx, &snap, true)
		if err != nil {
			log.Error(err, "snapshot phase-1 verification failed", "snapshot", req.NamespacedName)
			return r.markFailed(ctx, req.NamespacedName, err)
		}
		checkpointMethod, fallbackNote, err := r.resolveCheckpointMethod(ctx, &snap)
		if err != nil {
			log.Error(err, "checkpoint mode unavailable", "snapshot", req.NamespacedName)
			return r.markFailed(ctx, req.NamespacedName, err)
		}
		startMsg := "stopping container and capturing filtered delta"
		if fallbackNote != "" {
			log.Info("falling back to Filesystem checkpoint", "snapshot", req.NamespacedName, "reason", fallbackNote)
			startMsg = fallbackNote
		}
		if err := r.updateStatus(ctx, req.NamespacedName, func(s *cremav1alpha1.WorkspaceSnapshot) {
			now := metav1.Now()
			s.Status.Phase = cremav1alpha1.SnapshotPhaseCapturing
			s.Status.CheckpointMethod = checkpointMethod
			s.Status.Attempts++
			s.Status.StartedAt = &now
			s.Status.Message = startMsg
		}); err != nil {
			return ctrl.Result{}, err
		}

		captureStart := time.Now()
		capOut, err := r.Committer.CaptureContainer(ctx, params)
		if err != nil {
			agentSnapshotDurationSeconds.WithLabelValues(snapshotPhaseCapture, agentSnapshotResultError).
				Observe(time.Since(captureStart).Seconds())
			log.Error(err, "CaptureContainer failed", "snapshot", req.NamespacedName)
			return r.markFailed(ctx, req.NamespacedName, err)
		}
		agentSnapshotDurationSeconds.WithLabelValues(snapshotPhaseCapture, agentSnapshotResultOK).
			Observe(time.Since(captureStart).Seconds())
		agentSnapshotLayerBytes.Observe(float64(capOut.LayerSizeBytes))
		if capOut.Rebased {
			agentSnapshotRebasedTotal.Inc()
		}

		stagingPath = capOut.StagingPath
		if err := r.updateStatus(ctx, req.NamespacedName, func(s *cremav1alpha1.WorkspaceSnapshot) {
			s.Status.Phase = cremav1alpha1.SnapshotPhaseCaptured
			s.Status.CheckpointMethod = checkpointMethod
			s.Status.StagingPath = capOut.StagingPath
			s.Status.LayerDigest = capOut.LayerDigest
			s.Status.LayerSizeBytes = capOut.LayerSizeBytes
			s.Status.DiffSummary = capOut.DiffSummary
			s.Status.BaseChainID = capOut.ObservedBaseChainID
			s.Status.Rebased = capOut.Rebased
			s.Status.Message = "delta captured locally; publishing OCI image"
		}); err != nil {
			return ctrl.Result{}, err
		}
	}

	// Phase 2: publish staged delta (does not require the source Pod to still exist).
	params, err := r.verifyAndBuildParams(ctx, &snap, false)
	if err != nil {
		log.Error(err, "snapshot phase-2 verification failed", "snapshot", req.NamespacedName)
		return r.markFailed(ctx, req.NamespacedName, err)
	}
	publishStart := time.Now()
	outcome, err := r.Committer.PublishStaged(ctx, params, stagingPath)
	if err != nil {
		agentSnapshotDurationSeconds.WithLabelValues(snapshotPhasePublish, agentSnapshotResultError).
			Observe(time.Since(publishStart).Seconds())
		log.Error(err, "PublishStaged failed", "snapshot", req.NamespacedName)
		return r.markFailed(ctx, req.NamespacedName, err)
	}
	agentSnapshotDurationSeconds.WithLabelValues(snapshotPhasePublish, agentSnapshotResultOK).
		Observe(time.Since(publishStart).Seconds())
	agentLocalParentHitsTotal.WithLabelValues(strconv.FormatBool(outcome.LocalParentHit)).Inc()

	err = r.updateStatus(ctx, req.NamespacedName, func(s *cremav1alpha1.WorkspaceSnapshot) {
		done := metav1.Now()
		s.Status.Phase = cremav1alpha1.SnapshotPhaseSucceeded
		s.Status.StagingPath = ""
		s.Status.ImageRef = outcome.ImageRef
		s.Status.ImageDigest = outcome.ImageDigest
		s.Status.LayerDigest = outcome.LayerDigest
		s.Status.LayerSizeBytes = outcome.LayerSizeBytes
		s.Status.DiffSummary = outcome.DiffSummary
		s.Status.BaseChainID = outcome.ObservedBaseChainID
		s.Status.Rebased = outcome.Rebased
		s.Status.CompletedAt = &done
		s.Status.Message = fmt.Sprintf("committed %s (filtered=%d rebased=%v reused=%v)",
			outcome.ImageDigest, outcome.FilteredCount, outcome.Rebased, outcome.Reused)
	})
	return ctrl.Result{}, err
}

func (r *WorkspaceSnapshotReconciler) resolveCheckpointMethod(
	ctx context.Context, snap *cremav1alpha1.WorkspaceSnapshot,
) (string, string, error) {
	mode := cremav1alpha1.CheckpointMode(snap.Spec.CheckpointMode)
	fallbackToFS := true

	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	var ws cremav1alpha1.GPUWorkspace
	if err := reader.Get(ctx, types.NamespacedName{Namespace: snap.Namespace, Name: snap.Spec.WorkspaceName}, &ws); err == nil {
		if ws.Spec.Checkpoint != nil {
			if mode == "" && ws.Spec.Checkpoint.Mode != "" {
				mode = ws.Spec.Checkpoint.Mode
			}
			if ws.Spec.Checkpoint.FallbackToFilesystem != nil {
				fallbackToFS = *ws.Spec.Checkpoint.FallbackToFilesystem
			}
		}
	}

	if mode == "" || mode == cremav1alpha1.CheckpointModeFilesystem {
		return string(cremav1alpha1.CheckpointModeFilesystem), "", nil
	}

	if mode != cremav1alpha1.CheckpointModeCUDACheckpoint && mode != cremav1alpha1.CheckpointModeAuto {
		return "", "", fmt.Errorf("unsupported checkpoint mode %q", mode)
	}

	var availErr error
	if r.Checkpointer == nil {
		availErr = fmt.Errorf("no ProcessCheckpointer configured")
	} else {
		availErr = r.Checkpointer.Available(ctx)
	}
	if availErr == nil {
		return r.Checkpointer.Name(), "", nil
	}

	if mode == cremav1alpha1.CheckpointModeAuto || fallbackToFS {
		note := fmt.Sprintf("cuda-checkpoint unavailable (%v); falling back to Filesystem", availErr)
		return string(cremav1alpha1.CheckpointModeFilesystem), note, nil
	}
	return "", "", fmt.Errorf("checkpoint mode %q requires cuda-checkpoint/CRIU: %w", mode, availErr)
}

func (r *WorkspaceSnapshotReconciler) updateStatus(
	ctx context.Context,
	key types.NamespacedName,
	mutateFn func(*cremav1alpha1.WorkspaceSnapshot),
) error {
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var cur cremav1alpha1.WorkspaceSnapshot
		if err := reader.Get(ctx, key, &cur); err != nil {
			return err
		}
		if cur.Status.Phase == cremav1alpha1.SnapshotPhaseSucceeded {
			return nil
		}
		mutateFn(&cur)
		return r.Status().Update(ctx, &cur)
	})
}

func (r *WorkspaceSnapshotReconciler) markFailed(
	ctx context.Context, key types.NamespacedName, cause error,
) (ctrl.Result, error) {
	terminal := false
	err := r.updateStatus(ctx, key, func(s *cremav1alpha1.WorkspaceSnapshot) {
		s.Status.Phase = cremav1alpha1.SnapshotPhaseFailed
		s.Status.Message = cause.Error()
		if s.Status.Attempts >= MaxSnapshotAttempts {
			now := metav1.Now()
			s.Status.CompletedAt = &now
			terminal = true
		}
	})
	if err != nil {
		return ctrl.Result{}, err
	}
	if terminal {
		return ctrl.Result{}, nil
	}
	return ctrl.Result{}, cause
}

func (r *WorkspaceSnapshotReconciler) verifyAndBuildParams(
	ctx context.Context, snap *cremav1alpha1.WorkspaceSnapshot, requirePod bool,
) (CommitParams, error) {
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}

	var ws cremav1alpha1.GPUWorkspace
	if err := reader.Get(ctx, types.NamespacedName{Namespace: snap.Namespace, Name: snap.Spec.WorkspaceName}, &ws); err != nil {
		return CommitParams{}, fmt.Errorf("get GPUWorkspace %s/%s: %w", snap.Namespace, snap.Spec.WorkspaceName, err)
	}
	if ws.UID != snap.Spec.WorkspaceUID {
		return CommitParams{}, fmt.Errorf("workspace UID mismatch: expected %q, got %q", snap.Spec.WorkspaceUID, ws.UID)
	}

	var baseDockerConfigs [][]byte
	if requirePod {
		var pod corev1.Pod
		if err := reader.Get(ctx, types.NamespacedName{Namespace: snap.Namespace, Name: snap.Spec.PodName}, &pod); err != nil {
			return CommitParams{}, fmt.Errorf("get Pod %s/%s: %w", snap.Namespace, snap.Spec.PodName, err)
		}
		if pod.UID != snap.Spec.PodUID {
			return CommitParams{}, fmt.Errorf("pod UID mismatch: expected %q, got %q", snap.Spec.PodUID, pod.UID)
		}
		if pod.Spec.NodeName != r.NodeName {
			return CommitParams{}, fmt.Errorf("pod node mismatch: assigned to %q, agent runs on %q", pod.Spec.NodeName, r.NodeName)
		}
		if !metav1.IsControlledBy(&pod, &ws) {
			return CommitParams{}, fmt.Errorf("pod %s/%s is not owned by GPUWorkspace %s", pod.Namespace, pod.Name, ws.Name)
		}
		baseDockerConfigs = collectImagePullSecrets(ctx, reader, snap.Namespace, pod.Spec.ImagePullSecrets)
	} else {
		baseDockerConfigs = collectImagePullSecrets(ctx, reader, snap.Namespace, ws.Spec.Template.Spec.ImagePullSecrets)
	}

	regName := defaultRegistryName
	if snap.Spec.RegistryRef != nil && snap.Spec.RegistryRef.Name != "" {
		regName = snap.Spec.RegistryRef.Name
	} else if ws.Spec.RegistryRef != nil && ws.Spec.RegistryRef.Name != "" {
		regName = ws.Spec.RegistryRef.Name
	}

	var sreg cremav1alpha1.SnapshotRegistry
	if err := reader.Get(ctx, types.NamespacedName{Name: regName}, &sreg); err != nil {
		return CommitParams{}, fmt.Errorf("get SnapshotRegistry %q: %w", regName, err)
	}

	var dockerConfigJSON []byte
	if sreg.Spec.SecretRef != nil && sreg.Spec.SecretRef.Name != "" {
		secNS := sreg.Spec.SecretRef.Namespace
		if secNS == "" {
			secNS = snap.Namespace
		}
		var sec corev1.Secret
		if err := reader.Get(ctx, types.NamespacedName{Namespace: secNS, Name: sreg.Spec.SecretRef.Name}, &sec); err != nil {
			return CommitParams{}, fmt.Errorf("get registry secret %s/%s: %w", secNS, sreg.Spec.SecretRef.Name, err)
		}
		dockerConfigJSON = sec.Data[corev1.DockerConfigJsonKey]
	}

	uidShort := string(ws.UID)
	if len(uidShort) > 8 {
		uidShort = uidShort[:8]
	}
	targetRepo := strings.TrimSuffix(sreg.Spec.Repository, "/") + "/" + ws.Namespace + "/" + ws.Name
	targetTag := fmt.Sprintf("rev-%d-%s", snap.Spec.TargetSeq, uidShort)

	grace := defaultGracePeriod
	if snap.Spec.GracePeriodSeconds != nil && *snap.Spec.GracePeriodSeconds > 0 {
		grace = time.Duration(*snap.Spec.GracePeriodSeconds) * time.Second
	}

	return CommitParams{
		SnapshotUID:           string(snap.UID),
		WorkspaceUID:          string(ws.UID),
		Revision:              snap.Spec.TargetSeq,
		Namespace:             snap.Namespace,
		PodName:               snap.Spec.PodName,
		PodUID:                string(snap.Spec.PodUID),
		ContainerName:         snap.Spec.ContainerName,
		ContainerID:           snap.Spec.ContainerID,
		ParentImageRef:        snap.Spec.ParentImageRef,
		BaseImageRef:          snap.Spec.BaseImageRef,
		BaseChainID:           snap.Spec.BaseChainID,
		Rebase:                snap.Spec.Rebase,
		TargetRepository:      targetRepo,
		TargetTag:             targetTag,
		Compression:           snap.Spec.Compression,
		PlainHTTP:             sreg.Spec.PlainHTTP,
		InsecureSkipTLS:       sreg.Spec.InsecureSkipTLSVerify,
		DockerConfigJSON:      dockerConfigJSON,
		BaseDockerConfigJSONs: baseDockerConfigs,
		GracePeriod:           grace,
	}, nil
}

func collectImagePullSecrets(
	ctx context.Context,
	reader client.Reader,
	namespace string,
	refs []corev1.LocalObjectReference,
) [][]byte {
	var out [][]byte
	for _, ref := range refs {
		if ref.Name == "" {
			continue
		}
		var sec corev1.Secret
		if err := reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: ref.Name}, &sec); err == nil {
			if raw := sec.Data[corev1.DockerConfigJsonKey]; len(raw) > 0 {
				out = append(out, raw)
			}
		}
	}
	return out
}

// SetupWithManager registers the node-local WorkspaceSnapshot reconciler.
func (r *WorkspaceSnapshotReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&cremav1alpha1.WorkspaceSnapshot{}).
		Named("workspacesnapshot-agent").
		Complete(r)
}
