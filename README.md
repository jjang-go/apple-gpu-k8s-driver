**English** | [한국어](docs/README.ko.md)

# apple-gpu-k8s-driver

Use Apple Silicon Metal GPUs from existing local Kubernetes/K3s clusters on macOS **without spinning up an extra VM**, with a Kubernetes Dynamic Resource Allocation (DRA) + CDI workflow modeled after NVIDIA's DRA driver.

## Purpose & Key Features

Standard local Kubernetes environments on macOS (OrbStack, k3d, Docker Desktop, `apple/container machine`) run inside Linux VMs. Because Apple `Virtualization.framework` does not pass Metal GPUs through to Linux guests, AI/LLM workloads inside Pods normally fall back to CPU-only execution.

`apple-gpu-k8s-driver` bridges that gap with two lightweight Go components:

- **No extra VM required**: Works with your existing local K8s/K3s cluster.
- **NVIDIA-like DRA + CDI UX**: Pods request GPU memory via a standard `ResourceClaim` (`deviceClassName: gpu.apple.com`), and containerd injects the backend endpoint and credentials automatically.
- **Dual execution modes**:
  - `ggml-rpc`: Offloads `llama.cpp` layers directly to a host Metal `ggml-rpc-server`.
  - `metal-service`: Exposes host-native Metal services (e.g., Ollama, MLX, `llama-server`) through a per-Claim token-authenticated streaming reverse proxy (`/v1/proxy/{leaseID}`), injecting `OPENAI_BASE_URL`, `OPENAI_API_KEY`, and `OLLAMA_HOST`.
- **Unified memory budget & automatic reclamation**: Tracks `recommendedMaxWorkingSetSize`, keeps over-budget Pods `Pending`, enforces idempotent Claim leases, reconciles orphans on startup, and stops workers / revokes proxy tokens immediately when Pods are deleted.
- **`LaunchAgent` lifecycle & Prometheus `/metrics`**: Install as a macOS background service (`apple-gpu-hostd install|status|uninstall`) with a `0600` token file, and scrape real-time `IOAccelerator` GPU utilization, memory, leases, and proxy counters.
- **Loopback-only security by default**: `apple-gpu-hostd` refuses non-loopback binds or upstreams without explicit opt-in and a Bearer token, validates `Host` headers against DNS rebinding, strips client auth headers before proxying upstream, and passes a sanitized minimal environment to worker processes.

### Architecture

```mermaid
flowchart TB
  subgraph k8s["Existing K8s / K3s Cluster (1.34+, DRA & CDI)"]
    pod["User Pod (llama.cpp --rpc / OpenAI & Ollama client)"]
    cdi["containerd CDI (injects GGML_RPC_SERVERS or OPENAI_* / OLLAMA_HOST)"]
    dra["apple-gpu-dra-driver DaemonSet (resource.k8s.io/v1 ResourceSlice)"]
    dra -->|"NodePrepare / NodeUnprepare"| cdi
    cdi -->|"Injects runtime env vars"| pod
  end

  subgraph host["macOS Host (Apple Silicon, 127.0.0.1 only)"]
    hostd["apple-gpu-hostd (LaunchAgent, Lease & Memory Budget, /metrics)"]
    rpc["ggml-rpc-server (Metal worker per Claim)"]
    proxy["metal-service Auth Proxy (/v1/proxy/{leaseID})"]
    svc["Native Metal Service (Ollama / MLX, 127.0.0.1:11434)"]
    metal["Apple Silicon Metal GPU & IOAccelerator"]

    hostd -->|"Spawns / stops worker"| rpc
    hostd -->|"Claim token verify & header strip"| proxy
    proxy -->|"Loopback HTTP"| svc
    rpc --> metal
    svc --> metal
    hostd -.->|"Device discovery & telemetry"| metal
  end

  dra <-->|"HTTP/JSON (Bearer token + Host allowlist)"| hostd
  pod -.->|"ggml-rpc mode (loopback TCP)"| rpc
  pod -.->|"metal-service mode (Bearer / X-API-Key)"| proxy
```

#### Request & Reclamation Lifecycle

