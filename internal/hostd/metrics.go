package hostd

import (
	"context"
	"fmt"
	"net/http"
	"path"
	"sort"
	"strings"

	"github.com/jjang-go/apple-gpu-k8s-driver/internal/api"
)

const bytesPerMiB = 1024 * 1024

type proxyPathKey struct{}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.status = code
	sr.ResponseWriter.WriteHeader(code)
}

func (sr *statusRecorder) Flush() {
	if flusher, ok := sr.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func extractClaimToken(r *http.Request) string {
	if bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		return strings.TrimSpace(bearer)
	}
	return strings.TrimSpace(r.Header.Get("X-API-Key"))
}

func (s *Server) recordProxyStatus(code int) {
	switch {
	case code >= 200 && code < 300:
		s.proxy2xx.Add(1)
	case code >= 400 && code < 500:
		s.proxy4xx.Add(1)
	case code >= 500:
		s.proxy5xx.Add(1)
	}
}

func (s *Server) handleProxy(w http.ResponseWriter, r *http.Request) {
	if s.reverseProxy == nil || s.proxyUpstream == nil {
		s.proxy5xx.Add(1)
		writeError(w, http.StatusServiceUnavailable, "metal_service_disabled", "metal-service 업스트림이 설정되지 않았습니다")
		return
	}

	if r.Header.Get("Upgrade") != "" {
		s.proxy4xx.Add(1)
		writeError(w, http.StatusForbidden, "upgrade_not_allowed", "metal-service 프록시에서 HTTP Upgrade는 허용되지 않습니다")
		return
	}

	leaseID := r.PathValue("leaseID")
	token := extractClaimToken(r)
	l, leaseCtx, ok := s.manager.AuthorizeLeaseContext(leaseID, token)
	if !ok || l.Mode != api.ModeMetalService {
		s.proxy4xx.Add(1)
		writeError(w, http.StatusUnauthorized, "unauthorized", "유효한 metal-service Claim 토큰이 필요합니다")
		return
	}

	rest := r.PathValue("rest")
	targetPath := path.Clean("/" + strings.TrimPrefix(rest, "/"))
	if !s.metalServiceAllowAdmin && !isAllowedMetalServiceRoute(r.Method, targetPath) {
		s.proxy4xx.Add(1)
		writeError(w, http.StatusForbidden, "route_not_allowed", "허용되지 않은 metal-service 경로 또는 메서드입니다")
		return
	}

	// 리스 삭제·만료 시 진행 중인 스트리밍 요청도 즉시 취소한다.
	reqCtx, cancelReq := context.WithCancel(r.Context())
	defer cancelReq()
	stopWatch := context.AfterFunc(leaseCtx, cancelReq)
	defer stopWatch()

	ctx := context.WithValue(reqCtx, proxyPathKey{}, targetPath)

	rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	s.reverseProxy.ServeHTTP(rec, r.WithContext(ctx))
	s.recordProxyStatus(rec.status)
}

var allowedMetalServiceRoutes = map[string]map[string]struct{}{
	http.MethodGet: {
		"/v1/models":   {},
		"/api/tags":    {},
		"/api/ps":      {},
		"/api/version": {},
	},
	http.MethodPost: {
		"/v1/chat/completions": {},
		"/v1/completions":      {},
		"/v1/embeddings":       {},
		"/v1/responses":        {},
		"/api/generate":        {},
		"/api/chat":            {},
		"/api/embed":           {},
		"/api/embeddings":      {},
		"/api/show":            {},
	},
	http.MethodHead: {
		"/":          {},
		"/v1/models": {},
		"/api/tags":  {},
	},
}

func isAllowedMetalServiceRoute(method, cleanedPath string) bool {
	routes, ok := allowedMetalServiceRoutes[method]
	if !ok {
		return false
	}
	_, allowed := routes[cleanedPath]
	return allowed
}

func joinProxyPath(basePath, targetPath string) string {
	if basePath == "" || basePath == "/" {
		return targetPath
	}
	return strings.TrimRight(basePath, "/") + "/" + strings.TrimLeft(targetPath, "/")
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	dev, err := s.manager.DeviceInfo()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "device_error", err.Error())
		return
	}

	var sb strings.Builder
	writeGauge(&sb, "apple_gpu_memory_working_set_bytes", "Metal recommendedMaxWorkingSetSize in bytes.", dev.RecommendedMaxWorkingSetMiB*bytesPerMiB)
	writeGauge(&sb, "apple_gpu_lease_allocated_bytes", "Allocated GPU lease budget in bytes.", dev.AllocatedLeaseMiB*bytesPerMiB)
	writeGauge(&sb, "apple_gpu_lease_available_bytes", "Available GPU lease budget in bytes.", dev.AvailableLeaseMiB*bytesPerMiB)

	counts := s.manager.ActiveCountsByMode()
	modes := make([]string, 0, len(counts))
	for m := range counts {
		modes = append(modes, string(m))
	}
	sort.Strings(modes)
	sb.WriteString("# HELP apple_gpu_active_leases Number of active GPU leases by mode.\n")
	sb.WriteString("# TYPE apple_gpu_active_leases gauge\n")
	for _, m := range modes {
		fmt.Fprintf(&sb, "apple_gpu_active_leases{mode=%q} %d\n", m, counts[api.Mode(m)])
	}

	sb.WriteString("# HELP apple_gpu_proxy_requests_total Total metal-service proxy requests by HTTP status class.\n")
	sb.WriteString("# TYPE apple_gpu_proxy_requests_total counter\n")
	fmt.Fprintf(&sb, "apple_gpu_proxy_requests_total{status_class=\"2xx\"} %d\n", s.proxy2xx.Load())
	fmt.Fprintf(&sb, "apple_gpu_proxy_requests_total{status_class=\"4xx\"} %d\n", s.proxy4xx.Load())
	fmt.Fprintf(&sb, "apple_gpu_proxy_requests_total{status_class=\"5xx\"} %d\n", s.proxy5xx.Load())

	if s.telemetryProvider != nil {
		tel := s.telemetryProvider.Telemetry(r.Context())
		if tel.Available {
			writeGauge(&sb, "apple_gpu_utilization_percent", "Current Metal IOAccelerator device utilization percent.", uint64(tel.DeviceUtilizationPercent))
			writeGauge(&sb, "apple_gpu_renderer_utilization_percent", "Current Metal IOAccelerator renderer utilization percent.", uint64(tel.RendererUtilizationPercent))
			writeGauge(&sb, "apple_gpu_in_use_system_memory_bytes", "Current Metal IOAccelerator in-use system memory in bytes.", tel.InUseSystemMemoryBytes)
			writeGauge(&sb, "apple_gpu_alloc_system_memory_bytes", "Current Metal IOAccelerator allocated system memory in bytes.", tel.AllocSystemMemoryBytes)
		}
	}

	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(sb.String()))
}

func writeGauge(sb *strings.Builder, name, help string, val uint64) {
	fmt.Fprintf(sb, "# HELP %s %s\n# TYPE %s gauge\n%s %d\n", name, help, name, name, val)
}
