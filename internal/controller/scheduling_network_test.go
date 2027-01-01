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
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cremav1alpha1 "github.com/kubebottle/crema/api/v1alpha1"
)

var _ = Describe("Scheduling, Gang Multi-Replica & RDMA/IB", func() {
	ctx := context.Background()

	It("injects Kueue labels/annotations and releases quota immediately on Stopped after Captured", func() {
		wsName := "test-kueue-quota"
		wsKey := types.NamespacedName{Name: wsName, Namespace: "default"}
		podKey := types.NamespacedName{Name: WorkspacePodName(wsName), Namespace: "default"}

		pc := &schedulingv1.PriorityClass{
			ObjectMeta: metav1.ObjectMeta{Name: "high-priority-gpu"},
			Value:      1000,
		}
		if err := k8sClient.Create(ctx, pc); err != nil && !apierrors.IsAlreadyExists(err) {
			Expect(err).NotTo(HaveOccurred())
		}

		ws := &cremav1alpha1.GPUWorkspace{
			ObjectMeta: metav1.ObjectMeta{Name: wsName, Namespace: "default"},
			Spec: cremav1alpha1.GPUWorkspaceSpec{
				State: cremav1alpha1.StateRunning,
				Checkpoint: &cremav1alpha1.CheckpointSpec{
					Mode: cremav1alpha1.CheckpointModeAuto,
				},
				Scheduling: &cremav1alpha1.WorkspaceSchedulingSpec{
					Backend:           cremav1alpha1.SchedulingBackendKueue,
					QueueName:         "ml-team-local-queue",
					PriorityClassName: "high-priority-gpu",
					Gang: &cremav1alpha1.GangSchedulingSpec{
						Enabled:   true,
						MinMember: 1,
					},
				},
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

		recorder := record.NewFakeRecorder(16)
		r := &GPUWorkspaceReconciler{
			Client:    k8sClient,
			APIReader: k8sClient,
			Scheme:    k8sClient.Scheme(),
			Recorder:  recorder,
		}
		runReconcileLoop(ctx, r, wsKey, 2)

		var pod corev1.Pod
		Expect(k8sClient.Get(ctx, podKey, &pod)).To(Succeed())
		Expect(pod.Labels).To(HaveKeyWithValue(labelKueueQueueName, "ml-team-local-queue"))
		Expect(pod.Labels).To(HaveKeyWithValue(labelKueuePodGroupName, wsName))
		Expect(pod.Annotations).To(HaveKeyWithValue(annotationKueuePodGroupTotal, "1"))
		Expect(pod.Annotations).To(HaveKeyWithValue(annotationKueuePodGroupFastAdm, "true"))
		Expect(pod.Spec.PriorityClassName).To(Equal("high-priority-gpu"))

		Expect(k8sClient.Get(ctx, wsKey, ws)).To(Succeed())
		Expect(ws.Status.QuotaState).To(Equal(cremav1alpha1.QuotaStateActive))

		markPodRunningWithStatuses(ctx, podKey, []corev1.ContainerStatus{
			{
				Name:        "workspace",
				ContainerID: "containerd://kueue-1",
				State:       corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			},
		})
		runReconcileLoop(ctx, r, wsKey, 1)

		// Stop -> snapshot carries CheckpointMode=Auto.
		Expect(k8sClient.Get(ctx, wsKey, ws)).To(Succeed())
		ws.Spec.State = cremav1alpha1.StateStopped
		Expect(k8sClient.Update(ctx, ws)).To(Succeed())
		runReconcileLoop(ctx, r, wsKey, 1)

		snapKey := types.NamespacedName{Name: WorkspaceSnapshotName(wsName, 1), Namespace: "default"}
		var snap cremav1alpha1.WorkspaceSnapshot
		Expect(k8sClient.Get(ctx, snapKey, &snap)).To(Succeed())
		Expect(snap.Spec.CheckpointMode).To(Equal(string(cremav1alpha1.CheckpointModeAuto)))

		// Agent marks Captured -> Pod deleted, QuotaState immediately Released + QuotaReleased event.
		snap.Status.Phase = cremav1alpha1.SnapshotPhaseCaptured
		Expect(k8sClient.Status().Update(ctx, &snap)).To(Succeed())
		runReconcileLoop(ctx, r, wsKey, 1)

		Expect(k8sClient.Get(ctx, wsKey, ws)).To(Succeed())
		Expect(ws.Status.QuotaState).To(Equal(cremav1alpha1.QuotaStateReleased))

		foundQuotaEvent := false
		for len(recorder.Events) > 0 {
			ev := <-recorder.Events
			if strings.Contains(ev, "QuotaReleased") {
				foundQuotaEvent = true
			}
		}
		Expect(foundQuotaEvent).To(BeTrue(), "expected QuotaReleased event to be emitted")

		var deletingPod corev1.Pod
		if err := k8sClient.Get(ctx, podKey, &deletingPod); err == nil {
			Expect(k8sClient.Delete(ctx, &deletingPod, client.GracePeriodSeconds(0))).To(Succeed())
		}
	})

	It("applies KAI and Volcano gang scheduling metadata and RDMA/IB without overwriting user NCCL env", func() {
		replicas := int32(2)
		kaiWS := &cremav1alpha1.GPUWorkspace{
			ObjectMeta: metav1.ObjectMeta{Name: "kai-job", Namespace: "default"},
			Spec: cremav1alpha1.GPUWorkspaceSpec{
				Replicas: &replicas,
				Scheduling: &cremav1alpha1.WorkspaceSchedulingSpec{
					Backend:   cremav1alpha1.SchedulingBackendKAI,
					QueueName: "research-q",
					Gang: &cremav1alpha1.GangSchedulingSpec{
						Enabled:      true,
						PodGroupName: "custom-pg",
					},
				},
				Network: &cremav1alpha1.WorkspaceNetworkSpec{
					RDMA: &cremav1alpha1.RDMASpec{
						Enabled:           true,
						Count:             2,
						HostIPC:           true,
						NetworkAttachment: "ib-sriov-net",
						NCCLSocketIfname:  "ib0",
						InjectNCCLEnv:     true,
					},
				},
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "workspace",
								Image: "nvcr.io/nvidia/pytorch:24.09-py3",
								Env: []corev1.EnvVar{
									{Name: "NCCL_IB_DISABLE", Value: "1"},
								},
							},
						},
					},
				},
			},
		}

		pod := BuildWorkspacePodForRank(kaiWS, "nvcr.io/nvidia/pytorch:24.09-py3", "hash123", "", 1)
		Expect(pod.Name).To(Equal("kai-job-ws-1"))
		Expect(pod.Spec.SchedulerName).To(Equal("kai-scheduler"))
		Expect(pod.Labels).To(HaveKeyWithValue(labelKAIQueue, "research-q"))
		Expect(pod.Labels).To(HaveKeyWithValue(labelKAIPodGroupName, "custom-pg"))
		Expect(pod.Annotations).To(HaveKeyWithValue(annotationKAIPodGroupMinMember, "2"))
		Expect(pod.Annotations).To(HaveKeyWithValue(annotationMultusNetwork, "ib-sriov-net"))
		Expect(pod.Spec.HostIPC).To(BeTrue())
		Expect(pod.Spec.Hostname).To(Equal("kai-job-ws-1"))
		Expect(pod.Spec.Subdomain).To(Equal("kai-job-headless"))

		c := pod.Spec.Containers[0]
		reqQty := c.Resources.Requests[corev1.ResourceName(defaultRDMAResourceName)]
		limQty := c.Resources.Limits[corev1.ResourceName(defaultRDMAResourceName)]
		Expect(reqQty.Cmp(resource.MustParse("2"))).To(Equal(0))
		Expect(limQty.Cmp(resource.MustParse("2"))).To(Equal(0))
		Expect(c.SecurityContext).NotTo(BeNil())
		Expect(c.SecurityContext.Capabilities.Add).To(ContainElement(capIPCLock))

		envMap := map[string]string{}
		for _, e := range c.Env {
			envMap[e.Name] = e.Value
		}
		Expect(envMap).To(HaveKeyWithValue("NCCL_IB_DISABLE", "1"))
		Expect(envMap).To(HaveKeyWithValue("NCCL_SOCKET_IFNAME", "ib0"))
		Expect(envMap).To(HaveKeyWithValue("UCX_TLS", "rc,cuda_copy,cuda_ipc"))
		Expect(envMap).To(HaveKeyWithValue("CREMA_RANK", "1"))
		Expect(envMap).To(HaveKeyWithValue("CREMA_WORLD_SIZE", "2"))
		Expect(envMap).To(HaveKeyWithValue("CREMA_MASTER_ADDR", "kai-job-ws-0.kai-job-headless.default.svc.cluster.local"))

		volcanoWS := kaiWS.DeepCopy()
		volcanoWS.Name = "volcano-job"
		volcanoWS.Spec.Scheduling = &cremav1alpha1.WorkspaceSchedulingSpec{
			Backend:   cremav1alpha1.SchedulingBackendVolcano,
			QueueName: "default-vc",
		}
		vPod := BuildWorkspacePodForRank(volcanoWS, "img:v1", "hash456", "", 0)
		Expect(vPod.Spec.SchedulerName).To(Equal("volcano"))
		Expect(vPod.Annotations).To(HaveKeyWithValue(annotationVolcanoQueueName, "default-vc"))
		Expect(vPod.Annotations).To(HaveKeyWithValue(annotationVolcanoGroupName, "volcano-job"))

		// Multi-replica KAI workspace without explicit Gang block should also get gang labels.
		kaiImplicitWS := kaiWS.DeepCopy()
		kaiImplicitWS.Name = "kai-implicit"
		kaiImplicitWS.Spec.Scheduling = &cremav1alpha1.WorkspaceSchedulingSpec{
			Backend:   cremav1alpha1.SchedulingBackendKAI,
			QueueName: "research-q",
		}
		kaiImplicitPod := BuildWorkspacePodForRank(kaiImplicitWS, "img:v1", "hash789", "", 0)
		Expect(kaiImplicitPod.Labels).To(HaveKeyWithValue(labelKAIPodGroupName, "kai-implicit"))
		Expect(kaiImplicitPod.Annotations).To(HaveKeyWithValue(annotationKAIPodGroupMinMember, "2"))
	})

	It("creates headless service and indexed Pods for multi-replica workspace and deletes all on Captured", func() {
		replicas := int32(2)
		wsName := "test-gang-multi"
		wsKey := types.NamespacedName{Name: wsName, Namespace: "default"}
		svcKey := types.NamespacedName{Name: WorkspaceHeadlessServiceName(wsName), Namespace: "default"}
		pod0Key := types.NamespacedName{Name: "test-gang-multi-ws-0", Namespace: "default"}
		pod1Key := types.NamespacedName{Name: "test-gang-multi-ws-1", Namespace: "default"}

		ws := &cremav1alpha1.GPUWorkspace{
			ObjectMeta: metav1.ObjectMeta{Name: wsName, Namespace: "default"},
			Spec: cremav1alpha1.GPUWorkspaceSpec{
				State:    cremav1alpha1.StateRunning,
				Replicas: &replicas,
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
			Recorder:  record.NewFakeRecorder(16),
		}
		runReconcileLoop(ctx, r, wsKey, 2)

		var svc corev1.Service
		Expect(k8sClient.Get(ctx, svcKey, &svc)).To(Succeed())
		Expect(svc.Spec.ClusterIP).To(Equal(corev1.ClusterIPNone))

		var p0, p1 corev1.Pod
		Expect(k8sClient.Get(ctx, pod0Key, &p0)).To(Succeed())
		Expect(k8sClient.Get(ctx, pod1Key, &p1)).To(Succeed())

		markPodRunningWithStatuses(ctx, pod0Key, []corev1.ContainerStatus{
			{
				Name:        "workspace",
				ContainerID: "containerd://gang-r0",
				State:       corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			},
		})
		markPodRunningWithStatuses(ctx, pod1Key, []corev1.ContainerStatus{
			{
				Name:        "workspace",
				ContainerID: "containerd://gang-r1",
				State:       corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			},
		})
		runReconcileLoop(ctx, r, wsKey, 1)

		Expect(k8sClient.Get(ctx, wsKey, ws)).To(Succeed())
		Expect(ws.Status.Phase).To(Equal(cremav1alpha1.PhaseRunning))
		Expect(ws.Status.ReadyReplicas).To(Equal(int32(2)))

		// Stop snapshots rank 0 and deletes both pods on Captured.
		ws.Spec.State = cremav1alpha1.StateStopped
		Expect(k8sClient.Update(ctx, ws)).To(Succeed())
		runReconcileLoop(ctx, r, wsKey, 1)

		snapKey := types.NamespacedName{Name: WorkspaceSnapshotName(wsName, 1), Namespace: "default"}
		var snap cremav1alpha1.WorkspaceSnapshot
		Expect(k8sClient.Get(ctx, snapKey, &snap)).To(Succeed())
		Expect(snap.Spec.PodName).To(Equal("test-gang-multi-ws-0"))

		snap.Status.Phase = cremav1alpha1.SnapshotPhaseCaptured
		Expect(k8sClient.Status().Update(ctx, &snap)).To(Succeed())
		runReconcileLoop(ctx, r, wsKey, 1)

		for _, pk := range []types.NamespacedName{pod0Key, pod1Key} {
			var p corev1.Pod
			if err := k8sClient.Get(ctx, pk, &p); err == nil {
				Expect(p.DeletionTimestamp).NotTo(BeNil())
				Expect(k8sClient.Delete(ctx, &p, client.GracePeriodSeconds(0))).To(Succeed())
			}
		}

		Expect(k8sClient.Get(ctx, wsKey, ws)).To(Succeed())
		Expect(ws.Status.QuotaState).To(Equal(cremav1alpha1.QuotaStateReleased))
	})
})
