package hostd

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"

	"github.com/jjang-go/apple-gpu-k8s-driver/internal/api"
	"github.com/jjang-go/apple-gpu-k8s-driver/internal/lease"
	"github.com/jjang-go/apple-gpu-k8s-driver/internal/metal"
)

const maxRequestBodyBytes = 64 * 1024

var defaultAllowedHosts = []string{
	"127.0.0.1",
	"::1",
	"localhost",
	"host.orb.internal",
	"host.docker.internal",
	"host.k3d.internal",
	"host.lima.internal",
}

// Config는 호스트 데몬 HTTP 서버 설정이다.
type Config struct {
	AdminToken             string
	AllowedHosts           []string
	AllowAnyHost           bool
	AllowUnauthenticated   bool
	MetalServiceUpstream   *url.URL
	MetalServiceAllowAdmin bool
	TelemetryProvider      metal.TelemetryProvider
}

// Server는 lease.Manager를 HTTP/JSON API, 인증 리버스 프록시, Prometheus /metrics로 노출한다.
type Server struct {
	manager                *lease.Manager
	adminToken             string
	allowAnyHost           bool
	allowUnauthenticated   bool
	metalServiceAllowAdmin bool
	allowedHosts           map[string]struct{}
	telemetryProvider      metal.TelemetryProvider
	proxyUpstream          *url.URL
	reverseProxy           *httputil.ReverseProxy
	mux                    *http.ServeMux

	proxy2xx atomic.Uint64
	proxy4xx atomic.Uint64
	proxy5xx atomic.Uint64
}

// NewServer는 라우팅이 설정된 Server를 반환한다.
func NewServer(manager *lease.Manager, cfg Config) *Server {
	allowed := make(map[string]struct{}, len(defaultAllowedHosts)+len(cfg.AllowedHosts))
	for _, h := range defaultAllowedHosts {
		allowed[strings.ToLower(h)] = struct{}{}
	}
	for _, h := range cfg.AllowedHosts {
		if trimmed := strings.ToLower(strings.TrimSpace(h)); trimmed != "" {
			allowed[trimmed] = struct{}{}
		}
	}
	s := &Server{
		manager:                manager,
		adminToken:             cfg.AdminToken,
		allowAnyHost:           cfg.AllowAnyHost,
		allowUnauthenticated:   cfg.AllowUnauthenticated,
		metalServiceAllowAdmin: cfg.MetalServiceAllowAdmin,
		allowedHosts:           allowed,
		telemetryProvider:      cfg.TelemetryProvider,
		mux:                    http.NewServeMux(),
	}
	if cfg.MetalServiceUpstream != nil {
		cp := *cfg.MetalServiceUpstream
		s.proxyUpstream = &cp
		s.reverseProxy = &httputil.ReverseProxy{
			FlushInterval: -1,
			Rewrite: func(pr *httputil.ProxyRequest) {
				targetPath, _ := pr.In.Context().Value(proxyPathKey{}).(string)
				if targetPath == "" {
					targetPath = "/"
				}
				pr.SetURL(s.proxyUpstream)
				pr.Out.URL.Path = joinProxyPath(s.proxyUpstream.Path, targetPath)
				pr.Out.URL.RawPath = ""
				pr.Out.Host = s.proxyUpstream.Host
				// Claim 토큰이 업스트림(Ollama/MLX)으로 유출되지 않도록 제거하고 프로토콜 업그레이드를 차단한다.
				pr.Out.Header.Del("Authorization")
				pr.Out.Header.Del("X-API-Key")
				pr.Out.Header.Del("Upgrade")
			},
			ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
				writeError(w, http.StatusBadGateway, "upstream_error", err.Error())
			},
		}
	}

	s.mux.HandleFunc("GET /v1/healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /v1/device", s.withAuth(s.handleGetDevice))
	s.mux.HandleFunc("GET /v1/leases", s.withAuth(s.handleListLeases))
	s.mux.HandleFunc("POST /v1/leases", s.withAuth(s.handleCreateLease))
	s.mux.HandleFunc("DELETE /v1/leases/{claimUID}", s.withAuth(s.handleDeleteLease))
	s.mux.HandleFunc("GET /metrics", s.withAuth(s.handleMetrics))
	s.mux.HandleFunc("/v1/proxy/{leaseID}", s.handleProxy)
	s.mux.HandleFunc("/v1/proxy/{leaseID}/{rest...}", s.handleProxy)
	return s
}

// Handler는 Host 헤더 검증(DNS 리바인딩 방어)이 적용된 http.Handler를 반환한다.
func (s *Server) Handler() http.Handler {
	if s.allowAnyHost {
		return s.mux
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := extractHostname(r.Host)
		if _, ok := s.allowedHosts[strings.ToLower(host)]; !ok {
			writeError(w, http.StatusForbidden, "invalid_host", "허용되지 않은 Host 헤더입니다")
			return
		}
		s.mux.ServeHTTP(w, r)
	})
}

func extractHostname(rawHost string) string {
	host := strings.TrimSpace(rawHost)
	if h, _, err := net.SplitHostPort(host); err == nil {
		return strings.Trim(h, "[]")
	}
	return strings.Trim(host, "[]")
}

func (s *Server) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.adminToken == "" {
			if !s.allowUnauthenticated {
				writeError(w, http.StatusUnauthorized, "unauthorized", "유효한 관리 토큰이 필요합니다")
				return
			}
			next(w, r)
			return
		}
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(got), []byte(s.adminToken)) != 1 {
			writeError(w, http.StatusUnauthorized, "unauthorized", "유효한 관리 토큰이 필요합니다")
			return
		}
		next(w, r)
	}
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	info, err := s.manager.DeviceInfo()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "device_unavailable", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, api.HealthResponse{
		Status:     "ok",
		DeviceName: info.Name,
	})
}

func (s *Server) handleGetDevice(w http.ResponseWriter, _ *http.Request) {
	info, err := s.manager.DeviceInfo()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "device_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) handleListLeases(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, api.LeaseListResponse{
		Leases: s.manager.List(),
	})
}

func (s *Server) handleCreateLease(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	defer r.Body.Close()

	var req api.CreateLeaseRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}

	created, err := s.manager.Create(r.Context(), req)
	if err != nil {
		switch {
		case errors.Is(err, lease.ErrInvalidRequest), errors.Is(err, lease.ErrUnsupportedMode):
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		case errors.Is(err, lease.ErrInsufficientMemory):
			writeError(w, http.StatusConflict, "insufficient_memory", err.Error())
		case errors.Is(err, lease.ErrClaimConflict):
			writeError(w, http.StatusConflict, "claim_conflict", err.Error())
		default:
			writeError(w, http.StatusInternalServerError, "backend_error", err.Error())
		}
		return
	}

	writeJSON(w, http.StatusCreated, created)
}

func (s *Server) handleDeleteLease(w http.ResponseWriter, r *http.Request) {
	claimUID := r.PathValue("claimUID")
	if claimUID == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "claimUID가 비어 있습니다")
		return
	}
	if err := s.manager.Delete(r.Context(), claimUID); err != nil {
		writeError(w, http.StatusInternalServerError, "delete_error", err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, api.ErrorResponse{
		Code:    code,
		Message: msg,
	})
}