```mermaid
sequenceDiagram
  autonumber
  participant K8s as K8s Scheduler / Kubelet
  participant DRA as apple-gpu-dra-driver
  participant Hostd as apple-gpu-hostd
  participant CDI as containerd CDI
  participant Pod as User Pod

  K8s->>DRA: NodePrepareResources (ResourceClaim + memory request)
  DRA->>Hostd: POST /v1/leases (Bearer admin token)
  Hostd->>Hostd: Reserve unified memory budget & start worker or mint proxy token
  Hostd-->>DRA: Lease (endpoint + Claim token)
  DRA->>CDI: Write transient CDI JSON spec
  CDI-->>Pod: Inject GGML_RPC_SERVERS or OPENAI_* / OLLAMA_HOST
  Pod->>Hostd: Run Metal inference (ggml-rpc worker or /v1/proxy/{leaseID})
  Note over K8s,Pod: Pod deleted
  K8s->>DRA: NodeUnprepareResources
  DRA->>CDI: Delete transient CDI JSON spec
  DRA->>Hostd: DELETE /v1/leases/{leaseID}
  Hostd->>Hostd: Stop worker / revoke Claim token & release memory budget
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

### Option A: 2-Line Homebrew Install + One-Command Setup (Recommended)

```bash
brew install jjang-go/tap/apple-gpu-hostd
apple-gpu-hostd setup --dry-run   # preview plist, kubectl, and Helm commands
apple-gpu-hostd setup
```

`apple-gpu-hostd setup` creates the `0600` admin token file (`~/.config/apple-gpu-hostd/admin.token`), registers the `LaunchAgent`, applies the `apple-gpu-system` namespace and Secret via `--from-file=token=...` (without embedding secrets in CLI arguments), and installs the GHCR Helm OCI chart (`oci://ghcr.io/jjang-go/charts/apple-gpu-k8s-driver`). Pass `--context <ctx>` to target a specific cluster, `--rpc-server-bin <path>` for a custom Metal `ggml-rpc-server`, or `--skip-launchd` / `--skip-k8s` to run either half independently.

### Option B: Manual GitHub Release & GHCR OCI Chart Install

#### 1. Download `apple-gpu-hostd` and verify checksum

```bash
VERSION=0.1.0
BASE_URL="https://github.com/jjang-go/apple-gpu-k8s-driver/releases/download/v${VERSION}"
curl -fsSLO "${BASE_URL}/apple-gpu-hostd_${VERSION}_darwin_arm64.tar.gz"
curl -fsSLO "${BASE_URL}/checksums.txt"
shasum -a 256 -c checksums.txt
tar -xzf "apple-gpu-hostd_${VERSION}_darwin_arm64.tar.gz"
./apple-gpu-hostd --print-device
```

#### 2. Start `apple-gpu-hostd` or install as a `LaunchAgent`

```bash
export APPLE_GPU_ADMIN_TOKEN="$(openssl rand -hex 24)"
./apple-gpu-hostd install --dry-run   # preview plist & Helm commands
./apple-gpu-hostd install
./apple-gpu-hostd status
```

> By default `apple-gpu-hostd install` creates `~/.config/apple-gpu-hostd/admin.token` (`0600`) and references `--admin-token-file` without embedding secrets in the plist. Pass `--rpc-server-bin <path>` if using `ggml-rpc` with a custom Metal-enabled `ggml-rpc-server` binary.

#### 3. Create the token Secret and install the Helm OCI chart

```bash
kubectl create namespace apple-gpu-system
kubectl create secret generic apple-gpu-hostd-token \
  --namespace apple-gpu-system \
  --from-file=token="$HOME/.config/apple-gpu-hostd/admin.token"

helm upgrade --install apple-gpu \
  oci://ghcr.io/jjang-go/charts/apple-gpu-k8s-driver \
  --version 0.1.0 \
  --namespace apple-gpu-system \
  --set hostd.endpoint=http://host.orb.internal:9443 \
  --set hostd.existingSecretName=apple-gpu-hostd-token
```

This chart pulls `ghcr.io/jjang-go/apple-gpu-dra-driver:0.1.0` automatically (`image.tag` defaults to `Chart.yaml` `appVersion`). Verify that the GPU `ResourceSlice` is published:

```bash
kubectl get resourceslices
```

### Option C: Build from Source / Local Development

#### 1. Build `apple-gpu-hostd` and verify Metal detection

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

#### 2. Build standalone Metal `ggml-rpc-server` (for real LLM inference)

```bash
./scripts/build-rpc-server.sh
```

This builds a static Apple Silicon Metal `ggml-rpc-server` binary at `bin/rpc-server`.

#### 3. Start `apple-gpu-hostd` on loopback (or install as a `LaunchAgent`)

Run in the foreground:

```bash
export APPLE_GPU_ADMIN_TOKEN="$(openssl rand -hex 24)"
./bin/apple-gpu-hostd \
  --listen 127.0.0.1:9443 \
  --rpc-bind-host 127.0.0.1 \
  --advertise-host host.orb.internal \
  --rpc-server-bin ./bin/rpc-server \
  --metal-service-upstream http://127.0.0.1:11434
```

Or install as a persistent macOS `LaunchAgent` (creates `~/.config/apple-gpu-hostd/admin.token` with mode `0600` and references `--admin-token-file` without embedding secrets in the plist):

