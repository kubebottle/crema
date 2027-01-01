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
	"fmt"
	"log"
	"strings"
	"sync"
	"syscall"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/diff"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/errdefs"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

const (
	k8sNamespace       = "k8s.io"
	labelPodUID        = "io.kubernetes.pod.uid"
	labelPodName       = "io.kubernetes.pod.name"
	labelPodNamespace  = "io.kubernetes.pod.namespace"
	labelContainerName = "io.kubernetes.container.name"
	defaultGracePeriod = 10 * time.Second
)

type refCountedMutex struct {
	mu   sync.Mutex
	refs int
}

// ContainerdCommitter interacts with containerd over its UNIX socket to stop
// containers cleanly (or inspect already-stopped containers), extract filtered
// rootfs deltas via DiffService.Compare, and push incremental OCI images.
type ContainerdCommitter struct {
	client *containerd.Client

	mu             sync.Mutex
	containerLocks map[string]*refCountedMutex
}

// NewContainerdCommitter connects to the given containerd socket path.
func NewContainerdCommitter(socketPath string) (*ContainerdCommitter, error) {
	cli, err := containerd.New(socketPath)
	if err != nil {
		return nil, fmt.Errorf("connect containerd %s: %w", socketPath, err)
	}
	return &ContainerdCommitter{
		client:         cli,
		containerLocks: make(map[string]*refCountedMutex),
	}, nil
}

// Close closes the underlying containerd client connection.
func (c *ContainerdCommitter) Close() error {
	if c.client == nil {
		return nil
	}
	return c.client.Close()
}

func (c *ContainerdCommitter) lockContainer(containerID string) func() {
	c.mu.Lock()
	entry, ok := c.containerLocks[containerID]
	if !ok {
		entry = &refCountedMutex{}
		c.containerLocks[containerID] = entry
	}
	entry.refs++
	c.mu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		c.mu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(c.containerLocks, containerID)
		}
		c.mu.Unlock()
	}
}

// CommitParams describes a container stop-then-commit request.
type CommitParams struct {
	SnapshotUID      string
	WorkspaceUID     string
	Revision         int64
	Namespace        string
	PodName          string
	PodUID           string
	ContainerName    string
	ContainerID      string
	ParentImageRef   string
	TargetRepository string
	TargetTag        string
	Compression      string
	PlainHTTP        bool
	InsecureSkipTLS  bool
	DockerConfigJSON []byte
	GracePeriod      time.Duration
}

// CommitOutcome describes the result of committing and pushing a container delta.
type CommitOutcome struct {
	ImageRef       string
	ImageDigest    string
	LayerDigest    string
	LayerSizeBytes int64
	DiffSummary    string
	FilteredCount  int
	Reused         bool
}

// CommitContainer implements stop-then-commit: if the container task is still
// running (or paused), it sends SIGTERM (with SIGKILL fallback after GracePeriod)
// and waits for complete exit. Already-stopped/crashed containers are committed
// directly without signaling. Once quiescent, it computes the diff against the
// parent snapshot, strips runtime/mount artifacts, asserts parent ChainID, and
// pushes the incremental OCI image.
func (c *ContainerdCommitter) CommitContainer(ctx context.Context, p CommitParams) (CommitOutcome, error) {
	started := time.Now()
	containerID := strings.TrimPrefix(p.ContainerID, "containerd://")
	if containerID == "" {
		return CommitOutcome{}, fmt.Errorf("container_id is required")
	}

	unlock := c.lockContainer(containerID)
	defer unlock()

	ctx = namespaces.WithNamespace(ctx, k8sNamespace)

	ctr, err := c.client.LoadContainer(ctx, containerID)
	if err != nil {
		return CommitOutcome{}, fmt.Errorf("load container %s: %w", containerID, err)
	}
	info, err := ctr.Info(ctx)
	if err != nil {
		return CommitOutcome{}, fmt.Errorf("container info %s: %w", containerID, err)
	}
	if err := validateContainerIdentity(info.Labels, p); err != nil {
		return CommitOutcome{}, err
	}

	mountDests := extractMountDestinations(ctx, ctr)
	grace := p.GracePeriod
	if grace <= 0 {
		grace = defaultGracePeriod
	}
	if err := stopContainerTask(ctx, ctr, containerID, grace); err != nil {
		return CommitOutcome{}, err
	}

	sn := c.client.SnapshotService(info.Snapshotter)
	stat, err := sn.Stat(ctx, info.SnapshotKey)
	if err != nil {
		return CommitOutcome{}, fmt.Errorf("stat snapshot %s: %w", info.SnapshotKey, err)
	}

	parentImageRef := p.ParentImageRef
	if parentImageRef == "" {
		parentImageRef = info.Image
	}

	viewKey := fmt.Sprintf("crema-view-%s-%d", p.SnapshotUID, time.Now().UnixNano())
	lowerMounts, err := sn.View(ctx, viewKey, stat.Parent)
	if err != nil {
		return CommitOutcome{}, fmt.Errorf("create parent snapshot view: %w", err)
	}
	defer func() {
		rmCtx, cancel := context.WithTimeout(namespaces.WithNamespace(context.Background(), k8sNamespace), 10*time.Second)
		defer cancel()
		_ = sn.Remove(rmCtx, viewKey)
	}()

	upperMounts, err := sn.Mounts(ctx, info.SnapshotKey)
	if err != nil {
		return CommitOutcome{}, fmt.Errorf("get active snapshot mounts: %w", err)
	}

	diffDesc, err := c.client.DiffService().Compare(
		ctx,
		lowerMounts,
		upperMounts,
		diff.WithMediaType(ocispec.MediaTypeImageLayer),
	)
	if err != nil {
		return CommitOutcome{}, fmt.Errorf("containerd diff.Compare: %w", err)
	}
	defer func() {
		delCtx, cancel := context.WithTimeout(namespaces.WithNamespace(context.Background(), k8sNamespace), 10*time.Second)
		defer cancel()
		_ = c.client.ContentStore().Delete(delCtx, diffDesc.Digest)
	}()

	ra, err := c.client.ContentStore().ReaderAt(ctx, diffDesc)
	if err != nil {
		return CommitOutcome{}, fmt.Errorf("open diff content reader: %w", err)
	}
	defer func() { _ = ra.Close() }()

	layer, stats, err := BuildFilteredDeltaLayer(content.NewReader(ra), p.Compression, TarFilterOptions{
		MountDestinations:     mountDests,
		StripRuntimeArtifacts: true,
	})
	if err != nil {
		return CommitOutcome{}, fmt.Errorf("build delta layer: %w", err)
	}
	defer func() { _ = layer.Cleanup() }()

	annotations := map[string]string{
		AnnotationSnapshotUID:  p.SnapshotUID,
		AnnotationWorkspaceUID: p.WorkspaceUID,
		AnnotationRevision:     fmt.Sprintf("%d", p.Revision),
	}
	pushRes, err := PushIncrementalImage(ctx, PushOptions{
		ParentImageRef:        parentImageRef,
		TargetRepository:      p.TargetRepository,
		TargetTag:             p.TargetTag,
		PlainHTTP:             p.PlainHTTP,
		InsecureSkipTLSVerify: p.InsecureSkipTLS,
		DockerConfigJSON:      p.DockerConfigJSON,
		ExpectedParentChainID: stat.Parent,
		Annotations:           annotations,
		HistoryComment:        fmt.Sprintf("crema snapshot rev-%d (%s/%s)", p.Revision, p.Namespace, p.PodName),
	}, layer)
	if err != nil {
		return CommitOutcome{}, fmt.Errorf("push incremental image: %w", err)
	}

	log.Printf("committed container=%s pod=%s/%s digest=%s size=%dB filtered=%d reused=%v diff=%q elapsed=%s",
		containerID[:min(12, len(containerID))], p.Namespace, p.PodName, pushRes.ImageDigest,
		pushRes.LayerSizeBytes, layer.FilteredCount(), pushRes.Reused, stats.String(), time.Since(started).Round(time.Millisecond))

	return CommitOutcome{
		ImageRef:       pushRes.ImageRef,
		ImageDigest:    pushRes.ImageDigest,
		LayerDigest:    pushRes.LayerDigest,
		LayerSizeBytes: pushRes.LayerSizeBytes,
		DiffSummary:    stats.String(),
		FilteredCount:  layer.FilteredCount(),
		Reused:         pushRes.Reused,
	}, nil
}

