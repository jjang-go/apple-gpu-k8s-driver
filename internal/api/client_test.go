package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestClientEndpointsAndAuth(t *testing.T) {
	const token = "test-admin-token"
	var sawAuth bool

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/healthz", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(HealthResponse{Status: "ok", DeviceName: "Apple M4 Pro"})
	})
	mux.HandleFunc("GET /v1/device", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(ErrorResponse{Code: "unauthorized", Message: "token required"})
			return
		}
		sawAuth = true
		_ = json.NewEncoder(w).Encode(DeviceInfo{Name: "Apple M4 Pro", AvailableLeaseMiB: 8192})
	})
	mux.HandleFunc("POST /v1/leases", func(w http.ResponseWriter, r *http.Request) {
		var req CreateLeaseRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.MemoryMiB > 8192 {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(ErrorResponse{Code: "insufficient_memory", Message: "not enough"})
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(Lease{
			LeaseID:   "lease-1",
			ClaimUID:  req.ClaimUID,
			Mode:      req.Mode,
			MemoryMiB: req.MemoryMiB,
			Endpoint:  "host.k3d.internal:50052",
			Token:     "claim-tok",
			CreatedAt: time.Now(),
			ExpiresAt: time.Now().Add(time.Minute),
		})
	})
	mux.HandleFunc("GET /v1/leases", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(LeaseListResponse{Leases: []Lease{{ClaimUID: "claim-1"}}})
	})
	mux.HandleFunc("DELETE /v1/leases/{claimUID}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("claimUID") != "claim-1" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	ts := httptest.NewServer(mux)
	defer ts.Close()

	c := NewClient(ts.URL+"/", token, nil)

	health, err := c.Health(context.Background())
	if err != nil || health.DeviceName != "Apple M4 Pro" {
		t.Fatalf("Health 실패: %+v err=%v", health, err)
	}

	dev, err := c.DeviceInfo(context.Background())
	if err != nil || !sawAuth || dev.AvailableLeaseMiB != 8192 {
		t.Fatalf("DeviceInfo 실패: %+v sawAuth=%v err=%v", dev, sawAuth, err)
	}

	created, err := c.CreateLease(context.Background(), CreateLeaseRequest{
		ClaimUID:  "claim-1",
		Mode:      ModeGGMLRPC,
		MemoryMiB: 2048,
	})
	if err != nil || created.LeaseID != "lease-1" {
		t.Fatalf("CreateLease 실패: %+v err=%v", created, err)
	}

	_, err = c.CreateLease(context.Background(), CreateLeaseRequest{
		ClaimUID:  "claim-2",
		Mode:      ModeGGMLRPC,
		MemoryMiB: 16384,
	})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict || apiErr.Code != "insufficient_memory" {
		t.Fatalf("APIError 매핑 오류: %v", err)
	}

	leases, err := c.ListLeases(context.Background())
	if err != nil || len(leases) != 1 {
		t.Fatalf("ListLeases 실패: %+v err=%v", leases, err)
	}

	if err := c.DeleteLease(context.Background(), "claim-1"); err != nil {
		t.Fatalf("DeleteLease 실패: %v", err)
	}
}

func TestProbeEndpoint(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/healthz" {
			_ = json.NewEncoder(w).Encode(HealthResponse{Status: "ok", DeviceName: "Apple M4 Pro"})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ts.Close()

	// 명시적 주소는 탐색 없이 반환해야 한다.
	got, err := ProbeEndpoint(context.Background(), "http://explicit:9443/", nil)
	if err != nil || got != "http://explicit:9443" {
		t.Fatalf("explicit ProbeEndpoint 오류: got=%q err=%v", got, err)
	}

	// 후보 중 첫 번째 정상 서버를 반환해야 한다.
	got, err = ProbeEndpoint(context.Background(), "", []string{"http://127.0.0.1:1", ts.URL})
	if err != nil || got != ts.URL {
		t.Fatalf("후보 ProbeEndpoint 오류: got=%q want=%q err=%v", got, ts.URL, err)
	}

	_, err = ProbeEndpoint(context.Background(), "", []string{"http://127.0.0.1:1"})
	if err == nil || !strings.Contains(err.Error(), "찾지 못했습니다") {
		t.Fatalf("실패 오류 기대: %v", err)
	}
}
