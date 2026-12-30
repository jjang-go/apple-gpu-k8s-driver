[English](../README.md) | **한국어**

# apple-gpu-k8s-driver

macOS에서 **별도 가상머신을 추가로 띄우지 않고** 기존 로컬 Kubernetes/K3s 클러스터에서 Apple Silicon Metal GPU를 사용하기 위한 프로젝트입니다. NVIDIA의 Kubernetes DRA 드라이버와 유사한 DRA(`resource.k8s.io/v1`) + CDI 사용자 경험을 제공합니다.

## 목적과 주요 기능

macOS의 로컬 Kubernetes 환경(OrbStack, k3d, Docker Desktop, `apple/container machine`)은 모두 Linux VM 안에서 실행됩니다. Apple `Virtualization.framework`가 Linux 게스트에 Metal GPU 패스스루를 제공하지 않아, Pod 안에서 실행하는 AI/LLM 워크로드는 기본적으로 CPU로만 동작합니다.

`apple-gpu-k8s-driver`는 경량 Go 컴포넌트 2개로 이 문제를 해결합니다.

- **별도 VM 불필요**: 기존 로컬 K8s/K3s 클러스터를 그대로 사용합니다.
- **NVIDIA와 유사한 DRA + CDI UX**: Pod에서 `ResourceClaim`(`deviceClassName: gpu.apple.com`)으로 GPU 메모리를 요청하면 containerd가 접속 엔드포인트와 인증 정보를 자동 주입합니다.
- **이중 실행 모드 지원**:
  - `ggml-rpc`: `llama.cpp` 레이어를 호스트 Metal `ggml-rpc-server`로 직접 오프로딩합니다.
  - `metal-service`: 호스트 네이티브 Metal 서비스(Ollama, MLX, `llama-server` 등)를 Claim 단위 토큰 인증 스트리밍 리버스 프록시(`/v1/proxy/{leaseID}`)로 연결하고 `OPENAI_BASE_URL`, `OPENAI_API_KEY`, `OLLAMA_HOST`를 자동 주입합니다.
- **통합 메모리 예산 관리 및 자동 회수**: `recommendedMaxWorkingSetSize`를 기준으로 예산을 관리하고, 한도 초과 Pod는 `Pending`으로 대기시키며, 멱등 리스·기동 시 고아 리스 정리·Pod 삭제 시 워커 자동 종료 및 프록시 토큰 즉시 폐기를 수행합니다.
- **`LaunchAgent` 관리 및 Prometheus `/metrics`**: `apple-gpu-hostd install|status|uninstall`과 `0600` 토큰 파일로 상시 실행하고, 실시간 `IOAccelerator` GPU 사용률·메모리·리스·프록시 카운터를 조회합니다.
- **기본 루프백 전용 보안**: `apple-gpu-hostd`는 명시적 옵트인과 관리 토큰 없이 비-루프백 바인딩 및 업스트림을 거부하고, `Host` 헤더 검증(DNS 리바인딩 방어), 프록시 인증 헤더 제거, 워커 최소 환경변수 격리를 적용합니다.

### 아키텍처

