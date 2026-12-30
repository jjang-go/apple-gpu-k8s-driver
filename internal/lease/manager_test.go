package lease

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apple-gpu-k8s-driver/apple-gpu-k8s-driver/internal/api"
	"github.com/apple-gpu-k8s-driver/apple-gpu-k8s-driver/internal/backend"
	"github.com/apple-gpu-k8s-driver/apple-gpu-k8s-driver/internal/metal"
)

type fakeBackend struct {
	mode       api.Mode
	startErr   error
	startDelay time.Duration
	starts     atomic.Int32
	stops      atomic.Int32
}

func (f *fakeBackend) Mode() api.Mode {
	return f.mode
}

func (f *fakeBackend) Start(ctx context.Context, spec backend.StartSpec) (backend.Handle, error) {
	f.starts.Add(1)
	if f.startDelay > 0 {
		time.Sleep(f.startDelay)
	}
	if f.startErr != nil {
		return backend.Handle{}, f.startErr
	}
	return backend.Handle{
		Endpoint: fmt.Sprintf("127.0.0.1:5000-%s", spec.ClaimUID),
		Stop: func(context.Context) error {
			f.stops.Add(1)
			return nil
		},
	}, nil
}

func newTestProvider(maxMiB uint64) metal.FakeProvider {
	return metal.FakeProvider{
		Info: metal.Info{
			Name:                          "Apple M4 Pro (test)",
			RegistryID:                    42,
			HasUnifiedMemory:              true,
			RecommendedMaxWorkingSetBytes: maxMiB * 1024 * 1024,
			CurrentAllocatedBytes:         256 * 1024 * 1024,
		},
	}
}

