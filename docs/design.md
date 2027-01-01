# `crema` Architecture & Design

> *Crema is the thin golden layer on top of an espresso — just like the thin writable filesystem layer sitting on top of a heavy GPU base image.*

The central invariant is **capture cleanly on disk, release the GPU early, publish idempotently, then recreate from the immutable digest**. OCI images preserve the container rootfs environment; PVCs preserve separately mounted data. `crema` targets Linux/containerd with OverlayFS and does not checkpoint RAM, running processes, or CUDA contexts.

---

## 1. Problem Statement

In interactive GPU development (ML research, fine-tuning, inference debugging), engineers install OS packages (`apt`), Python/CUDA libraries (`pip`, `uv`), and dotfiles inside the container rootfs (`/`). On standard Kubernetes, changing GPU allocations (`0 → 1 → 4`), releasing idle GPUs, crashing/OOMing, or rescheduling wipes the writable `OverlayFS UpperDir`.

`crema` preserves that writable layer as incremental `zstd`-compressed OCI images while keeping large datasets and model weights on PVCs (`spec.volumeClaimTemplates`).

---

## 2. System Architecture

`crema` uses two Kubernetes-native components with **zero inbound ports on `crema-agent`**:

1. **`crema-controller` (Deployment)**: Reconciles `GPUWorkspace` objects, manages Pod/PVC lifecycle, enforces stop-before-update, triggers `WorkspaceSnapshot` CRs for both user-initiated stops (`spec.state: Stopped`) and automatic crash/OOM salvage (`RestartPolicy: Never`), releases source Pods early once `Captured`, and recreates Pods from immutable `@sha256:...` digests.
2. **`crema-agent` (DaemonSet)**: Watches only `WorkspaceSnapshot` CRs labeled `crema.kubebottle.io/node=<nodeName>`. Verifies Pod/Workspace ownership via non-cached `APIReader`, derives target repositories locally, runs two-phase stop-then-commit against `/run/containerd/containerd.sock` (`k8s.io`), and writes status back with `retry.RetryOnConflict`.

```mermaid
flowchart TB
    User["User / Platform API"] -->|spec.state: Running/Stopped| API["Kubernetes API"]
    API <-->|Watch / Status| Ctl["crema-controller"]
    Ctl -->|Create / Delete Pod| API
    Ctl -->|Create WorkspaceSnapshot CR| API
    API <-->|Label-scoped Watch| Agent["Node-local crema-agent\n(no inbound port)"]
    Agent -->|APIReader ownership check| API
    Agent -->|Stop + DiffService.Compare| Containerd["containerd (k8s.io)"]
    Agent -->|Stage compressed delta| Staging["emptyDir /var/lib/crema/staging"]
    Agent -->|Local ContentStore parent\n+ fallback remote| Registry[("OCI Registry")]
```

### Security & Trust Boundary
- No gRPC listener or unauthenticated network endpoint exists in `crema-agent` (only HTTP `:8082` `/healthz` and `/readyz` probes).
- `crema-agent` independently reads `GPUWorkspace`, `Pod`, `SnapshotRegistry`, and `Secret` via non-cached `APIReader` and validates: `pod.UID == snap.Spec.PodUID`, `ws.UID == snap.Spec.WorkspaceUID`, `metav1.IsControlledBy(pod, ws)`, and `pod.Spec.NodeName == r.NodeName`.
- Target image coordinates are never accepted from request payloads; `crema-agent` derives `<repository>/<namespace>/<workspace>:rev-<seq>-<wsUID[:8]>`.
- `crema-controller` disables Secret caching (`Client.Cache.DisableFor`) so it does not maintain a cluster-wide Secret informer.

---

## 3. CRD Reference (`crema.kubebottle.io/v1alpha1`)