```bash
./bin/apple-gpu-hostd install --dry-run   # preview plist & Helm commands
./bin/apple-gpu-hostd install --rpc-server-bin "$(pwd)/bin/rpc-server"
./bin/apple-gpu-hostd status
./bin/apple-gpu-hostd uninstall
```

> On OrbStack, `host.orb.internal` reaches macOS `127.0.0.1` directly—you do not need to bind `0.0.0.0`.

#### 4. Build the `apple-gpu-dra-driver` image

```bash
mkdir -p bin/linux/arm64
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o bin/linux/arm64/apple-gpu-dra-driver ./cmd/apple-gpu-dra-driver
docker build --platform linux/arm64 -f deploy/docker/Dockerfile.dra-driver -t apple-gpu-dra-driver:dev .
```

If using `k3d`, import the image into your cluster:

```bash
k3d image import apple-gpu-dra-driver:dev -c <your-cluster-name>
```

#### 5. Create the token Secret and install the local Helm chart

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

Verify that the GPU `ResourceSlice` is published:

```bash
kubectl get resourceslices
```

## Usage Examples

### NVIDIA-style 2-line Quickstart (Kubernetes 1.36+)

With `DRAExtendedResource` (Beta, enabled by default in Kubernetes 1.36+), the Helm chart maps `apple-gpu-service` to `gpu.apple.com/metal` and `apple-gpu-rpc` to `gpu.apple.com/rpc`. No `ResourceClaimTemplate`, CEL selector, or `opaque` config is required—just add 2 lines to `resources.limits` (default `4Gi` unified memory budget):

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: metal-service-demo
spec:
  restartPolicy: Never
  containers:
    - name: app
      image: curlimages/curl:8.11.1
      command: ["sh", "-c"]
      args:
        - |
          curl -sf "${OPENAI_BASE_URL}/chat/completions" \
            -H "Authorization: Bearer ${OPENAI_API_KEY}" \
            -H "Content-Type: application/json" \
            -d '{"model":"qwen2.5:3b","messages":[{"role":"user","content":"Say hello in Korean."}]}'
      resources:
        limits:
          gpu.apple.com/metal: 1
