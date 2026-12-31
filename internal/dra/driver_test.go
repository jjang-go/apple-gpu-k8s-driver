package dra

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/utils/ptr"

	"github.com/jjang-go/apple-gpu-k8s-driver/internal/api"
)

type fakeHostClient struct {
	mu      sync.Mutex
	leases  map[string]api.Lease
	lastReq api.CreateLeaseRequest
}

func newFakeHostClient() *fakeHostClient {
	return &fakeHostClient{leases: make(map[string]api.Lease)}
}

func (f *fakeHostClient) DeviceInfo(context.Context) (api.DeviceInfo, error) {
	return api.DeviceInfo{Name: "Apple M4 Pro", RecommendedMaxWorkingSetMiB: 18186}, nil
}

func (f *fakeHostClient) ListLeases(context.Context) ([]api.Lease, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]api.Lease, 0, len(f.leases))
	for _, l := range f.leases {
		out = append(out, l)
	}
	return out, nil
}

func (f *fakeHostClient) CreateLease(_ context.Context, req api.CreateLeaseRequest) (api.Lease, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastReq = req
	l := api.Lease{
		LeaseID:   "lease-" + req.ClaimUID,
		ClaimUID:  req.ClaimUID,
		Mode:      req.Mode,
		MemoryMiB: req.MemoryMiB,
		Endpoint:  "host.k3d.internal:50052",
		Token:     "tok-" + req.ClaimUID,
	}
	f.leases[req.ClaimUID] = l
	return l, nil
}

func (f *fakeHostClient) DeleteLease(_ context.Context, claimUID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.leases, claimUID)
	return nil
}

func TestDriverPrepareUnprepareAndShareID(t *testing.T) {
	cdiDir := filepath.Join(t.TempDir(), "cdi")
	writer, err := NewCDIWriter(cdiDir, DefaultDriverName)
	if err != nil {
		t.Fatalf("NewCDIWriter 실패: %v", err)
	}
	host := newFakeHostClient()
	drv := NewDriver(DefaultDriverName, host, writer, nil)

	shareID := types.UID("share-1")
	claim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-claim",
			Namespace: "default",
			UID:       types.UID("claim-uid-1"),
		},
		Status: resourceapi.ResourceClaimStatus{
			Allocation: &resourceapi.AllocationResult{
				Devices: resourceapi.DeviceAllocationResult{
					Results: []resourceapi.DeviceRequestAllocationResult{
						{
							Request: "gpu",
							Driver:  DefaultDriverName,
							Pool:    "node-0",
							Device:  DefaultDeviceName,
							ShareID: ptr.To(shareID),
							ConsumedCapacity: map[resourceapi.QualifiedName]resource.Quantity{
								"memory": resource.MustParse("8Gi"),
							},
						},
					},
					Config: []resourceapi.DeviceAllocationConfiguration{
						{
							DeviceConfiguration: resourceapi.DeviceConfiguration{
								Opaque: &resourceapi.OpaqueDeviceConfiguration{
									Driver: DefaultDriverName,
									Parameters: runtime.RawExtension{
										Raw: []byte(`{"mode":"ggml-rpc","ttlSeconds":300}`),
									},
								},
							},
						},
					},
				},
			},
		},
	}

	prepRes, err := drv.PrepareResourceClaims(context.Background(), []*resourceapi.ResourceClaim{claim})
	if err != nil {
		t.Fatalf("PrepareResourceClaims 실패: %v", err)
	}
	pr := prepRes[claim.UID]
	if pr.Err != nil {
		t.Fatalf("claim prepare 실패: %v", pr.Err)
	}
	if len(pr.Devices) != 1 {
		t.Fatalf("장치 수 불일치: %+v", pr.Devices)
	}
	dev := pr.Devices[0]
	if dev.ShareID == nil || *dev.ShareID != shareID {
		t.Fatalf("ShareID 보존 실패: %+v", dev.ShareID)
	}
	if host.lastReq.MemoryMiB != 8192 || host.lastReq.TTLSeconds != 300 || host.lastReq.Mode != api.ModeGGMLRPC {
		t.Fatalf("hostd 요청 필드 불일치: %+v", host.lastReq)
	}

	// 리스 갱신 확인
	if err := drv.RenewLeases(context.Background()); err != nil {
		t.Fatalf("RenewLeases 실패: %v", err)
	}

	// Unprepare 수행
	unprepRes, err := drv.UnprepareResourceClaims(context.Background(), []kubeletplugin.NamespacedObject{
		{UID: claim.UID, NamespacedName: types.NamespacedName{Namespace: "default", Name: "my-claim"}},
	})
	if err != nil || unprepRes[claim.UID] != nil {
		t.Fatalf("UnprepareResourceClaims 실패: res=%+v err=%v", unprepRes, err)
	}
	if len(host.leases) != 0 {
		t.Fatalf("해제 후 hostd 리스가 남아 있습니다: %+v", host.leases)
	}
}