func TestManagerLifecycleAndIdempotency(t *testing.T) {
	now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	fb := &fakeBackend{mode: api.ModeGGMLRPC}
	mgr, err := NewManager(newTestProvider(8192), []backend.Backend{fb}, Config{
		DefaultTTL: 10 * time.Minute,
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewManager 실패: %v", err)
	}

	req := api.CreateLeaseRequest{ClaimUID: "claim-a", Mode: api.ModeGGMLRPC, MemoryMiB: 2048}
	l1, err := mgr.Create(context.Background(), req)
	if err != nil {
		t.Fatalf("Create 실패: %v", err)
	}
	if l1.LeaseID == "" || l1.Token == "" || l1.Endpoint == "" {
		t.Fatalf("필수 필드가 비어 있습니다: %+v", l1)
	}

	// 동일 요청 재호출 시 워커를 새로 띄우지 않고 만료 시각만 갱신해야 한다.
	now = now.Add(5 * time.Minute)
	l2, err := mgr.Create(context.Background(), req)
	if err != nil {
		t.Fatalf("멱등 Create 실패: %v", err)
	}
	if l2.LeaseID != l1.LeaseID {
		t.Fatalf("leaseID가 변경되었습니다: got %s want %s", l2.LeaseID, l1.LeaseID)
	}
	if !l2.ExpiresAt.Equal(now.Add(10 * time.Minute)) {
		t.Fatalf("만료 시각이 갱신되지 않았습니다: %v", l2.ExpiresAt)
	}
	if got := fb.starts.Load(); got != 1 {
		t.Fatalf("백엔드 Start 호출 횟수 오류: got %d want 1", got)
	}

	dev, err := mgr.DeviceInfo()
	if err != nil {
		t.Fatalf("DeviceInfo 실패: %v", err)
	}
	if dev.AllocatedLeaseMiB != 2048 || dev.AvailableLeaseMiB != 6144 || dev.ActiveLeases != 1 {
		t.Fatalf("DeviceInfo 예산 계산 오류: %+v", dev)
	}

	if err := mgr.Delete(context.Background(), "claim-a"); err != nil {
		t.Fatalf("Delete 실패: %v", err)
	}
	// 중복 Delete도 오류 없이 통과해야 한다.
	if err := mgr.Delete(context.Background(), "claim-a"); err != nil {
		t.Fatalf("중복 Delete 실패: %v", err)
	}
	if got := fb.stops.Load(); got != 1 {
		t.Fatalf("백엔드 Stop 호출 횟수 오류: got %d want 1", got)
	}
	if len(mgr.List()) != 0 {
		t.Fatalf("삭제 후 활성 리스가 남아 있습니다: %+v", mgr.List())
	}
}

func TestManagerConflictAndBudget(t *testing.T) {
	fb := &fakeBackend{mode: api.ModeGGMLRPC}
	mgr, err := NewManager(newTestProvider(4096), []backend.Backend{fb}, Config{})
	if err != nil {
		t.Fatalf("NewManager 실패: %v", err)
	}

	if _, err := mgr.Create(context.Background(), api.CreateLeaseRequest{ClaimUID: "", Mode: api.ModeGGMLRPC, MemoryMiB: 1024}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("빈 claimUID 오류 기대: %v", err)
	}
	if _, err := mgr.Create(context.Background(), api.CreateLeaseRequest{ClaimUID: "../bad", Mode: api.ModeGGMLRPC, MemoryMiB: 1024}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("경로 순회 claimUID 오류 기대: %v", err)
	}
	if _, err := mgr.Create(context.Background(), api.CreateLeaseRequest{ClaimUID: "c-ttl", Mode: api.ModeGGMLRPC, MemoryMiB: 1024, TTLSeconds: 100000}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("과대 TTL 오류 기대: %v", err)
	}
	if _, err := mgr.Create(context.Background(), api.CreateLeaseRequest{ClaimUID: "c-ttl-neg", Mode: api.ModeGGMLRPC, MemoryMiB: 1024, TTLSeconds: -1}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("음수 TTL 오류 기대: %v", err)
	}
	if _, err := mgr.Create(context.Background(), api.CreateLeaseRequest{ClaimUID: "c1", Mode: api.ModeMetalService, MemoryMiB: 1024}); !errors.Is(err, ErrUnsupportedMode) {
		t.Fatalf("미지원 모드 오류 기대: %v", err)
	}

	if _, err := mgr.Create(context.Background(), api.CreateLeaseRequest{ClaimUID: "c1", Mode: api.ModeGGMLRPC, MemoryMiB: 3000}); err != nil {
		t.Fatalf("첫 Create 실패: %v", err)
	}
	if _, err := mgr.Create(context.Background(), api.CreateLeaseRequest{ClaimUID: "c1", Mode: api.ModeGGMLRPC, MemoryMiB: 1024}); !errors.Is(err, ErrClaimConflict) {
		t.Fatalf("상충 요청 오류 기대: %v", err)
	}
	if _, err := mgr.Create(context.Background(), api.CreateLeaseRequest{ClaimUID: "c2", Mode: api.ModeGGMLRPC, MemoryMiB: 2048}); !errors.Is(err, ErrInsufficientMemory) {
		t.Fatalf("메모리 부족 오류 기대: %v", err)
	}

	if err := mgr.Delete(context.Background(), "c1"); err != nil {
		t.Fatalf("Delete 실패: %v", err)
	}
	if _, err := mgr.Create(context.Background(), api.CreateLeaseRequest{ClaimUID: "c2", Mode: api.ModeGGMLRPC, MemoryMiB: 2048}); err != nil {
		t.Fatalf("해제 후 Create 실패: %v", err)
	}
}

func TestManagerConcurrentCreateRespectsBudget(t *testing.T) {
	fb := &fakeBackend{mode: api.ModeGGMLRPC, startDelay: 10 * time.Millisecond}
	mgr, err := NewManager(newTestProvider(4096), []backend.Backend{fb}, Config{})
	if err != nil {
		t.Fatalf("NewManager 실패: %v", err)
	}

	const workers = 8
	var wg sync.WaitGroup
	var succeeded atomic.Int32
	var rejected atomic.Int32

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := mgr.Create(context.Background(), api.CreateLeaseRequest{
				ClaimUID:  fmt.Sprintf("concurrent-%d", i),
				Mode:      api.ModeGGMLRPC,
				MemoryMiB: 1024,
			})
			switch {
			case err == nil:
				succeeded.Add(1)
			case errors.Is(err, ErrInsufficientMemory):
				rejected.Add(1)
			default:
				t.Errorf("예기치 않은 오류: %v", err)
			}
		}(i)
	}
	wg.Wait()

	if succeeded.Load() != 4 || rejected.Load() != 4 {
		t.Fatalf("동시 할당 결과 불일치: succeeded=%d rejected=%d", succeeded.Load(), rejected.Load())
	}
}

