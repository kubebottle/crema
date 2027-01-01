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
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/diff"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/errdefs"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

const (
	k8sNamespace       = "k8s.io"
	labelPodUID        = "io.kubernetes.pod.uid"
	labelPodName       = "io.kubernetes.pod.name"
	labelPodNamespace  = "io.kubernetes.pod.namespace"
	labelContainerName = "io.kubernetes.container.name"
	defaultGracePeriod = 10 * time.Second
	// DefaultMinFreeBytes guards against filling the node root/staging disk during delta capture.
	DefaultMinFreeBytes uint64 = 256 * 1024 * 1024
)

type refCountedMutex struct {
	mu   sync.Mutex
	refs int
}

// ContainerdCommitter interacts with containerd over its UNIX socket to run
// two-phase stop-then-commit snapshots:
//   - Phase 1 (CaptureContainer): stop container, diff (with optional base rebase),
//     filter runtime/mount/NVIDIA artifacts, and persist compressed delta to StagingDir.
//   - Phase 2 (PublishStaged): prefer local containerd ContentStore parent image,
//     fall back to remote registry with merged credentials, push idempotently, and clean staging.
type ContainerdCommitter struct {
	client       *containerd.Client
	StagingDir   string
	MinFreeBytes uint64

	mu             sync.Mutex
	containerLocks map[string]*refCountedMutex
}

