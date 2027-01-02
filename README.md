<p align="center">
  <img src="assets/crema-mascot.png" alt="crema mascot" width="210" />
</p>

<h1 align="center">crema</h1>

<p align="center">
  <em>Declarative, stateful GPU workspaces on Kubernetes — scale GPUs, release idle quota, and survive crashes without losing your container rootfs.</em>
</p>

<p align="center">
  <a href="https://github.com/kubebottle/crema/actions/workflows/lint.yml"><img src="https://github.com/kubebottle/crema/actions/workflows/lint.yml/badge.svg" alt="Lint" /></a>
  <a href="https://github.com/kubebottle/crema/actions/workflows/test.yml"><img src="https://github.com/kubebottle/crema/actions/workflows/test.yml/badge.svg" alt="Tests" /></a>
  <a href="https://github.com/kubebottle/crema/actions/workflows/test-e2e.yml"><img src="https://github.com/kubebottle/crema/actions/workflows/test-e2e.yml/badge.svg" alt="E2E Tests" /></a>
  <a href="go.mod"><img src="https://img.shields.io/github/go-mod/go-version/kubebottle/crema?style=flat-square&color=008EC4" alt="Go" /></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-Apache_2.0-00A3E0?style=flat-square" alt="Apache-2.0" /></a>
</p>

> *Crema is the thin golden layer on top of an espresso — just like the thin writable filesystem layer sitting on top of a heavy GPU base image.*

---

## Demo (32s · 1080p)

<p align="center">
  <a href="assets/demo/crema-promo.mp4">
    <img src="assets/demo/crema-poster.png" alt="Watch the crema demo video" width="85%" />
  </a>
</p>

<p align="center">
  <a href="https://github.com/kubebottle/crema/raw/main/assets/demo/crema-promo.mp4">▶ Watch Promo Video (32s · H.264/AAC)</a> ·
  <a href="docs/DEMO.md">60-Second <code>kind</code> Demo &amp; Storyboard</a>
</p>

---

## The Problem

ML engineers treat GPU dev containers like stateful workstations: installing `pip`/`apt` packages, building custom CUDA extensions, and tweaking dotfiles in `/root` or `/usr/local`. On vanilla Kubernetes, Pods are ephemeral — resizing GPUs (`0 → 1 → 4`), stopping an idle workspace to free cluster quota, or recovering from an OOM crash wipes that writable overlay layer clean.

**crema** keeps your container's rootfs delta as immutable, `zstd`-compressed OCI layers while keeping large datasets and model weights on standard PVCs — using `containerd`'s native `DiffService` and standard Kubernetes CRDs, with **zero runtime forks and zero inbound agent ports**.

## Key Capabilities

- **Stateful GPU Scaling (`0 ↔ 1 ↔ 4` GPUs)**: Patch `spec.state: Stopped` to commit your rootfs delta, update `nvidia.com/gpu` limits, and set `spec.state: Running` with every package, dotfile, and deleted file (`.wh.*` whiteout) intact.
- **Two-Phase Capture & Early GPU Release**: `crema-agent` stops the container, stages the filtered `zstd` delta on local disk (`Phase: Captured`), and lets the controller delete the Pod immediately — freeing GPUs and queue quota while Phase 2 uploads to the OCI registry asynchronously.
- **Local Parent Loading & Periodic Rebase**: Phase 2 reads parent layers straight from `containerd`'s local `ContentStore` before falling back to remote pulls. Setting `spec.rebaseInterval` periodically squashes cumulative diffs back to `base + 1` so layer depth stays bounded.
- **Automatic Crash Salvage**: Workspace Pods enforce `RestartPolicy: Never`, preserving the exited container's writable layer after OOM/crashes so `crema` automatically commits a `CrashRecovery` snapshot before recreating the Pod.
- **Zero Inbound Agent Ports**: `crema-agent` watches node-scoped `WorkspaceSnapshot` CRs over Kubernetes RBAC, verifies Pod/Workspace ownership, derives `<repo>/<namespace>/<name>:rev-<seq>-<uid>` locally, and filters runtime/mount/NVIDIA driver artifacts.
- **Kueue / KAI / Volcano Gang Scheduling & RDMA/IB**: Built-in decorators for **Kueue** (`status.quotaState: Active → Released` + `QuotaReleased` event on `Stopped`), **KAI Scheduler**, and **Volcano** pod-groups; multi-replica headless DNS (`<ws>-headless`, `CREMA_RANK`, `CREMA_WORLD_SIZE`, `CREMA_MASTER_ADDR`); and declarative **InfiniBand/RDMA** (`rdma/*`, `IPC_LOCK`, `hostIPC`, Multus, non-overwriting `NCCL_*`/`UCX_TLS`).
- **Pluggable `cuda-checkpoint` / CRIU Interface**: Opt-in `spec.checkpoint.mode: CUDACheckpoint | Auto` implements NVIDIA's 4-step `cuda-checkpoint` + CRIU lock/checkpoint/dump protocol with automatic `unlock` rollback and clean `Auto` fallback to `Filesystem` mode on CPU/`kind` nodes.
- **Production Packaging**: Helm chart (`charts/crema`), controller & agent Prometheus metrics with optional `ServiceMonitor`, and full CI (`Lint`, `envtest`, live `kind` E2E).

