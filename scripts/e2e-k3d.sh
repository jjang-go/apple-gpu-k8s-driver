#!/usr/bin/env bash
# Phase 3 K3s/k3d E2E 검증 스크립트.
# 기존 ~/.kube/config 및 k3d-* 클러스터를 건드리지 않고 격리된 k3d-apple-gpu-dev에서 검증 후 정리한다.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
CLUSTER_NAME="apple-gpu-dev"
KUBECONFIG_PATH="/tmp/apple-gpu-dev.kubeconfig"
HOSTD_PORT="19443"
HOSTD_BIN="/tmp/apple-gpu-hostd-e2e"
ECHO_BIN="/tmp/metal-echo-rpc-e2e"
IMAGE_TAG="apple-gpu-dra-driver:e2e"
HOSTD_LOG="/tmp/apple-gpu-hostd-e2e.log"
ADMIN_TOKEN="$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')"
HOSTD_PID=""
if docker info --format '{{.OperatingSystem}}' 2>/dev/null | grep -qi "orbstack"; then
  HOST_DNS="host.orb.internal"
else
  HOST_DNS="host.k3d.internal"
fi
echo "사용할 macOS 호스트 DNS: ${HOST_DNS}"

cleanup() {
  local rc=$?
  echo "=== 정리 시작 ==="
  if [ -n "$HOSTD_PID" ] && kill -0 "$HOSTD_PID" 2>/dev/null; then
    kill "$HOSTD_PID" 2>/dev/null || true
    wait "$HOSTD_PID" 2>/dev/null || true
  fi
  k3d cluster delete "$CLUSTER_NAME" >/dev/null 2>&1 || true
  rm -f "$KUBECONFIG_PATH" "$HOSTD_BIN" "$ECHO_BIN" "$HOSTD_LOG" "${REPO_ROOT}/bin/apple-gpu-dra-driver"
  echo "=== 정리 완료 (exit=${rc}) ==="
  exit "$rc"
}
trap cleanup EXIT

cd "$REPO_ROOT"

echo "=== 1. 바이너리 및 DRA 이미지 빌드 ==="
mkdir -p bin
go build -o "$HOSTD_BIN" ./cmd/apple-gpu-hostd
go build -o "$ECHO_BIN" ./test/cmd/metal-echo-rpc
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o bin/apple-gpu-dra-driver ./cmd/apple-gpu-dra-driver
docker build -f deploy/docker/Dockerfile.dra-driver -t "$IMAGE_TAG" .

echo "=== 2. macOS 호스트 apple-gpu-hostd 시작 (127.0.0.1:${HOSTD_PORT}) ==="
APPLE_GPU_ADMIN_TOKEN="$ADMIN_TOKEN" "$HOSTD_BIN" \
  --listen "127.0.0.1:${HOSTD_PORT}" \
  --rpc-server-bin "$ECHO_BIN" \
  --rpc-bind-host 127.0.0.1 \
  --advertise-host "$HOST_DNS" \
  --lease-ttl 15m \
  --reap-interval 10s >"$HOSTD_LOG" 2>&1 &
HOSTD_PID=$!

for _ in $(seq 1 20); do
  if curl -sf "http://127.0.0.1:${HOSTD_PORT}/v1/healthz" >/dev/null; then
    break
  fi
  sleep 0.25
done
curl -sf "http://127.0.0.1:${HOSTD_PORT}/v1/healthz" && echo ""

echo "=== 3. 격리된 k3d 클러스터 생성 (${CLUSTER_NAME}) ==="
k3d cluster delete "$CLUSTER_NAME" >/dev/null 2>&1 || true
k3d cluster create --config deploy/k3d/cluster.yaml
k3d kubeconfig get "$CLUSTER_NAME" > "$KUBECONFIG_PATH"
export KUBECONFIG="$KUBECONFIG_PATH"

echo "=== 4. containerd CDI 설정 확인 ==="
docker exec "k3d-${CLUSTER_NAME}-server-0" sh -c 'cat /var/lib/rancher/k3s/agent/etc/containerd/config-v3.toml.d/10-cdi.toml' || true

echo "=== 5. 이미지 임포트 및 Helm 설치 ==="
k3d image import "$IMAGE_TAG" -c "$CLUSTER_NAME"
kubectl create namespace apple-gpu-system --dry-run=client -o yaml | kubectl apply -f -
kubectl apply -f - <<EOF
apiVersion: v1
kind: Secret
metadata:
  name: apple-gpu-hostd-token
  namespace: apple-gpu-system
type: Opaque
stringData:
  token: "${ADMIN_TOKEN}"
EOF
helm upgrade --install apple-gpu ./charts/apple-gpu-k8s-driver \
  --namespace apple-gpu-system \
  --set image.repository=apple-gpu-dra-driver \
  --set image.tag=e2e \
  --set image.pullPolicy=IfNotPresent \
  --set "hostd.endpoint=http://${HOST_DNS}:${HOSTD_PORT}" \
  --set hostd.existingSecretName=apple-gpu-hostd-token \
  --set reconcileInterval=30s

kubectl -n apple-gpu-system rollout status daemonset/apple-gpu-dra-driver --timeout=90s

