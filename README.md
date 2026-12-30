**English** | [한국어](docs/README.ko.md)

# apple-gpu-k8s-driver

Use Apple Silicon Metal GPUs from existing local Kubernetes/K3s clusters on macOS **without spinning up an extra VM**, with NVIDIA-like `resources.limits` and DRA (`resource.k8s.io/v1`) + CDI support.

## Purpose & Key Features

Standard local Kubernetes tools on macOS run inside Linux VMs where `Virtualization.framework` does not pass Metal GPUs through. `apple-gpu-k8s-driver` bridges that gap with two lightweight Go components:

- **No extra VM**: Works with your existing OrbStack, k3d, Docker Desktop, or `apple/container machine` cluster.
- **NVIDIA-like 2-line UX**: Request GPUs with `gpu.apple.com/metal: 1` or `gpu.apple.com/rpc: 1` (Kubernetes 1.36+), or specify custom memory budgets via `ResourceClaimTemplate`.
- **Dual modes**: `metal-service` (authenticated streaming proxy to Ollama/MLX/`llama-server`) and `ggml-rpc` (per-Claim Metal `ggml-rpc-server` worker).
- **Unified memory budget & automatic reclamation**: Tracks `recommendedMaxWorkingSetSize`, keeps over-budget Pods `Pending`, and stops workers / revokes tokens immediately on Pod deletion.
- **Loopback-only by default & Prometheus `/metrics`**: Enforces `127.0.0.1`, Bearer/Claim token auth, `Host` allowlisting, auth header stripping, and exposes `IOAccelerator` metrics.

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

`Qwen2.5-1.5B-Instruct` Q4_K_M across the same 6 prompts in isolated `k3d` (`rancher/k3s:v1.36.4-k3s1`):

| Metric | CPU-only Pod (`-ngl 0`) | Metal GPU DRA Pod (`ggml-rpc`) | Difference |
| --- | :---: | :---: | :---: |
| Average generation speed | 4.83 tok/s | **111.99 tok/s** | **23.2x faster** |
| Peak `IOAccelerator` `Device Utilization %` | 21% (5.4% nonzero samples) | **84%** (80.0% nonzero samples) | Real Metal GPU load |
| `IOAccelerator` `In use system memory` delta | +3 MiB | **+1,111 MiB** (peak 1,895 MiB) | Model offloaded to GPU |

## Prerequisites

- **macOS on Apple Silicon** (M1–M4+) with Xcode Command Line Tools
- **Go** 1.26+ (when building from source)
- **Kubernetes** 1.34+ with `resource.k8s.io/v1` DRA and containerd CDI enabled (`enable_cdi = true`; 1.36+ for `resources.limits` shorthand)
- **kubectl** and **Helm** 3+/4+
- **cmake** (optional, only for building `ggml-rpc-server` from source)

## Installation

```bash
brew install jjang-go/tap/apple-gpu-hostd
apple-gpu-hostd setup --dry-run   # preview plist, kubectl, and Helm commands
apple-gpu-hostd setup
```

For manual GitHub Release installation, source builds, `k3d` image imports, and Kubernetes 1.34–1.35 flags, see [docs/installation.md](docs/installation.md).

## Usage Examples

On Kubernetes 1.36+ (`DRAExtendedResource` enabled by default), add 2 lines to request the default `4Gi` Metal service proxy:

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

Use `gpu.apple.com/rpc: 1` for `ggml-rpc` mode. For custom memory budgets (`apple-gpu-service` / `apple-gpu-rpc`), all 5 example manifests under [deploy/examples/](deploy/examples/), Prometheus `/metrics`, E2E tests, troubleshooting, and security notes, see [docs/usage.md](docs/usage.md).

## Documentation

| Guide | Description |
| --- | --- |
| [docs/installation.md](docs/installation.md) | Manual release install, `LaunchAgent`, source builds, and local Helm setup |
| [docs/usage.md](docs/usage.md) | Custom memory claims, example manifests, `/metrics`, E2E tests, troubleshooting, and security |
| [docs/releasing.md](docs/releasing.md) | Tag release workflow, GHCR OCI visibility, and Homebrew tap automation |
| [ARCHITECTURE.md](ARCHITECTURE.md) | Module map, invariants, and layer boundaries |
| [docs/specs/](docs/specs/) | Specifications ([mvp](docs/specs/mvp.md), [dra-driver](docs/specs/dra-driver.md), [phase4](docs/specs/phase4.md)) |

## License

Licensed under the [Apache License 2.0](LICENSE). Third-party notices are recorded in [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