---

## Architecture

![crema architecture](assets/architecture.svg)

1. **Control Plane (`crema-controller-manager`)**: Reconciles `GPUWorkspace` desired state (`Running` / `Stopped`), PVCs, headless Services (for multi-replica gangs), scheduler/RDMA Pod decoration, and `WorkspaceSnapshot` orchestration.
2. **Data Plane (`crema-agent` DaemonSet)**: Watches only `WorkspaceSnapshot` CRs labeled for its own node (`crema.kubebottle.io/node`). On `Stop` or `CrashRecovery`, it executes:
   - **Phase 1 (`Capture`)**: `SIGTERM → SIGKILL`, `containerd` `DiffService.Compare` (or base rebase), tar filtering (removing OCI mounts and 0-byte NVIDIA placeholders), `zstd` staging to `emptyDir` (`sizeLimit: 10Gi`) with `Statfs` disk preflight → marks `Captured` so GPUs release immediately.
   - **Phase 2 (`Publish`)**: Appends staged delta onto the local `ContentStore` parent (or remote fallback using merged registry + `imagePullSecrets` credentials) and pushes an immutable `@sha256:...` OCI image.
3. **State Separation**:
   - **Rootfs environment** → versioned OCI delta images (including `.wh.*` whiteouts).
   - **Datasets / weights / code** → standard PVCs (`spec.volumeClaimTemplates`), untouched by snapshots.
   - **Process & GPU VRAM state** → default `Filesystem` mode restarts processes on resume; opt-in `spec.checkpoint.mode: CUDACheckpoint | Auto` hooks NVIDIA `cuda-checkpoint` + CRIU where available.

> Full CRD specification, state machine, security model, and physical-GPU validation checklist: [docs/design.md](docs/design.md).

---

## How `crema` Compares

| Dimension | **crema** | Vanilla `StatefulSet` + PVC | DevPod / Coder | Run:ai Workspaces | Cloud VMs (EC2 / Modal) |
| --- | --- | --- | --- | --- | --- |
| Preserves rootfs (`apt`/`pip`/dotfiles) across GPU resize | **Yes** (OCI `zstd` delta + whiteouts) | No (only PVC paths survive) | Partial (rebuilds or PVC hacks) | Partial (image commit or PVC) | Yes (disk image / snapshot) |
| Releases GPUs & Kueue quota while `Stopped` | **Yes** (early Pod delete on `Captured`) | Manual scale-to-0 (loses rootfs) | Stops Pod (loses non-PVC rootfs) | Yes (proprietary platform) | Stop VM (cloud lock-in) |
| Automatic OOM/crash rootfs salvage | **Yes** (`RestartPolicy: Never`) | No (kubelet resets container) | No | No | N/A |
| Kueue / KAI / Volcano gang + InfiniBand/RDMA | **Built-in CRD fields** | Manual YAML boilerplate | Limited | KAI-only | N/A |
| Kubernetes-native / open-source footprint | **Apache-2.0 · 2 binaries · zero inbound agent ports** | Native | Extra agent/SSH tunnel | Commercial control plane | Non-K8s |

