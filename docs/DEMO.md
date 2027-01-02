# `crema` 60-Second Live Demo & Recording Storyboard

This guide accompanies [`hack/kind/demo-60s.sh`](../hack/kind/demo-60s.sh) so you can reproduce or record a crisp 60-second terminal screencast (OBS / QuickTime / `asciinema`) with **zero physical GPU hardware**.

## Pre-Flight (Before Recording)

```bash
./hack/kind/setup.sh
docker pull alpine:3.20
docker tag alpine:3.20 127.0.0.1:5001/library/alpine:3.20
docker push 127.0.0.1:5001/library/alpine:3.20
make kind-deploy
kubectl --context kind-crema-dev -n crema-system get pods
```

Recommended terminal setup: 16:9 window (`120×34`), dark theme, font size `18–20pt`, clean prompt (`PS1="$ "`).

---

## 60-Second Shot-by-Shot Storyboard

| Time | Visual / Command | Key Talking Point (Caption / VO) |
| :--- | :--- | :--- |
| **00–08s** | `kubectl apply -f config/samples/crema_v1alpha1_gpuworkspace_kind_nogpu.yaml` + `kubectl get gws demo-workspace` | *"Start a declarative GPUWorkspace with 0 GPUs for cheap code setup — no GPU wasted while installing dependencies."* |
| **08–20s** | `kubectl exec demo-workspace-ws -- sh -c 'echo ... > /root/.profile && ... > /usr/local/bin/my-tool && rm -f /etc/motd'` | *"Install a CLI tool, write a dotfile, and delete `/etc/motd` to verify OCI whiteouts."* |
| **20–35s** | `kubectl patch gws demo-workspace -p '{"spec":{"state":"Stopped"}}'` + `kubectl get gws,wsnap` | *"Set `spec.state=Stopped`. `crema-agent` captures the filtered `zstd` delta locally via `containerd` (no inbound gRPC port), releases the Pod immediately on `Captured`, and publishes an immutable `@sha256` OCI image."* |
| **35–48s** | `kubectl patch gws demo-workspace --type=json -p '[...state=Running, nvidia.com/gpu=1]'` + `kubectl get pod -o wide` | *"Scale from 0 to 1 GPU and resume. Notice the Pod starts from `rev-1-<uid>@sha256:...` with soft affinity to the previous node."* |
| **48–56s** | `kubectl exec demo-workspace-ws -- sh -c 'my-tool && cat /root/.profile && test ! -e /etc/motd && echo WHITEOUT_OK'` | *"Output: `CREMA_TOOL_OK`, `export CREMA_OK=1`, `WHITEOUT_OK`. Every rootfs mutation survived GPU scaling."* |
| **56–60s** | Show `github.com/kubebottle/crema` + `helm install crema ./charts/crema` | *"Stateful GPU workspaces for Kubernetes — Apache-2.0, zero runtime forks."* |

## One-Command Automated Run

```bash
./hack/kind/demo-60s.sh
```
