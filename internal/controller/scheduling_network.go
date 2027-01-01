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
	"fmt"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	cremav1alpha1 "github.com/kubebottle/crema/api/v1alpha1"
)

const (
	labelRankKey = "crema.kubebottle.io/rank"

	// Kueue labels and annotations.
	labelKueueQueueName            = "kueue.x-k8s.io/queue-name"
	labelKueuePodGroupName         = "kueue.x-k8s.io/pod-group-name"
	annotationKueuePodGroupTotal   = "kueue.x-k8s.io/pod-group-total-count"
	annotationKueuePodGroupFastAdm = "kueue.x-k8s.io/pod-group-fast-admission"

	// KAI Scheduler defaults, labels, and annotations.
	schedulerNameKAI               = "kai-scheduler"
	labelKAIQueue                  = "kai.scheduler/queue"
	labelKAIPodGroupName           = "pod-group-name"
	annotationKAIPodGroupMinMember = "kai.scheduler/pod-group-min-member"

	// Volcano defaults and annotations.
	schedulerNameVolcano       = "volcano"
	annotationVolcanoGroupName = "scheduling.volcano.sh/group-name"
	annotationVolcanoQueueName = "scheduling.volcano.sh/queue-name"

	// RDMA / InfiniBand defaults and annotations.
	defaultRDMAResourceName = "rdma/rdma_shared_device_a"
	defaultRDMACount        = int32(1)
	annotationMultusNetwork = "k8s.v1.cni.cncf.io/networks"
	capIPCLock              = corev1.Capability("IPC_LOCK")
)

func effectiveReplicas(ws *cremav1alpha1.GPUWorkspace) int32 {
	if ws.Spec.Replicas == nil || *ws.Spec.Replicas < 1 {
		return 1
	}
	return *ws.Spec.Replicas
}

// WorkspacePodNameForRank returns "<ws>-ws" when replicas <= 1 (backward compatible)
// and "<ws>-ws-<rank>" when replicas > 1.
func WorkspacePodNameForRank(wsName string, replicas, rank int32) string {
	if replicas <= 1 {
		return WorkspacePodName(wsName)
	}
	return fmt.Sprintf("%s-ws-%d", wsName, rank)
}

// WorkspaceHeadlessServiceName returns the headless Service name used for multi-replica DNS.
func WorkspaceHeadlessServiceName(wsName string) string {
	return fmt.Sprintf("%s-headless", wsName)
}

func buildHeadlessService(ws *cremav1alpha1.GPUWorkspace) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      WorkspaceHeadlessServiceName(ws.Name),
			Namespace: ws.Namespace,
			Labels: map[string]string{
				labelWorkspaceName: ws.Name,
			},
		},
		Spec: corev1.ServiceSpec{
			ClusterIP:                corev1.ClusterIPNone,
			PublishNotReadyAddresses: true,
			Selector: map[string]string{
				labelWorkspaceName: ws.Name,
			},
			Ports: []corev1.ServicePort{
				{
					Name:       "headless",
					Port:       1,
					TargetPort: intstr.FromInt32(1),
				},
			},
		},
	}
}