### `GPUWorkspace` (`gws`, namespaced)
- **`spec.template`** (`corev1.PodTemplateSpec`, required): Supports `metadata.labels`/`annotations` (generated with `crd:generateEmbeddedObjectMeta=true`) so Kueue, KAI, Volcano, and HAMi labels/annotations propagate cleanly to Pods. Rootfs capture targets `spec.template.spec.containers[0]` matched by **name** (safe with sidecars sorting before the main container). `RestartPolicy: Never` is enforced on created Pods.
- **`spec.state`** (`Running` | `Stopped`, default `Running`): Desired lifecycle state. Template changes while `Running` are rejected via `TemplateValid=False (MustStopBeforeUpdate)`.
- **`spec.volumeClaimTemplates`** (`[]VolumeClaimTemplate`, optional): Creates and retains PVCs across `Stopped` and Pod recreation.
- **`spec.registryRef`** (`*LocalObjectReference`, optional): Cluster-scoped `SnapshotRegistry` (defaults to `"default"`).
- **`spec.rebaseInterval`** (`int32`, optional, `0` disables): Every `N` revisions, attempts a cumulative diff against `status.baseChainID` (when present locally on the node) to reset the OCI layer chain back to `base + 1`.
- **`spec.replicas`** (`*int32`, default `1`, range `1..64`): Gang replica count. Single-replica workspaces keep the Pod name `<ws>-ws`; multi-replica workspaces create headless Service `<ws>-headless`, indexed Pods `<ws>-ws-0 .. <ws>-ws-(N-1)` with `CREMA_RANK`, `CREMA_WORLD_SIZE`, and `CREMA_MASTER_ADDR`, snapshot rank 0 on stop, and delete all replica Pods together once `Captured`.
- **`spec.checkpoint`** (`*CheckpointSpec`, optional): Configures pluggable GPU/process checkpointing (`mode`: `Filesystem` | `CUDACheckpoint` | `Auto`, `cudaCheckpointBin`, `criuBin`, `fallbackToFilesystem`, `storagePath`).
- **`spec.scheduling`** (`*WorkspaceSchedulingSpec`, optional): Unified integration for **Kueue** (`kueue.x-k8s.io/queue-name` + pod-group metadata), **KAI Scheduler** (`schedulerName: kai-scheduler`, `kai.scheduler/queue`, gang annotations), and **Volcano** (`schedulerName: volcano`, queue/group annotations), plus `priorityClassName`.
- **`spec.network.rdma`** (`*RDMASpec`, optional): Adds RDMA extended resource requests/limits (default `rdma/rdma_shared_device_a`), `IPC_LOCK` capability (default `true`), `hostIPC`, Multus `k8s.v1.cni.cncf.io/networks`, and non-overwriting `NCCL_IB_DISABLE`/`NCCL_SOCKET_IFNAME`/`UCX_TLS` env vars.
- **`status`**: `phase` (`Pending` | `Running` | `Snapshotting` | `Stopped` | `Starting` | `Failed`), `conditions`, `observedGeneration`, `baseImage`, `baseImageDigest`, `baseChainID`, `currentImage`, `snapshotSeq`, `appliedTemplateHash`, `podName`, `nodeName`, `activeSnapshot`, `quotaState` (`Active` | `Released`), `readyReplicas`.

### `WorkspaceSnapshot` (`wsnap`, namespaced)
- **`spec`**: `workspaceName`, `workspaceUID`, `podName`, `podUID`, `containerName`, `containerID`, `nodeName`, `parentImageRef`, `baseImageRef`, `baseChainID`, `rebase`, `targetSeq`, `registryRef`, `compression` (`zstd` | `gzip`), `reason` (`Stop` | `CrashRecovery`), `gracePeriodSeconds`, `checkpointMode`.
- **`status`**: `phase` (`Pending` | `Capturing` | `Captured` | `Succeeded` | `Failed`), `checkpointMethod` (`Filesystem` | `CUDACheckpoint`), `attempts`, `stagingPath`, `baseChainID`, `rebased`, `imageRef`, `imageDigest`, `layerDigest`, `layerSizeBytes`, `diffSummary`, `message`, `startedAt`, `completedAt`.

### `SnapshotRegistry` (`sreg`, cluster-scoped)
- **`spec`**: `repository`, `secretRef`, `plainHTTP`, `insecureSkipTLSVerify`. Same-namespace `secretRef` is also auto-injected into workspace Pod `imagePullSecrets`.

---

