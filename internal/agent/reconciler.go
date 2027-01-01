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
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	cremav1alpha1 "github.com/kubebottle/crema/api/v1alpha1"
)

const (
	// MaxSnapshotAttempts caps node-local commit retries before marking terminal failure.
	MaxSnapshotAttempts = 5
	defaultRegistryName = "default"
)

// Committer defines the containerd commit interface used by WorkspaceSnapshotReconciler.
type Committer interface {
	CommitContainer(ctx context.Context, p CommitParams) (CommitOutcome, error)
}

// WorkspaceSnapshotReconciler watches WorkspaceSnapshot CRs assigned to NodeName
// and executes stop-then-commit snapshots without exposing any inbound network port.
type WorkspaceSnapshotReconciler struct {
	client.Client
	APIReader client.Reader
	Committer Committer
	NodeName  string
}

// Reconcile validates ownership directly against the API server, derives the
// target OCI repository locally from SnapshotRegistry and GPUWorkspace, and
// drives a single WorkspaceSnapshot to Succeeded or terminal Failed.
func (r *WorkspaceSnapshotReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var snap cremav1alpha1.WorkspaceSnapshot
	if err := r.Get(ctx, req.NamespacedName, &snap); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	if !snap.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	if snap.Spec.NodeName != r.NodeName {
		return ctrl.Result{}, nil
	}
	if snap.Status.Phase == cremav1alpha1.SnapshotPhaseSucceeded {
		return ctrl.Result{}, nil
	}
	if snap.Status.Phase == cremav1alpha1.SnapshotPhaseFailed && snap.Status.Attempts >= MaxSnapshotAttempts {
		return ctrl.Result{}, nil
	}

	params, err := r.verifyAndBuildParams(ctx, &snap)
	if err != nil {
		log.Error(err, "snapshot verification failed", "snapshot", req.NamespacedName)
		return r.markFailed(ctx, &snap, err)
	}

	now := metav1.Now()
	snap.Status.Phase = cremav1alpha1.SnapshotPhaseRunning
	snap.Status.Attempts++
	snap.Status.StartedAt = &now
	snap.Status.Message = "stopping container and committing rootfs delta"
	if err := r.Status().Update(ctx, &snap); err != nil {
		return ctrl.Result{}, err
	}

	outcome, err := r.Committer.CommitContainer(ctx, params)
	if err != nil {
		log.Error(err, "CommitContainer failed", "snapshot", req.NamespacedName, "attempt", snap.Status.Attempts)
		return r.markFailed(ctx, &snap, err)
	}

	done := metav1.Now()
	snap.Status.Phase = cremav1alpha1.SnapshotPhaseSucceeded
	snap.Status.ImageRef = outcome.ImageRef
	snap.Status.ImageDigest = outcome.ImageDigest
	snap.Status.LayerDigest = outcome.LayerDigest
	snap.Status.LayerSizeBytes = outcome.LayerSizeBytes
	snap.Status.DiffSummary = outcome.DiffSummary
	snap.Status.CompletedAt = &done
	snap.Status.Message = fmt.Sprintf("committed %s (filtered=%d reused=%v)", outcome.ImageDigest, outcome.FilteredCount, outcome.Reused)
	if err := r.Status().Update(ctx, &snap); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

func (r *WorkspaceSnapshotReconciler) markFailed(ctx context.Context, snap *cremav1alpha1.WorkspaceSnapshot, cause error) (ctrl.Result, error) {
	snap.Status.Phase = cremav1alpha1.SnapshotPhaseFailed
	snap.Status.Message = cause.Error()
	if snap.Status.Attempts >= MaxSnapshotAttempts {
		now := metav1.Now()
		snap.Status.CompletedAt = &now
		if err := r.Status().Update(ctx, snap); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}
	if err := r.Status().Update(ctx, snap); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, cause
}

func (r *WorkspaceSnapshotReconciler) verifyAndBuildParams(ctx context.Context, snap *cremav1alpha1.WorkspaceSnapshot) (CommitParams, error) {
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
		SnapshotUID:      string(snap.UID),
		WorkspaceUID:     string(ws.UID),
		Revision:         snap.Spec.TargetSeq,
		Namespace:        snap.Namespace,
		PodName:          pod.Name,
		PodUID:           string(pod.UID),
		ContainerName:    snap.Spec.ContainerName,
		ContainerID:      snap.Spec.ContainerID,
		ParentImageRef:   snap.Spec.ParentImageRef,
		TargetRepository: targetRepo,
		TargetTag:        targetTag,
		Compression:      snap.Spec.Compression,
		PlainHTTP:        sreg.Spec.PlainHTTP,
		InsecureSkipTLS:  sreg.Spec.InsecureSkipTLSVerify,
		DockerConfigJSON: dockerConfigJSON,
		GracePeriod:      grace,
	}, nil
}

// SetupWithManager registers the node-local WorkspaceSnapshot reconciler.
func (r *WorkspaceSnapshotReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&cremav1alpha1.WorkspaceSnapshot{}).
		Named("workspacesnapshot-agent").
		Complete(r)
}
