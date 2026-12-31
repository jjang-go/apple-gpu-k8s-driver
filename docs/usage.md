**English** | [한국어](usage.ko.md) | [← README](../README.md)

# Usage, Metrics, Testing & Troubleshooting

## Custom Memory Budget (`apple-gpu-service` / `apple-gpu-rpc`)

For the 2-line quickstart (`resources.limits: { gpu.apple.com/metal: 1 }`), see [README.md](../README.md#usage-examples). When you need a custom unified memory budget instead of the default `4Gi`, reference the preconfigured `DeviceClass` (`apple-gpu-service` or `apple-gpu-rpc`)—no `cel` selector or `opaque` block is needed.

For `ggml-rpc`, expand CDI-injected `$GGML_RPC_SERVERS` inside `sh -c`:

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
      image: ghcr.io/jjang-go/llama-server-rpc:v1.2.0
      command: ["sh", "-c"]
      args:
        - exec llama-server -m /models/model.gguf --rpc "$GGML_RPC_SERVERS" -ngl 99 --host 0.0.0.0 --port 8080
      resources:
        claims:
          - name: gpu
```

## Example Manifests (`deploy/examples/`)

- [pod-metal-service.yaml](../deploy/examples/pod-metal-service.yaml) — 2-line `gpu.apple.com/metal: 1` Pod
- [pod-llama-rpc.yaml](../deploy/examples/pod-llama-rpc.yaml) — `apple-gpu-rpc` Pod with custom `8Gi` memory
- [deployment-openai-app.yaml](../deploy/examples/deployment-openai-app.yaml) — 2-line Python HTTP API Deployment + Service
- [job-batch-summary.yaml](../deploy/examples/job-batch-summary.yaml) — Batch inference `Job` with `apple-gpu-service` (`8Gi`)
- [deployment-llama-gateway.yaml](../deploy/examples/deployment-llama-gateway.yaml) — Shared `llama-server` gateway Deployment + Service (`apple-gpu-rpc`)

## Diagnostics & Version

```bash
apple-gpu-hostd doctor
apple-gpu-hostd version
```

`apple-gpu-hostd doctor` checks `hostd` (`/v1/healthz`), admin token file permissions (`0600`), `rpc-server`, the `metal-service` upstream, and Kubernetes `ResourceSlice` / `DeviceClass` status. It exits non-zero if any check fails (`FAIL`).

## Prometheus Metrics

```bash
curl -sf -H "Authorization: Bearer $APPLE_GPU_ADMIN_TOKEN" http://127.0.0.1:9443/metrics
```

Exposed metrics:

- Lease & memory budget: `apple_gpu_memory_working_set_bytes`, `apple_gpu_lease_allocated_bytes`, `apple_gpu_lease_available_bytes`, `apple_gpu_active_leases{mode}`
- Proxy counter: `apple_gpu_proxy_requests_total{status_class}`
- macOS `IOAccelerator`: `apple_gpu_utilization_percent`, `apple_gpu_renderer_utilization_percent`, `apple_gpu_in_use_system_memory_bytes`, `apple_gpu_alloc_system_memory_bytes`

## Verification & E2E Tests

```bash
go vet ./...
go test -race ./...
helm lint charts/apple-gpu-k8s-driver
./scripts/e2e-k3d.sh
```

`scripts/e2e-k3d.sh` creates an isolated `k3d-apple-gpu-dev` cluster with `/tmp/apple-gpu-dev.kubeconfig` (leaving `~/.kube/config` and existing clusters untouched), verifies 7 checks—`ResourceSlice` publication, CDI injection, host communication, over-budget `Pending` scheduling, automatic failover after Pod deletion, `metal-service` proxy auth / `/metrics` / token revocation, and NVIDIA-style 2-line `extendedResourceName` (`gpu.apple.com/metal: 1`, `gpu.apple.com/rpc: 1`)—and deletes all temporary resources afterward.

## Troubleshooting

- **`host.k3d.internal` returns `connection refused` on OrbStack**: On OrbStack, `host.k3d.internal` points to the Linux VM bridge gateway rather than macOS. Use `host.orb.internal` instead (`DefaultEndpointCandidates` probes `host.orb.internal` first).
- **CDI environment variables are missing inside the Pod**: Ensure containerd v3 loads [deploy/k3d/10-cdi.toml](../deploy/k3d/10-cdi.toml) under `/var/lib/rancher/k3s/agent/etc/containerd/config-v3.toml.d/10-cdi.toml` with `enable_cdi = true`.
- **Official `ghcr.io/ggml-org/llama.cpp:server` ignores `--rpc`**: Upstream minimal `:server` images do not always compile `GGML_RPC=ON`. Use our prebuilt matching image `ghcr.io/jjang-go/llama-server-rpc:v1.2.0` (built from the same `llama.cpp` tag as the bundled `rpc-server`).
- **Can I run Ollama with Apple Metal?** Not directly inside a Linux Pod via `ggml-rpc`, because official Ollama does not expose an RPC backend flag. Run Ollama natively on macOS (`127.0.0.1:11434`) and deploy Pods with `gpu.apple.com/metal: 1` or `deviceClassName: apple-gpu-service`.

## Security Notes

- `apple-gpu-hostd` binds to loopback (`127.0.0.1`) and allows only loopback `metal-service` upstreams by default; non-loopback targets require both `--allow-non-loopback` and `APPLE_GPU_ADMIN_TOKEN`.
- An admin token is required even on loopback (an empty `--admin-token-file` is rejected). Use `--allow-unauthenticated` only for local testing.
- `metal-service` proxy requests require a valid, non-expired per-Claim token (`Authorization: Bearer` or `X-API-Key`), strip client auth headers before forwarding upstream, and revoke immediately when the Pod/lease is deleted (in-flight streams are cancelled too).
- The `metal-service` proxy only forwards inference routes (for example `POST /v1/chat/completions`, `POST /api/generate`, `GET /api/tags`) and rejects HTTP `Upgrade`. Model management routes such as `/api/pull` or `/api/delete` require `--metal-service-allow-admin`.
- `ggml-rpc` has no per-packet token authentication upstream, so it relies on local loopback isolation. Binding it to a non-loopback address requires both `--allow-non-loopback` and `--allow-insecure-rpc-non-loopback`.
- A `ResourceClaim` cannot override the `mode` fixed by its `DeviceClass`.
- Prefer `APPLE_GPU_ADMIN_TOKEN` / `APPLE_GPU_ADMIN_TOKEN_FILE` and `hostd.existingSecretName` over CLI flags or `--set hostd.adminToken`.
