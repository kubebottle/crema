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

package main

import (
	"flag"
	"os"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	cremav1alpha1 "github.com/kubebottle/crema/api/v1alpha1"
	"github.com/kubebottle/crema/internal/agent"
	"github.com/kubebottle/crema/internal/agent/checkpoint"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(cremav1alpha1.AddToScheme(scheme))
}

func main() {
	var (
		metricsAddr      string
		probeAddr        string
		containerdSocket string
		nodeName         string
		stagingDir       string
		minFreeBytes     uint64
	)
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8083",
		"The address the metrics endpoint binds to. Use 0 to disable.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8082", "Health probe bind address")
	flag.StringVar(&containerdSocket, "containerd-socket", "/run/containerd/containerd.sock", "Path to containerd socket")
	flag.StringVar(&nodeName, "node-name", os.Getenv("NODE_NAME"), "Kubernetes node name")
	flag.StringVar(&stagingDir, "staging-dir", "/var/lib/crema/staging", "Directory for staged delta layers")
	flag.Uint64Var(&minFreeBytes, "min-free-bytes", agent.DefaultMinFreeBytes,
		"Minimum free bytes required before capture")
	opts := zap.Options{Development: true}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	if nodeName == "" {
		if h, err := os.Hostname(); err == nil {
			nodeName = h
		}
	}

	committer, err := agent.NewContainerdCommitter(containerdSocket, stagingDir, minFreeBytes)
	if err != nil {
		setupLog.Error(err, "failed to connect containerd")
		os.Exit(1)
	}
	defer func() { _ = committer.Close() }()

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: probeAddr,
		Cache: cache.Options{
			ByObject: map[client.Object]cache.ByObject{
				&cremav1alpha1.WorkspaceSnapshot{}: {
					Label: labels.SelectorFromSet(labels.Set{
						cremav1alpha1.LabelNodeName: nodeName,
					}),
				},
			},
		},
		Client: client.Options{
			Cache: &client.CacheOptions{
				DisableFor: []client.Object{
					&corev1.Pod{},
					&corev1.Secret{},
					&cremav1alpha1.GPUWorkspace{},
					&cremav1alpha1.SnapshotRegistry{},
				},
			},
		},
	})
	if err != nil {
		setupLog.Error(err, "unable to create agent manager")
		os.Exit(1)
	}

	if err := (&agent.WorkspaceSnapshotReconciler{
		Client:       mgr.GetClient(),
		APIReader:    mgr.GetAPIReader(),
		Committer:    committer,
		Checkpointer: checkpoint.NewCUDACRIUCheckpointer(checkpoint.CUDACRIUOptions{}),
		NodeName:     nodeName,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to setup WorkspaceSnapshot controller")
		os.Exit(1)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting crema-agent node controller", "node", nodeName, "containerd", containerdSocket)
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running agent manager")
		os.Exit(1)
	}
}
