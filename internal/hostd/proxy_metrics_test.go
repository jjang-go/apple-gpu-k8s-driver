package hostd

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jjang-go/apple-gpu-k8s-driver/internal/api"
	"github.com/jjang-go/apple-gpu-k8s-driver/internal/backend"
	"github.com/jjang-go/apple-gpu-k8s-driver/internal/lease"
	"github.com/jjang-go/apple-gpu-k8s-driver/internal/metal"
)

func TestProxyAuthHeaderStrippingAndRevocation(t *testing.T) {
	const adminToken = "admin-secret"

	var gotPath, gotAuth, gotAPIKey, gotBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotAPIKey = r.Header.Get("X-API-Key")
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"upstream":"metal-service-ok"}`))
	}))
	defer upstream.Close()

	msBackend, err := backend.NewMetalServiceBackend(backend.MetalServiceConfig{
		UpstreamURL:      upstream.URL,
		AdvertiseBaseURL: "http://127.0.0.1:9443",
	})
	if err != nil {
		t.Fatalf("NewMetalServiceBackend 실패: %v", err)
	}

	provider := metal.FakeProvider{
		Info: metal.Info{
			Name:                          "Apple M4 Pro",
			HasUnifiedMemory:              true,
			RecommendedMaxWorkingSetBytes: 8192 * 1024 * 1024,
		},
	}
	mgr, err := lease.NewManager(provider, []backend.Backend{stubBackend{}, msBackend}, lease.Config{})
	if err != nil {
		t.Fatalf("NewManager 실패: %v", err)
	}

	tel := metal.FakeTelemetryProvider{
		Value: metal.Telemetry{
			DeviceUtilizationPercent:   72,
			RendererUtilizationPercent: 31,
			InUseSystemMemoryBytes:     2048 * 1024 * 1024,
			AllocSystemMemoryBytes:     3072 * 1024 * 1024,
			Available:                  true,
		},
	}
	srv := NewServer(mgr, Config{
		AdminToken:           adminToken,
		MetalServiceUpstream: msBackend.Upstream(),
		TelemetryProvider:    tel,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	client := ts.Client()

	// 1. metal-service 리스 생성
	bodyBytes, _ := json.Marshal(api.CreateLeaseRequest{
		ClaimUID:  "claim-ms-1",
		Mode:      api.ModeMetalService,
		MemoryMiB: 2048,
	})
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/leases", bytes.NewReader(bodyBytes))
	req.Header.Set("Authorization", "Bearer "+adminToken)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("리스 생성 실패: %v", err)
	}
	var created api.Lease
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		resp.Body.Close()
		t.Fatalf("리스 디코딩 실패: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("리스 생성 상태 코드 오류: got %d", resp.StatusCode)
	}

	proxyURL := ts.URL + "/v1/proxy/" + created.LeaseID + "/v1/chat/completions"

	// 2. 무인증 및 잘못된 토큰 -> 401
	for _, hdr := range []string{"", "Bearer wrong-token"} {
		r, _ := http.NewRequest(http.MethodPost, proxyURL, strings.NewReader(`{"hi":1}`))
		if hdr != "" {
			r.Header.Set("Authorization", hdr)
		}
		res, err := client.Do(r)
		if err != nil {
			t.Fatalf("프록시 호출 실패: %v", err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("잘못된 인증 상태 코드 오류(%q): got %d want 401", hdr, res.StatusCode)
		}
	}

	// 3. 유효 Claim 토큰(Bearer) -> 200 및 업스트림으로 인증 헤더 미전달
	r, _ := http.NewRequest(http.MethodPost, proxyURL, strings.NewReader(`{"prompt":"hello"}`))
	r.Header.Set("Authorization", "Bearer "+created.Token)
	res, err := client.Do(r)
	if err != nil {
		t.Fatalf("정상 프록시 호출 실패: %v", err)
	}
	respRaw, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || !strings.Contains(string(respRaw), "metal-service-ok") {
		t.Fatalf("프록시 응답 오류: status=%d body=%s", res.StatusCode, string(respRaw))
	}
	if gotPath != "/v1/chat/completions" {
		t.Fatalf("업스트림 경로 불일치: got=%q", gotPath)
	}
	if gotAuth != "" || gotAPIKey != "" {
		t.Fatalf("Claim 토큰이 업스트림으로 유출되었습니다: auth=%q x-api-key=%q", gotAuth, gotAPIKey)
	}
	if gotBody != `{"prompt":"hello"}` {
		t.Fatalf("요청 본문 손실: got=%q", gotBody)
	}

	// 4. X-API-Key로도 동작 확인
	r, _ = http.NewRequest(http.MethodPost, proxyURL, strings.NewReader(`{"k":1}`))
	r.Header.Set("X-API-Key", created.Token)
	res, err = client.Do(r)
	if err != nil {
		t.Fatalf("X-API-Key 프록시 실패: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK || gotAPIKey != "" {
		t.Fatalf("X-API-Key 프록시 오류: status=%d leaked=%q", res.StatusCode, gotAPIKey)
	}

	// 5. /metrics 무인증 -> 401, 인증 -> 200 + 기대 지표
	res, _ = client.Get(ts.URL + "/metrics")
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("무인증 /metrics 상태 코드 오류: got %d want 401", res.StatusCode)
	}
	r, _ = http.NewRequest(http.MethodGet, ts.URL+"/metrics", nil)
	r.Header.Set("Authorization", "Bearer "+adminToken)
	res, err = client.Do(r)
	if err != nil {
		t.Fatalf("/metrics 조회 실패: %v", err)
	}
	metricsBytes, _ := io.ReadAll(res.Body)
	res.Body.Close()
	metricsText := string(metricsBytes)
	for _, want := range []string{
		`apple_gpu_active_leases{mode="metal-service"} 1`,
		`apple_gpu_proxy_requests_total{status_class="2xx"} 2`,
		`apple_gpu_proxy_requests_total{status_class="4xx"} 2`,
		`apple_gpu_utilization_percent 72`,
		`apple_gpu_in_use_system_memory_bytes 2147483648`,
	} {
		if !strings.Contains(metricsText, want) {
			t.Fatalf("메트릭 누락: %q\n---\n%s", want, metricsText)
		}
	}

	// 6. 리스 삭제 후 동일 토큰은 즉시 401 폐기
	delReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/v1/leases/claim-ms-1", nil)
	delReq.Header.Set("Authorization", "Bearer "+adminToken)
	delRes, err := client.Do(delReq)
	if err != nil {
		t.Fatalf("리스 삭제 실패: %v", err)
	}
	delRes.Body.Close()

	r, _ = http.NewRequest(http.MethodPost, proxyURL, strings.NewReader(`{}`))
	r.Header.Set("Authorization", "Bearer "+created.Token)
	res, err = client.Do(r)
	if err != nil {
		t.Fatalf("폐기 후 호출 실패: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("폐기된 토큰이 거부되지 않았습니다: got %d want 401", res.StatusCode)
	}
}

func TestProxyAdminRouteAllowlistUpgradeAndStreamCancel(t *testing.T) {
	const adminToken = "admin-secret"

	streamStarted := make(chan struct{}, 1)
	streamCanceled := make(chan struct{}, 1)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/generate" {
			streamStarted <- struct{}{}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"part":1}` + "\n"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-r.Context().Done()
			streamCanceled <- struct{}{}
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	msBackend, err := backend.NewMetalServiceBackend(backend.MetalServiceConfig{
		UpstreamURL:      upstream.URL,
		AdvertiseBaseURL: "http://127.0.0.1:9443",
	})
	if err != nil {
		t.Fatalf("NewMetalServiceBackend 실패: %v", err)
	}
	provider := metal.FakeProvider{
		Info: metal.Info{
			Name:                          "Apple M4 Pro",
			HasUnifiedMemory:              true,
			RecommendedMaxWorkingSetBytes: 8192 * 1024 * 1024,
		},
	}

	newSrv := func(allowAdmin bool) (*httptest.Server, api.Lease) {
		t.Helper()
		mgr, err := lease.NewManager(provider, []backend.Backend{stubBackend{}, msBackend}, lease.Config{})
		if err != nil {
			t.Fatalf("NewManager 실패: %v", err)
		}
		srv := NewServer(mgr, Config{
			AdminToken:             adminToken,
			MetalServiceUpstream:   msBackend.Upstream(),
			MetalServiceAllowAdmin: allowAdmin,
		})
		ts := httptest.NewServer(srv.Handler())
		t.Cleanup(ts.Close)

		bodyBytes, _ := json.Marshal(api.CreateLeaseRequest{
			ClaimUID:  "claim-sec-1",
			Mode:      api.ModeMetalService,
			MemoryMiB: 1024,
		})
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/leases", bytes.NewReader(bodyBytes))
		req.Header.Set("Authorization", "Bearer "+adminToken)
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("리스 생성 실패: %v", err)
		}
		var l api.Lease
		if err := json.NewDecoder(resp.Body).Decode(&l); err != nil {
			resp.Body.Close()
			t.Fatalf("리스 디코딩 실패: %v", err)
		}
		resp.Body.Close()
		return ts, l
	}

	// 1) 기본 모드: 관리 API(DELETE /api/delete, POST /api/pull)와 Upgrade 헤더 거부
	ts, l := newSrv(false)
	for _, tc := range []struct {
		method string
		path   string
		header map[string]string
	}{
		{http.MethodDelete, "/api/delete", nil},
		{http.MethodPost, "/api/pull", nil},
		{http.MethodPost, "/v1/chat/completions", map[string]string{"Upgrade": "websocket"}},
	} {
		r, _ := http.NewRequest(tc.method, ts.URL+"/v1/proxy/"+l.LeaseID+tc.path, strings.NewReader(`{}`))
		r.Header.Set("Authorization", "Bearer "+l.Token)
		for k, v := range tc.header {
			r.Header.Set(k, v)
		}
		res, err := ts.Client().Do(r)
		if err != nil {
			t.Fatalf("요청 실패(%s %s): %v", tc.method, tc.path, err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusForbidden {
			t.Fatalf("차단 기대(%s %s): got %d want 403", tc.method, tc.path, res.StatusCode)
		}
	}

	// 2) 스트리밍 도중 리스 삭제 -> 업스트림 컨텍스트 즉시 취소
	streamDone := make(chan struct{})
	go func() {
		defer close(streamDone)
		r, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/proxy/"+l.LeaseID+"/api/generate", strings.NewReader(`{"stream":true}`))
		r.Header.Set("Authorization", "Bearer "+l.Token)
		res, err := ts.Client().Do(r)
		if err == nil {
			_, _ = io.ReadAll(res.Body)
			res.Body.Close()
		}
	}()

	select {
	case <-streamStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("스트리밍 요청이 시작되지 않았습니다")
	}

	delReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/v1/leases/claim-sec-1", nil)
	delReq.Header.Set("Authorization", "Bearer "+adminToken)
	delRes, err := ts.Client().Do(delReq)
	if err != nil {
		t.Fatalf("리스 삭제 실패: %v", err)
	}
	delRes.Body.Close()

	select {
	case <-streamCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("리스 삭제 후 업스트림 스트림 컨텍스트가 취소되지 않았습니다")
	}
	<-streamDone

	// 3) MetalServiceAllowAdmin=true 시 관리 경로 통과
	tsAdmin, lAdmin := newSrv(true)
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodDelete, "/api/delete"},
		{http.MethodPost, "/api/pull"},
	} {
		r, _ := http.NewRequest(tc.method, tsAdmin.URL+"/v1/proxy/"+lAdmin.LeaseID+tc.path, strings.NewReader(`{}`))
		r.Header.Set("Authorization", "Bearer "+lAdmin.Token)
		res, err := tsAdmin.Client().Do(r)
		if err != nil {
			t.Fatalf("관리 허용 요청 실패(%s %s): %v", tc.method, tc.path, err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("관리 허용 기대(%s %s): got %d want 200", tc.method, tc.path, res.StatusCode)
		}
	}
}
