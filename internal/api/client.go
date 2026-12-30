package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	defaultClientTimeout = 30 * time.Second
	defaultProbeTimeout  = 2 * time.Second
	maxErrorBodyBytes    = 16 * 1024
)

// DefaultEndpointCandidates는 로컬 K8s 런타임에서 macOS 호스트에 닿는 기본 후보 주소다.
var DefaultEndpointCandidates = []string{
	"http://host.orb.internal:9443",
	"http://host.docker.internal:9443",
	"http://host.k3d.internal:9443",
	"http://192.168.64.1:9443",
}

// APIError는 apple-gpu-hostd HTTP API가 반환한 구조화된 오류다.
type APIError struct {
	StatusCode int
	Code       string
	Message    string
}

func (e *APIError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("hostd API 오류(%d %s): %s", e.StatusCode, e.Code, e.Message)
	}
	return fmt.Sprintf("hostd API 오류(%d): %s", e.StatusCode, e.Message)
}

// Client는 apple-gpu-hostd HTTP/JSON 클라이언트다.
type Client struct {
	baseURL    string
	adminToken string
	httpClient *http.Client
}

// NewClient는 baseURL을 정규화한 Client를 반환한다.
func NewClient(baseURL, adminToken string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultClientTimeout}
	}
	return &Client{
		baseURL:    strings.TrimRight(baseURL, "/"),
		adminToken: adminToken,
		httpClient: httpClient,
	}
}

// ProbeEndpoint는 명시된 주소가 있으면 그대로 반환하고, 없으면 후보 목록에서 정상 응답하는 첫 주소를 반환한다.
func ProbeEndpoint(ctx context.Context, explicit string, candidates []string) (string, error) {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return strings.TrimRight(trimmed, "/"), nil
	}
	if len(candidates) == 0 {
		candidates = DefaultEndpointCandidates
	}

	probeHTTP := &http.Client{Timeout: defaultProbeTimeout}
	var errs []error
	for _, candidate := range candidates {
		base := strings.TrimRight(strings.TrimSpace(candidate), "/")
		if base == "" {
			continue
		}
		probeCtx, cancel := context.WithTimeout(ctx, defaultProbeTimeout)
		_, err := NewClient(base, "", probeHTTP).Health(probeCtx)
		cancel()
		if err == nil {
			return base, nil
		}
		errs = append(errs, fmt.Errorf("%s: %w", base, err))
	}
	if len(errs) == 0 {
		return "", errors.New("탐색할 hostd 엔드포인트 후보가 없습니다")
	}
	return "", fmt.Errorf("연결 가능한 apple-gpu-hostd를 찾지 못했습니다: %w", errors.Join(errs...))
}

// Health는 /v1/healthz를 호출한다.
func (c *Client) Health(ctx context.Context) (HealthResponse, error) {
	var resp HealthResponse
	if err := c.doJSON(ctx, http.MethodGet, "/v1/healthz", nil, &resp, false); err != nil {
		return HealthResponse{}, err
	}
	return resp, nil
}

// DeviceInfo는 /v1/device를 호출해 호스트 GPU 및 예산 현황을 반환한다.
func (c *Client) DeviceInfo(ctx context.Context) (DeviceInfo, error) {
	var resp DeviceInfo
	if err := c.doJSON(ctx, http.MethodGet, "/v1/device", nil, &resp, true); err != nil {
		return DeviceInfo{}, err
	}
	return resp, nil
}

// ListLeases는 /v1/leases를 호출해 활성 리스 목록을 반환한다.
func (c *Client) ListLeases(ctx context.Context) ([]Lease, error) {
	var resp LeaseListResponse
	if err := c.doJSON(ctx, http.MethodGet, "/v1/leases", nil, &resp, true); err != nil {
		return nil, err
	}
	return resp.Leases, nil
}

// CreateLease는 POST /v1/leases로 리스를 생성하거나 멱등하게 만료 시각을 갱신한다.
func (c *Client) CreateLease(ctx context.Context, req CreateLeaseRequest) (Lease, error) {
	var resp Lease
	if err := c.doJSON(ctx, http.MethodPost, "/v1/leases", req, &resp, true); err != nil {
		return Lease{}, err
	}
	return resp, nil
}

// DeleteLease는 DELETE /v1/leases/{claimUID}로 리스를 해제한다.
func (c *Client) DeleteLease(ctx context.Context, claimUID string) error {
	path := "/v1/leases/" + url.PathEscape(claimUID)
	return c.doJSON(ctx, http.MethodDelete, path, nil, nil, true)
}

func (c *Client) doJSON(ctx context.Context, method, path string, body, out any, withAuth bool) error {
	var bodyReader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("요청 JSON 직렬화 실패: %w", err)
		}
		bodyReader = bytes.NewReader(encoded)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return fmt.Errorf("HTTP 요청 생성 실패: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if withAuth && c.adminToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.adminToken)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		var apiErr ErrorResponse
		if json.Unmarshal(raw, &apiErr) == nil && (apiErr.Code != "" || apiErr.Message != "") {
			return &APIError{
				StatusCode: resp.StatusCode,
				Code:       apiErr.Code,
				Message:    apiErr.Message,
			}
		}
		return &APIError{
			StatusCode: resp.StatusCode,
			Message:    strings.TrimSpace(string(raw)),
		}
	}

	if out == nil || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("응답 JSON 디코딩 실패: %w", err)
	}
	return nil
}
