# 아키텍처

- 마지막 점검: 2026-12-31

## 조감도

`apple-gpu-k8s-driver`는 별도 VM을 추가하지 않고 기존 로컬 Kubernetes/K3s 클러스터에서 Apple Silicon Metal GPU를 사용하기 위한 프로젝트다. macOS 호스트의 `apple-gpu-hostd`가 Metal 디바이스 조회, 실시간 `IOAccelerator` 텔레메트리, 통합 메모리 예산 리스 관리, `ggml-rpc` 워커 수명주기, `metal-service` 인증 리버스 프록시, `LaunchAgent` 관리, Prometheus `/metrics`를 담당하고, 클러스터 내 `apple-gpu-dra-driver`가 K8s DRA(`resource.k8s.io/v1`)와 CDI를 통해 `ResourceSlice` 게시, 리스 할당·해제, 컨테이너 환경변수 주입을 수행한다.

## 코드맵

### `cmd/apple-gpu-hostd`

macOS 호스트 데몬 진입점. `setup`/`teardown`/`doctor`/`install`/`status`/`uninstall`/`version` 서브커맨드, 플래그·토큰 파일 파싱, `--print-device`·`--version` 출력, 주기적 만료 리스 회수 루프, HTTP 서버와 시그널 기반 정상 종료를 조합한다.

### `cmd/apple-gpu-dra-driver`

Kubernetes DRA 노드 플러그인 DaemonSet 진입점. `hostd` 자동 탐색, 기동 시 고아 리스 정리, `ResourceSlice` 게시, 주기적 리스 갱신을 담당한다.

### `internal/api`

호스트 데몬과 DRA 드라이버가 공유하는 HTTP/JSON 계약 타입 및 HTTP 클라이언트. 핵심 이름: `Mode`, `DeviceInfo`, `CreateLeaseRequest`, `Lease`, `Client`, `APIError`, `ProbeEndpoint`, `DefaultEndpointCandidates`.

### `internal/metal`

Metal 디바이스 정보 조회와 실시간 `IOAccelerator` 텔레메트리. darwin+cgo 빌드에서는 Objective-C 브리지로 `MTLCreateSystemDefaultDevice`를 호출하고, darwin 환경에서는 `/usr/sbin/ioreg`로 GPU 사용률·메모리를 파싱하며, 그 외 환경에서는 스텁을 제공한다. 핵심 이름: `Info`, `Provider`, `FakeProvider`, `Telemetry`, `TelemetryProvider`, `ParseIOAcceleratorOutput`, `NewSystemTelemetryProvider`.

### `internal/backend`

GPU 백엔드 추상화와 구현. `GGMLRPCBackend`는 `ggml-rpc-server` 프로세스를 기동·종료하고, `MetalServiceBackend`는 루프백 검증을 거친 호스트 네이티브 Metal 서비스(Ollama/MLX 등)를 `/v1/proxy/{leaseID}` 엔드포인트로 연결한다. 핵심 이름: `Backend`, `StartSpec`, `Handle`, `GGMLRPCConfig`, `GGMLRPCBackend`, `MetalServiceConfig`, `MetalServiceBackend`.

### `internal/lease`

Claim 단위 통합 메모리 예산 예약·해제·멱등성·만료 회수·Claim 토큰 검증을 관리한다. 핵심 이름: `Manager`, `Config`, `AuthorizeLease`, `ActiveCountsByMode`, `ErrInvalidRequest`, `ErrUnsupportedMode`, `ErrInsufficientMemory`, `ErrClaimConflict`.

### `internal/hostd`

`internal/lease`를 HTTP/JSON API, Claim 토큰 인증 스트리밍 리버스 프록시(`/v1/proxy/{leaseID}`), Prometheus 텍스트 포맷(`/metrics`)으로 노출하는 서버. Bearer 토큰 상수 시간 검증, `Host` 헤더 검증, 프록시 인증 헤더 제거, 요청 본문 크기 제한을 수행한다. 핵심 이름: `Server`, `Config`.

### `internal/launchd`

macOS `LaunchAgent` 설치·상태·제거 헬퍼. `0600` 토큰 파일 생성·재사용과 비밀값 미포함 plist XML 렌더링(`--admin-token-file` 참조)을 담당한다. 핵심 이름: `Label`, `Config`, `Runner`, `EnsureTokenFile`, `RenderPlist`, `Install`, `Status`, `Uninstall`.

### `internal/setup`

원커맨드 설치(`apple-gpu-hostd setup`), 역순 정리(`teardown`), 호스트 DNS 자동 감지, 환경 진단(`doctor`) 헬퍼. `LaunchAgent` 설치·제거와 `kubectl`·`helm` 실행을 오케스트레이션하고, 데몬·토큰·백엔드·K8s 리소스 상태를 점검한다. 핵심 이름: `Options`, `TeardownOptions`, `Runner`, `DefaultOptions`, `DefaultTeardownOptions`, `DetectAdvertiseHost`, `Run`, `Teardown`, `DoctorOptions`, `CheckResult`, `RunDoctor`, `FormatDoctorReport`.

### `internal/dra`

K8s DRA 플러그인 구현, 임시 CDI JSON 스펙 작성(`ggml-rpc` 및 `metal-service` 환경변수), `ResourceSlice` 빌더(`metalService` bool 속성 포함)를 담는다. 핵심 이름: `Driver`, `HostClient`, `OpaqueConfig`, `CDIWriter`, `BuildDriverResources`, `DefaultDriverName`.

### `charts/apple-gpu-k8s-driver`