// NewContainerdCommitter connects to the given containerd socket path.
func NewContainerdCommitter(socketPath, stagingDir string, minFreeBytes uint64) (*ContainerdCommitter, error) {
	cli, err := containerd.New(socketPath)
	if err != nil {
		return nil, fmt.Errorf("connect containerd %s: %w", socketPath, err)
	}
	if stagingDir == "" {
		stagingDir = os.TempDir()
	}
	if minFreeBytes == 0 {
		minFreeBytes = DefaultMinFreeBytes
	}
	return &ContainerdCommitter{
		client:         cli,
		StagingDir:     stagingDir,
		MinFreeBytes:   minFreeBytes,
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

// CheckDiskSpace verifies that dir (or its closest existing parent) has at least minFreeBytes available.
func CheckDiskSpace(dir string, minFreeBytes uint64) error {
	target := dir
	for target != "" && target != "/" {
		if _, err := os.Stat(target); err == nil {
			break
		}
		target = filepath.Dir(target)
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(target, &st); err != nil {
		return fmt.Errorf("statfs %s: %w", target, err)
	}
	free := st.Bavail * uint64(st.Bsize)
	if free < minFreeBytes {
		return fmt.Errorf("insufficient disk space in %s: %d bytes free, require at least %d", target, free, minFreeBytes)
	}
	return nil
}

// CommitParams describes a container stop-then-commit snapshot request.
type CommitParams struct {
	SnapshotUID           string
	WorkspaceUID          string
	Revision              int64
	Namespace             string
	PodName               string
	PodUID                string
	ContainerName         string
	ContainerID           string
	ParentImageRef        string
	BaseImageRef          string
	BaseChainID           string
	Rebase                bool
	TargetRepository      string
	TargetTag             string
	Compression           string
	PlainHTTP             bool
	InsecureSkipTLS       bool
	DockerConfigJSON      []byte
	BaseDockerConfigJSONs [][]byte
	GracePeriod           time.Duration
}

// CaptureOutcome describes the result of Phase 1 (durable local delta capture).
type CaptureOutcome struct {
	StagingPath         string
	LayerDigest         string
	LayerSizeBytes      int64
	DiffSummary         string
	FilteredCount       int
	ObservedBaseChainID string
	Rebased             bool
}

// CommitOutcome describes the final result of Phase 2 (OCI image publication).
type CommitOutcome struct {
	ImageRef            string
	ImageDigest         string
	LayerDigest         string
	LayerSizeBytes      int64
	DiffSummary         string
	FilteredCount       int
	ObservedBaseChainID string
	Rebased             bool
	Reused              bool
	LocalParentHit      bool
}

// CaptureContainer stops the container (if running), checks staging disk space,
// captures a filtered delta layer (optionally rebasing against BaseChainID when
// present locally), writes the compressed layer + metadata sidecar to StagingDir,
// and deletes containerd's temporary uncompressed diff blob before returning.
func (c *ContainerdCommitter) CaptureContainer(ctx context.Context, p CommitParams) (CaptureOutcome, error) {
	started := time.Now()
	containerID := strings.TrimPrefix(p.ContainerID, "containerd://")
	if containerID == "" {
		return CaptureOutcome{}, fmt.Errorf("container_id is required")
	}

	if err := os.MkdirAll(c.StagingDir, 0o755); err != nil {
		return CaptureOutcome{}, fmt.Errorf("ensure staging dir %s: %w", c.StagingDir, err)
	}
	if err := CheckDiskSpace(c.StagingDir, c.MinFreeBytes); err != nil {
		return CaptureOutcome{}, err
	}

	unlock := c.lockContainer(containerID)
	defer unlock()

	ctx = namespaces.WithNamespace(ctx, k8sNamespace)

	ctr, err := c.client.LoadContainer(ctx, containerID)
	if err != nil {
		return CaptureOutcome{}, fmt.Errorf("load container %s: %w", containerID, err)
	}
	info, err := ctr.Info(ctx)
	if err != nil {
		return CaptureOutcome{}, fmt.Errorf("container info %s: %w", containerID, err)
	}
	if err := validateContainerIdentity(info.Labels, p); err != nil {
		return CaptureOutcome{}, err
	}

	mountDests := extractMountDestinations(ctx, ctr)
	grace := p.GracePeriod
	if grace <= 0 {
		grace = defaultGracePeriod
	}
	if err := stopContainerTask(ctx, ctr, containerID, grace); err != nil {
		return CaptureOutcome{}, err
	}

	sn := c.client.SnapshotService(info.Snapshotter)
	stat, err := sn.Stat(ctx, info.SnapshotKey)
	if err != nil {
		return CaptureOutcome{}, fmt.Errorf("stat snapshot %s: %w", info.SnapshotKey, err)
	}

	lowerSnapshot := stat.Parent
	effectiveParentImage := p.ParentImageRef
	if effectiveParentImage == "" {
		effectiveParentImage = info.Image
	}
	observedBaseChainID := p.BaseChainID
	if observedBaseChainID == "" {
		observedBaseChainID = stat.Parent
	}
	rebased := false
	if p.Rebase && p.BaseChainID != "" && p.BaseImageRef != "" {
		if _, statErr := sn.Stat(ctx, p.BaseChainID); statErr == nil {
			lowerSnapshot = p.BaseChainID
			effectiveParentImage = p.BaseImageRef
			rebased = true
		} else {
			log.Printf("base snapshot %s not found locally, falling back to incremental diff for %s", p.BaseChainID, p.SnapshotUID)
		}
	}

	viewKey := fmt.Sprintf("crema-view-%s-%d", p.SnapshotUID, time.Now().UnixNano())
	lowerMounts, err := sn.View(ctx, viewKey, lowerSnapshot)
	if err != nil {
		return CaptureOutcome{}, fmt.Errorf("create lower snapshot view: %w", err)
	}
	defer func() {
		rmCtx, cancel := context.WithTimeout(namespaces.WithNamespace(context.Background(), k8sNamespace), 10*time.Second)
		defer cancel()
		_ = sn.Remove(rmCtx, viewKey)
	}()

	upperMounts, err := sn.Mounts(ctx, info.SnapshotKey)
	if err != nil {
		return CaptureOutcome{}, fmt.Errorf("get active snapshot mounts: %w", err)
	}

	diffDesc, err := c.client.DiffService().Compare(
		ctx,
		lowerMounts,
		upperMounts,
		diff.WithMediaType(ocispec.MediaTypeImageLayer),
	)
	if err != nil {
		return CaptureOutcome{}, fmt.Errorf("containerd diff.Compare: %w", err)
	}
	defer func() {
		delCtx, cancel := context.WithTimeout(namespaces.WithNamespace(context.Background(), k8sNamespace), 10*time.Second)
		defer cancel()
		_ = c.client.ContentStore().Delete(delCtx, diffDesc.Digest)
	}()

	ra, err := c.client.ContentStore().ReaderAt(ctx, diffDesc)
	if err != nil {
		return CaptureOutcome{}, fmt.Errorf("open diff content reader: %w", err)
	}
	defer func() { _ = ra.Close() }()

	fileName := fmt.Sprintf("%s.layer", p.SnapshotUID)
	layer, stats, err := BuildFilteredDeltaLayerToDir(content.NewReader(ra), p.Compression, TarFilterOptions{
		MountDestinations:     mountDests,
		StripRuntimeArtifacts: true,
	}, c.StagingDir, fileName)
	if err != nil {
		return CaptureOutcome{}, fmt.Errorf("build staged delta layer: %w", err)
	}

	dHash, _ := layer.Digest()
	diffHash, _ := layer.DiffID()
	mt, _ := layer.MediaType()
	size, _ := layer.Size()
	meta := StagedLayerMeta{
		Digest:                dHash.String(),
		DiffID:                diffHash.String(),
		Size:                  size,
		MediaType:             string(mt),
		Compression:           layer.compression,
		DiffSummary:           stats.String(),
		FilteredCount:         layer.FilteredCount(),
		EffectiveParentImage:  effectiveParentImage,
		ExpectedParentChainID: lowerSnapshot,
		ObservedBaseChainID:   observedBaseChainID,
		Rebased:               rebased,
	}
	if err := writeStagedMeta(layer.path+".json", meta); err != nil {
		_ = layer.Cleanup()
		return CaptureOutcome{}, err
	}

	log.Printf("captured container=%s pod=%s/%s size=%dB filtered=%d rebased=%v diff=%q elapsed=%s",
		containerID[:min(12, len(containerID))], p.Namespace, p.PodName,
		size, layer.FilteredCount(), rebased, stats.String(), time.Since(started).Round(time.Millisecond))

	return CaptureOutcome{
		StagingPath:         layer.path,
		LayerDigest:         dHash.String(),
		LayerSizeBytes:      size,
		DiffSummary:         stats.String(),
		FilteredCount:       layer.FilteredCount(),
		ObservedBaseChainID: observedBaseChainID,
		Rebased:             rebased,
	}, nil
}

// PublishStaged executes Phase 2: loads the staged compressed delta, resolves the
// parent image from containerd's local ContentStore first (falling back to remote
// registry with merged credentials), pushes idempotently, and cleans up staging files.
func (c *ContainerdCommitter) PublishStaged(ctx context.Context, p CommitParams, stagingPath string) (CommitOutcome, error) {
	started := time.Now()
	meta, err := readStagedMeta(stagingPath + ".json")
	if err != nil {
		return CommitOutcome{}, err
	}
	layer, err := LoadStagedDeltaLayer(stagingPath, meta)
	if err != nil {
		return CommitOutcome{}, err
	}

	ctx = namespaces.WithNamespace(ctx, k8sNamespace)
	platform := v1.Platform{OS: runtime.GOOS, Architecture: runtime.GOARCH}

	var localParent v1.Image
	if lp, lpErr := LoadLocalParentImage(ctx, c.client, meta.EffectiveParentImage, platform); lpErr == nil {
		localParent = lp
	} else {
		log.Printf("local ContentStore miss for %q (%v); falling back to remote registry", meta.EffectiveParentImage, lpErr)
	}

	annotations := map[string]string{
		AnnotationSnapshotUID:  p.SnapshotUID,
		AnnotationWorkspaceUID: p.WorkspaceUID,
		AnnotationRevision:     fmt.Sprintf("%d", p.Revision),
	}
	pushRes, err := PushIncrementalImage(ctx, PushOptions{
		ParentImageRef:        meta.EffectiveParentImage,
		LocalParentImage:      localParent,
		TargetRepository:      p.TargetRepository,
		TargetTag:             p.TargetTag,
		PlainHTTP:             p.PlainHTTP,
		InsecureSkipTLSVerify: p.InsecureSkipTLS,
		DockerConfigJSON:      p.DockerConfigJSON,
		BaseDockerConfigJSONs: p.BaseDockerConfigJSONs,
		Platform:              &platform,
		ExpectedParentChainID: meta.ExpectedParentChainID,
		Annotations:           annotations,
		HistoryComment:        fmt.Sprintf("crema snapshot rev-%d (%s/%s)", p.Revision, p.Namespace, p.PodName),
	}, layer)
	if err != nil {
		return CommitOutcome{}, fmt.Errorf("push incremental image: %w", err)
	}

	// Only remove staging artifacts after successful publication.
	_ = os.Remove(stagingPath)
	_ = os.Remove(stagingPath + ".json")

	log.Printf("published snapshot=%s pod=%s/%s digest=%s size=%dB localParent=%v rebased=%v reused=%v elapsed=%s",
		p.SnapshotUID, p.Namespace, p.PodName, pushRes.ImageDigest, pushRes.LayerSizeBytes,
		localParent != nil, meta.Rebased, pushRes.Reused, time.Since(started).Round(time.Millisecond))

	return CommitOutcome{
		ImageRef:            pushRes.ImageRef,
		ImageDigest:         pushRes.ImageDigest,
		LayerDigest:         pushRes.LayerDigest,
		LayerSizeBytes:      pushRes.LayerSizeBytes,
		DiffSummary:         meta.DiffSummary,
		FilteredCount:       meta.FilteredCount,
		ObservedBaseChainID: meta.ObservedBaseChainID,
		Rebased:             meta.Rebased,
		Reused:              pushRes.Reused,
		LocalParentHit:      localParent != nil,
	}, nil
}

// CommitContainer runs CaptureContainer followed immediately by PublishStaged.
func (c *ContainerdCommitter) CommitContainer(ctx context.Context, p CommitParams) (CommitOutcome, error) {
	capOut, err := c.CaptureContainer(ctx, p)
	if err != nil {
		return CommitOutcome{}, err
	}
	return c.PublishStaged(ctx, p, capOut.StagingPath)
}

func writeStagedMeta(metaPath string, meta StagedLayerMeta) error {
	raw, err := json.Marshal(meta)
	if err != nil {
		return fmt.Errorf("marshal staged metadata: %w", err)
	}
	tmp := metaPath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return fmt.Errorf("write staged metadata: %w", err)
	}
	return os.Rename(tmp, metaPath)
}

func readStagedMeta(metaPath string) (StagedLayerMeta, error) {
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		return StagedLayerMeta{}, fmt.Errorf("read staged metadata %s: %w", metaPath, err)
	}
	var meta StagedLayerMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return StagedLayerMeta{}, fmt.Errorf("unmarshal staged metadata %s: %w", metaPath, err)
	}
	return meta, nil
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
