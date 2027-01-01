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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cremav1alpha1 "github.com/kubebottle/crema/api/v1alpha1"
	"github.com/kubebottle/crema/internal/agent"
)

func runReconcileLoop(ctx context.Context, r *GPUWorkspaceReconciler, key types.NamespacedName, steps int) {
	for i := 0; i < steps; i++ {
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
	}
}

func markPodRunningWithStatuses(
	ctx context.Context,
	key types.NamespacedName,
	statuses []corev1.ContainerStatus,
) {
	var pod corev1.Pod
	Expect(k8sClient.Get(ctx, key, &pod)).To(Succeed())

	if pod.Spec.NodeName == "" {
		binding := &corev1.Binding{
			ObjectMeta: metav1.ObjectMeta{Name: pod.Name, Namespace: pod.Namespace},
			Target:     corev1.ObjectReference{Kind: "Node", Name: "worker-1"},
		}
		Expect(k8sClient.SubResource("binding").Create(ctx, &pod, binding)).To(Succeed())
		Expect(k8sClient.Get(ctx, key, &pod)).To(Succeed())
	}
	pod.Status.Phase = corev1.PodRunning
	pod.Status.ContainerStatuses = statuses
	pod.Status.Conditions = []corev1.PodCondition{
		{Type: corev1.PodReady, Status: corev1.ConditionTrue},
	}
	Expect(k8sClient.Status().Update(ctx, &pod)).To(Succeed())
}

