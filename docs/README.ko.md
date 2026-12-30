[English](../README.md) | **한국어**

# apple-gpu-k8s-driver

macOS에서 **별도 가상머신을 추가로 띄우지 않고** 기존 로컬 Kubernetes/K3s 클러스터에서 Apple Silicon Metal GPU를 사용하기 위한 프로젝트입니다. NVIDIA와 유사한 `resources.limits` 2줄 문법과 DRA(`resource.k8s.io/v1`) + CDI를 지원합니다.

## 목적과 주요 기능

macOS의 로컬 Kubernetes 환경은 `Virtualization.framework`가 Metal GPU 패스스루를 제공하지 않는 Linux VM 안에서 실행됩니다. `apple-gpu-k8s-driver`는 경량 Go 컴포넌트 2개로 이 문제를 해결합니다.

- **별도 VM 불필요**: 기존 OrbStack, k3d, Docker Desktop, `apple/container machine` 클러스터를 그대로 사용합니다.
- **NVIDIA식 2줄 UX**: `gpu.apple.com/metal: 1` 또는 `gpu.apple.com/rpc: 1`(Kubernetes 1.36+)로 요청하거나 `ResourceClaimTemplate`으로 메모리 크기를 직접 지정합니다.
- **이중 실행 모드**: `metal-service`(Ollama/MLX/`llama-server` 인증 스트리밍 프록시)와 `ggml-rpc`(Claim별 Metal `ggml-rpc-server` 워커)를 지원합니다.
- **통합 메모리 예산 및 자동 회수**: `recommendedMaxWorkingSetSize` 기준으로 예산을 관리하고, 초과 Pod는 `Pending` 대기, 삭제 시 워커 종료·토큰 즉시 폐기를 수행합니다.
- **기본 루프백 전용 보안 및 Prometheus `/metrics`**: `127.0.0.1` 강제, Bearer/Claim 토큰 검증, `Host` 허용 목록, 인증 헤더 제거, `IOAccelerator` 지표를 제공합니다.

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

격리된 `k3d`(`rancher/k3s:v1.36.4-k3s1`)에서 `Qwen2.5-1.5B-Instruct` Q4_K_M 동일 프롬프트 6건을 호출한 결과입니다.

| 지표 | CPU 전용 Pod (`-ngl 0`) | Metal GPU DRA Pod (`ggml-rpc`) | 차이 |
| --- | :---: | :---: | :---: |
| 평균 생성 속도 | 4.83 tok/s | **111.99 tok/s** | **23.2배 빠름** |
| 피크 `IOAccelerator` `Device Utilization %` | 21% (비영 샘플 5.4%) | **84%** (비영 샘플 80.0%) | 실제 Metal GPU 부하 확인 |
| `IOAccelerator` `In use system memory` 증가 | +3 MiB | **+1,111 MiB** (피크 1,895 MiB) | 모델 GPU 오프로딩 확인 |

## 사전 요구사항

- **Apple Silicon Mac** (M1~M4+) 및 Xcode Command Line Tools
- **Go** 1.26+ (소스 빌드 시)
- **Kubernetes** 1.34+ (`resource.k8s.io/v1` DRA 및 containerd CDI `enable_cdi = true`; 2줄 문법은 1.36+)
- **kubectl**, **Helm** 3+/4+
- **cmake** (선택, `ggml-rpc-server` 직접 빌드 시)

## 설치 방법

```bash
brew install jjang-go/tap/apple-gpu-hostd
apple-gpu-hostd setup --dry-run   # plist, kubectl, Helm 명령 미리 보기
apple-gpu-hostd setup
```

수동 GitHub Release 설치, 소스 빌드, `k3d` 이미지 임포트, Kubernetes 1.34~1.35 플래그는 [docs/installation.ko.md](installation.ko.md)를 참고하세요.

## 사용 예시

Kubernetes 1.36+(`DRAExtendedResource` 기본 활성)에서는 2줄만 추가해 기본 `4Gi` Metal 서비스 프록시에 연결할 수 있습니다.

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

`ggml-rpc` 모드는 `gpu.apple.com/rpc: 1`을 사용합니다. 메모리 용량 직접 지정(`apple-gpu-service` / `apple-gpu-rpc`), [deploy/examples/](../deploy/examples/) 예제 5종, Prometheus `/metrics`, E2E 테스트, 문제 해결 및 보안 참고는 [docs/usage.ko.md](usage.ko.md)에 정리되어 있습니다.

## 문서

| 문서 | 설명 |
| --- | --- |
| [docs/installation.ko.md](installation.ko.md) | 수동 릴리스 설치, `LaunchAgent`, 소스 빌드, 로컬 Helm 설정 |
| [docs/usage.ko.md](usage.ko.md) | 메모리 용량 지정, 예제 매니페스트, `/metrics`, E2E 테스트, 문제 해결·보안 |
| [docs/releasing.ko.md](releasing.ko.md) | 태그 릴리스 워크플로, GHCR OCI 공개 설정, Homebrew tap 자동화 |
| [ARCHITECTURE.md](../ARCHITECTURE.md) | 모듈 코드맵, 불변조건, 계층 경계 |
| [docs/specs/](specs/) | 기능 명세 ([mvp](specs/mvp.md), [dra-driver](specs/dra-driver.md), [phase4](specs/phase4.md)) |

## 라이선스

이 프로젝트는 [Apache License 2.0](../LICENSE)에 따라 배포됩니다. 서드파티 고지는 [THIRD_PARTY_NOTICES.md](../THIRD_PARTY_NOTICES.md)를 참고하세요.