echo "=== [검증 1] ResourceSlice 게시 확인 ==="
SLICE_OK=0
for _ in $(seq 1 60); do
  if kubectl get resourceslices -o json | jq -e '.items[] | select(.spec.driver=="gpu.apple.com") | .spec.devices[] | select(.attributes.model.string | contains("Apple"))' >/dev/null 2>&1; then
    SLICE_OK=1
    break
  fi
  sleep 1
done
if [ "$SLICE_OK" -ne 1 ]; then
  kubectl get resourceslices -o yaml
  kubectl -n apple-gpu-system logs daemonset/apple-gpu-dra-driver
  exit 1
fi
kubectl get resourceslices -o jsonpath='{range .items[*]}{.metadata.name}{" model="}{.spec.devices[0].attributes.model.string}{" memory="}{.spec.devices[0].capacity.memory.value}{"\n"}{end}'

echo "=== [검증 2] pod-a(10Gi) CDI 주입 및 호스트 Metal 응답 확인 ==="
kubectl apply -f - <<'EOF'
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: gpu-10gi
spec:
  spec:
    devices:
      requests:
        - name: gpu
          exactly:
            deviceClassName: gpu.apple.com
            capacity:
              requests:
                memory: 10Gi
---
apiVersion: v1
kind: Pod
metadata:
  name: pod-a
spec:
  restartPolicy: Never
  resourceClaims:
    - name: gpu
      resourceClaimTemplateName: gpu-10gi
  containers:
    - name: app
      image: alpine:3.21
      command: ["sh", "-c"]
      args:
        - |
          set -e
          echo "ENV GGML_RPC_SERVERS=$GGML_RPC_SERVERS"
          echo "ENV APPLE_GPU_ENDPOINT=$APPLE_GPU_ENDPOINT"
          echo "ENV APPLE_GPU_MEMORY_MIB=$APPLE_GPU_MEMORY_MIB"
          test -n "$APPLE_GPU_TOKEN"
          HOST="${GGML_RPC_SERVERS%:*}"
          PORT="${GGML_RPC_SERVERS##*:}"
          RESP="$(nc -w 5 "$HOST" "$PORT")"
          echo "METAL_RESP=$RESP"
          echo "$RESP" | grep -q "Apple"
          sleep 3600
      resources:
        claims:
          - name: gpu
EOF

kubectl wait --for=condition=Ready pod/pod-a --timeout=90s
for _ in $(seq 1 15); do
  if kubectl logs pod/pod-a 2>/dev/null | grep -q "METAL_RESP="; then
    break
  fi
  sleep 1
done
kubectl logs pod/pod-a
kubectl logs pod/pod-a | grep -q "METAL_RESP=.*Apple"

echo "=== [검증 3] pod-b(10Gi) 메모리 예산 초과 Pending 확인 ==="
kubectl apply -f - <<'EOF'
apiVersion: v1
kind: Pod
metadata:
  name: pod-b
spec:
  restartPolicy: Never
  resourceClaims:
    - name: gpu
      resourceClaimTemplateName: gpu-10gi
  containers:
    - name: app
      image: alpine:3.21
      command: ["sh", "-c"]
      args:
        - |
          set -e
          HOST="${GGML_RPC_SERVERS%:*}"
          PORT="${GGML_RPC_SERVERS##*:}"
          RESP="$(nc -w 5 "$HOST" "$PORT")"
          echo "METAL_RESP_B=$RESP"
          echo "$RESP" | grep -q "Apple"
          sleep 3600
      resources:
        claims:
          - name: gpu
EOF

sleep 8
PHASE_B="$(kubectl get pod pod-b -o jsonpath='{.status.phase}')"
echo "pod-b phase while pod-a running: $PHASE_B"
if [ "$PHASE_B" != "Pending" ]; then
  kubectl describe pod pod-b
  exit 1
fi

echo "=== [검증 4] pod-a 삭제 후 pod-b 자동 실행 및 호스트 응답 확인 ==="
kubectl delete pod pod-a --wait=true
kubectl wait --for=condition=Ready pod/pod-b --timeout=90s
for _ in $(seq 1 15); do
  if kubectl logs pod/pod-b 2>/dev/null | grep -q "METAL_RESP_B="; then
    break
  fi
  sleep 1
done
kubectl logs pod/pod-b
kubectl logs pod/pod-b | grep -q "METAL_RESP_B=.*Apple"

echo "=== [검증 5] pod-b 삭제 후 hostd 리스 0건 회수 확인 ==="
kubectl delete pod pod-b --wait=true
RECOVERED=0
for _ in $(seq 1 20); do
  DEV_JSON="$(curl -sf -H "Authorization: Bearer ${ADMIN_TOKEN}" "http://127.0.0.1:${HOSTD_PORT}/v1/device")"
  ACTIVE="$(jq -r '.activeLeases' <<<"$DEV_JSON")"
  ALLOC="$(jq -r '.allocatedLeaseMiB' <<<"$DEV_JSON")"
  if [ "$ACTIVE" = "0" ] && [ "$ALLOC" = "0" ]; then
    echo "hostd 회수 완료: $DEV_JSON"
    RECOVERED=1
    break
  fi
  sleep 1
done
if [ "$RECOVERED" -ne 1 ]; then
  echo "리스 회수 실패: $DEV_JSON" >&2
  exit 1
fi

echo "=== ALL 5 E2E CHECKS PASSED ==="
