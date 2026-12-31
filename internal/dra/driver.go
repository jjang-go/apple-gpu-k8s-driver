package dra

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/klog/v2"

	"github.com/jjang-go/apple-gpu-k8s-driver/internal/api"
)

const bytesPerMiB = 1024 * 1024

// HostClient는 DRA 드라이버가 apple-gpu-hostd와 통신할 때 쓰는 인터페이스다.
type HostClient interface {
	DeviceInfo(ctx context.Context) (api.DeviceInfo, error)
	ListLeases(ctx context.Context) ([]api.Lease, error)
	CreateLease(ctx context.Context, req api.CreateLeaseRequest) (api.Lease, error)
	DeleteLease(ctx context.Context, claimUID string) error
}

// OpaqueConfig는 ResourceClaim opaque parameters로 전달할 수 있는 선택 설정이다.
type OpaqueConfig struct {
	Mode       api.Mode `json:"mode,omitempty"`
	MemoryMiB  uint64   `json:"memoryMiB,omitempty"`
	TTLSeconds int64    `json:"ttlSeconds,omitempty"`
}

// Driver는 kubeletplugin.DRAPlugin 인터페이스를 구현한다.
type Driver struct {
	driverName string
	host       HostClient
	cdi        *CDIWriter
	onFatal    func(error)

	mu       sync.Mutex
	prepared map[types.UID]api.CreateLeaseRequest
}

// NewDriver는 DRA 드라이버 인스턴스를 생성한다.
func NewDriver(driverName string, host HostClient, cdi *CDIWriter, onFatal func(error)) *Driver {
	if driverName == "" {
		driverName = DefaultDriverName
	}
	return &Driver{
		driverName: driverName,
		host:       host,
		cdi:        cdi,
		onFatal:    onFatal,
		prepared:   make(map[types.UID]api.CreateLeaseRequest),
	}
}

// PrepareResourceClaims는 할당된 Claim마다 호스트 리스와 CDI 스펙을 준비한다.
func (d *Driver) PrepareResourceClaims(ctx context.Context, claims []*resourceapi.ResourceClaim) (map[types.UID]kubeletplugin.PrepareResult, error) {
	result := make(map[types.UID]kubeletplugin.PrepareResult, len(claims))
	for _, claim := range claims {
		result[claim.UID] = d.prepareClaim(ctx, claim)
	}
	return result, nil
}

func (d *Driver) prepareClaim(ctx context.Context, claim *resourceapi.ResourceClaim) kubeletplugin.PrepareResult {
	if claim.Status.Allocation == nil {
		return kubeletplugin.PrepareResult{Err: fmt.Errorf("claim %s(%s)가 할당되지 않았습니다", claim.Name, claim.UID)}
	}

	var matched []resourceapi.DeviceRequestAllocationResult
	for _, res := range claim.Status.Allocation.Devices.Results {
		if res.Driver == d.driverName {
			matched = append(matched, res)
		}
	}
	if len(matched) == 0 {
		return kubeletplugin.PrepareResult{}
	}

	cfg, err := parseOpaqueConfig(claim.Status.Allocation.Devices.Config, d.driverName)
	if err != nil {
		return kubeletplugin.PrepareResult{Err: err}
	}

	mode := cfg.Mode
	if mode == "" {
		mode = api.ModeGGMLRPC
	}

	var totalMemMiB uint64
	for _, res := range matched {
		if q, ok := res.ConsumedCapacity["memory"]; ok {
			b := q.Value()
			if b > 0 {
				totalMemMiB += uint64((b + bytesPerMiB - 1) / bytesPerMiB)
			}
		}
	}
	if totalMemMiB == 0 {
		if cfg.MemoryMiB > 0 {
			totalMemMiB = cfg.MemoryMiB
		} else {
			totalMemMiB = DefaultRequestMiB
		}
	}

	req := api.CreateLeaseRequest{
		ClaimUID:   string(claim.UID),
		Mode:       mode,
		MemoryMiB:  totalMemMiB,
		TTLSeconds: cfg.TTLSeconds,
	}

	lease, err := d.host.CreateLease(ctx, req)
	if err != nil {
		return kubeletplugin.PrepareResult{Err: fmt.Errorf("hostd 리스 생성 실패(%s): %w", claim.UID, err)}
	}

	cdiID, err := d.cdi.WriteClaimSpec(string(claim.UID), lease)
	if err != nil {
		_ = d.host.DeleteLease(ctx, string(claim.UID))
		return kubeletplugin.PrepareResult{Err: err}
	}

	d.mu.Lock()
	d.prepared[claim.UID] = req
	d.mu.Unlock()

	devices := make([]kubeletplugin.Device, 0, len(matched))
	for _, res := range matched {
		devices = append(devices, kubeletplugin.Device{
			Requests:     []string{res.Request},
			PoolName:     res.Pool,
			DeviceName:   res.Device,
			CDIDeviceIDs: []string{cdiID},
			ShareID:      res.ShareID,
		})
	}
	return kubeletplugin.PrepareResult{Devices: devices}
}