DRA 드라이버 배포용 Helm 차트. `DeviceClass` 3종(`gpu.apple.com`, `apple-gpu-service`, `apple-gpu-rpc`), `ServiceAccount`, `ClusterRole`, `ClusterRoleBinding`, `Secret`, `DaemonSet`을 포함한다.

### `deploy/k3d`, `deploy/docker`, `deploy/examples`

격리된 `k3d-apple-gpu-dev` 클러스터 설정(containerd v3 CDI 드롭인), `apple-gpu-dra-driver` 멀티아키텍처 Dockerfile(`Dockerfile.dra-driver`), `ggml-rpc` 활성화 `llama-server` Dockerfile(`Dockerfile.llama-server-rpc`), 사용자 예제 매니페스트 5종(`pod-metal-service.yaml`, `pod-llama-rpc.yaml`, `deployment-openai-app.yaml`, `job-batch-summary.yaml`, `deployment-llama-gateway.yaml`)을 둔다.

### `test/cmd/metal-echo-rpc`, `scripts`

E2E 검증용 경량 Metal 응답 백엔드(`metal-echo-rpc`), `ggml-rpc-server` 빌드 스크립트(`build-rpc-server.sh`), 격리된 k3d E2E 스크립트(`e2e-k3d.sh`), Homebrew Formula 렌더 스크립트(`render-homebrew-formula.sh`)를 둔다.

## 불변조건

- 백엔드 워커 프로세스 기동·종료는 `Manager` 뮤텍스를 잡은 상태에서 수행하지 않는다. 메모리 예약과 pending 마커만 락 안에서 기록하고, 기동 실패 시 예약을 롤백한다.
- 동일 `claimUID`와 동일 파라미터의 `Create`는 중복 워커를 띄우지 않고 만료 시각만 갱신한다. 파라미터가 다르면 `ErrClaimConflict`를 반환한다.
- `GGMLRPCBackend`의 종료 핸들은 `sync.Once`로 보호해 중복 호출에 안전하며, `cmd.Wait`를 끝까지 수행해 좀비 프로세스를 남기지 않는다.
- 기본 리스 예산은 `recommendedMaxWorkingSetSize`에서 유도하며, 동시 요청에서도 예산을 초과해 할당하지 않는다.
- `AllowMultipleAllocations` 공유 디바이스 준비 시 `PrepareResourceClaims`는 항상 `ShareID`를 그대로 반환하고, 임시 CDI 스펙 삭제와 리스 해제는 멱등하게 처리한다.
- `metal-service` 프록시는 만료·해제된 리스나 잘못된 토큰을 즉시 `401`로 거부하며, 업스트림으로 넘기기 전에 클라이언트의 `Authorization`·`X-API-Key` 헤더를 반드시 제거한다.
- `LaunchAgent` plist XML에는 관리 토큰 값을 직접 포함하지 않고 `--admin-token-file` 경로만 참조한다.

## 계층과 경계

- `internal/api`는 표준 라이브러리 외 어떤 내부 패키지에도 의존하지 않는다.
- `internal/metal`은 cgo/Objective-C 코드를 `metal_darwin.go` 하나에 가두고, 비-darwin/비-cgo 빌드를 `metal_stub.go`로 분리한다.
- `internal/lease`, `internal/backend`, `internal/launchd`, `internal/setup`은 HTTP 계층(`internal/hostd`)이나 Kubernetes API(`internal/dra`)에 의존하지 않는다.
- `internal/dra`는 `hostd` 내부 패키지에 직접 의존하지 않고 `HostClient` 인터페이스와 `internal/api` 계약만 사용한다.

## 횡단 관심사

- **인증:** `/v1/healthz`와 프록시(`/v1/proxy/...`)를 제외한 모든 엔드포인트(`/metrics` 포함)에서 `Authorization: Bearer <token>`을 상수 시간 비교로 검증하며, 관리 토큰이 비어 있으면 `--allow-unauthenticated`(루프백 전용) 없이는 기동·요청을 거부한다(fail-closed). `apple-gpu-hostd`는 기본적으로 루프백 주소와 루프백 `metal-service` 업스트림만 허용하고, 비-루프백은 `--allow-non-loopback`과 `APPLE_GPU_ADMIN_TOKEN`을 함께 요구하며, 루프백 모드에서는 허용된 `Host` 헤더(기본 목록 + `--advertise-host`)만 통과시킨다. `metal-service` 프록시는 Claim 전용 토큰을 상수 시간 비교로 검증하고, 추론 경로 허용 목록만 전달하며(`--metal-service-allow-admin`으로 해제), `Upgrade`를 거부하고, 리스 삭제·만료 시 진행 중 요청을 취소한다. `ggml-rpc` 데이터플레인은 로컬 루프백 신뢰 전제로 동작하며 비-루프백 바인딩은 `--allow-insecure-rpc-non-loopback`을 추가로 요구한다. DRA 드라이버는 `DeviceClass`가 고정한 `mode`를 `ResourceClaim`이 덮어쓰지 못하게 거부하고, `DaemonSet`은 비특권(`capabilities.drop: ALL`)으로 실행된다.
- **토큰 생성:** `leaseID`, Claim 전용 `token`, `LaunchAgent` 관리 토큰 파일(`0600`)은 `crypto/rand`로 생성한다.
- **외부 의존성:** `internal/api`, `internal/metal`, `internal/lease`, `internal/backend`, `internal/hostd`, `internal/launchd`, `internal/setup`은 Go 표준 라이브러리만 사용하며, Kubernetes DRA/CDI 의존성은 `internal/dra`와 `cmd/apple-gpu-dra-driver`에만 둔다.
