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
	"errors"
	"testing"

	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	cremav1alpha1 "github.com/kubebottle/crema/api/v1alpha1"
	"github.com/kubebottle/crema/internal/agent/checkpoint"
)

type stubCheckpointer struct {
	name     string
	availErr error
}

func (s *stubCheckpointer) Name() string                    { return s.name }
func (s *stubCheckpointer) Available(context.Context) error { return s.availErr }
func (s *stubCheckpointer) LockAndCheckpoint(context.Context, checkpoint.Request) (checkpoint.Result, error) {
	return checkpoint.Result{Method: s.name}, nil
}
func (s *stubCheckpointer) RestoreAndUnlock(context.Context, checkpoint.Request) error {
	return nil
}

func TestAgentReconcilerCheckpointAutoFallback(t *testing.T) {
	ctx := context.Background()
	scheme := newAgentTestScheme(t)

	// Case 1: Auto mode with unavailable CUDA checkpointer falls back to Filesystem cleanly.
	ws1, pod1, sreg1, snap1 := buildSnapshotFixtures("ckpt-auto-fb")
	ws1.Spec.Checkpoint = &cremav1alpha1.CheckpointSpec{Mode: cremav1alpha1.CheckpointModeAuto}
	snap1.Spec.CheckpointMode = string(cremav1alpha1.CheckpointModeAuto)
	cli1 := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(ws1, pod1, sreg1, snap1).
		WithStatusSubresource(snap1).Build()
	r1 := &WorkspaceSnapshotReconciler{
		Client:       cli1,
		NodeName:     "worker-1",
		Checkpointer: &stubCheckpointer{name: checkpoint.PluginNameCUDACRIU, availErr: errors.New("no cuda-checkpoint")},
		Committer: &fakeCommitter{
			captureOut: CaptureOutcome{StagingPath: "/tmp/fb.layer", LayerSizeBytes: 128},
			publishOut: CommitOutcome{ImageDigest: "sha256:fb", LocalParentHit: true},
		},
	}
	if _, err := r1.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: snap1.Name}}); err != nil {
		t.Fatalf("expected Auto fallback to succeed, got %v", err)
	}
	var got1 cremav1alpha1.WorkspaceSnapshot
	if err := cli1.Get(ctx, types.NamespacedName{Namespace: "default", Name: snap1.Name}, &got1); err != nil {
		t.Fatalf("get snap1: %v", err)
	}
	if got1.Status.Phase != cremav1alpha1.SnapshotPhaseSucceeded {
		t.Fatalf("expected Succeeded, got %s", got1.Status.Phase)
	}
	if got1.Status.CheckpointMethod != string(cremav1alpha1.CheckpointModeFilesystem) {
		t.Fatalf("expected CheckpointMethod=Filesystem, got %q", got1.Status.CheckpointMethod)
	}

	// Case 2: CUDACheckpoint with FallbackToFilesystem=false fails cleanly when unavailable.
	noFallback := false
	ws2, pod2, sreg2, snap2 := buildSnapshotFixtures("ckpt-strict-fail")
	ws2.Spec.Checkpoint = &cremav1alpha1.CheckpointSpec{
		Mode:                 cremav1alpha1.CheckpointModeCUDACheckpoint,
		FallbackToFilesystem: &noFallback,
	}
	snap2.Spec.CheckpointMode = string(cremav1alpha1.CheckpointModeCUDACheckpoint)
	cli2 := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(ws2, pod2, sreg2, snap2).
		WithStatusSubresource(snap2).Build()
	r2 := &WorkspaceSnapshotReconciler{
		Client:       cli2,
		NodeName:     "worker-1",
		Checkpointer: &stubCheckpointer{name: checkpoint.PluginNameCUDACRIU, availErr: errors.New("criu missing")},
		Committer:    &fakeCommitter{},
	}
	if _, err := r2.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: snap2.Name}}); err == nil {
		t.Fatalf("expected error when CUDACheckpoint unavailable and fallback disabled")
	}
}
