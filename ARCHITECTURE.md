# 아키텍처

- 마지막 점검: 2026-12-30

## 조감도

`apple-gpu-k8s-driver`는 별도 VM을 추가하지 않고 기존 로컬 Kubernetes/K3s 클러스터에서 Apple Silicon Metal GPU를 사용하기 위한 프로젝트다. macOS 호스트의 `apple-gpu-hostd`가 Metal 디바이스 조회, 통합 메모리 예산 리스 관리, 백엔드 워커 수명주기를 담당하고, 클러스터 내 `apple-gpu-dra-driver`가 K8s DRA(`resource.k8s.io/v1`)와 CDI를 통해 `ResourceSlice` 게시, 리스 할당·해제, 컨테이너 환경변수 주입을 수행한다.

## 코드맵

### `cmd/apple-gpu-hostd`

macOS 호스트 데몬 진입점. 플래그 파싱, `--print-device` 출력, 주기적 만료 리스 회수 루프, HTTP 서버와 시그널 기반 정상 종료를 조합한다.

### `cmd/apple-gpu-dra-driver`

Kubernetes DRA 노드 플러그인 DaemonSet 진입점. `hostd` 자동 탐색, 기동 시 고아 리스 정리, `ResourceSlice` 게시, 주기적 리스 갱신을 담당한다.

### `internal/api`

호스트 데몬과 DRA 드라이버가 공유하는 HTTP/JSON 계약 타입 및 HTTP 클라이언트. 핵심 이름: `Mode`, `DeviceInfo`, `CreateLeaseRequest`, `Lease`, `Client`, `APIError`, `ProbeEndpoint`, `DefaultEndpointCandidates`.

### `internal/metal`

Metal 디바이스 정보 조회 추상화와 구현. darwin+cgo 빌드에서는 Objective-C 브리지로 `MTLCreateSystemDefaultDevice`를 호출하고, 그 외 환경에서는 스텁을 제공한다. 핵심 이름: `Info`, `Provider`, `FakeProvider`, `NewSystemProvider`, `ErrNoMetalDevice`, `ErrMetalUnsupported`.

### `internal/backend`

GPU 백엔드 워커 프로세스 실행 추상화와 `ggml-rpc` 구현. TCP 포트 할당, 준비 확인, stderr 수집, `SIGTERM`/`SIGKILL` 기반 멱등 종료를 담당한다. 핵심 이름: `Backend`, `StartSpec`, `Handle`, `GGMLRPCConfig`, `GGMLRPCBackend`.

### `internal/lease`

Claim 단위 통합 메모리 예산 예약·해제·멱등성·만료 회수를 관리한다. 핵심 이름: `Manager`, `Config`, `ErrInvalidRequest`, `ErrUnsupportedMode`, `ErrInsufficientMemory`, `ErrClaimConflict`.

### `internal/hostd`

`internal/lease`를 HTTP/JSON API로 노출하는 서버. Bearer 토큰 상수 시간 검증과 요청 본문 크기 제한을 수행한다. 핵심 이름: `Server`, `Config`.

### `internal/dra`

K8s DRA 플러그인 구현, 임시 CDI JSON 스펙 작성, `ResourceSlice` 빌더를 담는다. 핵심 이름: `Driver`, `HostClient`, `OpaqueConfig`, `CDIWriter`, `BuildDriverResources`, `DefaultDriverName`.

### `charts/apple-gpu-k8s-driver`

DRA 드라이버 배포용 Helm 차트. `DeviceClass`, `ServiceAccount`, `ClusterRole`, `ClusterRoleBinding`, `Secret`, `DaemonSet`을 포함한다.

### `deploy/k3d`, `deploy/docker`, `deploy/examples`

격리된 `k3d-apple-gpu-dev` 클러스터 설정(containerd CDI 템플릿), `apple-gpu-dra-driver` 경량 이미지 Dockerfile, 사용자 예제 매니페스트(`pod-llama-rpc.yaml`)를 둔다.

### `test/cmd/metal-echo-rpc`, `scripts`

E2E 검증용 경량 Metal 응답 백엔드(`metal-echo-rpc`), `llama.cpp` `rpc-server` 빌드 스크립트(`build-rpc-server.sh`), 격리된 k3d E2E 스크립트(`e2e-k3d.sh`)를 둔다.

## 불변조건

- 백엔드 워커 프로세스 기동·종료는 `Manager` 뮤텍스를 잡은 상태에서 수행하지 않는다. 메모리 예약과 pending 마커만 락 안에서 기록하고, 기동 실패 시 예약을 롤백한다.
- 동일 `claimUID`와 동일 파라미터의 `Create`는 중복 워커를 띄우지 않고 만료 시각만 갱신한다. 파라미터가 다르면 `ErrClaimConflict`를 반환한다.
- `GGMLRPCBackend`의 종료 핸들은 `sync.Once`로 보호해 중복 호출에 안전하며, `cmd.Wait`를 끝까지 수행해 좀비 프로세스를 남기지 않는다.
- 기본 리스 예산은 `recommendedMaxWorkingSetSize`에서 유도하며, 동시 요청에서도 예산을 초과해 할당하지 않는다.
- `AllowMultipleAllocations` 공유 디바이스 준비 시 `PrepareResourceClaims`는 항상 `ShareID`를 그대로 반환하고, 임시 CDI 스펙 삭제와 리스 해제는 멱등하게 처리한다.

## 계층과 경계

- `internal/api`는 표준 라이브러리 외 어떤 내부 패키지에도 의존하지 않는다.
- `internal/metal`은 cgo/Objective-C 코드를 `metal_darwin.go` 하나에 가두고, 비-darwin/비-cgo 빌드를 `metal_stub.go`로 분리한다.
- `internal/lease`와 `internal/backend`는 HTTP 계층(`internal/hostd`)이나 Kubernetes API(`internal/dra`)에 의존하지 않는다.
- `internal/dra`는 `hostd` 내부 패키지에 직접 의존하지 않고 `HostClient` 인터페이스와 `internal/api` 계약만 사용한다.

## 횡단 관심사

- **인증:** `adminToken`이 설정된 경우 `/v1/healthz`를 제외한 모든 엔드포인트에서 `Authorization: Bearer <token>`을 상수 시간 비교로 검증한다. `apple-gpu-hostd`는 기본적으로 루프백 주소만 허용하고 비-루프백은 `--allow-non-loopback`과 `APPLE_GPU_ADMIN_TOKEN`을 함께 요구하며, 루프백 모드에서는 허용된 `Host` 헤더만 통과시킨다. `ggml-rpc` 데이터플레인은 로컬 루프백 신뢰 전제로 동작하며 `APPLE_GPU_TOKEN`은 Phase 4 `metal-service`용 예약 필드다.
- **토큰 생성:** `leaseID`와 Claim 전용 `token`은 `crypto/rand`로 생성한다.
- **외부 의존성:** `internal/api`, `internal/metal`, `internal/lease`, `internal/backend`, `internal/hostd`는 Go 표준 라이브러리만 사용하며, Kubernetes DRA/CDI 의존성은 `internal/dra`와 `cmd/apple-gpu-dra-driver`에만 둔다.