func TestDriverReconcileOrphansAndHandleError(t *testing.T) {
	writer, err := NewCDIWriter(filepath.Join(t.TempDir(), "cdi"), DefaultDriverName)
	if err != nil {
		t.Fatalf("NewCDIWriter 실패: %v", err)
	}
	host := newFakeHostClient()
	_, _ = host.CreateLease(context.Background(), api.CreateLeaseRequest{ClaimUID: "alive", Mode: api.ModeGGMLRPC, MemoryMiB: 1024})
	_, _ = host.CreateLease(context.Background(), api.CreateLeaseRequest{ClaimUID: "orphan", Mode: api.ModeGGMLRPC, MemoryMiB: 1024})

	var fatalCalled bool
	drv := NewDriver(DefaultDriverName, host, writer, func(error) { fatalCalled = true })

	cleaned, err := drv.ReconcileOrphans(context.Background(), map[string]struct{}{"alive": {}})
	if err != nil || cleaned != 1 {
		t.Fatalf("ReconcileOrphans 오류: cleaned=%d err=%v", cleaned, err)
	}
	if _, ok := host.leases["alive"]; !ok {
		t.Fatal("활성 리스 alive가 삭제되었습니다")
	}
	if _, ok := host.leases["orphan"]; ok {
		t.Fatal("고아 리스 orphan이 남아 있습니다")
	}

	drv.HandleError(context.Background(), kubeletplugin.ErrRecoverable, "recoverable")
	if fatalCalled {
		t.Fatal("ErrRecoverable에서 onFatal이 호출되었습니다")
	}
	drv.HandleError(context.Background(), errors.New("boom"), "fatal")
	if !fatalCalled {
		t.Fatal("치명 오류에서 onFatal이 호출되지 않았습니다")
	}
}