```

> Use `gpu.apple.com/rpc: 1` for `ggml-rpc` mode. On Kubernetes 1.34–1.35, set `deviceClasses.service.extendedResourceName=""` / `deviceClasses.rpc.extendedResourceName=""` and use `ResourceClaimTemplate` below.

### Request a Custom Memory Budget (`apple-gpu-service` / `apple-gpu-rpc`)

Because `apple-gpu-service` and `apple-gpu-rpc` embed the mode and CEL selectors, you only need to specify the memory request—no `cel` or `opaque` blocks needed. For `ggml-rpc`, expand CDI-injected `$GGML_RPC_SERVERS` inside `sh -c`:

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
            deviceClassName: apple-gpu-rpc
            capacity:
              requests:
                memory: 8Gi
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

#### Ready-to-use manifests (`deploy/examples/`)

- [pod-metal-service.yaml](deploy/examples/pod-metal-service.yaml) — 2-line `gpu.apple.com/metal: 1` Pod
- [pod-llama-rpc.yaml](deploy/examples/pod-llama-rpc.yaml) — `apple-gpu-rpc` Pod with custom `8Gi` memory
- [deployment-openai-app.yaml](deploy/examples/deployment-openai-app.yaml) — 2-line Python HTTP API Deployment + Service
- [job-batch-summary.yaml](deploy/examples/job-batch-summary.yaml) — Batch inference `Job` with `apple-gpu-service` (`8Gi`)
- [deployment-llama-gateway.yaml](deploy/examples/deployment-llama-gateway.yaml) — Shared `llama-server` gateway Deployment + Service (`apple-gpu-rpc`)

### Scrape Prometheus metrics

```bash
curl -sf -H "Authorization: Bearer $APPLE_GPU_ADMIN_TOKEN" http://127.0.0.1:9443/metrics
```

Exposes `apple_gpu_memory_working_set_bytes`, `apple_gpu_lease_allocated_bytes`, `apple_gpu_lease_available_bytes`, `apple_gpu_active_leases{mode}`, `apple_gpu_proxy_requests_total{status_class}`, and macOS `IOAccelerator` metrics (`apple_gpu_utilization_percent`, `apple_gpu_renderer_utilization_percent`, `apple_gpu_in_use_system_memory_bytes`, `apple_gpu_alloc_system_memory_bytes`).

### Run unit tests and isolated k3d E2E verification

```bash
go vet ./...
go test -race ./...
helm lint charts/apple-gpu-k8s-driver
./scripts/e2e-k3d.sh
```

`scripts/e2e-k3d.sh` creates a temporary `k3d-apple-gpu-dev` cluster using `/tmp/apple-gpu-dev.kubeconfig` (never modifying `~/.kube/config` or existing clusters), verifies `ResourceSlice` publication, CDI injection, host communication, over-budget `Pending` scheduling, automatic failover after Pod deletion, full lease cleanup, `metal-service` proxy auth / `/metrics` / token revocation, and NVIDIA-style 2-line `extendedResourceName` (`gpu.apple.com/metal: 1`, `gpu.apple.com/rpc: 1`), then deletes all temporary resources.

## Troubleshooting

- **`host.k3d.internal` returns `connection refused` on OrbStack**: On OrbStack, `host.k3d.internal` points to the Linux VM bridge gateway rather than macOS. Use `host.orb.internal` instead (`DefaultEndpointCandidates` already probes `host.orb.internal` first).
- **CDI environment variables are missing inside the Pod**: Ensure containerd v3 loads [deploy/k3d/10-cdi.toml](deploy/k3d/10-cdi.toml) under `/var/lib/rancher/k3s/agent/etc/containerd/config-v3.toml.d/10-cdi.toml` with `enable_cdi = true`.
- **Official `ghcr.io/ggml-org/llama.cpp:server` ignores `--rpc`**: Upstream minimal `:server` images do not always compile `GGML_RPC=ON`. Build matching `llama-server` and `ggml-rpc-server` binaries from the same `llama.cpp` commit with `-DGGML_RPC=ON`.
- **Can I run Ollama with Apple Metal?** Not directly inside a Linux Pod via `ggml-rpc`, because official Ollama does not expose an RPC backend flag. Instead, run Ollama natively on macOS (`127.0.0.1:11434`) and deploy Pods with `mode: metal-service` ([deploy/examples/pod-metal-service.yaml](deploy/examples/pod-metal-service.yaml)).
- **Security notes**:
  - `apple-gpu-hostd` binds to loopback (`127.0.0.1`) and allows only loopback `metal-service` upstreams by default; non-loopback targets require both `--allow-non-loopback` and `APPLE_GPU_ADMIN_TOKEN`.
  - `metal-service` proxy requests require a valid, non-expired per-Claim token (`Authorization: Bearer` or `X-API-Key`), strip client auth headers before forwarding upstream, and revoke immediately when the Pod/lease is deleted.
  - `ggml-rpc` has no per-packet token authentication upstream, so it relies on local loopback isolation.
  - Prefer `APPLE_GPU_ADMIN_TOKEN` / `APPLE_GPU_ADMIN_TOKEN_FILE` and `hostd.existingSecretName` over CLI flags or `--set hostd.adminToken`.

## Release Process

1. Update both `version` and `appVersion` in [charts/apple-gpu-k8s-driver/Chart.yaml](charts/apple-gpu-k8s-driver/Chart.yaml) to match the target SemVer (e.g., `0.1.0`).
2. Push a matching Git tag (e.g., `git tag v0.1.0 && git push origin v0.1.0`).
3. [.github/workflows/release.yml](.github/workflows/release.yml) validates the tag and chart, then publishes:
   - Multi-arch DRA image: `ghcr.io/jjang-go/apple-gpu-dra-driver:<version>` (`linux/arm64`, `linux/amd64`)
   - Helm OCI chart: `oci://ghcr.io/jjang-go/charts/apple-gpu-k8s-driver:<version>`
   - GitHub Release macOS binary: `apple-gpu-hostd_<version>_darwin_arm64.tar.gz` and `checksums.txt`

> Newly created GHCR packages default to **Private**. After the first release push, switch package visibility to **Public** once in GitHub Packages settings to allow unauthenticated `helm install` and image pulls.
>
> To auto-update `jjang-go/homebrew-tap` on every release tag, add a `HOMEBREW_TAP_TOKEN` repository secret with push access to `homebrew-tap`. Otherwise, the workflow skips the Formula update step safely.

## Additional Documentation

- [ARCHITECTURE.md](ARCHITECTURE.md) — module map, invariants, and layer boundaries
- [docs/specs/mvp.md](docs/specs/mvp.md) — Phase 1 `apple-gpu-hostd` specification
- [docs/specs/dra-driver.md](docs/specs/dra-driver.md) — Phase 2/3 DRA driver & k3d E2E specification
- [docs/specs/phase4.md](docs/specs/phase4.md) — Phase 4 `metal-service`, `LaunchAgent` & `/metrics` specification
- [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md) — third-party notices

## License

Licensed under the [Apache License 2.0](LICENSE). Third-party notices are recorded in [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
