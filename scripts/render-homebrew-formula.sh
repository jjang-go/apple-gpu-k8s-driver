#!/usr/bin/env bash
# Homebrew Formula(apple-gpu-hostd.rb)를 표준 출력으로 생성한다.
# 사용법: ./scripts/render-homebrew-formula.sh <version> <sha256> [owner]
set -euo pipefail

if [ "$#" -lt 2 ] || [ "$#" -gt 3 ]; then
  echo "사용법: $0 <version> <sha256> [owner]" >&2
  exit 1
fi

VERSION="${1#v}"
SHA256="$2"
OWNER="${3:-jjang-go}"

if ! [[ "$VERSION" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]]; then
  echo "유효하지 않은 버전입니다: ${VERSION}" >&2
  exit 1
fi
if ! [[ "$SHA256" =~ ^[0-9a-f]{64}$ ]]; then
  echo "유효하지 않은 SHA256 해시입니다: ${SHA256}" >&2
  exit 1
fi

cat <<EOF
class AppleGpuHostd < Formula
  desc "macOS Metal GPU host daemon for Kubernetes DRA without an extra VM"
  homepage "https://github.com/${OWNER}/apple-gpu-k8s-driver"
  url "https://github.com/${OWNER}/apple-gpu-k8s-driver/releases/download/v${VERSION}/apple-gpu-hostd_${VERSION}_darwin_arm64.tar.gz"
  sha256 "${SHA256}"
  license "Apache-2.0"

  depends_on :macos
  depends_on arch: :arm64

  def install
    bin.install "apple-gpu-hostd"
    bin.install "rpc-server" if File.exist?("rpc-server")
  end

  def caveats
    <<~EOS
      To install the LaunchAgent and deploy the Kubernetes DRA driver in one command:
        apple-gpu-hostd setup --dry-run
        apple-gpu-hostd setup
    EOS
  end

  test do
    assert_match "com.apple-gpu-k8s-driver.hostd", shell_output("#{bin}/apple-gpu-hostd install --dry-run")
  end
end
EOF
