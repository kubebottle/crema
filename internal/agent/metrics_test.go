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

	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	cremav1alpha1 "github.com/kubebottle/crema/api/v1alpha1"
)

type fakeCommitter struct {
	captureOut CaptureOutcome
	captureErr error
	publishOut CommitOutcome
	publishErr error
}

func (f *fakeCommitter) CaptureContainer(_ context.Context, _ CommitParams) (CaptureOutcome, error) {
	return f.captureOut, f.captureErr
}

func (f *fakeCommitter) PublishStaged(_ context.Context, _ CommitParams, _ string) (CommitOutcome, error) {
	return f.publishOut, f.publishErr
}

func newAgentTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("add corev1 scheme: %v", err)
	}
	if err := cremav1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("add cremav1alpha1 scheme: %v", err)
	}
	return s
}

func buildSnapshotFixtures(name string) (*cremav1alpha1.GPUWorkspace, *corev1.Pod, *cremav1alpha1.SnapshotRegistry, *cremav1alpha1.WorkspaceSnapshot) {
	isController := true
	ws := &cremav1alpha1.GPUWorkspace{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ws-" + name,
			Namespace: "default",
			UID:       types.UID("ws-uid-" + name),
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ws-" + name + "-ws",
			Namespace: "default",
			UID:       types.UID("pod-uid-" + name),
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: cremav1alpha1.GroupVersion.String(),
					Kind:       "GPUWorkspace",
					Name:       ws.Name,
					UID:        ws.UID,
					Controller: &isController,
				},
			},
		},
		Spec: corev1.PodSpec{NodeName: "worker-1"},
	}
	sreg := &cremav1alpha1.SnapshotRegistry{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: cremav1alpha1.SnapshotRegistrySpec{
			Repository: "registry.local:5000/workspaces",
			PlainHTTP:  true,
		},
	}
	snap := &cremav1alpha1.WorkspaceSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			UID:       types.UID("snap-uid-" + name),
		},
		Spec: cremav1alpha1.WorkspaceSnapshotSpec{
			WorkspaceName: ws.Name,
			WorkspaceUID:  ws.UID,
			PodName:       pod.Name,
			PodUID:        pod.UID,
			ContainerName: "workspace",
			ContainerID:   "containerd://abc123",
			NodeName:      "worker-1",
			TargetSeq:     1,
			Compression:   CompressionZstd,
			Reason:        cremav1alpha1.SnapshotReasonStop,
		},
	}
	return ws, pod, sreg, snap
}

func histogramSampleCount(t *testing.T, metricName string, matchLabels map[string]string) uint64 {
	t.Helper()
	mfs, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	for _, mf := range mfs {
		if mf.GetName() != metricName {
			continue
		}
		for _, m := range mf.GetMetric() {
			matched := true
			for k, v := range matchLabels {
				found := false
				for _, lp := range m.GetLabel() {
					if lp.GetName() == k && lp.GetValue() == v {
						found = true
						break
					}
				}
				if !found {
					matched = false
					break
				}
			}
			if matched {
				return m.GetHistogram().GetSampleCount()
			}
		}
	}
	return 0
}

