**English** | [한국어](releasing.ko.md) | [← README](../README.md)

# Release Process

Releases are automated by [.github/workflows/release.yml](../.github/workflows/release.yml) when a SemVer Git tag (`vX.Y.Z`) is pushed to `main`.

## Release Steps

1. Update both `version` and `appVersion` in [charts/apple-gpu-k8s-driver/Chart.yaml](../charts/apple-gpu-k8s-driver/Chart.yaml) to match the target SemVer (for example, `0.2.0`).
2. Merge the change to `main`, then create and push a matching annotated tag:
   ```bash
   git tag -a v0.2.0 -m "Release v0.2.0"
   git push origin v0.2.0
   ```
3. The workflow runs 6 jobs (Docker image builds and the macOS build run in parallel after `validate`):
   - `validate`: checks tag/Chart.yaml version parity, `go vet ./...`, `go test -race ./...`, and `helm lint`.
   - `publish-dra-image`: cross-compiles and pushes `ghcr.io/jjang-go/apple-gpu-dra-driver:<version>` (`linux/arm64`, `linux/amd64`).
   - `publish-llama-server-rpc`: builds and pushes `ghcr.io/jjang-go/llama-server-rpc:<LLAMA_CPP_REF>` (`linux/arm64`, `-DGGML_RPC=ON`) on `ubuntu-24.04-arm`.
   - `build-hostd`: builds `apple-gpu-hostd` and Metal `rpc-server` (`darwin/arm64`, `Metal.framework` linked) on `macos-15` and uploads the tarball/checksums artifact.
   - `publish-helm-chart`: packages and pushes `oci://ghcr.io/jjang-go/charts/apple-gpu-k8s-driver:<version>`.
   - `publish-release`: downloads the macOS artifact on `ubuntu-latest`, publishes the GitHub Release, and optionally updates `jjang-go/homebrew-tap`.

## GHCR Visibility (First Release Only)

Newly created GHCR packages default to **Private**. After the first release push, switch package visibility to **Public** once in GitHub Packages settings to allow unauthenticated `helm install` and image pulls.

## Homebrew Tap Auto-Update

- To auto-update `jjang-go/homebrew-tap` on every release tag, add a `HOMEBREW_TAP_TOKEN` repository secret with push access to `homebrew-tap`.
- If `HOMEBREW_TAP_TOKEN` is unset, the workflow skips the Formula update step cleanly.
- To render a Formula manually:
  ```bash
  ./scripts/render-homebrew-formula.sh <version> <sha256> jjang-go > ../homebrew-tap/Formula/apple-gpu-hostd.rb
  ```