```mermaid
flowchart TB
  subgraph k8s["기존 K8s / K3s 클러스터 (1.34+, DRA & CDI)"]
    pod["사용자 Pod (llama.cpp --rpc / OpenAI·Ollama 클라이언트)"]
    cdi["containerd CDI (GGML_RPC_SERVERS 또는 OPENAI_* / OLLAMA_HOST 주입)"]
    dra["apple-gpu-dra-driver DaemonSet (resource.k8s.io/v1 ResourceSlice)"]
    dra -->|"NodePrepare / NodeUnprepare"| cdi
    cdi -->|"런타임 환경변수 주입"| pod
  end

  subgraph host["macOS 호스트 (Apple Silicon, 127.0.0.1 전용)"]
    hostd["apple-gpu-hostd (LaunchAgent, 리스·메모리 예산, /metrics)"]
    rpc["ggml-rpc-server (Claim별 Metal 워커)"]
    proxy["metal-service 인증 프록시 (/v1/proxy/{leaseID})"]
    svc["호스트 네이티브 Metal 서비스 (Ollama / MLX, 127.0.0.1:11434)"]
    metal["Apple Silicon Metal GPU & IOAccelerator"]

    hostd -->|"워커 기동·종료"| rpc
    hostd -->|"Claim 토큰 검증·인증 헤더 제거"| proxy
    proxy -->|"루프백 HTTP"| svc
    rpc --> metal
    svc --> metal
    hostd -.->|"디바이스 탐색·텔레메트리"| metal
  end

  dra <-->|"HTTP/JSON (Bearer 토큰 + Host 허용 목록)"| hostd
  pod -.->|"ggml-rpc 모드 (루프백 TCP)"| rpc
  pod -.->|"metal-service 모드 (Bearer / X-API-Key)"| proxy
```

#### 요청 및 회수 수명주기

```mermaid
sequenceDiagram
  autonumber
  participant K8s as K8s 스케줄러 / Kubelet
  participant DRA as apple-gpu-dra-driver
  participant Hostd as apple-gpu-hostd
  participant CDI as containerd CDI
  participant Pod as 사용자 Pod

  K8s->>DRA: NodePrepareResources (ResourceClaim + 메모리 요청)
  DRA->>Hostd: POST /v1/leases (Bearer 관리 토큰)
  Hostd->>Hostd: 통합 메모리 예산 예약 및 워커 기동 또는 프록시 토큰 발급
  Hostd-->>DRA: 리스 응답 (엔드포인트 + Claim 토큰)
  DRA->>CDI: 임시 CDI JSON 스펙 작성
  CDI-->>Pod: GGML_RPC_SERVERS 또는 OPENAI_* / OLLAMA_HOST 주입
  Pod->>Hostd: Metal GPU 추론 실행 (ggml-rpc 워커 또는 /v1/proxy/{leaseID})
  Note over K8s,Pod: Pod 삭제
  K8s->>DRA: NodeUnprepareResources
  DRA->>CDI: 임시 CDI JSON 스펙 삭제
  DRA->>Hostd: DELETE /v1/leases/{leaseID}
  Hostd->>Hostd: 워커 종료 / Claim 토큰 즉시 폐기 및 메모리 예산 반환
```

### Apple M4 Pro 실측 벤치마크

Apple M4 Pro(통합 메모리 24GB)에서 격리된 `k3d`(`rancher/k3s:v1.36.4-k3s1`) 클러스터로 `Qwen2.5-1.5B-Instruct` Q4_K_M(1.0GB) 모델에 동일한 6개 프롬프트를 호출한 결과입니다.

| 지표 | CPU 전용 Pod (`-ngl 0`) | Metal GPU DRA Pod (`ggml-rpc`) | 차이 |
| --- | :---: | :---: | :---: |
| 평균 생성 속도 | 4.83 tok/s | **111.99 tok/s** | **23.2배 빠름** |
| 피크 `IOAccelerator` `Device Utilization %` | 21% (비영 샘플 5.4%) | **84%** (비영 샘플 80.0%) | 실제 Metal GPU 부하 확인 |
| `IOAccelerator` `In use system memory` 증가 | +3 MiB | **+1,111 MiB** (피크 1,895 MiB) | 모델 GPU 오프로딩 확인 |

추가로 `Qwen2.5-3B-Instruct` Q4_K_M(2.0GB) 병렬 2슬롯 22초 연속 부하 테스트에서 **GPU 사용률 85~92%**(평균 76.5%, 피크 92%, 피크 메모리 3,111 MiB)가 유지되고 Pod 삭제 시 리스·프로세스가 모두 회수되는 것을 확인했습니다.

## 사전 요구사항

