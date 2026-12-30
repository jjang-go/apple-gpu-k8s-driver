# 기능 명세: Apple Silicon GPU 호스트 데몬 (Phase 1 MVP)

- 상태: 구현 중
- 작성일: 2026-12-30
- 관련 이슈: 없음 (초기 MVP)

## 문제 (필수)

macOS의 로컬 Kubernetes/K3s 클러스터는 Linux VM 위에서 실행되며 Apple `Virtualization.framework`가 Metal GPU 패스스루를 제공하지 않아, 컨테이너 안에서 Apple Silicon GPU를 직접 활용할 수 없다. 별도 VM을 추가하지 않고 기존 K8s 클러스터(k3d, OrbStack, Docker Desktop, `apple/container machine` 등)에서 NVIDIA와 유사한 DRA 기반 UX로 GPU를 쓰려면, 먼저 macOS 호스트에서 Metal 디바이스 정보 조회, 통합 메모리 예산 기반 리스 관리, 백엔드 워커 프로세스 수명주기를 담당하는 호스트 데몬(`apple-gpu-hostd`)이 필요하다.

## 사용자 시나리오 (필수)

### 시나리오 1 - 호스트 Metal 디바이스 정보 조회 (P1)

운영자 또는 이후 연동될 DRA 드라이버가 macOS 호스트의 Apple Silicon GPU 모델명, 통합 메모리 여부, 권장 최대 작업 메모리, 현재 할당 및 가용 리스 메모리를 조회한다.

**우선순위 이유:** 리소스 광고(`ResourceSlice`)와 메모리 예산 산정의 출발점이다.

**독립 검증 방법:** Apple Silicon Mac에서 `--print-device` 옵션으로 데몬을 실행하거나 `GET /v1/device`를 호출해 실제 칩 이름과 메모리 수치를 확인한다.

**수용 시나리오:**

1. **Given** Apple Silicon macOS 호스트에서 `apple-gpu-hostd`가 실행 가능한 상태일 때, **When** `--print-device`를 실행하면, **Then** 칩 이름, 통합 메모리 여부(`true`), 권장 최대 작업 메모리(MiB), 지원 모드(`ggml-rpc`)가 JSON으로 출력된다.
2. **Given** `apple-gpu-hostd` HTTP 서버가 실행 중일 때, **When** 유효한 관리 토큰으로 `GET /v1/device`를 호출하면, **Then** `200 OK`와 함께 현재 할당된 리스 메모리와 가용 메모리가 반환된다.

### 시나리오 2 - Claim 기반 GPU 리스 할당 및 회수 (P2)

DRA 드라이버가 특정 `claimUID`와 요청 메모리(`memoryMiB`), 실행 모드(`ggml-rpc`)를 지정해 리스를 생성하고, Pod 종료 시 리스를 해제한다.

**우선순위 이유:** K8s `ResourceClaim`과 호스트 Metal 백엔드 워커를 1:1로 연결하는 핵심 기능이다.

**독립 검증 방법:** 가짜 또는 실제 `rpc-server` 바이너리를 지정해 `POST /v1/leases`, `GET /v1/leases`, `DELETE /v1/leases/{claimUID}`를 호출하고 접속 가능 여부와 프로세스 종료 여부를 확인한다.

**수용 시나리오:**

1. **Given** 가용 메모리가 충분하고 `ggml-rpc` 바이너리가 준비된 상태에서, **When** `POST /v1/leases`를 호출하면, **Then** `201 Created`와 함께 고유 `leaseID`, 접속 가능한 `endpoint`, Claim 전용 `token`, 만료 시각(`expiresAt`)이 반환된다.
2. **Given** 이미 할당된 `claimUID`가 있을 때, **When** 같은 `claimUID`, `mode`, `memoryMiB`로 다시 요청하면, **Then** 중복 워커를 띄우지 않고 기존 리스의 만료 시각만 갱신해 반환한다.
3. **Given** 활성 리스가 있을 때, **When** `DELETE /v1/leases/{claimUID}`를 호출하면, **Then** 워커 프로세스가 종료되고 메모리 예산이 즉시 회수되며 `204 No Content`가 반환된다.

### 시나리오 3 - 메모리 예산 초과 거부 및 만료 리스 회수 (P3)

여러 요청이 동시에 들어와도 통합 메모리 예산을 초과해 할당하지 않으며, 해제 요청이 누락된 만료 리스는 자동으로 정리한다.

**우선순위 이유:** 통합 메모리 고갈로 호스트가 불안정해지는 것을 방지하고 비정상 종료로 인한 고아 워커를 회수한다.

**독립 검증 방법:** 동시 생성 단위 테스트(`-race`), 예산 초과 HTTP 요청 테스트, 만료 리스 정리 테스트로 확인한다.

**수용 시나리오:**

1. **Given** 가용 메모리가 요청 `memoryMiB`보다 작을 때, **When** `POST /v1/leases`를 호출하면, **Then** `409 Conflict`를 반환하고 워커 프로세스를 시작하지 않는다.
2. **Given** TTL이 지난 활성 리스가 있을 때, **When** 만료 회수가 실행되면, **Then** 해당 워커 프로세스가 종료되고 메모리 예산이 반환된다.

### 엣지 케이스

