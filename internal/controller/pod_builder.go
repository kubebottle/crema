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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cremav1alpha1 "github.com/kubebottle/crema/api/v1alpha1"
)

const (
	labelWorkspaceName = "crema.kubebottle.io/workspace"
	labelTemplateHash  = "crema.kubebottle.io/template-hash"
	nodeHostnameKey    = "kubernetes.io/hostname"
)

// WorkspacePodName returns the deterministic Pod name for a GPUWorkspace.
func WorkspacePodName(wsName string) string {
	return fmt.Sprintf("%s-ws", wsName)
}

// WorkspacePVCName returns the StatefulSet-style PVC name for a volumeClaimTemplate.
func WorkspacePVCName(wsName, claimName string) string {
	return fmt.Sprintf("%s-%s", wsName, claimName)
}

// WorkspaceSnapshotName returns the deterministic WorkspaceSnapshot CR name for a revision.
func WorkspaceSnapshotName(wsName string, seq int64) string {
	return fmt.Sprintf("%s-rev-%d", wsName, seq)
}

// ComputeTemplateHash hashes spec.template while ignoring containers[0].image so
// base image immutability is checked separately from template mutations.
func ComputeTemplateHash(tpl corev1.PodTemplateSpec) (string, error) {
	cloned := tpl.DeepCopy()
	if len(cloned.Spec.Containers) > 0 {
		cloned.Spec.Containers[0].Image = ""
	}
	raw, err := json.Marshal(cloned)
	if err != nil {
		return "", fmt.Errorf("marshal template for hash: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8]), nil
}

// BuildWorkspacePod constructs the rank-0 workspace Pod from spec.template.
// For single-replica workspaces (default), the Pod name stays <ws>-ws for full
// backward compatibility.
func BuildWorkspacePod(
	ws *cremav1alpha1.GPUWorkspace,
	image, templateHash, pullSecretName string,
) *corev1.Pod {
	return BuildWorkspacePodForRank(ws, image, templateHash, pullSecretName, 0)
}

// BuildWorkspacePodForRank constructs the workspace Pod for the given rank index,
// enforcing RestartPolicyNever (so crashes trigger rootfs salvage rather than
// silent container resets), injecting optional pullSecretName, binding
// VolumeClaimTemplates, adding soft node affinity toward ws.Status.NodeName,
// wiring multi-replica DNS/rank env vars when replicas > 1, and applying
// scheduling (Kueue / KAI / Volcano) and RDMA / InfiniBand decorators.
func BuildWorkspacePodForRank(
	ws *cremav1alpha1.GPUWorkspace,
	image, templateHash, pullSecretName string,
	rank int32,
) *corev1.Pod {
	replicas := effectiveReplicas(ws)

	labels := make(map[string]string, len(ws.Spec.Template.Labels)+3)
	for k, v := range ws.Spec.Template.Labels {
		labels[k] = v
	}
	labels[labelWorkspaceName] = ws.Name
	labels[labelTemplateHash] = templateHash

	annotations := make(map[string]string, len(ws.Spec.Template.Annotations))
	for k, v := range ws.Spec.Template.Annotations {
		annotations[k] = v
	}

	podSpec := ws.Spec.Template.Spec.DeepCopy()
	if len(podSpec.Containers) > 0 {
		podSpec.Containers[0].Image = image
	}
	// Enforce RestartPolicyNever so OOM/crash preserves the exited container's
	// writable layer for automatic CrashRecovery snapshotting.
	podSpec.RestartPolicy = corev1.RestartPolicyNever

	if pullSecretName != "" && !hasPullSecret(podSpec.ImagePullSecrets, pullSecretName) {
		podSpec.ImagePullSecrets = append(podSpec.ImagePullSecrets, corev1.LocalObjectReference{
			Name: pullSecretName,
		})
	}

	existingVols := make(map[string]bool, len(podSpec.Volumes))
	for _, v := range podSpec.Volumes {
		existingVols[v.Name] = true
	}
	for _, vct := range ws.Spec.VolumeClaimTemplates {
		if existingVols[vct.Metadata.Name] {
			continue
		}
		podSpec.Volumes = append(podSpec.Volumes, corev1.Volume{
			Name: vct.Metadata.Name,
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: WorkspacePVCName(ws.Name, vct.Metadata.Name),
				},
			},
		})
	}

	if ws.Status.NodeName != "" {
		injectSoftNodeAffinity(podSpec, ws.Status.NodeName)
	}

	podName := WorkspacePodNameForRank(ws.Name, replicas, rank)
	if replicas > 1 {
		headlessSvc := WorkspaceHeadlessServiceName(ws.Name)
		podSpec.Hostname = podName
		podSpec.Subdomain = headlessSvc
		labels[labelRankKey] = strconv.Itoa(int(rank))
		if len(podSpec.Containers) > 0 {
			masterAddr := fmt.Sprintf("%s.%s.%s.svc.cluster.local",
				WorkspacePodNameForRank(ws.Name, replicas, 0), headlessSvc, ws.Namespace)
			setEnvIfMissing(&podSpec.Containers[0], "CREMA_RANK", strconv.Itoa(int(rank)))
			setEnvIfMissing(&podSpec.Containers[0], "CREMA_WORLD_SIZE", strconv.Itoa(int(replicas)))
			setEnvIfMissing(&podSpec.Containers[0], "CREMA_MASTER_ADDR", masterAddr)
		}
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        podName,
			Namespace:   ws.Namespace,
			Labels:      labels,
			Annotations: annotations,
		},
		Spec: *podSpec,
	}

	applySchedulingSpec(ws, pod)
	applyNetworkSpec(ws, pod)

	return pod
}

func hasPullSecret(list []corev1.LocalObjectReference, name string) bool {
	for _, ref := range list {
		if ref.Name == name {
			return true
		}
	}
	return false
}

func injectSoftNodeAffinity(podSpec *corev1.PodSpec, nodeName string) {
	term := corev1.PreferredSchedulingTerm{
		Weight: 100,
		Preference: corev1.NodeSelectorTerm{
			MatchExpressions: []corev1.NodeSelectorRequirement{
				{
					Key:      nodeHostnameKey,
					Operator: corev1.NodeSelectorOpIn,
					Values:   []string{nodeName},
				},
			},
		},
	}
	if podSpec.Affinity == nil {
		podSpec.Affinity = &corev1.Affinity{}
	}
	if podSpec.Affinity.NodeAffinity == nil {
		podSpec.Affinity.NodeAffinity = &corev1.NodeAffinity{}
	}
	podSpec.Affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution = append(
		podSpec.Affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution,
		term,
	)
}