- **Apple Silicon Mac** (M1~M4+)
- **Xcode Command Line Tools** (`Metal.framework`, `clang` 포함)
- **Go** 1.26+ (`go1.27.5 darwin/arm64`에서 검증)
- **Docker / OrbStack** 및 **k3d** (로컬 클러스터 테스트용)
- **Kubernetes** 1.34+ (`resource.k8s.io/v1` DRA 및 containerd CDI `enable_cdi = true` 활성화)
- **kubectl**, **Helm** 3+/4+
- **cmake** (`llama.cpp` `ggml-rpc-server` 직접 빌드 시 필요)

## 설치 방법

### 방법 A: Homebrew 2줄 설치 + 원커맨드 셋업 (권장)

```bash
brew install jjang-go/tap/apple-gpu-hostd
apple-gpu-hostd setup --dry-run   # plist, kubectl, Helm 명령 미리 보기
apple-gpu-hostd setup
```

`apple-gpu-hostd setup`은 `0600` 관리 토큰 파일(`~/.config/apple-gpu-hostd/admin.token`) 생성, `LaunchAgent` 등록, `--from-file=token=...` 기반 `apple-gpu-system` Namespace·Secret 적용(CLI 인자에 비밀값 미노출), GHCR Helm OCI 차트(`oci://ghcr.io/jjang-go/charts/apple-gpu-k8s-driver`) 설치를 한 번에 처리합니다. 특정 클러스터는 `--context <ctx>`, 커스텀 `ggml-rpc-server`는 `--rpc-server-bin <경로>`, 한쪽만 실행할 때는 `--skip-launchd` / `--skip-k8s`를 지정하세요.

### 방법 B: GitHub Release 및 GHCR OCI 차트 수동 설치

#### 1. `apple-gpu-hostd` 다운로드 및 체크섬 검증

```bash
VERSION=0.1.0
BASE_URL="https://github.com/jjang-go/apple-gpu-k8s-driver/releases/download/v${VERSION}"
curl -fsSLO "${BASE_URL}/apple-gpu-hostd_${VERSION}_darwin_arm64.tar.gz"
curl -fsSLO "${BASE_URL}/checksums.txt"
shasum -a 256 -c checksums.txt
tar -xzf "apple-gpu-hostd_${VERSION}_darwin_arm64.tar.gz"
./apple-gpu-hostd --print-device
```

#### 2. `apple-gpu-hostd` 실행 또는 `LaunchAgent` 설치

```bash
export APPLE_GPU_ADMIN_TOKEN="$(openssl rand -hex 24)"
./apple-gpu-hostd install --dry-run   # plist 및 Helm 명령 미리 보기
./apple-gpu-hostd install
./apple-gpu-hostd status
```

> 기본값으로 `apple-gpu-hostd install`은 `~/.config/apple-gpu-hostd/admin.token`(`0600`)을 생성하고 plist에는 `--admin-token-file` 경로만 기록합니다. Metal이 활성화된 별도 `ggml-rpc-server` 바이너리를 쓰려면 `--rpc-server-bin <경로>`를 전달하세요.

#### 3. 토큰 Secret 생성 및 Helm OCI 차트 설치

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

차트는 `ghcr.io/jjang-go/apple-gpu-dra-driver:0.1.0` 이미지를 자동으로 가져옵니다(`image.tag` 기본값은 `Chart.yaml`의 `appVersion`). GPU `ResourceSlice` 게시 여부를 확인하세요.

```bash
kubectl get resourceslices
```

### 방법 C: 소스 빌드 / 로컬 개발 설치

#### 1. `apple-gpu-hostd` 빌드 및 Metal 감지 확인

```bash
go build -o bin/apple-gpu-hostd ./cmd/apple-gpu-hostd
./bin/apple-gpu-hostd --print-device
```

출력 예시:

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

#### 2. Metal 활성화 `ggml-rpc-server` 단일 바이너리 빌드 (실제 LLM 추론용)

```bash
./scripts/build-rpc-server.sh
```

