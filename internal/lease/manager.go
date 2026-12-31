package lease

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"sync"
	"time"

	"github.com/jjang-go/apple-gpu-k8s-driver/internal/api"
	"github.com/jjang-go/apple-gpu-k8s-driver/internal/backend"
	"github.com/jjang-go/apple-gpu-k8s-driver/internal/metal"
)

const (
	defaultLeaseTTL = 15 * time.Minute
	// MaxLeaseTTL은 단일 리스 요청이 지정할 수 있는 최대 만료 시간이다.
	MaxLeaseTTL = 24 * time.Hour
)

var claimUIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

var (
	// ErrInvalidRequest는 리스 요청 필드가 올바르지 않을 때 반환한다.
	ErrInvalidRequest = errors.New("잘못된 리스 요청입니다")
	// ErrUnsupportedMode는 등록되지 않은 백엔드 모드를 요청했을 때 반환한다.
	ErrUnsupportedMode = errors.New("지원하지 않는 백엔드 모드입니다")
	// ErrInsufficientMemory는 가용 통합 메모리 예산을 초과했을 때 반환한다.
	ErrInsufficientMemory = errors.New("가용 GPU 메모리 예산이 부족합니다")
	// ErrClaimConflict는 동일 claimUID로 다른 설정의 요청이 있거나 처리 중일 때 반환한다.
	ErrClaimConflict = errors.New("기존 리스와 설정이 충돌합니다")
)

// Config는 리스 관리자 설정이다.
type Config struct {
	TotalMemoryMiB uint64
	DefaultTTL     time.Duration
	Now            func() time.Time
}

type leaseEntry struct {
	lease  api.Lease
	handle backend.Handle
	ctx    context.Context
	cancel context.CancelFunc
}

// Manager는 Claim 단위 GPU 메모리 예산 예약, 백엔드 수명주기, 만료 회수를 관리한다.
type Manager struct {
	provider       metal.Provider
	backends       map[api.Mode]backend.Backend
	supportedModes []api.Mode
	totalMemoryMiB uint64
	defaultTTL     time.Duration
	now            func() time.Time

	mu           sync.Mutex
	allocatedMiB uint64
	leases       map[string]*leaseEntry
	pending      map[string]uint64
}

