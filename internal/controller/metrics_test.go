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
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cremav1alpha1 "github.com/kubebottle/crema/api/v1alpha1"
)

func TestSetPhaseMetrics(t *testing.T) {
	ws := &cremav1alpha1.GPUWorkspace{
		ObjectMeta: metav1.ObjectMeta{Name: "ws-metrics", Namespace: "ns-metrics"},
	}

	beforeNoneToPending := testutil.ToFloat64(
		workspacePhaseTransitionsTotal.WithLabelValues("None", string(cremav1alpha1.PhasePending)),
	)
	beforePendingToRunning := testutil.ToFloat64(
		workspacePhaseTransitionsTotal.WithLabelValues(string(cremav1alpha1.PhasePending), string(cremav1alpha1.PhaseRunning)),
	)

	setPhase(ws, cremav1alpha1.PhasePending)
	// Same-phase assignment must not increment transitions.
	setPhase(ws, cremav1alpha1.PhasePending)
	setPhase(ws, cremav1alpha1.PhaseRunning)

	if ws.Status.Phase != cremav1alpha1.PhaseRunning {
		t.Fatalf("expected phase Running, got %s", ws.Status.Phase)
	}
	if got := testutil.ToFloat64(
		workspacePhaseTransitionsTotal.WithLabelValues("None", string(cremav1alpha1.PhasePending)),
	); got != beforeNoneToPending+1 {
		t.Fatalf("expected None->Pending counter %v, got %v", beforeNoneToPending+1, got)
	}
	if got := testutil.ToFloat64(
		workspacePhaseTransitionsTotal.WithLabelValues(string(cremav1alpha1.PhasePending), string(cremav1alpha1.PhaseRunning)),
	); got != beforePendingToRunning+1 {
		t.Fatalf("expected Pending->Running counter %v, got %v", beforePendingToRunning+1, got)
	}
}

func TestSnapshotAndSeqMetrics(t *testing.T) {
	beforeOK := testutil.ToFloat64(
		workspaceSnapshotsTotal.WithLabelValues(cremav1alpha1.SnapshotReasonStop, snapshotResultSucceeded),
	)
	beforeEmpty := testutil.ToFloat64(
		workspaceSnapshotsTotal.WithLabelValues("unknown", snapshotResultFailed),
	)
	beforeRebase := testutil.ToFloat64(workspaceRebasesTotal)

	recordSnapshotResult(cremav1alpha1.SnapshotReasonStop, snapshotResultSucceeded)
	recordSnapshotResult("", snapshotResultFailed)
	workspaceRebasesTotal.Inc()

	if got := testutil.ToFloat64(
		workspaceSnapshotsTotal.WithLabelValues(cremav1alpha1.SnapshotReasonStop, snapshotResultSucceeded),
	); got != beforeOK+1 {
		t.Fatalf("expected succeeded counter %v, got %v", beforeOK+1, got)
	}
	if got := testutil.ToFloat64(
		workspaceSnapshotsTotal.WithLabelValues("unknown", snapshotResultFailed),
	); got != beforeEmpty+1 {
		t.Fatalf("expected unknown/failed counter %v, got %v", beforeEmpty+1, got)
	}
	if got := testutil.ToFloat64(workspaceRebasesTotal); got != beforeRebase+1 {
		t.Fatalf("expected rebase counter %v, got %v", beforeRebase+1, got)
	}

	workspaceSnapshotSeq.WithLabelValues("ns-seq-test", "ws-seq-test").Set(3)
	if got := testutil.ToFloat64(workspaceSnapshotSeq.WithLabelValues("ns-seq-test", "ws-seq-test")); got != 3 {
		t.Fatalf("expected snapshot seq gauge 3, got %v", got)
	}
	if deleted := workspaceSnapshotSeq.DeleteLabelValues("ns-seq-test", "ws-seq-test"); !deleted {
		t.Fatalf("expected DeleteLabelValues to remove the gauge series")
	}
}
