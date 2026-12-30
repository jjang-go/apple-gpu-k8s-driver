#!/usr/bin/env bash
# Phase 3·4 K3s/k3d E2E 검증 스크립트.
# 기존 ~/.kube/config 및 k3d-* 클러스터를 건드리지 않고 격리된 k3d-apple-gpu-dev에서 검증 후 정리한다.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
CLUSTER_NAME="apple-gpu-dev"
KUBECONFIG_PATH="/tmp/apple-gpu-dev.kubeconfig"
HOSTD_PORT="19443"
UPSTREAM_PORT="19444"
HOSTD_BIN="/tmp/apple-gpu-hostd-e2e"
ECHO_BIN="/tmp/metal-echo-rpc-e2e"
IMAGE_TAG="apple-gpu-dra-driver:e2e"
HOSTD_LOG="/tmp/apple-gpu-hostd-e2e.log"
ADMIN_TOKEN="$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')"
HOSTD_PID=""
UPSTREAM_PID=""
if docker info --format '{{.OperatingSystem}}' 2>/dev/null | grep -qi "orbstack"; then
  HOST_DNS="host.orb.internal"
else
  HOST_DNS="host.k3d.internal"
fi
echo "사용할 macOS 호스트 DNS: ${HOST_DNS}"

cleanup() {
  local rc=$?
  echo "=== 정리 시작 ==="
  if [ -n "$UPSTREAM_PID" ] && kill -0 "$UPSTREAM_PID" 2>/dev/null; then
    kill "$UPSTREAM_PID" 2>/dev/null || true
    wait "$UPSTREAM_PID" 2>/dev/null || true
  fi
  if [ -n "$HOSTD_PID" ] && kill -0 "$HOSTD_PID" 2>/dev/null; then
    kill "$HOSTD_PID" 2>/dev/null || true
    wait "$HOSTD_PID" 2>/dev/null || true
  fi
  k3d cluster delete "$CLUSTER_NAME" >/dev/null 2>&1 || true
  rm -f "$KUBECONFIG_PATH" "$HOSTD_BIN" "$ECHO_BIN" "$HOSTD_LOG" "${REPO_ROOT}/bin/linux/arm64/apple-gpu-dra-driver"
  echo "=== 정리 완료 (exit=${rc}) ==="
  exit "$rc"
}
trap cleanup EXIT

cd "$REPO_ROOT"

echo "=== 1. 바이너리 및 DRA 이미지 빌드 ==="
mkdir -p bin/linux/arm64
go build -o "$HOSTD_BIN" ./cmd/apple-gpu-hostd
go build -o "$ECHO_BIN" ./test/cmd/metal-echo-rpc
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o bin/linux/arm64/apple-gpu-dra-driver ./cmd/apple-gpu-dra-driver
docker build --platform linux/arm64 -f deploy/docker/Dockerfile.dra-driver -t "$IMAGE_TAG" .

