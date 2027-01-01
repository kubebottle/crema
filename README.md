<p align="center">
  <img src="assets/crema-mascot.png" alt="crema mascot" width="220" />
</p>

# crema

[![Lint](https://github.com/kubebottle/crema/actions/workflows/lint.yml/badge.svg)](https://github.com/kubebottle/crema/actions/workflows/lint.yml)
[![Tests](https://github.com/kubebottle/crema/actions/workflows/test.yml/badge.svg)](https://github.com/kubebottle/crema/actions/workflows/test.yml)
[![E2E Tests](https://github.com/kubebottle/crema/actions/workflows/test-e2e.yml/badge.svg)](https://github.com/kubebottle/crema/actions/workflows/test-e2e.yml)
[![Go](https://img.shields.io/github/go-mod/go-version/kubebottle/crema)](go.mod)
[![License](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](LICENSE)

> *Crema is the thin golden layer on top of an espresso — just like the thin writable filesystem layer sitting on top of a heavy GPU base image.*

Declarative GPU Workspace management for Kubernetes.

## Demo Video

[![Watch the crema demo video](assets/demo/crema-poster.png)](assets/demo/crema-promo.mp4)

Direct video link: [assets/demo/crema-promo.mp4](assets/demo/crema-promo.mp4)

## Why

In GPU development environments, users routinely install Python packages, tweak dotfiles, and keep local tools in the container's root filesystem. On standard Kubernetes, changing GPU counts (e.g. `0 → 1 → 4` GPUs), suspending to release idle GPUs, or rescheduling a Pod wipes that writable layer clean.

**crema** bridges the gap between stateful dev machines and Kubernetes Pods:

- **Stateful GPU Scaling**: Stop your workspace to save its rootfs, change GPU allocation (`0 ↔ 1 ↔ 4`), and start again with all installed packages and dotfiles intact.
- **Stop & Start (`spec.state`)**: Release expensive GPU resources when idle (`spec.state: Stopped`) and restart from the latest committed OCI image (`spec.state: Running`).
- **Two-Phase Capture & Early GPU Release**: `crema-agent` stops the container, persists the filtered `zstd` delta locally (`Phase: Captured`), and signals the controller to delete the Pod immediately — releasing GPUs while Phase 2 publishes to the OCI registry in the background.
- **Local Parent Loading & Periodic Rebase**: Phase 2 reads parent image layers directly from `containerd`'s local `ContentStore` before falling back to the remote registry. Setting `spec.rebaseInterval` periodically computes a cumulative diff against the original base snapshot so the OCI layer chain stays bounded at `base + 1`.
- **Crash Salvage (Stop-then-Commit)**: Workspace Pods run with `RestartPolicy: Never` so OOM/crash exits preserve the writable layer for automatic `CrashRecovery` snapshotting instead of silently resetting the container.
- **Zero Inbound Agent Ports**: Each node's `crema-agent` watches node-scoped `WorkspaceSnapshot` CRs directly over Kubernetes RBAC (no unauthenticated gRPC port), verifies Pod/Workspace ownership, derives `<repo>/<namespace>/<name>:rev-<seq>-<uid>` locally, filters runtime/mount/NVIDIA placeholders, and commits idempotently with platform-aware `ChainID` checks.
- **Prometheus Observability**: First-class controller and node-agent metrics for phase transitions, snapshot outcomes, capture/publish latency histograms, delta layer sizes, rebases, and local parent cache hit rates — with optional `ServiceMonitor` manifests in the Helm chart.
- **Pluggable `cuda-checkpoint` / CRIU Interface**: Optional `spec.checkpoint.mode` (`Filesystem` | `CUDACheckpoint` | `Auto`) implements NVIDIA's 4-step `cuda-checkpoint` + CRIU lock/checkpoint/dump protocol with automatic `unlock` rollback and clean `Auto` fallback to OCI delta capture on CPU-only/`kind` nodes.
- **Unified Scheduling, Gang Multi-Replica & RDMA/IB**: Built-in decorators for **Kueue** (including `status.quotaState: Active → Released` + `QuotaReleased` event on `Stopped`), **KAI Scheduler**, and **Volcano** gang pod-groups; multi-replica headless Service DNS (`<ws>-headless`) with `CREMA_RANK`/`CREMA_WORLD_SIZE`/`CREMA_MASTER_ADDR`; and InfiniBand/RDMA resource, `IPC_LOCK`, Multus, and non-overwriting NCCL/UCX injection.
- **Orthogonal Storage**: Rootfs environment deltas are persisted as incremental `zstd` OCI layers; large datasets, code, and model weights stay on PVCs (`spec.volumeClaimTemplates`).
- **Kubernetes Native**: Uses standard `corev1.PodTemplateSpec` (supporting `/dev/shm` `emptyDir`, `runtimeClassName`, probes, and secrets), `containerd` `DiffService.Compare`, and standard OCI registries.

Inspired by [gpu-docker-api](https://github.com/mayooot/gpu-docker-api), redesigned for Kubernetes.

## Architecture

> See [docs/design.md](docs/design.md) for the full architecture, CRD specification, and state machine details.

![crema architecture: the controller reconciles Kubernetes resources, the node agent commits rootfs changes to an OCI registry, and containerd restores images while PVC data remains separate.](assets/architecture.svg)

The controller owns **desired state**; the node agent captures **filesystem state** asynchronously via node-scoped `WorkspaceSnapshot` CRs (no inbound gRPC port). Before deleting a workspace Pod during `spec.state: Stopped`, `crema-agent` gracefully stops the container (`SIGTERM` → `SIGKILL` fallback) via `containerd`, extracts only the filtered writable delta layer, compresses it with `zstd`, and publishes an immutable OCI image (`@sha256:...`). When started again (`spec.state: Running`), `kubelet` pulls the saved image and starts a fresh Pod with soft node affinity toward the previous node.

- **Rootfs state** lives in incremental OCI images (file-level diffs, including `.wh.*` whiteouts for deleted files).
- **Persistent data** stays on PVCs and is not included in rootfs snapshots.
- **Stop/start restarts processes by default** (`Filesystem` mode persists the filesystem environment, not RAM or CUDA contexts); opt-in `spec.checkpoint.mode: CUDACheckpoint | Auto` integrates NVIDIA `cuda-checkpoint` + CRIU for process/GPU state checkpointing where available on GPU nodes.

## Install with Helm

Install `crema` (CRDs, controller, node agent DaemonSet, RBAC, and metrics services) with the chart at [charts/crema](charts/crema):

```bash
helm install crema ./charts/crema \
  --namespace crema-system --create-namespace \
  --set defaultRegistry.enabled=true \
  --set defaultRegistry.repository=registry.crema-system.svc:5000/workspaces \
  --set serviceMonitor.enabled=true
```

Key chart values:

| Value | Default | Description |
| --- | --- | --- |
| `controller.image.repository` | `ghcr.io/kubebottle/crema-controller` | Controller image repository |
| `controller.metrics.secure` | `true` | Serve controller `/metrics` over HTTPS with authn/authz (`:8443`) |
| `agent.image.repository` | `ghcr.io/kubebottle/crema-agent` | Node agent image repository |
| `agent.metrics.port` | `8083` | Node agent HTTP `/metrics` port |
| `serviceMonitor.enabled` | `false` | Create Prometheus Operator `ServiceMonitor` resources |
| `defaultRegistry.enabled` | `false` | Create a default cluster-scoped `SnapshotRegistry` |

## Observability (Prometheus Metrics)

Both `crema-controller-manager` (default `:8443` HTTPS) and `crema-agent` (default `:8083` HTTP, configurable via `--metrics-bind-address`) export Prometheus metrics registered on `controller-runtime`'s global registry.

| Component | Metric | Type | Labels | Description |
| --- | --- | --- | --- | --- |
| Controller | `crema_workspace_phase_transitions_total` | Counter | `from_phase`, `to_phase` | Total `GPUWorkspace` lifecycle phase transitions |
| Controller | `crema_workspace_snapshots_total` | Counter | `reason`, `result` | Snapshot outcomes (`succeeded`, `failed`, `cancelled`, `pod_lost`) |
| Controller | `crema_workspace_rebases_total` | Counter | — | Total snapshots completed as a base rebase |
| Controller | `crema_workspace_snapshot_seq` | Gauge | `namespace`, `workspace` | Latest committed snapshot sequence (removed on workspace deletion) |
| Agent | `crema_agent_snapshot_duration_seconds` | Histogram | `phase`, `result` | Duration of `capture` and `publish` phases (`ok`, `error`) |
| Agent | `crema_agent_snapshot_layer_bytes` | Histogram | — | Captured compressed delta layer size in bytes |
| Agent | `crema_agent_snapshot_rebased_total` | Counter | — | Total captured snapshots rebased against the base snapshot |
| Agent | `crema_agent_local_parent_hits_total` | Counter | `hit` | Publish operations by local `containerd` `ContentStore` parent hit (`true`, `false`) |

## Quickstart (Local `kind`, No Physical GPU Required)

This walkthrough runs `crema` locally on `kind` using an in-cluster OCI registry (`crema-registry:5000`) and a **simulated `nvidia.com/gpu` extended resource** on the worker node — **no physical GPU hardware is required**.

### Prerequisites

- `docker`, `kind`, `kubectl`, `go` (`1.23+`)

### 1. Create `kind` Cluster + Local Registry + Mock GPU

```bash
# Starts registry:2 on 127.0.0.1:5001, creates kind cluster "crema-dev",
# configures containerd plainHTTP mirror, patches nvidia.com/gpu=4 on worker,
# and installs CRDs + default SnapshotRegistry.
./hack/kind/setup.sh

# Push a base image (alpine:3.20) to the local registry for offline-friendly testing
docker pull alpine:3.20
docker tag alpine:3.20 127.0.0.1:5001/library/alpine:3.20
docker push 127.0.0.1:5001/library/alpine:3.20
```

### 2. Build & Deploy `crema-controller` and `crema-agent` from Source

```bash
make kind-deploy
kubectl --context kind-crema-dev -n crema-system get pods
```

Wait until `crema-controller-manager` and `crema-agent` Pods are `1/1 Running`.

### 3. Run the Demo Workspace (No Physical GPU)

Apply [config/samples/crema_v1alpha1_gpuworkspace_kind_nogpu.yaml](config/samples/crema_v1alpha1_gpuworkspace_kind_nogpu.yaml) (starts with `nvidia.com/gpu: "0"`):

```bash
kubectl --context kind-crema-dev apply -f config/samples/crema_v1alpha1_gpuworkspace_kind_nogpu.yaml
kubectl --context kind-crema-dev get gws demo-workspace -w
```

Once `PHASE` is `Running`, mutate the container rootfs (write a dotfile, install a tool, and delete `/etc/motd` from the base image to test OCI whiteout):

```bash
kubectl --context kind-crema-dev exec demo-workspace-ws -- sh -c '
  echo "export CREMA_OK=1" > /root/.profile &&
  printf "#!/bin/sh\necho CREMA_TOOL_OK\n" > /usr/local/bin/my-tool &&
  chmod +x /usr/local/bin/my-tool &&
  rm -f /etc/motd
'
```

### 4. Stop, Scale `nvidia.com/gpu` `0 → 1`, and Start

`crema` requires stopping before changing compute/GPU resources:

```bash
# 1) Stop to snapshot rootfs and release compute
kubectl --context kind-crema-dev patch gws demo-workspace --type=merge -p '{"spec":{"state":"Stopped"}}'
kubectl --context kind-crema-dev get gws demo-workspace -w
# Wait for PHASE=Stopped, SEQ=1 (demo-workspace-ws Pod is deleted)

# 2) Scale nvidia.com/gpu from 0 to 1 and start
kubectl --context kind-crema-dev patch gws demo-workspace --type=json \
  -p '[{"op":"replace","path":"/spec/state","value":"Running"},{"op":"replace","path":"/spec/template/spec/containers/0/resources/limits/nvidia.com~1gpu","value":"1"}]'
kubectl --context kind-crema-dev get gws demo-workspace -w
# Wait for PHASE=Running, SEQ=1
```

Verify that your tool, dotfile, and deleted `/etc/motd` all survived recreation on the GPU worker node:

```bash
kubectl --context kind-crema-dev exec demo-workspace-ws -- sh -c \
  'my-tool && cat /root/.profile && test ! -e /etc/motd && echo WHITEOUT_OK'
```

### Clean Up

```bash
kubectl --context kind-crema-dev delete gws demo-workspace
# Optional: kind delete cluster --name crema-dev && docker rm -f crema-registry
```

## Status

🚀 **MVP Implemented & Verified** — `crema-controller`, `crema-agent`, `envtest` suite, and local `kind` E2E verified.

## License

[Apache-2.0](LICENSE)