func TestAgentReconcilerMetrics(t *testing.T) {
	ctx := context.Background()
	scheme := newAgentTestScheme(t)

	beforeCaptureOK := histogramSampleCount(t, "crema_agent_snapshot_duration_seconds",
		map[string]string{"phase": snapshotPhaseCapture, "result": agentSnapshotResultOK})
	beforeCaptureErr := histogramSampleCount(t, "crema_agent_snapshot_duration_seconds",
		map[string]string{"phase": snapshotPhaseCapture, "result": agentSnapshotResultError})
	beforePublishOK := histogramSampleCount(t, "crema_agent_snapshot_duration_seconds",
		map[string]string{"phase": snapshotPhasePublish, "result": agentSnapshotResultOK})
	beforePublishErr := histogramSampleCount(t, "crema_agent_snapshot_duration_seconds",
		map[string]string{"phase": snapshotPhasePublish, "result": agentSnapshotResultError})
	beforeLayerCount := histogramSampleCount(t, "crema_agent_snapshot_layer_bytes", nil)
	beforeRebased := testutil.ToFloat64(agentSnapshotRebasedTotal)
	beforeHitTrue := testutil.ToFloat64(agentLocalParentHitsTotal.WithLabelValues("true"))
	beforeHitFalse := testutil.ToFloat64(agentLocalParentHitsTotal.WithLabelValues("false"))

	// 1. Successful rebased capture + local parent hit publish.
	ws1, pod1, sreg1, snap1 := buildSnapshotFixtures("ok-hit")
	cli1 := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(ws1, pod1, sreg1, snap1).
		WithStatusSubresource(snap1).Build()
	r1 := &WorkspaceSnapshotReconciler{
		Client:   cli1,
		NodeName: "worker-1",
		Committer: &fakeCommitter{
			captureOut: CaptureOutcome{
				StagingPath:    "/tmp/ok-hit.layer",
				LayerDigest:    "sha256:111",
				LayerSizeBytes: 8192,
				Rebased:        true,
			},
			publishOut: CommitOutcome{
				ImageRef:       "registry.local:5000/workspaces/default/ws-ok-hit@sha256:222",
				ImageDigest:    "sha256:222",
				LayerSizeBytes: 8192,
				Rebased:        true,
				LocalParentHit: true,
			},
		},
	}
	if _, err := r1.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: snap1.Name}}); err != nil {
		t.Fatalf("expected nil error on ok-hit reconcile, got %v", err)
	}

	// 2. Capture error.
	ws2, pod2, sreg2, snap2 := buildSnapshotFixtures("cap-err")
	cli2 := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(ws2, pod2, sreg2, snap2).
		WithStatusSubresource(snap2).Build()
	r2 := &WorkspaceSnapshotReconciler{
		Client:    cli2,
		NodeName:  "worker-1",
		Committer: &fakeCommitter{captureErr: errors.New("boom")},
	}
	if _, err := r2.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: snap2.Name}}); err == nil {
		t.Fatalf("expected error on cap-err reconcile")
	}

	// 3. Publish error after staged capture (non-rebased).
	ws3, pod3, sreg3, snap3 := buildSnapshotFixtures("pub-err")
	cli3 := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(ws3, pod3, sreg3, snap3).
		WithStatusSubresource(snap3).Build()
	r3 := &WorkspaceSnapshotReconciler{
		Client:   cli3,
		NodeName: "worker-1",
		Committer: &fakeCommitter{
			captureOut: CaptureOutcome{StagingPath: "/tmp/pub-err.layer", LayerSizeBytes: 2048},
			publishErr: errors.New("push failed"),
		},
	}
	if _, err := r3.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: snap3.Name}}); err == nil {
		t.Fatalf("expected error on pub-err reconcile")
	}

	// 4. Staged publish succeeding with local parent miss.
	ws4, pod4, sreg4, snap4 := buildSnapshotFixtures("pub-miss")
	snap4.Status.StagingPath = "/tmp/pub-miss.layer"
	cli4 := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(ws4, pod4, sreg4, snap4).
		WithStatusSubresource(snap4).Build()
	r4 := &WorkspaceSnapshotReconciler{
		Client:   cli4,
		NodeName: "worker-1",
		Committer: &fakeCommitter{
			publishOut: CommitOutcome{ImageDigest: "sha256:444", LocalParentHit: false},
		},
	}
	if _, err := r4.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: snap4.Name}}); err != nil {
		t.Fatalf("expected nil error on pub-miss reconcile, got %v", err)
	}

	if got := histogramSampleCount(t, "crema_agent_snapshot_duration_seconds",
		map[string]string{"phase": snapshotPhaseCapture, "result": agentSnapshotResultOK}); got != beforeCaptureOK+2 {
		t.Fatalf("expected capture ok count %d, got %d", beforeCaptureOK+2, got)
	}
	if got := histogramSampleCount(t, "crema_agent_snapshot_duration_seconds",
		map[string]string{"phase": snapshotPhaseCapture, "result": agentSnapshotResultError}); got != beforeCaptureErr+1 {
		t.Fatalf("expected capture error count %d, got %d", beforeCaptureErr+1, got)
	}
	if got := histogramSampleCount(t, "crema_agent_snapshot_duration_seconds",
		map[string]string{"phase": snapshotPhasePublish, "result": agentSnapshotResultOK}); got != beforePublishOK+2 {
		t.Fatalf("expected publish ok count %d, got %d", beforePublishOK+2, got)
	}
	if got := histogramSampleCount(t, "crema_agent_snapshot_duration_seconds",
		map[string]string{"phase": snapshotPhasePublish, "result": agentSnapshotResultError}); got != beforePublishErr+1 {
		t.Fatalf("expected publish error count %d, got %d", beforePublishErr+1, got)
	}
	if got := histogramSampleCount(t, "crema_agent_snapshot_layer_bytes", nil); got != beforeLayerCount+2 {
		t.Fatalf("expected layer bytes count %d, got %d", beforeLayerCount+2, got)
	}
	if got := testutil.ToFloat64(agentSnapshotRebasedTotal); got != beforeRebased+1 {
		t.Fatalf("expected rebased counter %v, got %v", beforeRebased+1, got)
	}
	if got := testutil.ToFloat64(agentLocalParentHitsTotal.WithLabelValues("true")); got != beforeHitTrue+1 {
		t.Fatalf("expected local parent hit=true %v, got %v", beforeHitTrue+1, got)
	}
	if got := testutil.ToFloat64(agentLocalParentHitsTotal.WithLabelValues("false")); got != beforeHitFalse+1 {
		t.Fatalf("expected local parent hit=false %v, got %v", beforeHitFalse+1, got)
	}
}