func stopContainerTask(ctx context.Context, ctr containerd.Container, containerID string, grace time.Duration) error {
	task, err := ctr.Task(ctx, nil)
	if err != nil {
		if errdefs.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("lookup task %s: %w", containerID, err)
	}
	st, err := task.Status(ctx)
	if err != nil {
		if errdefs.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("task status %s: %w", containerID, err)
	}
	if st.Status == containerd.Stopped || st.Status == containerd.Created {
		return nil
	}

	exitCh, err := task.Wait(ctx)
	if err != nil {
		return fmt.Errorf("wait task %s: %w", containerID, err)
	}
	if st.Status == containerd.Paused {
		_ = task.Resume(ctx)
	}
	if err := task.Kill(ctx, syscall.SIGTERM); err != nil && !errdefs.IsNotFound(err) {
		return fmt.Errorf("SIGTERM task %s: %w", containerID, err)
	}

	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-exitCh:
		return nil
	case <-timer.C:
		log.Printf("container %s did not exit within %s after SIGTERM, sending SIGKILL", containerID, grace)
		if err := task.Kill(ctx, syscall.SIGKILL); err != nil && !errdefs.IsNotFound(err) {
			return fmt.Errorf("SIGKILL task %s: %w", containerID, err)
		}
		select {
		case <-exitCh:
			return nil
		case <-time.After(10 * time.Second):
			return fmt.Errorf("timed out waiting for container %s to stop after SIGKILL", containerID)
		case <-ctx.Done():
			return ctx.Err()
		}
	case <-ctx.Done():
		return ctx.Err()
	}
}

func extractMountDestinations(ctx context.Context, ctr containerd.Container) []string {
	spec, err := ctr.Spec(ctx)
	if err != nil || spec == nil {
		return nil
	}
	dests := make([]string, 0, len(spec.Mounts))
	for _, m := range spec.Mounts {
		if m.Destination != "" && m.Destination != "/" {
			dests = append(dests, m.Destination)
		}
	}
	return dests
}

func validateContainerIdentity(labels map[string]string, p CommitParams) error {
	if p.PodUID != "" {
		if got := labels[labelPodUID]; got != p.PodUID {
			return fmt.Errorf("pod UID mismatch: expected %q, got %q", p.PodUID, got)
		}
	}
	if p.Namespace != "" {
		if got := labels[labelPodNamespace]; got != p.Namespace {
			return fmt.Errorf("pod namespace mismatch: expected %q, got %q", p.Namespace, got)
		}
	}
	if p.PodName != "" {
		if got := labels[labelPodName]; got != p.PodName {
			return fmt.Errorf("pod name mismatch: expected %q, got %q", p.PodName, got)
		}
	}
	if p.ContainerName != "" {
		if got := labels[labelContainerName]; got != p.ContainerName {
			return fmt.Errorf("container name mismatch: expected %q, got %q", p.ContainerName, got)
		}
	}
	return nil
}
