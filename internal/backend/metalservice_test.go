package backend

import (
	"context"
	"testing"

	"github.com/apple-gpu-k8s-driver/apple-gpu-k8s-driver/internal/api"
)

func TestNewMetalServiceBackendValidation(t *testing.T) {
	// 기본 루프백 업스트림 허용 및 엔드포인트 포맷 확인
	b, err := NewMetalServiceBackend(MetalServiceConfig{
		UpstreamURL:      "http://127.0.0.1:11434",
		AdvertiseBaseURL: "http://host.orb.internal:9443/",
	})
	if err != nil {
		t.Fatalf("루프백 업스트림 생성 실패: %v", err)
	}
	if b.Mode() != api.ModeMetalService {
		t.Fatalf("모드 불일치: got=%s", b.Mode())
	}
	h, err := b.Start(context.Background(), StartSpec{ClaimUID: "c1", LeaseID: "lease-xyz", MemoryMiB: 2048})
	if err != nil {
		t.Fatalf("Start 실패: %v", err)
	}
	if h.Endpoint != "http://host.orb.internal:9443/v1/proxy/lease-xyz" {
		t.Fatalf("엔드포인트 불일치: got=%q", h.Endpoint)
	}

	// 비-루프백 업스트림은 기본 거부(SSRF 방어)
	if _, err := NewMetalServiceBackend(MetalServiceConfig{
		UpstreamURL: "http://169.254.169.254/latest/meta-data",
	}); err == nil {
		t.Fatal("비-루프백 업스트림이 차단되지 않았습니다")
	}

	// AllowNonLoopback 명시 시 허용
	if _, err := NewMetalServiceBackend(MetalServiceConfig{
		UpstreamURL:      "http://10.0.0.5:11434",
		AllowNonLoopback: true,
	}); err != nil {
		t.Fatalf("AllowNonLoopback=true에서 실패: %v", err)
	}

	// 지원하지 않는 스킴 거부
	if _, err := NewMetalServiceBackend(MetalServiceConfig{
		UpstreamURL: "file:///etc/passwd",
	}); err == nil {
		t.Fatal("file:// 스킴이 차단되지 않았습니다")
	}
}