Apple Silicon Metal이 내장된 정적 바이너리가 `bin/rpc-server`에 생성됩니다.

#### 3. 루프백 전용 `apple-gpu-hostd` 실행 (또는 `LaunchAgent` 설치)

포그라운드 실행:

```bash
export APPLE_GPU_ADMIN_TOKEN="$(openssl rand -hex 24)"
./bin/apple-gpu-hostd \
  --listen 127.0.0.1:9443 \
  --rpc-bind-host 127.0.0.1 \
  --advertise-host host.orb.internal \
  --rpc-server-bin ./bin/rpc-server \
  --metal-service-upstream http://127.0.0.1:11434
```

macOS `LaunchAgent` 상시 서비스로 설치(`~/.config/apple-gpu-hostd/admin.token`을 `0600`으로 생성하고 plist에는 `--admin-token-file` 경로만 기록):

```bash
./bin/apple-gpu-hostd install --dry-run   # plist 및 Helm 명령 미리 보기
./bin/apple-gpu-hostd install --rpc-server-bin "$(pwd)/bin/rpc-server"
./bin/apple-gpu-hostd status
./bin/apple-gpu-hostd uninstall
```

> OrbStack에서는 `host.orb.internal`이 macOS `127.0.0.1`에 바로 닿으므로 `0.0.0.0`으로 열 필요가 없습니다.

#### 4. `apple-gpu-dra-driver` 이미지 빌드

```bash
mkdir -p bin/linux/arm64
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o bin/linux/arm64/apple-gpu-dra-driver ./cmd/apple-gpu-dra-driver
docker build --platform linux/arm64 -f deploy/docker/Dockerfile.dra-driver -t apple-gpu-dra-driver:dev .
```

`k3d` 클러스터를 쓰는 경우 이미지를 임포트합니다.

```bash
k3d image import apple-gpu-dra-driver:dev -c <클러스터-이름>
```

#### 5. 토큰 Secret 생성 및 로컬 Helm 차트 설치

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

GPU `ResourceSlice` 게시 확인:

```bash
kubectl get resourceslices
```

## 사용 예시

### NVIDIA식 2줄 빠른 시작 (Kubernetes 1.36+)

`DRAExtendedResource`(Kubernetes 1.36+ Beta 기본 활성)를 통해 Helm 차트가 `apple-gpu-service`를 `gpu.apple.com/metal`에, `apple-gpu-rpc`를 `gpu.apple.com/rpc`에 자동 연결합니다. `ResourceClaimTemplate`, CEL 셀렉터, `opaque` 설정 없이 `resources.limits` 2줄만 적으면 됩니다(기본 통합 메모리 예산 `4Gi`):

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

> `ggml-rpc` 모드는 `gpu.apple.com/rpc: 1`을 사용합니다. Kubernetes 1.34~1.35에서는 `deviceClasses.service.extendedResourceName=""` / `deviceClasses.rpc.extendedResourceName=""`로 끄고 아래 `ResourceClaimTemplate` 방식을 사용하세요.

### 메모리 용량 직접 지정 (`apple-gpu-service` / `apple-gpu-rpc`)

`apple-gpu-service`와 `apple-gpu-rpc` `DeviceClass`에 모드와 CEL 셀렉터가 내장되어 있어 `cel`·`opaque` 없이 메모리 크기만 적으면 됩니다. `ggml-rpc` 모드에서는 CDI가 런타임에 주입하는 `$GGML_RPC_SERVERS`를 `sh -c` 안에서 확장해야 합니다:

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
      image: <rpc-활성화-llama-server-이미지>
      command: ["sh", "-c"]
      args:
        - exec llama-server -m /models/model.gguf --rpc "$GGML_RPC_SERVERS" -ngl 99 --host 0.0.0.0 --port 8080
      resources:
        claims:
          - name: gpu
