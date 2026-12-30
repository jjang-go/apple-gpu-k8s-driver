package api

import "time"

// Mode는 호스트 GPU 백엔드 실행 모드를 나타낸다.
type Mode string

const (
	// ModeGGMLRPC는 Metal 활성화 llama.cpp rpc-server 백엔드 모드다.
	ModeGGMLRPC Mode = "ggml-rpc"
	// ModeMetalService는 향후 호스트 네이티브 추론 서비스 모드다.
	ModeMetalService Mode = "metal-service"
)

// DeviceInfo는 호스트 Apple Silicon GPU 속성과 리스 예산 현황이다.
type DeviceInfo struct {
	Name                        string `json:"name"`
	RegistryID                  uint64 `json:"registryID"`
	HasUnifiedMemory            bool   `json:"hasUnifiedMemory"`
	RecommendedMaxWorkingSetMiB uint64 `json:"recommendedMaxWorkingSetMiB"`
	CurrentAllocatedMiB         uint64 `json:"currentAllocatedMiB"`
	AllocatedLeaseMiB           uint64 `json:"allocatedLeaseMiB"`
	AvailableLeaseMiB           uint64 `json:"availableLeaseMiB"`
	ActiveLeases                int    `json:"activeLeases"`
	SupportedModes              []Mode `json:"supportedModes"`
}

// CreateLeaseRequest는 Claim 단위 GPU 리스 생성 요청이다.
type CreateLeaseRequest struct {
	ClaimUID   string `json:"claimUID"`
	Mode       Mode   `json:"mode"`
	MemoryMiB  uint64 `json:"memoryMiB"`
	TTLSeconds int64  `json:"ttlSeconds,omitempty"`
}

// Lease는 할당된 호스트 GPU 리스 정보다.
type Lease struct {
	LeaseID   string    `json:"leaseID"`
	ClaimUID  string    `json:"claimUID"`
	Mode      Mode      `json:"mode"`
	MemoryMiB uint64    `json:"memoryMiB"`
	Endpoint  string    `json:"endpoint"`
	Token     string    `json:"token"`
	CreatedAt time.Time `json:"createdAt"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// LeaseListResponse는 활성 리스 목록 응답이다.
type LeaseListResponse struct {
	Leases []Lease `json:"leases"`
}

// ErrorResponse는 HTTP API 오류 응답 본문이다.
type ErrorResponse struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// HealthResponse는 데몬 상태 확인 응답이다.
type HealthResponse struct {
	Status     string `json:"status"`
	DeviceName string `json:"deviceName"`
}
