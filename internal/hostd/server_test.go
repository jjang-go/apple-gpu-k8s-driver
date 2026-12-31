package hostd

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jjang-go/apple-gpu-k8s-driver/internal/api"
	"github.com/jjang-go/apple-gpu-k8s-driver/internal/backend"
	"github.com/jjang-go/apple-gpu-k8s-driver/internal/lease"
	"github.com/jjang-go/apple-gpu-k8s-driver/internal/metal"
)

type stubBackend struct{}

func (stubBackend) Mode() api.Mode { return api.ModeGGMLRPC }

func (stubBackend) Start(_ context.Context, spec backend.StartSpec) (backend.Handle, error) {
	return backend.Handle{
		Endpoint: "127.0.0.1:50052",
		Stop:     func(context.Context) error { return nil },
	}, nil
}

func newTestServer(t *testing.T, adminToken string, maxMiB uint64) *httptest.Server {
	t.Helper()
	provider := metal.FakeProvider{
		Info: metal.Info{
			Name:                          "Apple M4 Pro",
			RegistryID:                    1,
			HasUnifiedMemory:              true,
			RecommendedMaxWorkingSetBytes: maxMiB * 1024 * 1024,
		},
	}
	mgr, err := lease.NewManager(provider, []backend.Backend{stubBackend{}}, lease.Config{})
	if err != nil {
		t.Fatalf("NewManager 실패: %v", err)
	}
	srv := NewServer(mgr, Config{AdminToken: adminToken})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts
}