func TestManagerRollbackOnStartFailure(t *testing.T) {
	fb := &fakeBackend{mode: api.ModeGGMLRPC, startErr: errors.New("boom")}
	mgr, err := NewManager(newTestProvider(2048), []backend.Backend{fb}, Config{})
	if err != nil {
		t.Fatalf("NewManager 실패: %v", err)
	}

	if _, err := mgr.Create(context.Background(), api.CreateLeaseRequest{ClaimUID: "fail-1", Mode: api.ModeGGMLRPC, MemoryMiB: 2048}); err == nil {
		t.Fatal("기동 실패 오류를 기대했으나 성공했습니다")
	}

	dev, err := mgr.DeviceInfo()
	if err != nil {
		t.Fatalf("DeviceInfo 실패: %v", err)
	}
	if dev.AllocatedLeaseMiB != 0 || dev.AvailableLeaseMiB != 2048 {
		t.Fatalf("실패 후 메모리 예약이 롤백되지 않았습니다: %+v", dev)
	}
}

func TestManagerReapExpiredAndShutdown(t *testing.T) {
	now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	fb := &fakeBackend{mode: api.ModeGGMLRPC}
	mgr, err := NewManager(newTestProvider(8192), []backend.Backend{fb}, Config{
		DefaultTTL: 5 * time.Minute,
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewManager 실패: %v", err)
	}

	if _, err := mgr.Create(context.Background(), api.CreateLeaseRequest{ClaimUID: "short", Mode: api.ModeGGMLRPC, MemoryMiB: 1024, TTLSeconds: 60}); err != nil {
		t.Fatalf("short Create 실패: %v", err)
	}
	if _, err := mgr.Create(context.Background(), api.CreateLeaseRequest{ClaimUID: "long", Mode: api.ModeGGMLRPC, MemoryMiB: 1024, TTLSeconds: 600}); err != nil {
		t.Fatalf("long Create 실패: %v", err)
	}

	now = now.Add(2 * time.Minute)
	if reaped := mgr.ReapExpired(context.Background()); reaped != 1 {
		t.Fatalf("만료 회수 개수 불일치: got %d want 1", reaped)
	}
	if got := fb.stops.Load(); got != 1 {
		t.Fatalf("만료 후 Stop 호출 횟수 오류: got %d want 1", got)
	}

	if err := mgr.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown 실패: %v", err)
	}
	if got := fb.stops.Load(); got != 2 {
		t.Fatalf("Shutdown 후 Stop 호출 횟수 오류: got %d want 2", got)
	}
	if len(mgr.List()) != 0 {
		t.Fatalf("Shutdown 이후 활성 리스가 남아 있습니다: %+v", mgr.List())
	}
}

func TestManagerAuthorizeLeaseAndCountsByMode(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	fbRPC := &fakeBackend{mode: api.ModeGGMLRPC}
	fbMS := &fakeBackend{mode: api.ModeMetalService}
	mgr, err := NewManager(newTestProvider(8192), []backend.Backend{fbRPC, fbMS}, Config{
		DefaultTTL: 5 * time.Minute,
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewManager 실패: %v", err)
	}

	l, err := mgr.Create(context.Background(), api.CreateLeaseRequest{
		ClaimUID:   "ms-1",
		Mode:       api.ModeMetalService,
		MemoryMiB:  2048,
		TTLSeconds: 60,
	})
	if err != nil {
		t.Fatalf("Create 실패: %v", err)
	}

	if got, ok := mgr.AuthorizeLease(l.LeaseID, l.Token); !ok || got.ClaimUID != "ms-1" {
		t.Fatalf("유효 토큰 인증 실패: ok=%v lease=%+v", ok, got)
	}
	if _, ok := mgr.AuthorizeLease(l.LeaseID, "wrong-token"); ok {
		t.Fatal("잘못된 토큰이 통과했습니다")
	}
	if _, ok := mgr.AuthorizeLease("unknown", l.Token); ok {
		t.Fatal("없는 leaseID가 통과했습니다")
	}

	counts := mgr.ActiveCountsByMode()
	if counts[api.ModeMetalService] != 1 || counts[api.ModeGGMLRPC] != 0 {
		t.Fatalf("모드별 리스 개수 불일치: %+v", counts)
	}

	// 만료 시 즉시 거부되어야 한다.
	now = now.Add(2 * time.Minute)
	if _, ok := mgr.AuthorizeLease(l.LeaseID, l.Token); ok {
		t.Fatal("만료된 리스 토큰이 통과했습니다")
	}

	// 유효 시간으로 되돌린 뒤 삭제 시에도 즉시 거부되어야 한다.
	now = now.Add(-90 * time.Second)
	if err := mgr.Delete(context.Background(), "ms-1"); err != nil {
		t.Fatalf("Delete 실패: %v", err)
	}
	if _, ok := mgr.AuthorizeLease(l.LeaseID, l.Token); ok {
		t.Fatal("삭제된 리스 토큰이 통과했습니다")
	}
}
