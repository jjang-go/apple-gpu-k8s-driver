package backend

import (
	"context"

	"github.com/apple-gpu-k8s-driver/apple-gpu-k8s-driver/internal/api"
)

// StartSpec은 백엔드 워커 기동에 필요한 리스 정보다.
type StartSpec struct {
	ClaimUID  string
	LeaseID   string
	MemoryMiB uint64
}

// Handle은 실행 중인 백엔드 워커 인스턴스 제어 핸들이다.
type Handle struct {
	Endpoint string
	Stop     func(ctx context.Context) error
}

// Backend는 모드별 호스트 GPU 워커를 시작하는 추상화다.
type Backend interface {
	Mode() api.Mode
	Start(ctx context.Context, spec StartSpec) (Handle, error)
}