---

## 60-Second Quickstart (Local `kind`, Zero Physical GPU)

Prerequisites: `docker`, `kind`, `kubectl`, `go` (`1.23+`).

```bash
# 1. Spin up local kind cluster + in-cluster OCI registry + mock nvidia.com/gpu=4
./hack/kind/setup.sh
docker pull alpine:3.20
docker tag alpine:3.20 127.0.0.1:5001/library/alpine:3.20
docker push 127.0.0.1:5001/library/alpine:3.20

# 2. Build and deploy crema-controller and crema-agent
make kind-deploy

# 3. Run the 60-second end-to-end demo (0 GPU -> mutate rootfs -> Stop -> 1 GPU -> verify)
./hack/kind/demo-60s.sh
```

See [docs/DEMO.md](docs/DEMO.md) for the step-by-step terminal walkthrough and recording storyboard, and [config/samples/](config/samples/) for Kueue (`crema_v1alpha1_gpuworkspace_kueue_vllm.yaml`) and KAI 2-node Gang + InfiniBand (`crema_v1alpha1_gpuworkspace_kai_gang_ib.yaml`) manifests.

---

## Install with Helm

```bash
helm install crema ./charts/crema \
  --namespace crema-system --create-namespace \
  --set defaultRegistry.enabled=true \
  --set defaultRegistry.repository=registry.crema-system.svc:5000/workspaces \
  --set serviceMonitor.enabled=true
```

| Value | Default | Description |
| --- | --- | --- |
| `controller.image.repository` | `ghcr.io/kubebottle/crema-controller` | Controller image |
| `controller.metrics.secure` | `true` | HTTPS `/metrics` with authn/authz (`:8443`) |
| `agent.image.repository` | `ghcr.io/kubebottle/crema-agent` | Node agent image |
| `agent.metrics.port` | `8083` | Node agent HTTP `/metrics` port |
| `serviceMonitor.enabled` | `false` | Create Prometheus Operator `ServiceMonitor`s |
| `defaultRegistry.enabled` | `false` | Provision default cluster-scoped `SnapshotRegistry` |

## Observability (Prometheus Metrics)

| Component | Metric | Type | Labels | Description |
| --- | --- | --- | --- | --- |
| Controller | `crema_workspace_phase_transitions_total` | Counter | `from_phase`, `to_phase` | Lifecycle phase transitions |
| Controller | `crema_workspace_snapshots_total` | Counter | `reason`, `result` | Snapshot outcomes (`succeeded`, `failed`, `cancelled`, `pod_lost`) |
| Controller | `crema_workspace_rebases_total` | Counter | — | Snapshots completed as a base rebase |
| Controller | `crema_workspace_snapshot_seq` | Gauge | `namespace`, `workspace` | Latest committed revision (cleaned on delete) |
| Agent | `crema_agent_snapshot_duration_seconds` | Histogram | `phase`, `result` | `capture` and `publish` latency (`ok`, `error`) |
| Agent | `crema_agent_snapshot_layer_bytes` | Histogram | — | Compressed delta layer size in bytes |
| Agent | `crema_agent_snapshot_rebased_total` | Counter | — | Captures rebased against base snapshot |
| Agent | `crema_agent_local_parent_hits_total` | Counter | `hit` | Local `containerd` `ContentStore` parent hit rate |

---

## Roadmap (v0.3) & Contributing

- **v0.3 Roadmap**: Full OCI checkpoint bundle push/restore for `cuda-checkpoint`/CRIU on physical GPU nodes, `kubectl-crema` CLI plugin (`stop`/`start`/`resize`/`diff`), In-Place Pod Vertical Scaling for CPU/memory without stop-then-commit, and registry tag garbage collection.
- Track progress or pick up a starter task in [Issues](https://github.com/kubebottle/crema/issues) (look for [`good first issue`](https://github.com/kubebottle/crema/labels/good%20first%20issue)).

Part of the [**kubebottle**](https://github.com/kubebottle) Kubernetes GPU infrastructure suite (`crema` · `badnode-guard` · `fake-dra-gpu`). Inspired by [gpu-docker-api](https://github.com/mayooot/gpu-docker-api).

## License

[Apache-2.0](LICENSE)
