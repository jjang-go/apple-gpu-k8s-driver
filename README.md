**English** | [한국어](docs/README.ko.md)

# apple-gpu-k8s-driver

Use Apple Silicon Metal GPUs from existing local Kubernetes/K3s clusters on macOS **without spinning up an extra VM**, with a Kubernetes Dynamic Resource Allocation (DRA) + CDI workflow modeled after NVIDIA's DRA driver.

## Purpose & Key Features

Standard local Kubernetes environments on macOS (OrbStack, k3d, Docker Desktop, `apple/container machine`) run inside Linux VMs. Because Apple `Virtualization.framework` does not pass Metal GPUs through to Linux guests, AI/LLM workloads inside Pods normally fall back to CPU-only execution.

`apple-gpu-k8s-driver` bridges that gap with two lightweight Go components:

- **No extra VM required**: Works with your existing local K8s/K3s cluster.
- **NVIDIA-like DRA + CDI UX**: Pods request GPU memory via a standard `ResourceClaim` (`deviceClassName: gpu.apple.com`), and containerd injects the backend endpoint and metadata automatically.
- **Unified memory budget & automatic reclamation**: Tracks `recommendedMaxWorkingSetSize`, keeps over-budget Pods `Pending`, enforces idempotent Claim leases, reconciles orphans on startup, and stops host worker processes automatically when Pods are deleted.
- **Loopback-only security by default**: `apple-gpu-hostd` refuses non-loopback binds without explicit opt-in and a Bearer token, validates `Host` headers against DNS rebinding, and passes a sanitized minimal environment to worker processes.

### Architecture

```text
[macOS Host — 127.0.0.1 only]
  apple-gpu-hostd (Go + Metal.framework cgo)
   ├─ Metal device discovery (chip, unified memory, recommendedMaxWorkingSetSize)
   ├─ Claim lease & unified memory budget manager (idempotent, TTL reaping)
   └─ ggml-rpc worker lifecycle (Metal-enabled ggml-rpc-server)
          ▲
          │ HTTP/JSON (Bearer token + Host allowlist) / local loopback TCP
          ▼
[Existing K8s / K3s Cluster (1.34+ with DRA & CDI)]
  apple-gpu-dra-driver (DaemonSet, resource.k8s.io/v1)
   ├─ Publishes ResourceSlice (driver: gpu.apple.com, AllowMultipleAllocations)
   ├─ NodePrepareResources  → creates host lease + writes transient CDI spec
   └─ NodeUnprepareResources → deletes CDI spec + releases host lease
          │
          ▼ (CDI injects GGML_RPC_SERVERS, APPLE_GPU_* env vars)
  [User Pod] — llama.cpp llama-server --rpc "$GGML_RPC_SERVERS"
```

### Verified Apple M4 Pro Benchmark

Tested on Apple M4 Pro (24 GB unified memory) with `Qwen2.5-1.5B-Instruct` Q4_K_M (1.0 GB) inside an isolated `k3d` (`rancher/k3s:v1.36.4-k3s1`) cluster across the same 6 prompts:

| Metric | CPU-only Pod (`-ngl 0`) | Metal GPU DRA Pod (`ggml-rpc`) | Difference |
| --- | :---: | :---: | :---: |
| Average generation speed | 4.83 tok/s | **111.99 tok/s** | **23.2x faster** |
| Peak `IOAccelerator` `Device Utilization %` | 21% (5.4% nonzero samples) | **84%** (80.0% nonzero samples) | Real Metal GPU load |
| `IOAccelerator` `In use system memory` delta | +3 MiB | **+1,111 MiB** (peak 1,895 MiB) | Model offloaded to GPU |

A separate 22-second sustained 2-slot run with `Qwen2.5-3B-Instruct` Q4_K_M (2.0 GB) held **85–92% GPU utilization** (avg 76.5%, peak 92%, peak 3,111 MiB) and released all leases and processes upon Pod deletion.

## Prerequisites

- **macOS on Apple Silicon** (M1–M4+)
- **Xcode Command Line Tools** (provides `Metal.framework` and `clang`)
- **Go** 1.26+ (verified with `go1.27.5 darwin/arm64`)
- **Docker / OrbStack** and **k3d** (for local cluster testing)
- **Kubernetes** 1.34+ with `resource.k8s.io/v1` DRA and containerd CDI enabled (`enable_cdi = true`)
- **kubectl** and **Helm** 3+/4+
- **cmake** (required only when building `llama.cpp` `ggml-rpc-server`)

## Installation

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
    "ggml-rpc"
  ]
}
```

### 2. Build standalone Metal `ggml-rpc-server` (for real LLM inference)

```bash
./scripts/build-rpc-server.sh
```

This builds a static Apple Silicon Metal `ggml-rpc-server` binary at `bin/rpc-server`.

### 3. Start `apple-gpu-hostd` on loopback

```bash
export APPLE_GPU_ADMIN_TOKEN="$(openssl rand -hex 24)"
./bin/apple-gpu-hostd \
  --listen 127.0.0.1:9443 \
  --rpc-bind-host 127.0.0.1 \
  --advertise-host host.orb.internal \
  --rpc-server-bin ./bin/rpc-server