- 같은 `claimUID`로 다른 `mode` 또는 다른 `memoryMiB`를 요청하면 `409 Conflict`를 반환한다.
- 빈 `claimUID`, `memoryMiB == 0`, 지원하지 않는 `mode` 요청은 `400 Bad Request`를 반환한다.
- 관리 토큰이 설정된 상태에서 토큰이 없거나 잘못된 요청은 `401 Unauthorized`를 반환한다(`/v1/healthz` 제외).
- 이미 삭제되었거나 존재하지 않는 `claimUID`에 `DELETE`를 호출하면 멱등하게 `204 No Content`를 반환한다.
- 백엔드 워커 시작에 실패하거나 조기 종료되면 예약했던 메모리 예산을 즉시 롤백한다.
- `SIGTERM` 또는 `SIGINT`를 수신하면 HTTP 서버를 정상 종료하고 모든 활성 워커 프로세스를 정리한다.

## 요구사항 (필수)

- **FR-001**: 시스템은 macOS 호스트의 기본 Metal 디바이스 이름, `registryID`, 통합 메모리 여부, 권장 최대 작업 메모리, 현재 할당 메모리를 조회해야 한다.
- **FR-002**: 시스템은 비-darwin 또는 cgo 비활성 환경에서도 컴파일 가능해야 하며, Metal 조회 시 명확한 미지원 오류를 반환해야 한다.
- **FR-003**: 시스템은 `claimUID`, `mode`, `memoryMiB` 기반 리스 생성·조회·해제를 제공해야 한다.
- **FR-004**: 시스템은 리스 생성에 대해 동일 요청 멱등성과 상충 요청 거부(`409 Conflict`)를 보장해야 한다.
- **FR-005**: 시스템은 동시 요청 환경에서도 총 메모리 예산을 초과해 리스를 할당하지 않아야 하며, 백엔드 기동 실패 시 예약을 롤백해야 한다.
- **FR-006**: 시스템은 `ggml-rpc` 모드로 로컬 TCP 포트에 워커 프로세스를 기동하고, 준비 확인 실패 시 종료·정리하며, 해제 시 정상 종료(`SIGTERM` 후 필요 시 `SIGKILL`)해야 한다.
- **FR-007**: 시스템은 관리 토큰(설정 시)으로 `/v1/healthz` 외의 모든 API를 상수 시간 비교로 보호해야 하며, 요청 본문 크기를 제한해야 한다.
- **FR-008**: 시스템은 만료된 리스를 주기적으로 회수하고 데몬 종료 시 모든 활성 워커를 정리해야 한다.

### 핵심 데이터 (선택)

- **DeviceInfo**: 호스트 GPU 속성(이름, 레지스트리 ID, 통합 메모리 여부, 권장 최대 작업 메모리, 현재 할당 메모리)과 리스 예산 현황(할당/가용 메모리, 활성 리스 수, 지원 모드).
- **Lease**: `claimUID`와 1:1로 대응되는 호스트 GPU 사용 권한(`leaseID`, `mode`, `memoryMiB`, `endpoint`, `token`, 생성·만료 시각).

## 성공 기준 (필수)

- **SC-001**: Apple Silicon Mac에서 `apple-gpu-hostd --print-device`가 실제 칩셋 이름과 0보다 큰 `recommendedMaxWorkingSetMiB`를 반환한다.
- **SC-002**: `go vet ./...`와 `go test -race ./...`가 모든 패키지(Metal 실제 조회, 백엔드 프로세스 기동/종료/충돌, 리스 동시성/만료/롤백, HTTP API 인증/상태 코드)에서 통과한다.
- **SC-003**: `GOOS=linux GOARCH=arm64` 크로스 빌드가 공유·도메인 패키지(`internal/api`, `internal/metal`, `internal/lease`, `internal/backend`, `internal/hostd`)에서 오류 없이 성공한다.
- **SC-004**: 리스 해제 또는 데몬 종료 후 활성 워커 프로세스가 남지 않고 가용 메모리가 원래 값으로 복원된다.

## 가정

- macOS 호스트의 Xcode Command Line Tools(`Metal.framework`)를 사용해 `CGO_ENABLED=1`로 빌드한다.
- `ggml-rpc` 실제 추론 검증에는 사용자가 준비한 Metal 활성화 `rpc-server` 바이너리가 필요하다. Phase 1 자동 테스트는 테스트 헬퍼 프로세스로 프로세스 수명주기와 실패 경로를 검증한다.
- 기본 바인딩 주소는 보안상 루프백(`127.0.0.1:9443`)으로 둔다.

## 비목표

- Phase 1에서는 K8s DRA 드라이버(`cmd/apple-gpu-dra-driver`), CDI 스펙 생성, Helm 차트, k3d 클러스터 설정을 구현하지 않는다(Phase 2·3).
- `metal-service`(MLX / `llama-server`) 백엔드, `LaunchAgent` 자동 설치, Prometheus `/metrics`는 Phase 1에 포함하지 않는다(Phase 4).
- Apple Silicon에서 하드웨어 수준 VRAM 파티셔닝(MIG)은 제공하지 않는다.
- `ggml-rpc` 데이터플레인은 업스트림 프로토콜 특성상 별도 패킷 인증이 없으므로 로컬 루프백 신뢰 경계를 전제로 한다. `APPLE_GPU_TOKEN`은 Phase 4 `metal-service`(HTTP) 인증을 위한 예약 필드다.

## 변경 범위

- **수정해도 되는 곳:** `go.mod`, `.gitignore`, `ARCHITECTURE.md`, `docs/specs/mvp.md`, `internal/api/`, `internal/metal/`, `internal/lease/`, `internal/backend/`, `internal/hostd/`, `cmd/apple-gpu-hostd/`
- **건드리면 안 되는 곳:** `.claude/`, `.githooks/`, `.gitleaks.toml`, 기존 k3d 클러스터
- **종료 조건:** `go vet ./...`, `go test -race ./...`, `apple-gpu-hostd --print-device`, Linux arm64 크로스 빌드 통과