func applySchedulingSpec(ws *cremav1alpha1.GPUWorkspace, pod *corev1.Pod) {
	sched := ws.Spec.Scheduling
	if sched == nil {
		return
	}
	if pod.Labels == nil {
		pod.Labels = map[string]string{}
	}
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	if sched.PriorityClassName != "" {
		pod.Spec.PriorityClassName = sched.PriorityClassName
	}

	replicas := effectiveReplicas(ws)
	gangExplicit := sched.Gang != nil && sched.Gang.Enabled
	gangActive := gangExplicit || replicas > 1

	podGroupName := ws.Name
	if sched.Gang != nil && sched.Gang.PodGroupName != "" {
		podGroupName = sched.Gang.PodGroupName
	}
	minMember := replicas
	if sched.Gang != nil && sched.Gang.MinMember > 0 {
		minMember = sched.Gang.MinMember
	}

	switch sched.Backend {
	case cremav1alpha1.SchedulingBackendKueue:
		if sched.QueueName != "" {
			pod.Labels[labelKueueQueueName] = sched.QueueName
		}
		if sched.SchedulerName != "" {
			pod.Spec.SchedulerName = sched.SchedulerName
		}
		if gangActive {
			pod.Labels[labelKueuePodGroupName] = podGroupName
			pod.Annotations[annotationKueuePodGroupTotal] = strconv.Itoa(int(minMember))
			pod.Annotations[annotationKueuePodGroupFastAdm] = "true"
		}
	case cremav1alpha1.SchedulingBackendKAI:
		if sched.SchedulerName != "" {
			pod.Spec.SchedulerName = sched.SchedulerName
		} else {
			pod.Spec.SchedulerName = schedulerNameKAI
		}
		if sched.QueueName != "" {
			pod.Labels[labelKAIQueue] = sched.QueueName
		}
		if gangExplicit {
			pod.Labels[labelKAIPodGroupName] = podGroupName
			pod.Annotations[annotationKAIPodGroupMinMember] = strconv.Itoa(int(minMember))
		}
	case cremav1alpha1.SchedulingBackendVolcano:
		if sched.SchedulerName != "" {
			pod.Spec.SchedulerName = sched.SchedulerName
		} else {
			pod.Spec.SchedulerName = schedulerNameVolcano
		}
		if sched.QueueName != "" {
			pod.Annotations[annotationVolcanoQueueName] = sched.QueueName
		}
		if gangActive {
			pod.Annotations[annotationVolcanoGroupName] = podGroupName
		}
	default:
		if sched.SchedulerName != "" {
			pod.Spec.SchedulerName = sched.SchedulerName
		}
	}
}

func applyNetworkSpec(ws *cremav1alpha1.GPUWorkspace, pod *corev1.Pod) {
	if ws.Spec.Network == nil || ws.Spec.Network.RDMA == nil || !ws.Spec.Network.RDMA.Enabled {
		return
	}
	rdma := ws.Spec.Network.RDMA
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	if rdma.HostIPC {
		pod.Spec.HostIPC = true
	}
	if rdma.NetworkAttachment != "" {
		pod.Annotations[annotationMultusNetwork] = rdma.NetworkAttachment
	}
	if len(pod.Spec.Containers) == 0 {
		return
	}

	c := &pod.Spec.Containers[0]
	resName := rdma.ResourceName
	if resName == "" {
		resName = defaultRDMAResourceName
	}
	count := rdma.Count
	if count < 1 {
		count = defaultRDMACount
	}
	qty := resource.NewQuantity(int64(count), resource.DecimalSI)
	if c.Resources.Requests == nil {
		c.Resources.Requests = corev1.ResourceList{}
	}
	if c.Resources.Limits == nil {
		c.Resources.Limits = corev1.ResourceList{}
	}
	c.Resources.Requests[corev1.ResourceName(resName)] = *qty
	c.Resources.Limits[corev1.ResourceName(resName)] = *qty

	ipcLock := true
	if rdma.IPCLock != nil {
		ipcLock = *rdma.IPCLock
	}
	if ipcLock {
		addCapability(c, capIPCLock)
	}

	if rdma.InjectNCCLEnv {
		setEnvIfMissing(c, "NCCL_IB_DISABLE", "0")
		if rdma.NCCLSocketIfname != "" {
			setEnvIfMissing(c, "NCCL_SOCKET_IFNAME", rdma.NCCLSocketIfname)
		}
		setEnvIfMissing(c, "UCX_TLS", "rc,cuda_copy,cuda_ipc")
	}
}

func addCapability(c *corev1.Container, capName corev1.Capability) {
	if c.SecurityContext == nil {
		c.SecurityContext = &corev1.SecurityContext{}
	}
	if c.SecurityContext.Capabilities == nil {
		c.SecurityContext.Capabilities = &corev1.Capabilities{}
	}
	for _, existing := range c.SecurityContext.Capabilities.Add {
		if existing == capName {
			return
		}
	}
	c.SecurityContext.Capabilities.Add = append(c.SecurityContext.Capabilities.Add, capName)
}

func setEnvIfMissing(c *corev1.Container, name, value string) {
	for _, existing := range c.Env {
		if existing.Name == name {
			return
		}
	}
	c.Env = append(c.Env, corev1.EnvVar{Name: name, Value: value})
}
