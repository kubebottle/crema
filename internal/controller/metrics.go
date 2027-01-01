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
	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	cremav1alpha1 "github.com/kubebottle/crema/api/v1alpha1"
)

const (
	snapshotResultSucceeded = "succeeded"
	snapshotResultFailed    = "failed"
	snapshotResultCancelled = "cancelled"
	snapshotResultPodLost   = "pod_lost"
)

var (
	workspacePhaseTransitionsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "crema_workspace_phase_transitions_total",
			Help: "Total number of GPUWorkspace lifecycle phase transitions.",
		},
		[]string{"from_phase", "to_phase"},
	)

	workspaceSnapshotsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "crema_workspace_snapshots_total",
			Help: "Total number of GPUWorkspace snapshot outcomes by reason and result.",
		},
		[]string{"reason", "result"},
	)

	workspaceRebasesTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "crema_workspace_rebases_total",
			Help: "Total number of GPUWorkspace snapshots that completed as a base rebase.",
		},
	)

	workspaceSnapshotSeq = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "crema_workspace_snapshot_seq",
			Help: "Latest committed snapshot revision sequence per GPUWorkspace.",
		},
		[]string{"namespace", "workspace"},
	)
)

func init() {
	metrics.Registry.MustRegister(
		workspacePhaseTransitionsTotal,
		workspaceSnapshotsTotal,
		workspaceRebasesTotal,
		workspaceSnapshotSeq,
	)
}

func setPhase(ws *cremav1alpha1.GPUWorkspace, next cremav1alpha1.Phase) {
	prev := ws.Status.Phase
	if prev == next {
		return
	}
	ws.Status.Phase = next
	fromLabel := string(prev)
	if fromLabel == "" {
		fromLabel = "None"
	}
	workspacePhaseTransitionsTotal.WithLabelValues(fromLabel, string(next)).Inc()
}

func recordSnapshotResult(reason, result string) {
	if reason == "" {
		reason = "unknown"
	}
	workspaceSnapshotsTotal.WithLabelValues(reason, result).Inc()
}
