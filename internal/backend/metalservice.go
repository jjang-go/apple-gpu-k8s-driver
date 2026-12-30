package backend

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/apple-gpu-k8s-driver/apple-gpu-k8s-driver/internal/api"
)

const defaultMetalServiceUpstream = "http://127.0.0.1:11434"

// MetalServiceConfig는 호스트 네이티브 Metal 추론 서비스(Ollama, MLX 등) 프록시 백엔드 설정이다.
type MetalServiceConfig struct {
	UpstreamURL      string
	AdvertiseBaseURL string
	AllowNonLoopback bool
}

// MetalServiceBackend는 호스트의 기존 Metal 서비스를 리스별 /v1/proxy/{leaseID} 엔드포인트로 노출한다.
type MetalServiceBackend struct {
	upstream         *url.URL
	advertiseBaseURL string
}

// NewMetalServiceBackend는 업스트림 URL을 검증하고 MetalServiceBackend를 생성한다.
func NewMetalServiceBackend(cfg MetalServiceConfig) (*MetalServiceBackend, error) {
	rawUpstream := strings.TrimSpace(cfg.UpstreamURL)
	if rawUpstream == "" {
		rawUpstream = defaultMetalServiceUpstream
	}
	u, err := url.Parse(rawUpstream)
	if err != nil {
		return nil, fmt.Errorf("잘못된 metal-service 업스트림 URL(%q): %w", rawUpstream, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("지원하지 않는 metal-service 업스트림 스킴: %q", u.Scheme)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("metal-service 업스트림 호스트가 비어 있습니다: %q", rawUpstream)
	}
	if !cfg.AllowNonLoopback && !isLoopbackHostname(u.Hostname()) {
		return nil, fmt.Errorf("비-루프백 metal-service 업스트림(%q)은 기본 차단됩니다(allow-non-loopback 필요)", u.Hostname())
	}

	adv := strings.TrimRight(strings.TrimSpace(cfg.AdvertiseBaseURL), "/")
	if adv == "" {
		adv = "http://127.0.0.1:9443"
	}
	return &MetalServiceBackend{
		upstream:         u,
		advertiseBaseURL: adv,
	}, nil
}

// Mode는 api.ModeMetalService를 반환한다.
func (b *MetalServiceBackend) Mode() api.Mode {
	return api.ModeMetalService
}

// Upstream은 검증된 업스트림 URL 복사본을 반환한다.
func (b *MetalServiceBackend) Upstream() *url.URL {
	if b.upstream == nil {
		return nil
	}
	cp := *b.upstream
	return &cp
}

// Start는 별도 프로세스를 띄우지 않고 인증 프록시 엔드포인트 핸들을 반환한다.
func (b *MetalServiceBackend) Start(_ context.Context, spec StartSpec) (Handle, error) {
	return Handle{
		Endpoint: fmt.Sprintf("%s/v1/proxy/%s", b.advertiseBaseURL, spec.LeaseID),
		Stop:     func(context.Context) error { return nil },
	}, nil
}

func isLoopbackHostname(host string) bool {
	h := strings.TrimSpace(host)
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}
