[English](installation.md) | **한국어** | [← README](README.ko.md)

# 설치 가이드

Homebrew 2줄 빠른 설치(`brew install jjang-go/tap/apple-gpu-hostd` + `apple-gpu-hostd setup`)는 [README.ko.md](README.ko.md#설치-방법)를 참고하세요. 이 문서는 수동 릴리스 설치와 소스 빌드 절차를 다룹니다.

## 수동 설치 (GitHub Release 및 GHCR OCI 차트)

### 1. `apple-gpu-hostd` 다운로드 및 체크섬 검증

```bash
VERSION=0.3.0
BASE_URL="https://github.com/jjang-go/apple-gpu-k8s-driver/releases/download/v${VERSION}"
curl -fsSLO "${BASE_URL}/apple-gpu-hostd_${VERSION}_darwin_arm64.tar.gz"
curl -fsSLO "${BASE_URL}/checksums.txt"
shasum -a 256 -c checksums.txt
tar -xzf "apple-gpu-hostd_${VERSION}_darwin_arm64.tar.gz"
./apple-gpu-hostd --print-device
```

### 2. macOS `LaunchAgent` 등록

```bash
./apple-gpu-hostd install --dry-run   # plist 및 Helm 명령 미리 보기
./apple-gpu-hostd install
./apple-gpu-hostd status
./apple-gpu-hostd uninstall
```

`apple-gpu-hostd install`은 `~/.config/apple-gpu-hostd/admin.token`(`0600`)을 생성하고 plist에는 `--admin-token-file` 경로만 기록합니다. `v0.2.0`부터는 릴리스 아카이브와 Homebrew 패키지에 버전이 맞는 Metal `rpc-server`가 `apple-gpu-hostd` 옆에 함께 동봉되며 `DefaultConfig`가 이를 자동 탐지합니다. 별도 바이너리를 쓸 때만 `--rpc-server-bin <경로>`를 지정하세요.

> OrbStack에서는 `host.orb.internal`이 macOS `127.0.0.1`에 바로 닿으므로 `0.0.0.0`으로 열 필요가 없습니다.

### 3. 토큰 Secret 생성 및 Helm OCI 차트 설치

```bash
kubectl create namespace apple-gpu-system
kubectl create secret generic apple-gpu-hostd-token \
  --namespace apple-gpu-system \
  --from-file=token="$HOME/.config/apple-gpu-hostd/admin.token"

helm upgrade --install apple-gpu \
  oci://ghcr.io/jjang-go/charts/apple-gpu-k8s-driver \
  --version 0.3.0 \
  --namespace apple-gpu-system \
  --set hostd.endpoint=http://host.orb.internal:9443 \
  --set hostd.existingSecretName=apple-gpu-hostd-token
```

차트는 `ghcr.io/jjang-go/apple-gpu-dra-driver:0.3.0` 이미지를 자동으로 가져옵니다(`image.tag` 기본값은 `Chart.yaml`의 `appVersion`). GPU `ResourceSlice` 게시 여부를 확인하세요.

```bash
kubectl get resourceslices
```

> Kubernetes 1.34~1.35(`DRAExtendedResource` 기본 비활성)에서는 `--set deviceClasses.service.extendedResourceName="" --set deviceClasses.rpc.extendedResourceName=""`를 추가해 끄고 `ResourceClaimTemplate` 방식을 사용하세요.

## 소스 빌드 / 로컬 개발 설치

### 1. `apple-gpu-hostd` 빌드 및 Metal 감지 확인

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
    "ggml-rpc",
    "metal-service"
  ]
}
```

### 2. Metal 활성화 `ggml-rpc-server` 단일 바이너리 빌드 (선택, `ggml-rpc` 모드용)

```bash
./scripts/build-rpc-server.sh
```

Apple Silicon Metal이 내장된 정적 바이너리가 `bin/rpc-server`에 생성됩니다.

### 3. 포그라운드에서 `apple-gpu-hostd` 실행

```bash
export APPLE_GPU_ADMIN_TOKEN="$(openssl rand -hex 24)"
./bin/apple-gpu-hostd \
  --listen 127.0.0.1:9443 \
  --rpc-bind-host 127.0.0.1 \
  --advertise-host host.orb.internal \
  --rpc-server-bin ./bin/rpc-server \
  --metal-service-upstream http://127.0.0.1:11434
```

### 4. `apple-gpu-dra-driver` 이미지 빌드

```bash
mkdir -p bin/linux/arm64
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o bin/linux/arm64/apple-gpu-dra-driver ./cmd/apple-gpu-dra-driver
docker build --platform linux/arm64 -f deploy/docker/Dockerfile.dra-driver -t apple-gpu-dra-driver:dev .
```

`k3d` 클러스터를 쓰는 경우 이미지를 임포트합니다.

```bash
k3d image import apple-gpu-dra-driver:dev -c <클러스터-이름>
```

### 5. 토큰 Secret 생성 및 로컬 Helm 차트 설치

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

## 제거 (Teardown)

Helm 릴리스, 토큰 Secret, macOS `LaunchAgent`를 `setup`의 역순으로 한 번에 정리합니다.

```bash
apple-gpu-hostd teardown --dry-run                       # 실행 예정 명령 미리 보기
apple-gpu-hostd teardown                                 # 네임스페이스·토큰 파일 보존
apple-gpu-hostd teardown --delete-namespace --purge-token # 네임스페이스·토큰까지 완전 삭제
```