## 4. Two-Phase Stop-then-Commit State Machine

```mermaid
stateDiagram-v2
    [*] --> Pending: Create GPUWorkspace
    Pending --> Running: Pod Ready
    Running --> Snapshotting: spec.state=Stopped OR main container Terminated (CrashRecovery)
    Snapshotting --> Stopped: Snapshot Succeeded (spec.state=Stopped)
    Snapshotting --> Starting: Snapshot Succeeded (spec.state=Running)
    Snapshotting --> Running: Pending Stop cancelled (spec.state=Running)
    Snapshotting --> Failed: MaxAttempts (5) exhausted (source Pod retained)
    Stopped --> Starting: spec.state=Running (recreate from currentImage)
    Starting --> Running: Pod Ready
```

```mermaid
sequenceDiagram
    participant C as crema-controller
    participant A as crema-agent (Node)
    participant D as containerd
    participant S as Staging emptyDir
    participant R as OCI Registry

    C->>A: Create WorkspaceSnapshot (label node=<nodeName>)
    Note over A: Phase 1 — CaptureContainer
    A->>A: Verify ownership (APIReader) + CheckDiskSpace (256 MiB min)
    A->>D: SIGTERM (gracePeriod) -> SIGKILL if needed (skip if already exited)
    A->>D: DiffService.Compare (parent or baseChainID if Rebase)
    A->>S: Stream filtered zstd layer + sidecar .json metadata
    A->>D: Delete uncompressed diff blob immediately
    A-->>C: Status Phase = Captured
    C->>C: Delete source Pod immediately (releases GPU early!)
    Note over A: Phase 2 — PublishStaged (source Pod no longer required)
    A->>D: Try LoadLocalParentImage (ContentStore)
    A->>R: Fallback remote.Image with merged target + imagePullSecrets keychain
    A->>R: Check annotation snapshot-uid (idempotent skip if already published)
    A->>R: Verify identity.ChainID == lowerSnapshot, append OCI history/annotations, push
    A->>S: Remove staged .layer and .json after push succeeds
    A-->>C: Status Phase = Succeeded (ImageRef, BaseChainID, Rebased)
    C->>C: Record currentImage/baseChainID, clear activeSnapshot -> Stopped or Starting
```

---

## 5. Key Engineering Guarantees

1. **Runtime & GPU Placeholder Filtering (`internal/agent/oci.go`)**:
   - Rewrites the delta tar stream to exclude all container OCI mount destinations (`ctr.Spec().Mounts`), `product_uuid`, `etc/resolv.conf`, `etc/hosts`, `etc/hostname`, `/run/secrets/kubernetes.io/serviceaccount/*`, and 0-byte NVIDIA driver placeholders/symlinks (`lib{cuda,nvidia-*,nvcuvid,cudadebugger,nvoptix}.so*`).
   - Preserves all overlayfs whiteouts (`.wh.*`) so deletions survive across stop/start and node migration.
   - Properly closes pipe errors (`pr.CloseWithError`) so corrupt tar streams fail immediately instead of deadlocking.
2. **Multi-Arch & ChainID Safety**:
   - Resolves parent images with `remote.WithPlatform` (or matching platform inside local containerd OCI/Docker indexes).
   - Verifies `identity.ChainID(parent.RootFS.DiffIDs) == lowerSnapshot` before pushing to block arch mismatches, tag drift, or wrong parent records.
3. **Crash / OOM Salvage**:
   - Because workspace Pods enforce `RestartPolicy: Never`, kubelet preserves the exited container's writable layer instead of silently wiping it. The controller detects `status.State.Terminated != nil` and creates a `WorkspaceSnapshot(Reason: CrashRecovery)` automatically.
4. **Periodic Rebase & Disk Protection**:
   - When `spec.rebaseInterval > 0` and `targetSeq % rebaseInterval == 0`, the agent checks whether `status.baseChainID` exists locally on the node. If present, it diffs against the base snapshot and builds `base + 1` (resetting layer count); if the workspace migrated to another node without the base snapshot, it gracefully falls back to an incremental diff.
   - Before capture, `CheckDiskSpace` checks free space on the staging `emptyDir` (`sizeLimit: 10Gi`, default threshold `256 MiB`).