func TestServerAuthAndEndpoints(t *testing.T) {
	const token = "secret-admin-token"
	ts := newTestServer(t, token, 4096)
	client := ts.Client()

	// healthz는 인증 없이 200이어야 한다.
	resp, err := client.Get(ts.URL + "/v1/healthz")
	if err != nil {
		t.Fatalf("healthz 호출 실패: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz 상태 코드 오류: got %d want 200", resp.StatusCode)
	}

	// 토큰 없는 device 조회는 401이어야 한다.
	resp, err = client.Get(ts.URL + "/v1/device")
	if err != nil {
		t.Fatalf("device 무인증 호출 실패: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("무인증 상태 코드 오류: got %d want 401", resp.StatusCode)
	}

	doReq := func(method, path string, body any) *http.Response {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatalf("요청 인코딩 실패: %v", err)
			}
		}
		req, err := http.NewRequest(method, ts.URL+path, &buf)
		if err != nil {
			t.Fatalf("요청 생성 실패: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		r, err := client.Do(req)
		if err != nil {
			t.Fatalf("요청 실행 실패: %v", err)
		}
		return r
	}

	// 디바이스 조회
	resp = doReq(http.MethodGet, "/v1/device", nil)
	var dev api.DeviceInfo
	if err := json.NewDecoder(resp.Body).Decode(&dev); err != nil {
		resp.Body.Close()
		t.Fatalf("device 디코딩 실패: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || dev.AvailableLeaseMiB != 4096 {
		t.Fatalf("device 응답 오류: status=%d dev=%+v", resp.StatusCode, dev)
	}

	// 잘못된 요청 -> 400
	resp = doReq(http.MethodPost, "/v1/leases", api.CreateLeaseRequest{ClaimUID: "", Mode: api.ModeGGMLRPC, MemoryMiB: 1024})
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("잘못된 요청 상태 코드 오류: got %d want 400", resp.StatusCode)
	}

	// 정상 생성 -> 201
	leaseReq := api.CreateLeaseRequest{ClaimUID: "claim-1", Mode: api.ModeGGMLRPC, MemoryMiB: 3000}
	resp = doReq(http.MethodPost, "/v1/leases", leaseReq)
	var l1 api.Lease
	if err := json.NewDecoder(resp.Body).Decode(&l1); err != nil {
		resp.Body.Close()
		t.Fatalf("lease 디코딩 실패: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || l1.Endpoint != "127.0.0.1:50052" {
		t.Fatalf("lease 생성 응답 오류: status=%d lease=%+v", resp.StatusCode, l1)
	}

	// 동일 요청 멱등 -> 201 및 동일 leaseID
	resp = doReq(http.MethodPost, "/v1/leases", leaseReq)
	var l2 api.Lease
	if err := json.NewDecoder(resp.Body).Decode(&l2); err != nil {
		resp.Body.Close()
		t.Fatalf("멱등 lease 디코딩 실패: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || l2.LeaseID != l1.LeaseID {
		t.Fatalf("멱등 응답 오류: status=%d l1=%s l2=%s", resp.StatusCode, l1.LeaseID, l2.LeaseID)
	}

	// 예산 초과 -> 409
	resp = doReq(http.MethodPost, "/v1/leases", api.CreateLeaseRequest{ClaimUID: "claim-2", Mode: api.ModeGGMLRPC, MemoryMiB: 2048})
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("예산 초과 상태 코드 오류: got %d want 409", resp.StatusCode)
	}

	// 목록 조회
	resp = doReq(http.MethodGet, "/v1/leases", nil)
	var list api.LeaseListResponse
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		resp.Body.Close()
		t.Fatalf("list 디코딩 실패: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(list.Leases) != 1 {
		t.Fatalf("list 응답 오류: status=%d list=%+v", resp.StatusCode, list)
	}

	// 삭제 및 중복 삭제 -> 204
	resp = doReq(http.MethodDelete, "/v1/leases/claim-1", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("삭제 상태 코드 오류: got %d want 204", resp.StatusCode)
	}
	resp = doReq(http.MethodDelete, "/v1/leases/claim-1", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("중복 삭제 상태 코드 오류: got %d want 204", resp.StatusCode)
	}
}

func TestServerHostHeaderGuard(t *testing.T) {
	ts := newTestServer(t, "", 4096)
	client := ts.Client()

	// 허용되지 않은 Host 헤더(DNS 리바인딩)는 403이어야 한다.
	req, err := http.NewRequest(http.MethodGet, ts.URL+"/v1/healthz", nil)
	if err != nil {
		t.Fatalf("요청 생성 실패: %v", err)
	}
	req.Host = "evil.example:9443"
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("요청 실행 실패: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("비허용 Host 상태 코드 오류: got %d want 403", resp.StatusCode)
	}

	// 허용된 호스트(host.orb.internal, host.lima.internal)는 200이어야 한다.
	for _, host := range []string{"host.orb.internal:19443", "host.lima.internal:9443"} {
		req, err = http.NewRequest(http.MethodGet, ts.URL+"/v1/healthz", nil)
		if err != nil {
			t.Fatalf("요청 생성 실패: %v", err)
		}
		req.Host = host
		resp, err = client.Do(req)
		if err != nil {
			t.Fatalf("요청 실행 실패: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("허용 Host(%s) 상태 코드 오류: got %d want 200", host, resp.StatusCode)
		}
	}

	// 빈 AdminToken + AllowUnauthenticated=false 는 fail-closed(401)여야 한다.
	resp, err = client.Get(ts.URL + "/v1/device")
	if err != nil {
		t.Fatalf("fail-closed device 호출 실패: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("빈 토큰 기본 거부 상태 코드 오류: got %d want 401", resp.StatusCode)
	}
}

func TestServerCustomAllowedHosts(t *testing.T) {
	provider := metal.FakeProvider{
		Info: metal.Info{
			Name:                          "Apple M4 Pro",
			RegistryID:                    1,
			HasUnifiedMemory:              true,
			RecommendedMaxWorkingSetBytes: 4096 * 1024 * 1024,
		},
	}
	mgr, err := lease.NewManager(provider, []backend.Backend{stubBackend{}}, lease.Config{})
	if err != nil {
		t.Fatalf("NewManager 실패: %v", err)
	}
	srv := NewServer(mgr, Config{
		AdminToken:   "tok",
		AllowedHosts: []string{"custom-host.internal"},
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/healthz", nil)
	req.Host = "custom-host.internal:9443"
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("요청 실행 실패: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("AllowedHosts 호스트 상태 코드 오류: got %d want 200", resp.StatusCode)
	}
}