// UnprepareResourceClaims는 Claim의 CDI 스펙 삭제와 호스트 리스 해제를 멱등하게 수행한다.
func (d *Driver) UnprepareResourceClaims(ctx context.Context, claims []kubeletplugin.NamespacedObject) (map[types.UID]error, error) {
	result := make(map[types.UID]error, len(claims))
	for _, claim := range claims {
		result[claim.UID] = d.unprepareClaim(ctx, claim.UID)
	}
	return result, nil
}

func (d *Driver) unprepareClaim(ctx context.Context, uid types.UID) error {
	cdiErr := d.cdi.DeleteClaimSpec(string(uid))
	leaseErr := d.host.DeleteLease(ctx, string(uid))
	d.mu.Lock()
	delete(d.prepared, uid)
	d.mu.Unlock()
	return errors.Join(cdiErr, leaseErr)
}

// ReconcileOrphans는 활성 Claim 집합에 없는 호스트 고아 리스를 정리한다.
func (d *Driver) ReconcileOrphans(ctx context.Context, activeClaims map[string]struct{}) (int, error) {
	leases, err := d.host.ListLeases(ctx)
	if err != nil {
		return 0, fmt.Errorf("고아 리스 조회 실패: %w", err)
	}
	var cleaned int
	var errs []error
	for _, l := range leases {
		if _, alive := activeClaims[l.ClaimUID]; alive {
			continue
		}
		if err := d.host.DeleteLease(ctx, l.ClaimUID); err != nil {
			errs = append(errs, fmt.Errorf("고아 리스 삭제 실패(%s): %w", l.ClaimUID, err))
			continue
		}
		_ = d.cdi.DeleteClaimSpec(l.ClaimUID)
		cleaned++
	}
	return cleaned, errors.Join(errs...)
}

// RenewLeases는 현재 준비된 모든 Claim의 호스트 리스 만료 시각을 멱등하게 연장한다.
func (d *Driver) RenewLeases(ctx context.Context) error {
	d.mu.Lock()
	reqs := make([]api.CreateLeaseRequest, 0, len(d.prepared))
	for _, req := range d.prepared {
		reqs = append(reqs, req)
	}
	d.mu.Unlock()

	var errs []error
	for _, req := range reqs {
		if _, err := d.host.CreateLease(ctx, req); err != nil {
			errs = append(errs, fmt.Errorf("리스 갱신 실패(%s): %w", req.ClaimUID, err))
		}
	}
	return errors.Join(errs...)
}

// HandleError는 kubeletplugin 백그라운드 오류를 로깅하고 치명적 오류 시 onFatal 콜백을 호출한다.
func (d *Driver) HandleError(ctx context.Context, err error, msg string) {
	klog.FromContext(ctx).Error(err, msg)
	if !errors.Is(err, kubeletplugin.ErrRecoverable) && d.onFatal != nil {
		d.onFatal(fmt.Errorf("%s: %w", msg, err))
	}
}

func parseOpaqueConfig(configs []resourceapi.DeviceAllocationConfiguration, driverName string) (OpaqueConfig, error) {
	var out OpaqueConfig
	var classMode api.Mode
	apply := func(cfg resourceapi.DeviceAllocationConfiguration, isClass bool) error {
		if cfg.Opaque == nil || cfg.Opaque.Driver != driverName || len(cfg.Opaque.Parameters.Raw) == 0 {
			return nil
		}
		var next OpaqueConfig
		if err := json.Unmarshal(cfg.Opaque.Parameters.Raw, &next); err != nil {
			return fmt.Errorf("opaque 설정 디코딩 실패: %w", err)
		}
		if !isClass && classMode != "" && next.Mode != "" && next.Mode != classMode {
			return fmt.Errorf("ResourceClaim이 DeviceClass의 mode(%s)를 %s(으)로 덮어쓸 수 없습니다", classMode, next.Mode)
		}
		if err := json.Unmarshal(cfg.Opaque.Parameters.Raw, &out); err != nil {
			return fmt.Errorf("opaque 설정 디코딩 실패: %w", err)
		}
		if isClass && next.Mode != "" {
			classMode = next.Mode
		}
		return nil
	}
	// DeviceClass 기본 설정(FromClass)을 먼저 적용하고, Claim별 설정(FromClaim 등)으로 mode 외 필드만 덮어쓴다.
	for _, cfg := range configs {
		if cfg.Source == resourceapi.AllocationConfigSourceClass {
			if err := apply(cfg, true); err != nil {
				return OpaqueConfig{}, err
			}
		}
	}
	for _, cfg := range configs {
		if cfg.Source != resourceapi.AllocationConfigSourceClass {
			if err := apply(cfg, false); err != nil {
				return OpaqueConfig{}, err
			}
		}
	}
	return out, nil
}