```

#### 예제 매니페스트 (`deploy/examples/`)

- [pod-metal-service.yaml](../deploy/examples/pod-metal-service.yaml) — 2줄 `gpu.apple.com/metal: 1` Pod
- [pod-llama-rpc.yaml](../deploy/examples/pod-llama-rpc.yaml) — `apple-gpu-rpc` `8Gi` 메모리 지정 Pod
- [deployment-openai-app.yaml](../deploy/examples/deployment-openai-app.yaml) — 2줄 Python HTTP API Deployment + Service
- [job-batch-summary.yaml](../deploy/examples/job-batch-summary.yaml) — `apple-gpu-service`(`8Gi`) 배치 추론 `Job`
- [deployment-llama-gateway.yaml](../deploy/examples/deployment-llama-gateway.yaml) — 공유 `llama-server` 게이트웨이 Deployment + Service (`apple-gpu-rpc`)

### Prometheus 메트릭 조회

```bash
curl -sf -H "Authorization: Bearer $APPLE_GPU_ADMIN_TOKEN" http://127.0.0.1:9443/metrics
```

`apple_gpu_memory_working_set_bytes`, `apple_gpu_lease_allocated_bytes`, `apple_gpu_lease_available_bytes`, `apple_gpu_active_leases{mode}`, `apple_gpu_proxy_requests_total{status_class}` 및 macOS `IOAccelerator` 지표(`apple_gpu_utilization_percent`, `apple_gpu_renderer_utilization_percent`, `apple_gpu_in_use_system_memory_bytes`, `apple_gpu_alloc_system_memory_bytes`)를 노출합니다.

### 단위 테스트 및 격리된 k3d E2E 검증

```bash
go vet ./...
go test -race ./...
helm lint charts/apple-gpu-k8s-driver
./scripts/e2e-k3d.sh
```

`scripts/e2e-k3d.sh`는 `/tmp/apple-gpu-dev.kubeconfig`와 임시 `k3d-apple-gpu-dev` 클러스터만 사용하므로 기존 `~/.kube/config`나 클러스터를 건드리지 않으며, `ResourceSlice` 게시·CDI 주입·호스트 통신·예산 초과 `Pending`·Pod 삭제 후 대기 Pod 자동 실행 및 리스 0건 회수·`metal-service` 프록시 인증/메트릭/토큰 폐기·NVIDIA식 2줄 `extendedResourceName`(`gpu.apple.com/metal: 1`, `gpu.apple.com/rpc: 1`)까지 검증한 뒤 모두 자동 정리합니다.

## 자주 발생하는 문제와 해결 방법

- **OrbStack에서 `host.k3d.internal`이 `connection refused`로 실패**: OrbStack에서는 `host.k3d.internal`이 Linux VM 브리지 게이트웨이로 연결됩니다. macOS 호스트에 연결되는 `host.orb.internal`을 사용하세요(`DefaultEndpointCandidates`가 `host.orb.internal`을 우선 탐색합니다).
- **Pod 안에 CDI 환경변수가 주입되지 않음**: containerd v3 설정 드롭인 [deploy/k3d/10-cdi.toml](../deploy/k3d/10-cdi.toml)이 `/var/lib/rancher/k3s/agent/etc/containerd/config-v3.toml.d/10-cdi.toml`에 마운트되고 `enable_cdi = true`인지 확인하세요.
- **공식 `ghcr.io/ggml-org/llama.cpp:server`가 `--rpc`를 무시함**: 업스트림 최소 `:server` 이미지는 `GGML_RPC=ON`이 꺼져 있을 수 있습니다. 동일한 `llama.cpp` 커밋에서 `-DGGML_RPC=ON`으로 `llama-server`와 `ggml-rpc-server`를 함께 빌드해야 합니다.
- **Ollama를 Apple Metal로 쓸 수 있나요?**: 공식 Ollama는 외부 `--rpc` 옵션을 제공하지 않아 Linux Pod 안에서는 CPU로만 동작합니다. 대신 macOS 호스트에서 Ollama(`127.0.0.1:11434`)를 네이티브로 실행하고 Pod를 `mode: metal-service`([deploy/examples/pod-metal-service.yaml](../deploy/examples/pod-metal-service.yaml))로 배포하세요.
- **보안 참고**:
  - `apple-gpu-hostd`는 기본적으로 루프백(`127.0.0.1`) 바인딩과 루프백 `metal-service` 업스트림만 허용하며, 비-루프백 대상은 `--allow-non-loopback`과 `APPLE_GPU_ADMIN_TOKEN`을 함께 지정해야 합니다.
  - `metal-service` 프록시 요청은 만료되지 않은 유효한 Claim 전용 토큰(`Authorization: Bearer` 또는 `X-API-Key`)이 필수이며, 업스트림 전달 전 인증 헤더를 제거하고 Pod/리스 삭제 시 즉시 폐기합니다.
  - `ggml-rpc` 프로토콜은 업스트림 특성상 패킷 단위 토큰 인증이 없어 로컬 루프백 신뢰 경계를 전제로 합니다.
  - CLI 플래그나 `--set hostd.adminToken` 대신 `APPLE_GPU_ADMIN_TOKEN` / `APPLE_GPU_ADMIN_TOKEN_FILE` 및 `hostd.existingSecretName` 사용을 권장합니다.

## 릴리스 절차

1. [charts/apple-gpu-k8s-driver/Chart.yaml](../charts/apple-gpu-k8s-driver/Chart.yaml)의 `version`과 `appVersion`을 목표 SemVer(예: `0.1.0`)로 갱신합니다.
2. 일치하는 Git 태그를 푸시합니다(예: `git tag v0.1.0 && git push origin v0.1.0`).
3. [.github/workflows/release.yml](../.github/workflows/release.yml)이 태그와 차트를 검증한 뒤 아래 산출물을 일괄 배포합니다.
   - 멀티아키텍처 DRA 이미지: `ghcr.io/jjang-go/apple-gpu-dra-driver:<version>` (`linux/arm64`, `linux/amd64`)
   - Helm OCI 차트: `oci://ghcr.io/jjang-go/charts/apple-gpu-k8s-driver:<version>`
   - GitHub Release macOS 바이너리: `apple-gpu-hostd_<version>_darwin_arm64.tar.gz` 및 `checksums.txt`

