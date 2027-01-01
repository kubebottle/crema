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
	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

const (
	snapshotPhaseCapture = "capture"
	snapshotPhasePublish = "publish"

	agentSnapshotResultOK    = "ok"
	agentSnapshotResultError = "error"
)

var (
	agentSnapshotDurationSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "crema_agent_snapshot_duration_seconds",
			Help:    "Duration of node agent snapshot phases in seconds.",
			Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300},
		},
		[]string{"phase", "result"},
	)

	agentSnapshotLayerBytes = prometheus.NewHistogram(
		prometheus.HistogramOpts{
			Name:    "crema_agent_snapshot_layer_bytes",
			Help:    "Size of captured compressed snapshot delta layers in bytes.",
			Buckets: prometheus.ExponentialBuckets(1024, 4, 12),
		},
	)

	agentSnapshotRebasedTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "crema_agent_snapshot_rebased_total",
			Help: "Total number of captured snapshots rebased against the base snapshot.",
		},
	)

	agentLocalParentHitsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "crema_agent_local_parent_hits_total",
			Help: "Total number of publish operations by local containerd ContentStore parent cache hit.",
		},
		[]string{"hit"},
	)
)

func init() {
	metrics.Registry.MustRegister(
		agentSnapshotDurationSeconds,
		agentSnapshotLayerBytes,
		agentSnapshotRebasedTotal,
		agentLocalParentHitsTotal,
	)
}
