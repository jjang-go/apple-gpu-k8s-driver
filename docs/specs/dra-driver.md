# 기능 명세: K8s DRA 드라이버 및 K3s E2E (Phase 2·3)

- 상태: 구현 중
- 작성일: 2026-12-30
- 관련 이슈: 없음 (초기 MVP)

## 문제 (필수)

Phase 1의 `apple-gpu-hostd`는 macOS 호스트에서 Metal 디바이스 조회, 통합 메모리 예산 리스 관리, `ggml-rpc` 워커 수명주기를 제공하지만, Kubernetes/K3s 클러스터의 스케줄러와 kubelet은 아직 이를 인식하지 못한다. 사용자는 기존 K8s 클러스터에서 호스트 IP·포트를 직접 관리하지 않고 NVIDIA DRA와 동일한 방식으로 `ResourceClaim`만으로 Apple Silicon GPU를 요청·할당·회수할 수 있어야 한다.

## 사용자 시나리오 (필수)

### 시나리오 1 - GPU 리소스 자동 게시 (P1)

클러스터 운영자가 Helm 차트로 `apple-gpu-dra-driver`를 설치하면 드라이버가 호스트 `apple-gpu-hostd`를 자동 탐색해 `ResourceSlice`를 게시한다.

**우선순위 이유:** 스케줄러가 Apple Silicon GPU 모델명과 공유 가능한 통합 메모리 용량을 알 수 있어야 이후 할당이 동작한다.

**독립 검증 방법:** `kubectl get resourceslices`로 `driver: gpu.apple.com` 리소스 슬라이스에 `Apple M4 Pro` 및 메모리 용량이 게시되는지 확인한다.

**수용 시나리오:**

1. **Given** macOS 호스트에서 `apple-gpu-hostd`가 실행 중이고 K3s(DRA·CDI 활성화) 클러스터에 드라이버가 설치되었을 때, **When** 드라이버가 기동하면, **Then** 호스트 엔드포인트를 탐지해 `resource.k8s.io/v1` `ResourceSlice`에 `apple-gpu-0` 디바이스, 모델명, 통합 메모리 여부, 공유 가능 메모리 용량을 게시한다.

### 시나리오 2 - ResourceClaim 기반 할당과 CDI 환경변수 주입 (P1)

사용자가 `deviceClassName: gpu.apple.com`과 메모리 요청량을 담은 `ResourceClaimTemplate`을 Pod에 연결해 배포하면, 호스트 리스가 자동 할당되고 컨테이너 안에 접속 정보·토큰 환경변수가 주입된다.

**우선순위 이유:** 사용자가 호스트 주소나 포트를 하드코딩하지 않는 NVIDIA 유사 UX의 핵심이다.

**독립 검증 방법:** Pod 내부에서 `GGML_RPC_SERVERS`, `APPLE_GPU_ENDPOINT`, `APPLE_GPU_TOKEN`, `APPLE_GPU_MEMORY_MIB`를 확인하고 해당 엔드포인트로 접속해 호스트 Metal 디바이스 응답을 받는다.

**수용 시나리오:**

1. **Given** `ResourceSlice`가 게시되어 있을 때, **When** `10Gi` 메모리를 요청하는 `pod-a`를 생성하면, **Then** `pod-a`가 `Running` 상태가 되고 CDI로 주입된 환경변수를 통해 macOS 호스트의 백엔드 워커와 통신한다.

### 시나리오 3 - 통합 메모리 예산 초과 시 대기 및 자동 회수 (P2)

두 번째 Pod가 남은 통합 메모리 예산을 초과해 요청하면 스케줄러가 `Pending` 상태로 유지하고, 첫 번째 Pod가 삭제되면 리스가 자동 회수되어 두 번째 Pod가 실행된다.

**우선순위 이유:** 단일 Apple Silicon GPU를 여러 Pod가 안전하게 공유하려면 예산 초과 방지와 자동 회수가 필수다.

**독립 검증 방법:** `pod-a`(`10Gi`) 실행 상태에서 `pod-b`(`10Gi`)를 생성해 `Pending`을 확인하고, `pod-a` 삭제 후 `pod-b`가 `Running`으로 전환되며 `pod-b` 삭제 후 `hostd`의 `activeLeases`가 `0`으로 돌아오는지 확인한다.

**수용 시나리오:**

1. **Given** 총 예산이 약 `18Gi`인 노드에서 `pod-a`가 `10Gi`를 점유 중일 때, **When** `10Gi`를 요청하는 `pod-b`를 생성하면, **Then** `pod-b`는 `Pending`으로 유지된다.
2. **Given** `pod-b`가 `Pending`인 상태에서, **When** `pod-a`를 삭제하면, **Then** `pod-a` 리스와 CDI 스펙이 정리되고 `pod-b`가 자동으로 `Running`으로 전환되어 호스트 백엔드와 통신한다.
3. **Given** `pod-b`만 실행 중일 때, **When** `pod-b`를 삭제하면, **Then** `apple-gpu-hostd`의 `activeLeases`와 `allocatedLeaseMiB`가 모두 `0`이 된다.

### 엣지 케이스