func TestDriverClassConfigAndClaimOverride(t *testing.T) {
	writer, err := NewCDIWriter(filepath.Join(t.TempDir(), "cdi"), DefaultDriverName)
	if err != nil {
		t.Fatalf("NewCDIWriter 실패: %v", err)
	}
	host := newFakeHostClient()
	drv := NewDriver(DefaultDriverName, host, writer, nil)

	// 1) FromClass 기본 설정만 있을 때(mode: metal-service) 정상 적용 확인
	classOnly := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "ext-claim", Namespace: "default", UID: types.UID("uid-class-only")},
		Status: resourceapi.ResourceClaimStatus{
			Allocation: &resourceapi.AllocationResult{
				Devices: resourceapi.DeviceAllocationResult{
					Results: []resourceapi.DeviceRequestAllocationResult{
						{
							Request: "gpu",
							Driver:  DefaultDriverName,
							Pool:    "node-0",
							Device:  DefaultDeviceName,
							ConsumedCapacity: map[resourceapi.QualifiedName]resource.Quantity{
								"memory": resource.MustParse("4Gi"),
							},
						},
					},
					Config: []resourceapi.DeviceAllocationConfiguration{
						{
							Source: resourceapi.AllocationConfigSourceClass,
							DeviceConfiguration: resourceapi.DeviceConfiguration{
								Opaque: &resourceapi.OpaqueDeviceConfiguration{
									Driver:     DefaultDriverName,
									Parameters: runtime.RawExtension{Raw: []byte(`{"mode":"metal-service"}`)},
								},
							},
						},
					},
				},
			},
		},
	}

	res1, err := drv.PrepareResourceClaims(context.Background(), []*resourceapi.ResourceClaim{classOnly})
	if err != nil || res1[classOnly.UID].Err != nil {
		t.Fatalf("FromClass 준비 실패: res=%+v err=%v", res1, err)
	}
	if host.lastReq.Mode != api.ModeMetalService || host.lastReq.MemoryMiB != 4096 {
		t.Fatalf("FromClass 요청 필드 불일치: %+v", host.lastReq)
	}

	// 2) FromClaim이 ttlSeconds만 덮어쓸 때는 허용되고 FromClass mode(metal-service)는 유지돼야 한다.
	claimOverride := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "override-claim", Namespace: "default", UID: types.UID("uid-override")},
		Status: resourceapi.ResourceClaimStatus{
			Allocation: &resourceapi.AllocationResult{
				Devices: resourceapi.DeviceAllocationResult{
					Results: []resourceapi.DeviceRequestAllocationResult{
						{
							Request: "gpu",
							Driver:  DefaultDriverName,
							Pool:    "node-0",
							Device:  DefaultDeviceName,
							ConsumedCapacity: map[resourceapi.QualifiedName]resource.Quantity{
								"memory": resource.MustParse("8Gi"),
							},
						},
					},
					Config: []resourceapi.DeviceAllocationConfiguration{
						{
							Source: resourceapi.AllocationConfigSourceClaim,
							DeviceConfiguration: resourceapi.DeviceConfiguration{
								Opaque: &resourceapi.OpaqueDeviceConfiguration{
									Driver:     DefaultDriverName,
									Parameters: runtime.RawExtension{Raw: []byte(`{"ttlSeconds":600}`)},
								},
							},
						},
						{
							Source: resourceapi.AllocationConfigSourceClass,
							DeviceConfiguration: resourceapi.DeviceConfiguration{
								Opaque: &resourceapi.OpaqueDeviceConfiguration{
									Driver:     DefaultDriverName,
									Parameters: runtime.RawExtension{Raw: []byte(`{"mode":"metal-service","ttlSeconds":120}`)},
								},
							},
						},
					},
				},
			},
		},
	}

	res2, err := drv.PrepareResourceClaims(context.Background(), []*resourceapi.ResourceClaim{claimOverride})
	if err != nil || res2[claimOverride.UID].Err != nil {
		t.Fatalf("FromClaim ttlSeconds 오버라이드 준비 실패: res=%+v err=%v", res2, err)
	}
	if host.lastReq.Mode != api.ModeMetalService || host.lastReq.TTLSeconds != 600 || host.lastReq.MemoryMiB != 8192 {
		t.Fatalf("FromClaim ttlSeconds 우선 적용 실패: %+v", host.lastReq)
	}

	// 3) FromClaim이 DeviceClass의 mode(metal-service)를 ggml-rpc로 덮어쓰려 하면 거부돼야 한다.
	claimModeOverride := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "mode-override-claim", Namespace: "default", UID: types.UID("uid-mode-override")},
		Status: resourceapi.ResourceClaimStatus{
			Allocation: &resourceapi.AllocationResult{
				Devices: resourceapi.DeviceAllocationResult{
					Results: []resourceapi.DeviceRequestAllocationResult{
						{
							Request: "gpu",
							Driver:  DefaultDriverName,
							Pool:    "node-0",
							Device:  DefaultDeviceName,
							ConsumedCapacity: map[resourceapi.QualifiedName]resource.Quantity{
								"memory": resource.MustParse("4Gi"),
							},
						},
					},
					Config: []resourceapi.DeviceAllocationConfiguration{
						{
							Source: resourceapi.AllocationConfigSourceClaim,
							DeviceConfiguration: resourceapi.DeviceConfiguration{
								Opaque: &resourceapi.OpaqueDeviceConfiguration{
									Driver:     DefaultDriverName,
									Parameters: runtime.RawExtension{Raw: []byte(`{"mode":"ggml-rpc"}`)},
								},
							},
						},
						{
							Source: resourceapi.AllocationConfigSourceClass,
							DeviceConfiguration: resourceapi.DeviceConfiguration{
								Opaque: &resourceapi.OpaqueDeviceConfiguration{
									Driver:     DefaultDriverName,
									Parameters: runtime.RawExtension{Raw: []byte(`{"mode":"metal-service"}`)},
								},
							},
						},
					},
				},
			},
		},
	}

	res3, err := drv.PrepareResourceClaims(context.Background(), []*resourceapi.ResourceClaim{claimModeOverride})
	if err != nil {
		t.Fatalf("PrepareResourceClaims 호출 자체 오류: %v", err)
	}
	if res3[claimModeOverride.UID].Err == nil {
		t.Fatal("FromClaim의 DeviceClass mode 덮어쓰기가 거부되지 않았습니다")
	}
}
