#!/usr/bin/env bash
set -euo pipefail

# 60-second end-to-end demo for crema on local kind (no physical GPU required).
# Prerequisites: run `./hack/kind/setup.sh`, push alpine:3.20 to 127.0.0.1:5001, and run `make kind-deploy`.

CTX="${KUBE_CONTEXT:-kind-crema-dev}"
NS="${NAMESPACE:-default}"
WS="demo-workspace"

say() { printf '\n\033[1;33m==> %s\033[0m\n' "$*"; }

wait_gws() {
  local want="$1"
  local field="$2"
  local deadline=$((SECONDS + 90))
  while [ "${SECONDS}" -lt "${deadline}" ]; do
    local got
    got="$(kubectl --context "${CTX}" -n "${NS}" get gws "${WS}" -o "jsonpath=${field}" 2>/dev/null || true)"
    if [ "${got}" = "${want}" ]; then
      return 0
    fi
    sleep 1
  done
  echo "Timed out waiting for ${field} == ${want}" >&2
  kubectl --context "${CTX}" -n "${NS}" describe gws "${WS}" >&2 || true
  exit 1
}

say "[00s] Cleaning up any previous ${WS}"
kubectl --context "${CTX}" -n "${NS}" delete gws "${WS}" --ignore-not-found=true >/dev/null

say "[05s] Creating GPUWorkspace (0 GPUs, alpine:3.20 base image)"
kubectl --context "${CTX}" -n "${NS}" apply -f config/samples/crema_v1alpha1_gpuworkspace_kind_nogpu.yaml
wait_gws "Running" "{.status.phase}"
kubectl --context "${CTX}" -n "${NS}" get gws "${WS}"

say "[15s] Mutating rootfs: write dotfile, install custom CLI tool, delete /etc/motd (OCI whiteout)"
kubectl --context "${CTX}" -n "${NS}" exec "${WS}-ws" -- sh -c '
  echo "export CREMA_OK=1" > /root/.profile &&
  printf "#!/bin/sh\necho CREMA_TOOL_OK\n" > /usr/local/bin/my-tool &&
  chmod +x /usr/local/bin/my-tool &&
  rm -f /etc/motd &&
  my-tool
'

say "[25s] Stopping workspace -> two-phase stop-then-commit (frees GPUs & quota on Captured)"
kubectl --context "${CTX}" -n "${NS}" patch gws "${WS}" --type=merge -p '{"spec":{"state":"Stopped"}}'
wait_gws "Stopped:1" "{.status.phase}:{.status.snapshotSeq}"
kubectl --context "${CTX}" -n "${NS}" get gws,wsnap -l "crema.kubebottle.io/workspace=${WS}" 2>/dev/null || \
  kubectl --context "${CTX}" -n "${NS}" get gws "${WS}"

say "[40s] Scaling nvidia.com/gpu 0 -> 1 and resuming from immutable OCI snapshot"
kubectl --context "${CTX}" -n "${NS}" patch gws "${WS}" --type=json \
  -p '[{"op":"replace","path":"/spec/state","value":"Running"},{"op":"replace","path":"/spec/template/spec/containers/0/resources/limits/nvidia.com~1gpu","value":"1"}]'
wait_gws "Running:1" "{.status.phase}:{.status.snapshotSeq}"
kubectl --context "${CTX}" -n "${NS}" get pod "${WS}-ws" -o wide

say "[55s] Verifying custom CLI tool, dotfile, and /etc/motd whiteout all survived 0 -> 1 GPU resize!"
kubectl --context "${CTX}" -n "${NS}" exec "${WS}-ws" -- sh -c \
  'my-tool && cat /root/.profile && test ! -e /etc/motd && echo "WHITEOUT_OK"'

say "[60s] Done! Clean up with: kubectl --context ${CTX} -n ${NS} delete gws ${WS}"
