[English](releasing.md) | **한국어** | [← README](README.ko.md)

# 릴리스 절차

`main`에 SemVer Git 태그(`vX.Y.Z`)를 푸시하면 [.github/workflows/release.yml](../.github/workflows/release.yml)이 릴리스를 자동 수행합니다.

## 릴리스 단계

1. [charts/apple-gpu-k8s-driver/Chart.yaml](../charts/apple-gpu-k8s-driver/Chart.yaml)의 `version`과 `appVersion`을 목표 SemVer(예: `0.2.0`)로 갱신합니다.
2. 변경을 `main`에 병합한 뒤 일치하는 어노테이션 태그를 푸시합니다:
   ```bash
   git tag -a v0.2.0 -m "Release v0.2.0"
   git push origin v0.2.0
   ```
3. 워크플로가 아래 6개 잡을 실행합니다(`validate` 이후 Docker 이미지 빌드 2종과 macOS 빌드는 병렬 실행):
   - `validate`: 태그와 `Chart.yaml` 버전 일치 확인, `go vet ./...`, `go test -race ./...`, `helm lint`
   - `publish-dra-image`: `ghcr.io/jjang-go/apple-gpu-dra-driver:<version>` 멀티아키텍처(`linux/arm64`, `linux/amd64`) 푸시
   - `publish-llama-server-rpc`: `ubuntu-24.04-arm`에서 `ghcr.io/jjang-go/llama-server-rpc:<LLAMA_CPP_REF>` (`linux/arm64`, `-DGGML_RPC=ON`) 빌드 및 푸시
   - `build-hostd`: `macos-15`에서 `apple-gpu-hostd` 및 Metal `rpc-server`(`darwin/arm64`, `Metal.framework` 링크) 빌드 후 아티팩트 업로드
   - `publish-helm-chart`: `oci://ghcr.io/jjang-go/charts/apple-gpu-k8s-driver:<version>` 패키징 및 푸시
   - `publish-release`: `ubuntu-latest`에서 macOS 아티팩트를 내려받아 GitHub Release 업로드 및 선택적 `jjang-go/homebrew-tap` 갱신

## GHCR 공개 설정 (최초 1회)

최초 푸시된 GHCR 패키지는 기본적으로 **Private**입니다. 로그인 없이 `helm install`과 이미지 풀을 허용하려면 첫 릴리스 푸시 후 GitHub Packages 설정에서 공개 여부(Public)를 1회 전환하세요.

## Homebrew Tap 자동 갱신

- 태그 릴리스마다 `jjang-go/homebrew-tap`을 자동 갱신하려면 저장소 시크릿에 `homebrew-tap` 푸시 권한이 있는 `HOMEBREW_TAP_TOKEN`을 등록하세요.
- `HOMEBREW_TAP_TOKEN`이 없으면 워크플로는 Formula 갱신 스텝을 안전하게 건너뜁니다.
- 수동으로 Formula를 생성할 때:
  ```bash
  ./scripts/render-homebrew-formula.sh <version> <sha256> jjang-go > ../homebrew-tap/Formula/apple-gpu-hostd.rb
  ```