var _ = Describe("GPUWorkspace Controller", func() {
	ctx := context.Background()

	BeforeEach(func() {
		sreg := &cremav1alpha1.SnapshotRegistry{}
		err := k8sClient.Get(ctx, types.NamespacedName{Name: "default"}, sreg)
		if errors.IsNotFound(err) {
			Expect(k8sClient.Create(ctx, &cremav1alpha1.SnapshotRegistry{
				ObjectMeta: metav1.ObjectMeta{Name: "default"},
				Spec: cremav1alpha1.SnapshotRegistrySpec{
					Repository: "registry.crema-system.svc:5000/workspaces",
					PlainHTTP:  true,
				},
			})).To(Succeed())
		}
	})

	It("enforces stop-before-resize, propagates template metadata, handles sidecar sorting, and restores with soft affinity", func() {
		wsName := "test-gws-lifecycle"
		wsKey := types.NamespacedName{Name: wsName, Namespace: "default"}
		podKey := types.NamespacedName{Name: WorkspacePodName(wsName), Namespace: "default"}

		ws := &cremav1alpha1.GPUWorkspace{
			ObjectMeta: metav1.ObjectMeta{Name: wsName, Namespace: "default"},
			Spec: cremav1alpha1.GPUWorkspaceSpec{
				State: cremav1alpha1.StateRunning,
				VolumeClaimTemplates: []cremav1alpha1.VolumeClaimTemplate{
					{
						Metadata: cremav1alpha1.VolumeClaimMetadata{Name: "data"},
						Spec: corev1.PersistentVolumeClaimSpec{
							AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
							Resources: corev1.VolumeResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceStorage: resource.MustParse("10Gi"),
								},
							},
						},
					},
				},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{
						Labels:      map[string]string{"kueue.x-k8s.io/queue-name": "team-a"},
						Annotations: map[string]string{"crema.test/key": "val"},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:    "workspace",
								Image:   "ubuntu:22.04",
								Command: []string{"sleep", "infinity"},
								Resources: corev1.ResourceRequirements{
									Limits: corev1.ResourceList{
										"nvidia.com/gpu": resource.MustParse("1"),
									},
								},
							},
							{
								Name:    "aa-sidecar",
								Image:   "busybox:latest",
								Command: []string{"sleep", "infinity"},
							},
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, ws)).To(Succeed())
		defer func() {
			var latest cremav1alpha1.GPUWorkspace
			if err := k8sClient.Get(ctx, wsKey, &latest); err == nil {
				_ = k8sClient.Delete(ctx, &latest)
			}
		}()

		r := &GPUWorkspaceReconciler{
			Client:    k8sClient,
			APIReader: k8sClient,
			Scheme:    k8sClient.Scheme(),
		}

		// 1. Add finalizer, create PVC & Pod (template metadata + RestartPolicyNever).
		runReconcileLoop(ctx, r, wsKey, 2)

		var createdPod corev1.Pod
		Expect(k8sClient.Get(ctx, podKey, &createdPod)).To(Succeed())
		Expect(createdPod.Labels).To(HaveKeyWithValue("kueue.x-k8s.io/queue-name", "team-a"))
		Expect(createdPod.Annotations).To(HaveKeyWithValue("crema.test/key", "val"))
		Expect(createdPod.Spec.RestartPolicy).To(Equal(corev1.RestartPolicyNever))

		// Sidecar sorts BEFORE main container in status.containerStatuses.
		markPodRunningWithStatuses(ctx, podKey, []corev1.ContainerStatus{
			{
				Name:        "aa-sidecar",
				ContainerID: "containerd://sidecar-cid",
				ImageID:     "docker-pullable://busybox@sha256:sidecar",
				State:       corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			},
			{
				Name:        "workspace",
				ContainerID: "containerd://main-cid",
				ImageID:     "docker-pullable://ubuntu@sha256:base",
				State:       corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			},
		})
		runReconcileLoop(ctx, r, wsKey, 1)

		Expect(k8sClient.Get(ctx, wsKey, ws)).To(Succeed())
		Expect(ws.Status.Phase).To(Equal(cremav1alpha1.PhaseRunning))
		Expect(ws.Status.NodeName).To(Equal("worker-1"))
		Expect(ws.Status.BaseImageDigest).To(ContainSubstring("@sha256:base"))

		// 2. Modifying GPU while Running must be rejected without touching the Pod.
		ws.Spec.Template.Spec.Containers[0].Resources.Limits["nvidia.com/gpu"] = resource.MustParse("2")
		Expect(k8sClient.Update(ctx, ws)).To(Succeed())
		runReconcileLoop(ctx, r, wsKey, 1)

		Expect(k8sClient.Get(ctx, wsKey, ws)).To(Succeed())
		cond := meta.FindStatusCondition(ws.Status.Conditions, condTypeTemplateValid)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal("MustStopBeforeUpdate"))

		// 3. Setting State=Stopped creates a WorkspaceSnapshot targeting "workspace" (not aa-sidecar).
		ws.Spec.State = cremav1alpha1.StateStopped
		Expect(k8sClient.Update(ctx, ws)).To(Succeed())
		runReconcileLoop(ctx, r, wsKey, 1)

		snapKey := types.NamespacedName{Name: WorkspaceSnapshotName(wsName, 1), Namespace: "default"}
		var snap cremav1alpha1.WorkspaceSnapshot
		Expect(k8sClient.Get(ctx, snapKey, &snap)).To(Succeed())
		Expect(snap.Spec.ContainerName).To(Equal("workspace"))
		Expect(snap.Spec.ContainerID).To(Equal("containerd://main-cid"))
		Expect(snap.Labels).To(HaveKeyWithValue(cremav1alpha1.LabelNodeName, "worker-1"))

		// 4. In-flight snapshot takes priority over later spec edits (base image change).
		Expect(k8sClient.Get(ctx, wsKey, ws)).To(Succeed())
		ws.Spec.Template.Spec.Containers[0].Image = "debian:12"
		Expect(k8sClient.Update(ctx, ws)).To(Succeed())

		snap.Status.Phase = cremav1alpha1.SnapshotPhaseSucceeded
		snap.Status.ImageRef = "registry.crema-system.svc:5000/workspaces/default/" + wsName + "@sha256:rev1"
		snap.Status.ImageDigest = "sha256:rev1"
		snap.Status.DiffSummary = "~1 (root/a.txt)"
		Expect(k8sClient.Status().Update(ctx, &snap)).To(Succeed())

		runReconcileLoop(ctx, r, wsKey, 1)
		var survivingPod corev1.Pod
		Expect(k8sClient.Get(ctx, podKey, &survivingPod)).To(Succeed())
		Expect(survivingPod.DeletionTimestamp).NotTo(BeNil())
		Expect(k8sClient.Delete(ctx, &survivingPod, client.GracePeriodSeconds(0))).To(Succeed())

		runReconcileLoop(ctx, r, wsKey, 1)
		Expect(k8sClient.Get(ctx, wsKey, ws)).To(Succeed())
		Expect(ws.Status.Phase).To(Equal(cremav1alpha1.PhaseStopped))
		Expect(ws.Status.SnapshotSeq).To(Equal(int64(1)))
		Expect(ws.Status.CurrentImage).To(Equal(snap.Status.ImageRef))

		// Revert base image and start with GPU=2.
		ws.Spec.Template.Spec.Containers[0].Image = "ubuntu:22.04"
		ws.Spec.State = cremav1alpha1.StateRunning
		Expect(k8sClient.Update(ctx, ws)).To(Succeed())
		runReconcileLoop(ctx, r, wsKey, 1)

		var newPod corev1.Pod
		Expect(k8sClient.Get(ctx, podKey, &newPod)).To(Succeed())
		Expect(newPod.Spec.Containers[0].Image).To(Equal(snap.Status.ImageRef))
		Expect(newPod.Spec.Containers[0].Resources.Limits["nvidia.com/gpu"]).To(Equal(resource.MustParse("2")))
		Expect(newPod.Spec.Affinity).NotTo(BeNil())
	})

	It("triggers automatic CrashRecovery snapshot when main container terminates and cancels pending stop", func() {
		wsName := "test-gws-crash"
		wsKey := types.NamespacedName{Name: wsName, Namespace: "default"}
		podKey := types.NamespacedName{Name: WorkspacePodName(wsName), Namespace: "default"}

		ws := &cremav1alpha1.GPUWorkspace{
			ObjectMeta: metav1.ObjectMeta{Name: wsName, Namespace: "default"},
			Spec: cremav1alpha1.GPUWorkspaceSpec{
				State: cremav1alpha1.StateRunning,
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: "workspace", Image: "alpine:3.20", Command: []string{"sleep", "infinity"}},
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, ws)).To(Succeed())
		defer func() {
			var latest cremav1alpha1.GPUWorkspace
			if err := k8sClient.Get(ctx, wsKey, &latest); err == nil {
				_ = k8sClient.Delete(ctx, &latest)
			}
		}()

		r := &GPUWorkspaceReconciler{
			Client:    k8sClient,
			APIReader: k8sClient,
			Scheme:    k8sClient.Scheme(),
		}
		runReconcileLoop(ctx, r, wsKey, 2)

		markPodRunningWithStatuses(ctx, podKey, []corev1.ContainerStatus{
			{
				Name:        "workspace",
				ContainerID: "containerd://crash-cid",
				ImageID:     "docker-pullable://alpine@sha256:base",
				State: corev1.ContainerState{
					Running: &corev1.ContainerStateRunning{},
				},
			},
		})
		runReconcileLoop(ctx, r, wsKey, 1)

		// User initiates Stop then immediately cancels back to Running while snapshot is Pending.
		Expect(k8sClient.Get(ctx, wsKey, ws)).To(Succeed())
		ws.Spec.State = cremav1alpha1.StateStopped
		Expect(k8sClient.Update(ctx, ws)).To(Succeed())
		runReconcileLoop(ctx, r, wsKey, 1)

		Expect(k8sClient.Get(ctx, wsKey, ws)).To(Succeed())
		Expect(ws.Status.ActiveSnapshot).To(Equal(WorkspaceSnapshotName(wsName, 1)))
		ws.Spec.State = cremav1alpha1.StateRunning
		Expect(k8sClient.Update(ctx, ws)).To(Succeed())
		runReconcileLoop(ctx, r, wsKey, 1)

		Expect(k8sClient.Get(ctx, wsKey, ws)).To(Succeed())
		Expect(ws.Status.ActiveSnapshot).To(BeEmpty())
		Expect(ws.Status.Phase).To(Equal(cremav1alpha1.PhaseRunning))

		// Now simulate container crash -> CrashRecovery snapshot is created automatically.
		markPodRunningWithStatuses(ctx, podKey, []corev1.ContainerStatus{
			{
				Name:        "workspace",
				ContainerID: "containerd://crash-cid",
				State: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, Reason: "OOMKilled"},
				},
			},
		})
		runReconcileLoop(ctx, r, wsKey, 1)

		var snap cremav1alpha1.WorkspaceSnapshot
		snapKey := types.NamespacedName{Name: WorkspaceSnapshotName(wsName, 1), Namespace: "default"}
		Expect(k8sClient.Get(ctx, snapKey, &snap)).To(Succeed())
		Expect(snap.Spec.Reason).To(Equal(cremav1alpha1.SnapshotReasonCrashRecovery))

		// Terminal failure after max attempts keeps Pod intact and sets Failed.
		snap.Status.Phase = cremav1alpha1.SnapshotPhaseFailed
		snap.Status.Attempts = agent.MaxSnapshotAttempts
		snap.Status.Message = fmt.Errorf("disk full").Error()
		Expect(k8sClient.Status().Update(ctx, &snap)).To(Succeed())
		runReconcileLoop(ctx, r, wsKey, 1)

		Expect(k8sClient.Get(ctx, wsKey, ws)).To(Succeed())
		Expect(ws.Status.Phase).To(Equal(cremav1alpha1.PhaseFailed))
		var keptPod corev1.Pod
		Expect(k8sClient.Get(ctx, podKey, &keptPod)).To(Succeed())
	})

	It("releases Pod early on Captured and requests periodic rebase at rebaseInterval", func() {
		wsName := "test-gws-twophase-rebase"
		wsKey := types.NamespacedName{Name: wsName, Namespace: "default"}
		podKey := types.NamespacedName{Name: WorkspacePodName(wsName), Namespace: "default"}

		ws := &cremav1alpha1.GPUWorkspace{
			ObjectMeta: metav1.ObjectMeta{Name: wsName, Namespace: "default"},
			Spec: cremav1alpha1.GPUWorkspaceSpec{
				State:          cremav1alpha1.StateRunning,
				RebaseInterval: 2,
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: "workspace", Image: "alpine:3.20", Command: []string{"sleep", "infinity"}},
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, ws)).To(Succeed())
		defer func() {
			var latest cremav1alpha1.GPUWorkspace
			if err := k8sClient.Get(ctx, wsKey, &latest); err == nil {
				_ = k8sClient.Delete(ctx, &latest)
			}
		}()

		r := &GPUWorkspaceReconciler{
			Client:    k8sClient,
			APIReader: k8sClient,
			Scheme:    k8sClient.Scheme(),
		}
		runReconcileLoop(ctx, r, wsKey, 2)
		markPodRunningWithStatuses(ctx, podKey, []corev1.ContainerStatus{
			{
				Name:        "workspace",
				ContainerID: "containerd://tp-1",
				State:       corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			},
		})
		runReconcileLoop(ctx, r, wsKey, 1)

		// Stop -> rev-1 snapshot (Rebase=false, BaseChainID empty).
		Expect(k8sClient.Get(ctx, wsKey, ws)).To(Succeed())
		ws.Spec.State = cremav1alpha1.StateStopped
		Expect(k8sClient.Update(ctx, ws)).To(Succeed())
		runReconcileLoop(ctx, r, wsKey, 1)

		snap1Key := types.NamespacedName{Name: WorkspaceSnapshotName(wsName, 1), Namespace: "default"}
		var snap1 cremav1alpha1.WorkspaceSnapshot
		Expect(k8sClient.Get(ctx, snap1Key, &snap1)).To(Succeed())
		Expect(snap1.Spec.Rebase).To(BeFalse())

		// Agent marks Captured -> controller must immediately delete Pod to release GPU.
		snap1.Status.Phase = cremav1alpha1.SnapshotPhaseCaptured
		snap1.Status.BaseChainID = "sha256:basechain"
		Expect(k8sClient.Status().Update(ctx, &snap1)).To(Succeed())
		runReconcileLoop(ctx, r, wsKey, 1)

		var releasedPod corev1.Pod
		Expect(k8sClient.Get(ctx, podKey, &releasedPod)).To(Succeed())
		Expect(releasedPod.DeletionTimestamp).NotTo(BeNil())
		Expect(k8sClient.Delete(ctx, &releasedPod, client.GracePeriodSeconds(0))).To(Succeed())

		// Agent marks Succeeded -> controller records BaseChainID and transitions to Stopped.
		Expect(k8sClient.Get(ctx, snap1Key, &snap1)).To(Succeed())
		snap1.Status.Phase = cremav1alpha1.SnapshotPhaseSucceeded
		snap1.Status.ImageRef = "registry.crema-system.svc:5000/workspaces/default/" + wsName + "@sha256:r1"
		snap1.Status.ImageDigest = "sha256:r1"
		Expect(k8sClient.Status().Update(ctx, &snap1)).To(Succeed())
		runReconcileLoop(ctx, r, wsKey, 1)

		Expect(k8sClient.Get(ctx, wsKey, ws)).To(Succeed())
		Expect(ws.Status.Phase).To(Equal(cremav1alpha1.PhaseStopped))
		Expect(ws.Status.BaseChainID).To(Equal("sha256:basechain"))

		// Start again and stop for rev-2 -> must request Rebase=true with BaseChainID.
		ws.Spec.State = cremav1alpha1.StateRunning
		Expect(k8sClient.Update(ctx, ws)).To(Succeed())
		runReconcileLoop(ctx, r, wsKey, 1)
		markPodRunningWithStatuses(ctx, podKey, []corev1.ContainerStatus{
			{
				Name:        "workspace",
				ContainerID: "containerd://tp-2",
				State:       corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			},
		})
		runReconcileLoop(ctx, r, wsKey, 1)

		Expect(k8sClient.Get(ctx, wsKey, ws)).To(Succeed())
		ws.Spec.State = cremav1alpha1.StateStopped
		Expect(k8sClient.Update(ctx, ws)).To(Succeed())
		runReconcileLoop(ctx, r, wsKey, 1)

		snap2Key := types.NamespacedName{Name: WorkspaceSnapshotName(wsName, 2), Namespace: "default"}
		var snap2 cremav1alpha1.WorkspaceSnapshot
		Expect(k8sClient.Get(ctx, snap2Key, &snap2)).To(Succeed())
		Expect(snap2.Spec.Rebase).To(BeTrue())
		Expect(snap2.Spec.BaseChainID).To(Equal("sha256:basechain"))
		Expect(snap2.Spec.BaseImageRef).To(Equal("alpine:3.20"))
	})
})