5. **Local ContentStore Parent & Multi-Registry Credentials**:
   - Phase 2 reads parent manifests/configs/layers directly from containerd's local `ContentStore` whenever all blobs are present locally (avoiding upstream pulls and tag drift).
   - On a local cache miss, `buildMergedKeychain` combines `SnapshotRegistry.Spec.SecretRef` with the workspace Pod's `imagePullSecrets` so private base images (e.g. `nvcr.io`) and separate snapshot registries authenticate independently.
6. **Idempotency & Optimistic Concurrency**:
   - Every published manifest carries `crema.kubebottle.io/snapshot-uid`, `workspace-uid`, `revision`, and `parent-digest`. Retries check the target tag annotation and skip re-uploading if already published.
   - `WorkspaceSnapshotReconciler` wraps all status writes in `retry.RetryOnConflict`.
7. **Pluggable `cuda-checkpoint` / CRIU Protocol (`internal/agent/checkpoint`)**:
   - Defines `ProcessCheckpointer`, injectable `ExecRunner`, and `Registry`.
   - `CUDACRIUCheckpointer` runs `cuda-checkpoint --action lock` → `cuda-checkpoint --action checkpoint` → `criu dump --shell-job --leave-stopped`, automatically executing `cuda-checkpoint --action unlock` rollback if checkpoint or dump fails. Restore reverses the sequence (`criu restore` → `cuda-checkpoint --action restore` → `unlock`).
   - In `Auto` mode (or when `fallbackToFilesystem: true`), unavailable binaries degrade cleanly to `checkpointMethod: Filesystem` so CPU-only and `kind` clusters keep working.
8. **Kueue Quota-Release Closed Loop & Gang Multi-Replica**:
   - `status.quotaState` tracks `Active` while workspace Pods exist and transitions immediately to `Released` (emitting a `QuotaReleased` Event) once Pods are deleted on `Stopped` (`Captured` / `Stopped`), releasing Kueue/gang GPUs together.

---

## 6. Verification

### Automated (CI & Local)
- **Lint**: `golangci-lint run` (0 errors)
- **Unit & envtest**: `make test` covering corrupt tar deadlock prevention, tar filtering, multi-arch `ChainID` enforcement, merged keychains, disk space guard, two-phase staged publish, `spec.template.metadata` propagation, sidecar sorting, `Captured` early Pod release, `rebaseInterval` triggering, cancel of pending stop, and automatic `CrashRecovery`.
- **Live `kind` E2E** (`test/e2e/gpuworkspace_e2e_test.go`, `CREMA_E2E_PREDEPLOYED=true`):
  1. `0 → 1 GPU` stop/start + template labels/annotations + `RestartPolicy: Never` + whiteout persistence
  2. Multi-container workspace with `aa-sidecar` sorting before `workspace`
  3. Container crash (`kill 1`) automatic `CrashRecovery` salvage
  4. Periodic rebase (`rebaseInterval: 2`) keeping `rev-2` manifest at exactly `2` layers (`base + 1`)

### Physical GPU Gate Checklist (Manual, Requires Real NVIDIA Nodes)
`kind` validates lifecycle and scheduling with mock `nvidia.com/gpu=4`, not CUDA runtime behavior. Before declaring production GPU readiness, run these checks on real GPU nodes:
1. **`GPU → 0 GPU → GPU`**: Start a PyTorch/CUDA workspace on 1 GPU, install a package via `pip`, stop (`spec.state: Stopped`), restart with `nvidia.com/gpu: "0"`, verify `python3 -c "import torch"` succeeds without `libcuda.so.1: file too short`, then stop and restart on 1 GPU verifying `torch.cuda.is_available() == True`.
2. **Cross-driver node migration**: Stop a workspace on a node with driver version A, cordon/exclude that node, start on driver version B, verify `nvidia-smi` and `torch.cuda.is_available() == True`.
3. **HAMi / CDI coexistence**: Verify `/etc/ld.so.preload` and `/tmp/vgpulock` mounts are excluded from the delta layer and vGPU allocation works after restart.