echo "=== 2. 모의 metal-service 업스트림 시작 (127.0.0.1:${UPSTREAM_PORT}) ==="
python3 - "$UPSTREAM_PORT" <<'PY' >/dev/null 2>&1 &
import http.server, json, sys
port = int(sys.argv[1])
class H(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        n = int(self.headers.get("Content-Length", "0"))
        if n:
            self.rfile.read(n)
        leaked = bool(self.headers.get("Authorization") or self.headers.get("X-API-Key"))
        body = json.dumps({"upstream": "metal-service-ok", "path": self.path, "auth_leaked": leaked}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)
    def log_message(self, *args):
        pass
http.server.ThreadingHTTPServer(("127.0.0.1", port), H).serve_forever()
PY
UPSTREAM_PID=$!

echo "=== 3. macOS 호스트 apple-gpu-hostd 시작 (127.0.0.1:${HOSTD_PORT}) ==="
APPLE_GPU_ADMIN_TOKEN="$ADMIN_TOKEN" "$HOSTD_BIN" \
  --listen "127.0.0.1:${HOSTD_PORT}" \
  --rpc-server-bin "$ECHO_BIN" \
  --rpc-bind-host 127.0.0.1 \
  --advertise-host "$HOST_DNS" \
  --metal-service-upstream "http://127.0.0.1:${UPSTREAM_PORT}" \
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

echo "=== 4. 격리된 k3d 클러스터 생성 (${CLUSTER_NAME}) ==="
k3d cluster delete "$CLUSTER_NAME" >/dev/null 2>&1 || true
k3d cluster create --config deploy/k3d/cluster.yaml \
  --volume "${REPO_ROOT}/deploy/k3d/10-cdi.toml:/var/lib/rancher/k3s/agent/etc/containerd/config-v3.toml.d/10-cdi.toml@server:*"
k3d kubeconfig get "$CLUSTER_NAME" > "$KUBECONFIG_PATH"
export KUBECONFIG="$KUBECONFIG_PATH"

echo "=== 5. containerd CDI 설정 확인 ==="
docker exec "k3d-${CLUSTER_NAME}-server-0" sh -c 'cat /var/lib/rancher/k3s/agent/etc/containerd/config-v3.toml.d/10-cdi.toml' || true

echo "=== 6. 이미지 임포트 및 Helm 설치 ==="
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
  if kubectl get resourceslices -o json | jq -e '.items[] | select(.spec.driver=="gpu.apple.com") | .spec.devices[] | select(.attributes.model.string | contains("Apple")) | select(.attributes.metalService.bool == true)' >/dev/null 2>&1; then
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
kubectl get resourceslices -o jsonpath='{range .items[*]}{.metadata.name}{" model="}{.spec.devices[0].attributes.model.string}{" memory="}{.spec.devices[0].capacity.memory.value}{" metalService="}{.spec.devices[0].attributes.metalService.bool}{"\n"}{end}'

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

echo "=== [검증 6] metal-service 인증 프록시 + /metrics + 토큰 폐기 확인 ==="
kubectl apply -f - <<'EOF'
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: gpu-ms-2gi
spec:
  spec:
    devices:
      requests:
        - name: gpu
          exactly:
            deviceClassName: gpu.apple.com
            capacity:
              requests:
                memory: 2Gi
      config:
        - requests: ["gpu"]
          opaque:
            driver: gpu.apple.com
            parameters:
              mode: metal-service
---
apiVersion: v1
kind: Pod
metadata:
  name: pod-metal
spec:
  restartPolicy: Never
  resourceClaims:
    - name: gpu
      resourceClaimTemplateName: gpu-ms-2gi
  containers:
    - name: app
      image: alpine:3.21
      command: ["sh", "-c"]
      args:
        - |
          set -e
          test -n "$OPENAI_BASE_URL"
          test -n "$OPENAI_API_KEY"
          test -n "$OLLAMA_HOST"
          echo "ENV OPENAI_BASE_URL=$OPENAI_BASE_URL"
          echo "ENV OLLAMA_HOST=$OLLAMA_HOST"
          RESP="$(wget -qO- --header="Authorization: Bearer $OPENAI_API_KEY" --header="Content-Type: application/json" --post-data='{"model":"test"}' "$OPENAI_BASE_URL/chat/completions")"
          echo "MS_RESP=$RESP"
          echo "$RESP" | grep -q "metal-service-ok"
          echo "$RESP" | grep -q '"auth_leaked": false'
          if wget -qO- --header="Authorization: Bearer wrong-token" --post-data='{"model":"test"}' "$OPENAI_BASE_URL/chat/completions" >/dev/null 2>&1; then
            echo "ERROR: wrong token succeeded"
            exit 1
          fi
          echo "WRONG_TOKEN_DENIED=ok"
          sleep 3600
      resources:
        claims:
          - name: gpu
EOF

kubectl wait --for=condition=Ready pod/pod-metal --timeout=90s
for _ in $(seq 1 15); do
  if kubectl logs pod/pod-metal 2>/dev/null | grep -q "WRONG_TOKEN_DENIED=ok"; then
    break
  fi
  sleep 1
done
kubectl logs pod/pod-metal
kubectl logs pod/pod-metal | grep -q "MS_RESP=.*metal-service-ok"
kubectl logs pod/pod-metal | grep -q "WRONG_TOKEN_DENIED=ok"

OLD_LEASE_ID="$(kubectl exec pod/pod-metal -- printenv APPLE_GPU_LEASE_ID)"
OLD_TOKEN="$(kubectl exec pod/pod-metal -- printenv APPLE_GPU_TOKEN)"

METRICS_OUT="$(curl -sf -H "Authorization: Bearer ${ADMIN_TOKEN}" "http://127.0.0.1:${HOSTD_PORT}/metrics")"
echo "$METRICS_OUT" | grep -E "apple_gpu_(utilization_percent|active_leases|proxy_requests_total)"
echo "$METRICS_OUT" | grep -q 'apple_gpu_utilization_percent '
echo "$METRICS_OUT" | grep -q 'apple_gpu_active_leases{mode="metal-service"} 1'
echo "$METRICS_OUT" | grep -q 'apple_gpu_proxy_requests_total{status_class="2xx"} 1'

kubectl delete pod pod-metal --wait=true
RECOVERED_MS=0
for _ in $(seq 1 20); do
  DEV_JSON="$(curl -sf -H "Authorization: Bearer ${ADMIN_TOKEN}" "http://127.0.0.1:${HOSTD_PORT}/v1/device")"
  if [ "$(jq -r '.activeLeases' <<<"$DEV_JSON")" = "0" ]; then
    echo "metal-service 회수 완료: $DEV_JSON"
    RECOVERED_MS=1
    break
  fi
  sleep 1
done
[ "$RECOVERED_MS" -eq 1 ]

REVOKED_CODE="$(curl -s -o /dev/null -w '%{http_code}' -X POST \
  -H "Authorization: Bearer ${OLD_TOKEN}" \
  -d '{}' \
  "http://127.0.0.1:${HOSTD_PORT}/v1/proxy/${OLD_LEASE_ID}/v1/chat/completions")"
echo "revoked token status: $REVOKED_CODE"
[ "$REVOKED_CODE" = "401" ]

echo "=== [검증 7] NVIDIA식 2줄 extendedResourceName 및 DeviceClass 기본 설정 확인 ==="
for dc in gpu.apple.com apple-gpu-service apple-gpu-rpc; do
  kubectl get deviceclass "$dc" >/dev/null
done
kubectl get deviceclasses -o custom-columns='NAME:.metadata.name,EXTENDED:.spec.extendedResourceName'

kubectl apply -f - <<'EOF'
apiVersion: v1
kind: Pod
metadata:
  name: pod-simple-metal
spec:
  restartPolicy: Never
  containers:
    - name: app
      image: alpine:3.21
      command: ["sh", "-c"]
      args:
        - |
          set -e
          test -n "$OPENAI_BASE_URL"
          test -n "$OPENAI_API_KEY"
          test -n "$OLLAMA_HOST"
          RESP="$(wget -qO- --header="Authorization: Bearer $OPENAI_API_KEY" --header="Content-Type: application/json" --post-data='{"model":"test"}' "$OPENAI_BASE_URL/chat/completions")"
          echo "SIMPLE_MS_RESP=$RESP"
          echo "$RESP" | grep -q "metal-service-ok"
          echo "$RESP" | grep -q '"auth_leaked": false'
          sleep 3600
      resources:
        limits:
          gpu.apple.com/metal: 1
EOF

kubectl wait --for=condition=Ready pod/pod-simple-metal --timeout=90s
for _ in $(seq 1 15); do
  if kubectl logs pod/pod-simple-metal 2>/dev/null | grep -q "SIMPLE_MS_RESP="; then
    break
  fi
  sleep 1
done
kubectl logs pod/pod-simple-metal
kubectl logs pod/pod-simple-metal | grep -q "SIMPLE_MS_RESP=.*metal-service-ok"

DEV_SIMPLE_MS="$(curl -sf -H "Authorization: Bearer ${ADMIN_TOKEN}" "http://127.0.0.1:${HOSTD_PORT}/v1/device")"
echo "pod-simple-metal device state: $DEV_SIMPLE_MS"
[ "$(jq -r '.allocatedLeaseMiB' <<<"$DEV_SIMPLE_MS")" = "4096" ]

SIMPLE_LEASE_ID="$(kubectl exec pod/pod-simple-metal -- printenv APPLE_GPU_LEASE_ID)"
SIMPLE_TOKEN="$(kubectl exec pod/pod-simple-metal -- printenv APPLE_GPU_TOKEN)"
kubectl delete pod pod-simple-metal --wait=true

RECOVERED_SIMPLE_MS=0
for _ in $(seq 1 20); do
  DEV_JSON="$(curl -sf -H "Authorization: Bearer ${ADMIN_TOKEN}" "http://127.0.0.1:${HOSTD_PORT}/v1/device")"
  if [ "$(jq -r '.activeLeases' <<<"$DEV_JSON")" = "0" ]; then
    echo "pod-simple-metal 회수 완료: $DEV_JSON"
    RECOVERED_SIMPLE_MS=1
    break
  fi
  sleep 1
done
[ "$RECOVERED_SIMPLE_MS" -eq 1 ]

SIMPLE_REVOKED_CODE="$(curl -s -o /dev/null -w '%{http_code}' -X POST \
  -H "Authorization: Bearer ${SIMPLE_TOKEN}" \
  -d '{}' \
  "http://127.0.0.1:${HOSTD_PORT}/v1/proxy/${SIMPLE_LEASE_ID}/v1/chat/completions")"
echo "pod-simple-metal revoked token status: $SIMPLE_REVOKED_CODE"
[ "$SIMPLE_REVOKED_CODE" = "401" ]

kubectl apply -f - <<'EOF'
apiVersion: v1
kind: Pod
metadata:
  name: pod-simple-rpc
spec:
  restartPolicy: Never
  containers:
    - name: app
      image: alpine:3.21
      command: ["sh", "-c"]
      args:
        - |
          set -e
          echo "ENV GGML_RPC_SERVERS=$GGML_RPC_SERVERS"
          HOST="${GGML_RPC_SERVERS%:*}"
          PORT="${GGML_RPC_SERVERS##*:}"
          RESP="$(nc -w 5 "$HOST" "$PORT")"
          echo "SIMPLE_RPC_RESP=$RESP"
          echo "$RESP" | grep -q "Apple"
          sleep 3600
      resources:
        limits:
          gpu.apple.com/rpc: 1
EOF

kubectl wait --for=condition=Ready pod/pod-simple-rpc --timeout=90s
for _ in $(seq 1 15); do
  if kubectl logs pod/pod-simple-rpc 2>/dev/null | grep -q "SIMPLE_RPC_RESP="; then
    break
  fi
  sleep 1
done
kubectl logs pod/pod-simple-rpc
kubectl logs pod/pod-simple-rpc | grep -q "SIMPLE_RPC_RESP=.*Apple"

kubectl delete pod pod-simple-rpc --wait=true
RECOVERED_SIMPLE_RPC=0
for _ in $(seq 1 20); do
  DEV_JSON="$(curl -sf -H "Authorization: Bearer ${ADMIN_TOKEN}" "http://127.0.0.1:${HOSTD_PORT}/v1/device")"
  if [ "$(jq -r '.activeLeases' <<<"$DEV_JSON")" = "0" ]; then
    echo "pod-simple-rpc 회수 완료: $DEV_JSON"
    RECOVERED_SIMPLE_RPC=1
    break
  fi
  sleep 1
done
[ "$RECOVERED_SIMPLE_RPC" -eq 1 ]

echo "=== ALL 7 E2E CHECKS PASSED ==="