- 드라이버가 재시작되면 클러스터에 남아 있는 활성 `ResourceClaim` 목록과 호스트 `hostd` 리스를 대조해 고아 리스를 정리한다.
- 장기 실행 Pod의 리스가 `hostd` TTL로 만료되지 않도록 드라이버가 활성 리스를 주기적으로 갱신한다.
- `PrepareResourceClaims`는 재시도 시에도 멱등하게 동작해야 하며, `AllowMultipleAllocations` 사용 시 `ShareID`를 그대로 반환해야 한다.
- `UnprepareResourceClaims`는 이미 삭제된 CDI 파일이나 호스트 리스에 대해 오류 없이 성공해야 한다.
- 관리 토큰이 설정된 `hostd`에는 Kubernetes `Secret`으로 주입된 Bearer 토큰으로 통신한다.

## 요구사항 (필수)

- **FR-009**: 시스템은 명시적 엔드포인트가 없으면 알려진 로컬 K8s 호스트 후보 주소를 순서대로 탐지해 연결 가능한 `apple-gpu-hostd`를 찾아야 한다.
- **FR-010**: 시스템은 `resource.k8s.io/v1` `ResourceSlice`에 호스트 GPU 속성(`model`, `unifiedMemory`, `registryID`, `mode`)과 공유 가능한 메모리 용량(`AllowMultipleAllocations: true`, `RequestPolicy`)을 게시해야 한다.
- **FR-011**: 시스템은 `PrepareResourceClaims`에서 `ConsumedCapacity["memory"]`(없으면 opaque 설정 또는 기본값)만큼 호스트 리스를 할당하고, CDI JSON 스펙을 생성해 자격 있는 장치 ID와 `ShareID`를 반환해야 한다.
- **FR-012**: 시스템은 `UnprepareResourceClaims`에서 CDI JSON 스펙을 삭제하고 호스트 리스를 해제해야 한다.
- **FR-013**: 시스템은 드라이버 기동 시 활성 `ResourceClaim`과 대조해 고아 리스를 회수하고, 실행 중에는 준비된 리스의 만료 시각을 주기적으로 갱신해야 한다.
- **FR-014**: 시스템은 `apple-gpu-k8s-driver` Helm 차트(`DeviceClass`, RBAC, Secret, DaemonSet)와 Linux arm64 컨테이너 이미지를 제공해야 한다.
- **FR-015**: 시스템은 기존 클러스터를 건드리지 않는 격리된 `k3d-apple-gpu-dev`(K8s 1.36, DRA·CDI 활성화) 설정과 재현 가능한 E2E 검증 스크립트를 제공해야 한다.

## 성공 기준 (필수)

- **SC-005**: `go vet ./...`, `go test -race ./...`, `GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build ./cmd/apple-gpu-dra-driver`, `helm lint charts/apple-gpu-k8s-driver`가 모두 통과한다.
- **SC-006**: `scripts/e2e-k3d.sh`에서 `ResourceSlice` 게시(`Apple M4 Pro`), `pod-a` CDI 주입 및 호스트 통신 성공, `pod-b` 예산 초과 `Pending`, `pod-a` 삭제 후 `pod-b` 자동 실행, `pod-b` 삭제 후 `activeLeases == 0` 5개 검증이 모두 통과한다.
- **SC-007**: E2E 실행 및 종료 후 기존 `~/.kube/config` 컨텍스트(`k3d-asp-dev`)가 변경되지 않고 임시 `k3d-apple-gpu-dev` 클러스터와 백그라운드 프로세스가 남아 있지 않다.
- **SC-008**: `metal-echo-rpc` 대신 실제 `llama.cpp` `rpc-server`를 쓸 수 있도록 빌드 헬퍼 스크립트와 예제 매니페스트가 준비되어 있다.

## 가정

- 로컬에 캐시된 `rancher/k3s:v1.36.4-k3s1`은 `resource.k8s.io/v1` 및 `DRAConsumableCapacity` 베타 기능을 기본 활성화하고 있으며, containerd `v3` 템플릿으로 `enable_cdi = true`를 설정할 수 있다.
- 실제 `llama.cpp` `rpc-server` 바이너리가 미설치 상태이므로, Phase 3 자동 E2E 검증은 실제 Metal 디바이스 정보를 응답하는 `test/cmd/metal-echo-rpc` 백엔드로 통신·스케줄링·회수 경로를 검증한다.
- `k3d` 환경에서는 macOS 호스트 주소가 `host.k3d.internal`로 해석된다.

## 비목표

- `metal-service`(MLX / `llama-server`) 백엔드, macOS `LaunchAgent` 자동 설치, Prometheus `/metrics`는 Phase 4 범위다.
- 기존 `k3d-asp-*` 클러스터는 어떤 이유로도 수정하거나 사용하지 않는다.
- `ggml-rpc` 데이터플레인은 로컬 루프백 신뢰 경계를 전제로 하며 패킷별 토큰 검증 프록시는 포함하지 않는다(`APPLE_GPU_TOKEN`은 Phase 4 `metal-service`용 예약 필드).

## 변경 범위

- **수정해도 되는 곳:** `go.mod`, `go.sum`, `ARCHITECTURE.md`, `docs/specs/dra-driver.md`, `internal/api/`, `internal/dra/`, `cmd/apple-gpu-dra-driver/`, `deploy/`, `charts/`, `test/cmd/metal-echo-rpc/`, `scripts/`
- **건드리면 안 되는 곳:** `.claude/`, `.githooks/`, `.gitleaks.toml`, `~/.kube/config`, 기존 `k3d-*` 클러스터
- **종료 조건:** 단위/레이스 테스트, Linux arm64 빌드, `helm lint`, `scripts/e2e-k3d.sh` 5개 검증 전체 통과 및 정리 확인
