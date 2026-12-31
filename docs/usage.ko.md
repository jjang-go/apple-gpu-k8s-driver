[English](usage.md) | **한국어** | [← README](README.ko.md)

# 사용법 · 메트릭 · 테스트 · 문제 해결

## 메모리 용량 직접 지정 (`apple-gpu-service` / `apple-gpu-rpc`)

2줄 빠른 시작(`resources.limits: { gpu.apple.com/metal: 1 }`)은 [README.ko.md](README.ko.md#사용-예시)를 참고하세요. 기본 `4Gi` 대신 다른 통합 메모리 예산을 지정하려면 모드와 CEL 셀렉터가 내장된 `DeviceClass`(`apple-gpu-service` 또는 `apple-gpu-rpc`)를 사용하면 됩니다(`cel`·`opaque` 불필요).

`ggml-rpc` 모드에서는 CDI가 런타임에 주입하는 `$GGML_RPC_SERVERS`를 `sh -c` 안에서 확장해야 합니다:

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

## 예제 매니페스트 (`deploy/examples/`)

- [pod-metal-service.yaml](../deploy/examples/pod-metal-service.yaml) — 2줄 `gpu.apple.com/metal: 1` Pod
- [pod-llama-rpc.yaml](../deploy/examples/pod-llama-rpc.yaml) — `apple-gpu-rpc` `8Gi` 메모리 지정 Pod
- [deployment-openai-app.yaml](../deploy/examples/deployment-openai-app.yaml) — 2줄 Python HTTP API Deployment + Service
- [job-batch-summary.yaml](../deploy/examples/job-batch-summary.yaml) — `apple-gpu-service`(`8Gi`) 배치 추론 `Job`
- [deployment-llama-gateway.yaml](../deploy/examples/deployment-llama-gateway.yaml) — 공유 `llama-server` 게이트웨이 Deployment + Service (`apple-gpu-rpc`)

## 상태 진단 및 버전 확인

```bash
apple-gpu-hostd doctor
apple-gpu-hostd version
```

`apple-gpu-hostd doctor`는 `hostd`(`/v1/healthz`), 관리 토큰 파일 권한(`0600`), `rpc-server`, `metal-service` 업스트림, Kubernetes `ResourceSlice`·`DeviceClass` 상태를 한 번에 점검합니다. `FAIL` 항목이 있으면 종료 코드 1을 반환합니다.

## Prometheus 메트릭 조회

```bash
curl -sf -H "Authorization: Bearer $APPLE_GPU_ADMIN_TOKEN" http://127.0.0.1:9443/metrics
```

노출 지표:

- 리스 및 메모리 예산: `apple_gpu_memory_working_set_bytes`, `apple_gpu_lease_allocated_bytes`, `apple_gpu_lease_available_bytes`, `apple_gpu_active_leases{mode}`
- 프록시 요청 카운터: `apple_gpu_proxy_requests_total{status_class}`
- macOS `IOAccelerator`: `apple_gpu_utilization_percent`, `apple_gpu_renderer_utilization_percent`, `apple_gpu_in_use_system_memory_bytes`, `apple_gpu_alloc_system_memory_bytes`

## 단위 테스트 및 격리된 k3d E2E 검증

```bash
go vet ./...
go test -race ./...
helm lint charts/apple-gpu-k8s-driver
./scripts/e2e-k3d.sh
```

`scripts/e2e-k3d.sh`는 `/tmp/apple-gpu-dev.kubeconfig`와 임시 `k3d-apple-gpu-dev` 클러스터만 사용해 기존 `~/.kube/config`나 클러스터를 건드리지 않으며, 7개 항목(`ResourceSlice` 게시, CDI 주입, 호스트 통신, 예산 초과 `Pending`, Pod 삭제 후 자동 실행 및 리스 0건 회수, `metal-service` 프록시 인증/메트릭/토큰 폐기, NVIDIA식 2줄 `extendedResourceName` `gpu.apple.com/metal: 1`·`gpu.apple.com/rpc: 1`)을 검증한 뒤 모두 자동 정리합니다.

## 자주 발생하는 문제와 해결 방법

- **OrbStack에서 `host.k3d.internal`이 `connection refused`로 실패**: OrbStack에서는 `host.k3d.internal`이 Linux VM 브리지 게이트웨이로 연결됩니다. macOS 호스트에 연결되는 `host.orb.internal`을 사용하세요(`DefaultEndpointCandidates`가 `host.orb.internal`을 우선 탐색합니다).
- **Pod 안에 CDI 환경변수가 주입되지 않음**: containerd v3 설정 드롭인 [deploy/k3d/10-cdi.toml](../deploy/k3d/10-cdi.toml)이 `/var/lib/rancher/k3s/agent/etc/containerd/config-v3.toml.d/10-cdi.toml`에 마운트되고 `enable_cdi = true`인지 확인하세요.
- **공식 `ghcr.io/ggml-org/llama.cpp:server`가 `--rpc`를 무시함**: 업스트림 최소 `:server` 이미지는 `GGML_RPC=ON`이 꺼져 있을 수 있습니다. 동봉된 `rpc-server`와 동일한 `llama.cpp` 태그로 빌드된 `ghcr.io/jjang-go/llama-server-rpc:v1.2.0` 프리빌트 이미지를 사용하세요.
- **Ollama를 Apple Metal로 쓸 수 있나요?**: 공식 Ollama는 외부 `--rpc` 옵션을 제공하지 않아 Linux Pod 안에서는 CPU로만 동작합니다. macOS 호스트에서 Ollama(`127.0.0.1:11434`)를 네이티브로 실행하고 Pod는 `gpu.apple.com/metal: 1` 또는 `deviceClassName: apple-gpu-service`로 배포하세요.

## 보안 참고

- `apple-gpu-hostd`는 기본적으로 루프백(`127.0.0.1`) 바인딩과 루프백 `metal-service` 업스트림만 허용하며, 비-루프백 대상은 `--allow-non-loopback`과 `APPLE_GPU_ADMIN_TOKEN`을 함께 지정해야 합니다.
- 루프백에서도 관리 토큰이 필수이며 빈 `--admin-token-file`은 거부됩니다. `--allow-unauthenticated`는 로컬 테스트에서만 사용하세요.
- `metal-service` 프록시 요청은 만료되지 않은 유효한 Claim 전용 토큰(`Authorization: Bearer` 또는 `X-API-Key`)이 필수이며, 업스트림 전달 전 인증 헤더를 제거하고 Pod/리스 삭제 시 즉시 폐기합니다(진행 중인 스트림도 함께 취소).
- `metal-service` 프록시는 추론 경로(예: `POST /v1/chat/completions`, `POST /api/generate`, `GET /api/tags`)만 전달하고 HTTP `Upgrade`는 거부합니다. `/api/pull`, `/api/delete` 같은 모델 관리 경로는 `--metal-service-allow-admin`을 지정해야 합니다.
- `ggml-rpc` 프로토콜은 업스트림 특성상 패킷 단위 토큰 인증이 없어 로컬 루프백 신뢰 경계를 전제로 합니다. 비-루프백 바인딩에는 `--allow-non-loopback`과 `--allow-insecure-rpc-non-loopback`이 모두 필요합니다.
- `ResourceClaim`은 `DeviceClass`가 고정한 `mode`를 덮어쓸 수 없습니다.
- CLI 플래그나 `--set hostd.adminToken` 대신 `APPLE_GPU_ADMIN_TOKEN` / `APPLE_GPU_ADMIN_TOKEN_FILE` 및 `hostd.existingSecretName` 사용을 권장합니다.
