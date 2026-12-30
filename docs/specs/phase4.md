# 기능 명세: Phase 4 (`metal-service` 프록시 · `LaunchAgent` · `/metrics`)

- 상태: 완료
- 작성일: 2026-12-30
- 관련 이슈: 없음 (Phase 4)

## 문제 (필수)

Phase 1~3은 `llama.cpp`(`ggml-rpc`) 전용이며 터미널에서 `apple-gpu-hostd`를 수동으로 실행해야 하고 GPU 사용률 관측 수단이 없다. 사용자는 macOS 호스트의 네이티브 Metal 서비스(Ollama, `mlx_lm.server`, `llama-server`)를 Claim 단위 토큰 인증 프록시로 안전하게 연결하고, `LaunchAgent`로 상시 자동 실행하며, Prometheus `/metrics`로 실시간 Metal GPU 지표와 리스 현황을 확인하고 싶다.

## 사용자 시나리오 (필수)

### 시나리오 1 - `metal-service` 모드 할당 및 토큰 인증 프록시 (P1)

사용자가 `mode: metal-service`를 지정한 `ResourceClaim`을 Pod에 연결해 배포하면, `hostd`가 내장 리버스 프록시 엔드포인트(`/v1/proxy/{leaseID}`)와 Claim 전용 토큰을 발급하고 CDI가 OpenAI/Ollama 표준 환경변수(`OPENAI_BASE_URL`, `OPENAI_API_KEY`, `OLLAMA_HOST`)를 주입한다.

**우선순위 이유:** Ollama·MLX 등 호스트 네이티브 Metal 서비스를 Linux Pod에서 인증 경계와 함께 사용하기 위한 핵심 기능이다.

**독립 검증 방법:** 모의 업스트림 서버를 `hostd`에 연결해 유효 토큰 200 프록시 전달, 잘못된 토큰 401 거부, 업스트림으로 인증 헤더 미전달, 리스 삭제 후 즉시 401 폐기를 검증한다.

**수용 시나리오:**

1. **Given** `apple-gpu-hostd`가 루프백 업스트림(예: `http://127.0.0.1:11434`)에 연결되어 있을 때, **When** `mode: metal-service` 리스를 생성한 Pod가 `Bearer <APPLE_GPU_TOKEN>`(또는 `X-API-Key`)으로 `$OPENAI_BASE_URL/chat/completions`를 호출하면, **Then** 프록시가 인증 헤더를 제거하고 업스트림으로 스트리밍 전달해 정상 응답을 반환한다.
2. **Given** 활성 `metal-service` 리스가 있을 때, **When** 누락되거나 잘못된 토큰으로 프록시를 호출하면, **Then** `401 Unauthorized`를 반환한다.
3. **Given** `metal-service` Pod가 삭제되어 리스가 회수되었을 때, **When** 이전 엔드포인트와 토큰으로 다시 호출하면, **Then** 즉시 `401 Unauthorized`를 반환한다.

### 시나리오 2 - `LaunchAgent` 설치·상태·제거 CLI (P2)

운영자가 `apple-gpu-hostd install`로 토큰 파일(`0600`)과 `LaunchAgent` plist를 생성하고 백그라운드 상시 실행을 관리한다.

**우선순위 이유:** 매번 터미널에서 데몬을 수동으로 띄우지 않아도 Mac 재부팅 후 자동 실행되도록 하기 위함이다.

**독립 검증 방법:** `install --dry-run` 출력과 임시 디렉터리(`t.TempDir()`) 단위 테스트로 `0600` 토큰 파일 생성·재사용, plist 내 토큰 미노출(`--admin-token-file` 참조), `launchctl` 호출 시퀀스를 확인한다.

**수용 시나리오:**

1. **Given** macOS 호스트에서 `apple-gpu-hostd install --dry-run`을 실행하면, **Then** 실제 `~/Library/LaunchAgents`를 수정하지 않고 생성될 plist XML(비밀값 미포함)과 K8s Secret·Helm 설치 안내를 출력한다.
2. **Given** `apple-gpu-hostd install` 실행 시 토큰 파일이 없으면, **Then** 디렉터리(`0700`)와 랜덤 32바이트 hex 토큰 파일(`0600`)을 생성하고 plist는 `--admin-token-file` 경로만 참조한다.

### 시나리오 3 - Prometheus `/metrics` 및 실시간 `IOAccelerator` 지표 (P3)

운영자가 관리 토큰으로 `GET /metrics`를 호출해 리스 예산, 모드별 활성 리스, 프록시 상태 코드별 카운터, 실시간 Metal GPU 사용률·메모리 지표를 조회한다.

**우선순위 이유:** 호스트 Apple Silicon GPU 사용률과 Pod별 할당 현황을 표준 Prometheus 형식으로 관측하기 위함이다.

**독립 검증 방법:** 단위 테스트와 E2E에서 관리 토큰 없는 요청 401, 유효 토큰 요청 200 및 기대 메트릭 라인(`apple_gpu_utilization_percent`, `apple_gpu_active_leases`, `apple_gpu_proxy_requests_total`) 존재 여부를 확인한다.

**수용 시나리오:**

1. **Given** 관리 토큰이 설정된 상태에서, **When** `GET /metrics`를 유효한 토큰으로 호출하면, **Then** Prometheus 텍스트 형식(`text/plain; version=0.0.4`)으로 예산·리스·프록시·`IOAccelerator` 지표가 반환된다.