> 최초 푸시된 GHCR 패키지는 기본적으로 **Private**입니다. 로그인 없이 `helm install`과 이미지 풀을 허용하려면 첫 릴리스 푸시 후 GitHub Packages 설정에서 공개 여부(Public)를 1회 전환하세요.
>
> 태그 릴리스마다 `jjang-go/homebrew-tap`을 자동 갱신하려면 저장소 시크릿에 `homebrew-tap` 푸시 권한을 가진 `HOMEBREW_TAP_TOKEN`을 등록하세요. 시크릿이 없으면 해당 스텝은 안전하게 건너뜁니다.

## 추가 문서

- [ARCHITECTURE.md](../ARCHITECTURE.md) — 모듈 코드맵, 불변조건, 계층 경계
- [docs/specs/mvp.md](specs/mvp.md) — Phase 1 `apple-gpu-hostd` 기능 명세
- [docs/specs/dra-driver.md](specs/dra-driver.md) — Phase 2·3 DRA 드라이버 및 k3d E2E 기능 명세
- [docs/specs/phase4.md](specs/phase4.md) — Phase 4 `metal-service` · `LaunchAgent` · `/metrics` 기능 명세
- [THIRD_PARTY_NOTICES.md](../THIRD_PARTY_NOTICES.md) — 서드파티 고지

## 라이선스

이 프로젝트는 [Apache License 2.0](../LICENSE)에 따라 배포됩니다. 서드파티 고지는 [THIRD_PARTY_NOTICES.md](../THIRD_PARTY_NOTICES.md)를 참고하세요.