// NewManager는 Metal 정보와 백엔드 목록으로 리스 관리자를 생성한다.
func NewManager(provider metal.Provider, backends []backend.Backend, cfg Config) (*Manager, error) {
	if provider == nil {
		return nil, errors.New("metal provider가 nil입니다")
	}

	totalMiB := cfg.TotalMemoryMiB
	if totalMiB == 0 {
		info, err := provider.DeviceInfo()
		if err != nil {
			return nil, fmt.Errorf("초기 Metal 디바이스 조회 실패: %w", err)
		}
		totalMiB = info.RecommendedMaxWorkingSetMiB()
	}

	defaultTTL := cfg.DefaultTTL
	if defaultTTL <= 0 {
		defaultTTL = defaultLeaseTTL
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	backendMap := make(map[api.Mode]backend.Backend, len(backends))
	modes := make([]api.Mode, 0, len(backends))
	for _, b := range backends {
		if b == nil {
			continue
		}
		mode := b.Mode()
		if _, exists := backendMap[mode]; exists {
			return nil, fmt.Errorf("중복 등록된 백엔드 모드: %s", mode)
		}
		backendMap[mode] = b
		modes = append(modes, mode)
	}
	sort.Slice(modes, func(i, j int) bool { return modes[i] < modes[j] })

	return &Manager{
		provider:       provider,
		backends:       backendMap,
		supportedModes: modes,
		totalMemoryMiB: totalMiB,
		defaultTTL:     defaultTTL,
		now:            nowFn,
		leases:         make(map[string]*leaseEntry),
		pending:        make(map[string]uint64),
	}, nil
}

// DeviceInfo는 현재 Metal 상태와 리스 예산 현황을 합쳐 반환한다.
func (m *Manager) DeviceInfo() (api.DeviceInfo, error) {
	info, err := m.provider.DeviceInfo()
	if err != nil {
		return api.DeviceInfo{}, err
	}

	m.mu.Lock()
	allocated := m.allocatedMiB
	active := len(m.leases)
	total := m.totalMemoryMiB
	m.mu.Unlock()

	var available uint64
	if total > allocated {
		available = total - allocated
	}

	modes := make([]api.Mode, len(m.supportedModes))
	copy(modes, m.supportedModes)

	return api.DeviceInfo{
		Name:                        info.Name,
		RegistryID:                  info.RegistryID,
		HasUnifiedMemory:            info.HasUnifiedMemory,
		RecommendedMaxWorkingSetMiB: info.RecommendedMaxWorkingSetMiB(),
		CurrentAllocatedMiB:         info.CurrentAllocatedMiB(),
		AllocatedLeaseMiB:           allocated,
		AvailableLeaseMiB:           available,
		ActiveLeases:                active,
		SupportedModes:              modes,
	}, nil
}

// Create는 Claim에 대한 리스를 할당한다. 동일 파라미터 재요청은 만료 시각만 갱신한다.
func (m *Manager) Create(ctx context.Context, req api.CreateLeaseRequest) (api.Lease, error) {
	if !claimUIDPattern.MatchString(req.ClaimUID) || req.MemoryMiB == 0 {
		return api.Lease{}, ErrInvalidRequest
	}
	if req.TTLSeconds < 0 || req.TTLSeconds > int64(MaxLeaseTTL/time.Second) {
		return api.Lease{}, ErrInvalidRequest
	}
	b, ok := m.backends[req.Mode]
	if !ok {
		return api.Lease{}, fmt.Errorf("%w: %s", ErrUnsupportedMode, req.Mode)
	}

	ttl := m.defaultTTL
	if req.TTLSeconds > 0 {
		ttl = time.Duration(req.TTLSeconds) * time.Second
	}

	now := m.now()

	m.mu.Lock()
	if existing, exists := m.leases[req.ClaimUID]; exists {
		if existing.lease.Mode != req.Mode || existing.lease.MemoryMiB != req.MemoryMiB {
			m.mu.Unlock()
			return api.Lease{}, ErrClaimConflict
		}
		existing.lease.ExpiresAt = now.Add(ttl)
		res := existing.lease
		m.mu.Unlock()
		return res, nil
	}
	if _, isPending := m.pending[req.ClaimUID]; isPending {
		m.mu.Unlock()
		return api.Lease{}, ErrClaimConflict
	}
	if req.MemoryMiB > m.totalMemoryMiB || m.allocatedMiB > m.totalMemoryMiB-req.MemoryMiB {
		m.mu.Unlock()
		return api.Lease{}, ErrInsufficientMemory
	}

	// 백엔드 기동 중에는 락을 풀고 메모리 예산과 pending 마커만 먼저 예약한다.
	m.allocatedMiB += req.MemoryMiB
	m.pending[req.ClaimUID] = req.MemoryMiB
	m.mu.Unlock()

	rollback := func() {
		m.mu.Lock()
		if reserved, ok := m.pending[req.ClaimUID]; ok {
			delete(m.pending, req.ClaimUID)
			if m.allocatedMiB >= reserved {
				m.allocatedMiB -= reserved
			} else {
				m.allocatedMiB = 0
			}
		}
		m.mu.Unlock()
	}

	leaseID, err := randomHex(16)
	if err != nil {
		rollback()
		return api.Lease{}, fmt.Errorf("leaseID 생성 실패: %w", err)
	}
	token, err := randomHex(32)
	if err != nil {
		rollback()
		return api.Lease{}, fmt.Errorf("claim 토큰 생성 실패: %w", err)
	}

	handle, err := b.Start(ctx, backend.StartSpec{
		ClaimUID:  req.ClaimUID,
		LeaseID:   leaseID,
		MemoryMiB: req.MemoryMiB,
	})
	if err != nil {
		rollback()
		return api.Lease{}, err
	}

	created := api.Lease{
		LeaseID:   leaseID,
		ClaimUID:  req.ClaimUID,
		Mode:      req.Mode,
		MemoryMiB: req.MemoryMiB,
		Endpoint:  handle.Endpoint,
		Token:     token,
		CreatedAt: now,
		ExpiresAt: now.Add(ttl),
	}

	leaseCtx, leaseCancel := context.WithCancel(context.Background())
	m.mu.Lock()
	delete(m.pending, req.ClaimUID)
	m.leases[req.ClaimUID] = &leaseEntry{
		lease:  created,
		handle: handle,
		ctx:    leaseCtx,
		cancel: leaseCancel,
	}
	m.mu.Unlock()

	return created, nil
}

// Delete는 Claim의 리스를 해제하고 백엔드 워커를 종료한다. 이미 없어도 nil을 반환한다.
func (m *Manager) Delete(ctx context.Context, claimUID string) error {
	m.mu.Lock()
	entry, ok := m.leases[claimUID]
	if ok {
		delete(m.leases, claimUID)
		if m.allocatedMiB >= entry.lease.MemoryMiB {
			m.allocatedMiB -= entry.lease.MemoryMiB
		} else {
			m.allocatedMiB = 0
		}
	}
	m.mu.Unlock()

	if !ok {
		return nil
	}
	if entry.cancel != nil {
		entry.cancel()
	}
	if entry.handle.Stop == nil {
		return nil
	}
	return entry.handle.Stop(ctx)
}

// List는 생성 시각 순으로 정렬된 활성 리스 복사본을 반환한다.
func (m *Manager) List() []api.Lease {
	m.mu.Lock()
	out := make([]api.Lease, 0, len(m.leases))
	for _, entry := range m.leases {
		out = append(out, entry.lease)
	}
	m.mu.Unlock()

	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ClaimUID < out[j].ClaimUID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out
}

// AuthorizeLease는 leaseID와 Claim 토큰을 상수 시간으로 검증하고 만료되지 않은 리스를 반환한다.
func (m *Manager) AuthorizeLease(leaseID, token string) (api.Lease, bool) {
	l, _, ok := m.AuthorizeLeaseContext(leaseID, token)
	return l, ok
}

// AuthorizeLeaseContext는 leaseID와 Claim 토큰을 상수 시간으로 검증하고 만료되지 않은 리스와 취소 컨텍스트를 반환한다.
func (m *Manager) AuthorizeLeaseContext(leaseID, token string) (api.Lease, context.Context, bool) {
	if leaseID == "" || token == "" {
		return api.Lease{}, nil, false
	}
	now := m.now()

	m.mu.Lock()
	defer m.mu.Unlock()
	for _, entry := range m.leases {
		if entry.lease.LeaseID != leaseID {
			continue
		}
		if now.After(entry.lease.ExpiresAt) {
			return api.Lease{}, nil, false
		}
		if subtle.ConstantTimeCompare([]byte(token), []byte(entry.lease.Token)) != 1 {
			return api.Lease{}, nil, false
		}
		ctx := entry.ctx
		if ctx == nil {
			ctx = context.Background()
		}
		return entry.lease, ctx, true
	}
	return api.Lease{}, nil, false
}

// ActiveCountsByMode는 등록된 백엔드 모드별 활성 리스 개수를 반환한다.
func (m *Manager) ActiveCountsByMode() map[api.Mode]int {
	m.mu.Lock()
	defer m.mu.Unlock()
	counts := make(map[api.Mode]int, len(m.supportedModes))
	for _, mode := range m.supportedModes {
		counts[mode] = 0
	}
	for _, entry := range m.leases {
		counts[entry.lease.Mode]++
	}
	return counts
}

// ReapExpired는 만료된 리스를 제거하고 백엔드 워커를 종료한 뒤 정리한 개수를 반환한다.
func (m *Manager) ReapExpired(ctx context.Context) int {
	now := m.now()
	var expired []*leaseEntry

	m.mu.Lock()
	for uid, entry := range m.leases {
		if now.After(entry.lease.ExpiresAt) {
			delete(m.leases, uid)
			if m.allocatedMiB >= entry.lease.MemoryMiB {
				m.allocatedMiB -= entry.lease.MemoryMiB
			} else {
				m.allocatedMiB = 0
			}
			expired = append(expired, entry)
		}
	}
	m.mu.Unlock()

	for _, entry := range expired {
		if entry.cancel != nil {
			entry.cancel()
		}
		if entry.handle.Stop != nil {
			_ = entry.handle.Stop(ctx)
		}
	}
	return len(expired)
}

// Shutdown은 모든 활성 리스를 해제하고 워커 프로세스를 종료한다.
func (m *Manager) Shutdown(ctx context.Context) error {
	m.mu.Lock()
	entries := make([]*leaseEntry, 0, len(m.leases))
	for uid, entry := range m.leases {
		delete(m.leases, uid)
		entries = append(entries, entry)
	}
	m.allocatedMiB = 0
	m.mu.Unlock()

	var errs []error
	for _, entry := range entries {
		if entry.cancel != nil {
			entry.cancel()
		}
		if entry.handle.Stop != nil {
			if err := entry.handle.Stop(ctx); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func randomHex(numBytes int) (string, error) {
	b := make([]byte, numBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