### 엣지 케이스

- `metal-service` 업스트림 URL이 루프백이 아니면 `--allow-non-loopback` 없이는 초기화 단계에서 거부한다(SSRF 방어).
- `metal-service` 업스트림이 설정되지 않은 상태에서 프록시를 호출하면 `503 Service Unavailable`을 반환한다.
- 프록시는 업스트림으로 넘기기 전에 클라이언트의 `Authorization` 및 `X-API-Key` 헤더를 반드시 제거하고 `r.Host`를 업스트림 호스트로 설정한다.
- 비-darwin 환경에서는 `IOAccelerator` 텔레메트리 스텁이 `Available: false`를 반환하고 메트릭에서 해당 게이지를 생략한다.
- 만료(`TTL`)된 리스의 토큰은 즉시 프록시 인증에 실패해야 한다.

## 요구사항 (필수)

- **FR-016**: 시스템은 루프백 검증을 거친 `metal-service` 백엔드를 제공하고 `mode: metal-service` 리스 생성 시 `/v1/proxy/{leaseID}` 엔드포인트를 반환해야 한다.
- **FR-017**: 시스템은 `/v1/proxy/{leaseID}[/{rest...}]`에서 Claim 토큰을 상수 시간 비교로 검증하고(`Authorization: Bearer` 또는 `X-API-Key`), 만료·해제된 리스나 잘못된 토큰을 `401`로 거부하며, 업스트림 전달 전 인증 헤더를 제거해야 한다.
- **FR-018**: 시스템은 프록시 응답을 스트리밍(`FlushInterval: -1`)으로 전달하고 상태 코드 클래스(`2xx`, `4xx`, `5xx`)별 카운터를 집계해야 한다.
- **FR-019**: 시스템은 DRA CDI 스펙에서 `mode: metal-service`일 때 `OPENAI_BASE_URL`, `OPENAI_API_KEY`, `OLLAMA_HOST` 환경변수를 주입하고 `ResourceSlice`에 `metalService` bool 속성을 게시해야 한다.
- **FR-020**: 시스템은 macOS `IOAccelerator` 출력을 파싱해 GPU 사용률 및 시스템 메모리 지표를 수집하고, 관리 토큰으로 보호된 `GET /metrics`에 Prometheus 텍스트 형식으로 노출해야 한다.
- **FR-021**: 시스템은 `apple-gpu-hostd`의 `install`/`status`/`uninstall` 서브커맨드와 `--admin-token-file` 플래그를 제공하며, plist XML에 비밀값을 직접 넣지 않아야 한다.
- **FR-022**: 시스템은 `deploy/examples/pod-metal-service.yaml`, 확장된 `scripts/e2e-k3d.sh`(`[검증 6]`), 동기화된 영문·국문 README와 `ARCHITECTURE.md`를 제공해야 한다.

## 성공 기준 (필수)

- **SC-009**: `go vet ./...`와 `go test -race -v ./...`가 신규 패키지(`internal/launchd`, `metal-service`, 텔레메트리, 프록시/메트릭, DRA `metal-service` CDI)를 포함해 모두 통과한다.
- **SC-010**: `scripts/e2e-k3d.sh`의 6개 검증(기존 5개 + `[검증 6]` `metal-service` 프록시 인증·`/metrics`·토큰 폐기)이 모두 통과한다.
- **SC-011**: `apple-gpu-hostd install --dry-run`이 실제 `~/Library/LaunchAgents/`를 건드리지 않고 비밀값 없는 plist를 출력한다.
- **SC-012**: `README.md`와 `docs/README.ko.md`의 모든 상대 링크가 존재하고 `helm lint` 및 Linux arm64 크로스 빌드가 성공한다.

## 가정

- 기본 `metal-service` 업스트림 주소는 로컬 Ollama 기본값(`http://127.0.0.1:11434`)으로 둔다.
- 테스트 중에는 사용자의 실제 `~/Library/LaunchAgents/` 및 `~/.config/apple-gpu-hostd/`를 수정하지 않는다.

## 비목표

- Phase 4에서는 `mlx_lm.server` 등 별도 프로세스 자동 스폰 매니저는 추가하지 않고 기존 로컬 서버 프록시 연결에 집중한다.
- TLS 종단이나 멀티-호스트 클러스터 지원은 범위 밖이다.

## 변경 범위

- **수정해도 되는 곳:** `docs/specs/phase4.md`, `internal/backend/`, `internal/lease/`, `internal/metal/`, `internal/hostd/`, `internal/dra/`, `internal/launchd/`, `cmd/apple-gpu-hostd/`, `deploy/examples/`, `scripts/e2e-k3d.sh`, `ARCHITECTURE.md`, `README.md`, `docs/README.ko.md`
- **건드리면 안 되는 곳:** `.claude/`, `.githooks/`, `.gitleaks.toml`, `~/.kube/config`, 기존 `k3d-*` 클러스터, 실제 `~/Library/LaunchAgents/`
- **종료 조건:** `go vet`, `go test -race`, Linux arm64 빌드, `install --dry-run`, `helm lint`, `scripts/e2e-k3d.sh` 6개 검증 전체 통과 및 커밋 완료