```

> On OrbStack, `host.orb.internal` reaches macOS `127.0.0.1` directly—you do not need to bind `0.0.0.0`.

### 4. Build the `apple-gpu-dra-driver` image

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o bin/apple-gpu-dra-driver ./cmd/apple-gpu-dra-driver
docker build -f deploy/docker/Dockerfile.dra-driver -t apple-gpu-dra-driver:dev .
```

If using `k3d`, import the image into your cluster:

```bash
k3d image import apple-gpu-dra-driver:dev -c <your-cluster-name>
```

### 5. Create the token Secret and install the Helm chart

```bash
kubectl create namespace apple-gpu-system
kubectl create secret generic apple-gpu-hostd-token \
  --namespace apple-gpu-system \
  --from-literal=token="$APPLE_GPU_ADMIN_TOKEN"

helm upgrade --install apple-gpu ./charts/apple-gpu-k8s-driver \
  --namespace apple-gpu-system \
  --set hostd.endpoint=http://host.orb.internal:9443 \
  --set hostd.existingSecretName=apple-gpu-hostd-token
```

Verify that the GPU `ResourceSlice` is published:

```bash
kubectl get resourceslices
```

## Usage Examples

### Deploy a Pod with a GPU `ResourceClaim`

Because CDI injects `GGML_RPC_SERVERS` at container runtime (not as a Pod-spec env var), expand `$GGML_RPC_SERVERS` inside `sh -c`:

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: apple-gpu-llama
spec:
  spec:
    devices:
      requests:
        - name: gpu
          exactly:
            deviceClassName: gpu.apple.com
            capacity:
              requests:
                memory: 4Gi
---
apiVersion: v1
kind: Pod
metadata:
  name: llama-rpc-demo
spec:
  restartPolicy: Never
  resourceClaims:
    - name: gpu
      resourceClaimTemplateName: apple-gpu-llama
  containers:
    - name: app
      image: <your-rpc-enabled-llama-server-image>
      command: ["sh", "-c"]
      args:
        - exec llama-server -m /models/model.gguf --rpc "$GGML_RPC_SERVERS" -ngl 99 --host 0.0.0.0 --port 8080
      resources:
        claims:
          - name: gpu
```

See [deploy/examples/pod-llama-rpc.yaml](deploy/examples/pod-llama-rpc.yaml) for the starter manifest.

### Run unit tests and isolated k3d E2E verification

```bash
go vet ./...
go test -race ./...
helm lint charts/apple-gpu-k8s-driver
./scripts/e2e-k3d.sh
```

`scripts/e2e-k3d.sh` creates a temporary `k3d-apple-gpu-dev` cluster using `/tmp/apple-gpu-dev.kubeconfig` (never modifying `~/.kube/config` or existing clusters), verifies `ResourceSlice` publication, CDI injection, host communication, over-budget `Pending` scheduling, automatic failover after Pod deletion, and full lease cleanup, then deletes all temporary resources.

## Troubleshooting

- **`host.k3d.internal` returns `connection refused` on OrbStack**: On OrbStack, `host.k3d.internal` points to the Linux VM bridge gateway rather than macOS. Use `host.orb.internal` instead (`DefaultEndpointCandidates` already probes `host.orb.internal` first).
- **CDI environment variables are missing inside the Pod**: Ensure containerd v3 loads [deploy/k3d/10-cdi.toml](deploy/k3d/10-cdi.toml) under `/var/lib/rancher/k3s/agent/etc/containerd/config-v3.toml.d/10-cdi.toml` with `enable_cdi = true`.
- **Official `ghcr.io/ggml-org/llama.cpp:server` ignores `--rpc`**: Upstream minimal `:server` images do not always compile `GGML_RPC=ON`. Build matching `llama-server` and `ggml-rpc-server` binaries from the same `llama.cpp` commit with `-DGGML_RPC=ON`.
- **Can I run Ollama inside a Linux Pod with `ggml-rpc`?** No. Official Ollama releases do not expose an RPC backend flag, so Linux Pods running Ollama fall back to CPU. Running Ollama/MLX natively on macOS Metal via a host `metal-service` proxy is planned for Phase 4.
- **Security notes**:
  - `apple-gpu-hostd` binds to loopback (`127.0.0.1`) by default and rejects non-loopback addresses unless both `--allow-non-loopback` and `APPLE_GPU_ADMIN_TOKEN` are supplied.
  - `ggml-rpc` has no per-packet token authentication upstream, so it relies on local loopback isolation. `APPLE_GPU_TOKEN` is reserved for the Phase 4 `metal-service` authenticated HTTP proxy.
  - Prefer `APPLE_GPU_ADMIN_TOKEN` (env var) and `hostd.existingSecretName` over CLI flags or `--set hostd.adminToken`.

## Additional Documentation

- [ARCHITECTURE.md](ARCHITECTURE.md) — module map, invariants, and layer boundaries
- [docs/specs/mvp.md](docs/specs/mvp.md) — Phase 1 `apple-gpu-hostd` specification
- [docs/specs/dra-driver.md](docs/specs/dra-driver.md) — Phase 2/3 DRA driver & k3d E2E specification
- [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md) — third-party notices

## License

Project license is not yet selected (TBD). Third-party notices are recorded in [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
