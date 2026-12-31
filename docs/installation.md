**English** | [한국어](installation.ko.md) | [← README](../README.md)

# Installation Guide

For the 2-line Homebrew quickstart (`brew install jjang-go/tap/apple-gpu-hostd` + `apple-gpu-hostd setup`), see [README.md](../README.md#installation). This guide covers manual release installation and building from source.

## Manual Install (GitHub Release & GHCR OCI Chart)

### 1. Download `apple-gpu-hostd` and verify checksum

```bash
VERSION=0.3.0
BASE_URL="https://github.com/jjang-go/apple-gpu-k8s-driver/releases/download/v${VERSION}"
curl -fsSLO "${BASE_URL}/apple-gpu-hostd_${VERSION}_darwin_arm64.tar.gz"
curl -fsSLO "${BASE_URL}/checksums.txt"
shasum -a 256 -c checksums.txt
tar -xzf "apple-gpu-hostd_${VERSION}_darwin_arm64.tar.gz"
./apple-gpu-hostd --print-device
```

### 2. Install as a macOS `LaunchAgent`

```bash
./apple-gpu-hostd install --dry-run   # preview plist & Helm commands
./apple-gpu-hostd install
./apple-gpu-hostd status
./apple-gpu-hostd uninstall
```

`apple-gpu-hostd install` creates `~/.config/apple-gpu-hostd/admin.token` (`0600`) and references `--admin-token-file` without embedding secrets in the plist. Starting from `v0.2.0`, the release tarball and Homebrew package bundle a matching Metal-enabled `rpc-server` next to `apple-gpu-hostd`, and `DefaultConfig` auto-detects it. Pass `--rpc-server-bin <path>` only if you want to override it.

> On OrbStack, `host.orb.internal` reaches macOS `127.0.0.1` directly—you do not need to bind `0.0.0.0`.

### 3. Create the token Secret and install the Helm OCI chart

```bash
kubectl create namespace apple-gpu-system
kubectl create secret generic apple-gpu-hostd-token \
  --namespace apple-gpu-system \
  --from-file=token="$HOME/.config/apple-gpu-hostd/admin.token"

helm upgrade --install apple-gpu \
  oci://ghcr.io/jjang-go/charts/apple-gpu-k8s-driver \
  --version 0.3.0 \
  --namespace apple-gpu-system \
  --set hostd.endpoint=http://host.orb.internal:9443 \
  --set hostd.existingSecretName=apple-gpu-hostd-token
```

The chart pulls `ghcr.io/jjang-go/apple-gpu-dra-driver:0.3.0` automatically (`image.tag` defaults to `Chart.yaml` `appVersion`). Verify that the GPU `ResourceSlice` is published:

```bash
kubectl get resourceslices
```

> On Kubernetes 1.34–1.35 (where `DRAExtendedResource` is not enabled by default), disable extended resource names by adding `--set deviceClasses.service.extendedResourceName="" --set deviceClasses.rpc.extendedResourceName=""` and use `ResourceClaimTemplate`.

## Build from Source / Local Development

### 1. Build `apple-gpu-hostd` and verify Metal detection

```bash
go build -o bin/apple-gpu-hostd ./cmd/apple-gpu-hostd
./bin/apple-gpu-hostd --print-device
```

Example output:

```json
{
  "name": "Apple M4 Pro",
  "registryID": 4294968312,
  "hasUnifiedMemory": true,
  "recommendedMaxWorkingSetMiB": 18186,
  "currentAllocatedMiB": 0,
  "allocatedLeaseMiB": 0,
  "availableLeaseMiB": 18186,
  "activeLeases": 0,
  "supportedModes": [
    "ggml-rpc",
    "metal-service"
  ]
}
```

### 2. Build standalone Metal `ggml-rpc-server` (optional, for `ggml-rpc` mode)

```bash
./scripts/build-rpc-server.sh
```

This builds a static Apple Silicon Metal `ggml-rpc-server` binary at `bin/rpc-server`.

### 3. Start `apple-gpu-hostd` in the foreground

```bash
export APPLE_GPU_ADMIN_TOKEN="$(openssl rand -hex 24)"
./bin/apple-gpu-hostd \
  --listen 127.0.0.1:9443 \
  --rpc-bind-host 127.0.0.1 \
  --advertise-host host.orb.internal \
  --rpc-server-bin ./bin/rpc-server \
  --metal-service-upstream http://127.0.0.1:11434
```

### 4. Build the `apple-gpu-dra-driver` image

```bash
mkdir -p bin/linux/arm64
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o bin/linux/arm64/apple-gpu-dra-driver ./cmd/apple-gpu-dra-driver
docker build --platform linux/arm64 -f deploy/docker/Dockerfile.dra-driver -t apple-gpu-dra-driver:dev .
```

If using `k3d`, import the image into your cluster:

```bash
k3d image import apple-gpu-dra-driver:dev -c <your-cluster-name>
```

### 5. Create the token Secret and install the local Helm chart

```bash
kubectl create namespace apple-gpu-system
kubectl create secret generic apple-gpu-hostd-token \
  --namespace apple-gpu-system \
  --from-literal=token="$APPLE_GPU_ADMIN_TOKEN"

helm upgrade --install apple-gpu ./charts/apple-gpu-k8s-driver \
  --namespace apple-gpu-system \
  --set image.repository=apple-gpu-dra-driver \
  --set image.tag=dev \
  --set hostd.endpoint=http://host.orb.internal:9443 \
  --set hostd.existingSecretName=apple-gpu-hostd-token
```

## Uninstall / Teardown

To remove the Helm release, token Secret, and macOS `LaunchAgent` in reverse order:

```bash
apple-gpu-hostd teardown --dry-run                       # preview commands
apple-gpu-hostd teardown                                 # keep namespace and token file
apple-gpu-hostd teardown --delete-namespace --purge-token # full cleanup
```
