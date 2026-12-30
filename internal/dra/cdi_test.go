package dra

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"

	"github.com/apple-gpu-k8s-driver/apple-gpu-k8s-driver/internal/api"
)

func TestCDIWriterWriteAndDelete(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cdi")
	writer, err := NewCDIWriter(dir, DefaultDriverName)
	if err != nil {
		t.Fatalf("NewCDIWriter 실패: %v", err)
	}

	lease := api.Lease{
		LeaseID:   "lease-123",
		ClaimUID:  "claim-abc",
		Mode:      api.ModeGGMLRPC,
		MemoryMiB: 4096,
		Endpoint:  "host.k3d.internal:50052",
		Token:     "tok-xyz",
	}
	deviceID, err := writer.WriteClaimSpec("claim-abc", lease)
	if err != nil {
		t.Fatalf("WriteClaimSpec 실패: %v", err)
	}
	wantID := "k8s.gpu.apple.com/gpu=claim-abc"
	if deviceID != wantID {
		t.Fatalf("CDI 장치 ID 불일치: got=%q want=%q", deviceID, wantID)
	}

	// 캐시에서 실제 기록된 스펙과 환경변수를 검증한다.
	cache, err := cdiapi.NewCache(cdiapi.WithSpecDirs(dir))
	if err != nil {
		t.Fatalf("캐시 재조회 실패: %v", err)
	}
	dev := cache.GetDevice(deviceID)
	if dev == nil {
		t.Fatalf("기록된 CDI 장치를 찾을 수 없습니다: %s", deviceID)
	}
	for _, expected := range []string{
		"APPLE_GPU_LEASE_ID=lease-123",
		"APPLE_GPU_CLAIM_UID=claim-abc",
		"APPLE_GPU_MODE=ggml-rpc",
		"APPLE_GPU_ENDPOINT=host.k3d.internal:50052",
		"APPLE_GPU_TOKEN=tok-xyz",
		"APPLE_GPU_MEMORY_MIB=4096",
		"GGML_RPC_SERVERS=host.k3d.internal:50052",
	} {
		if !slices.Contains(dev.ContainerEdits.Env, expected) {
			t.Fatalf("CDI 환경변수 누락: %q not in %v", expected, dev.ContainerEdits.Env)
		}
	}

	// 삭제 및 중복 삭제는 모두 오류 없이 성공해야 한다.
	if err := writer.DeleteClaimSpec("claim-abc"); err != nil {
		t.Fatalf("DeleteClaimSpec 실패: %v", err)
	}
	if err := writer.DeleteClaimSpec("claim-abc"); err != nil {
		t.Fatalf("중복 DeleteClaimSpec 실패: %v", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("디렉터리 확인 실패: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("삭제 후 CDI 파일이 남아 있습니다: %v", entries)
	}
}

func TestCDIWriterMetalServiceEnv(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cdi")
	writer, err := NewCDIWriter(dir, DefaultDriverName)
	if err != nil {
		t.Fatalf("NewCDIWriter 실패: %v", err)
	}

	lease := api.Lease{
		LeaseID:   "lease-ms",
		ClaimUID:  "claim-ms",
		Mode:      api.ModeMetalService,
		MemoryMiB: 2048,
		Endpoint:  "http://host.orb.internal:9443/v1/proxy/lease-ms",
		Token:     "tok-ms",
	}
	deviceID, err := writer.WriteClaimSpec("claim-ms", lease)
	if err != nil {
		t.Fatalf("WriteClaimSpec 실패: %v", err)
	}

	cache, err := cdiapi.NewCache(cdiapi.WithSpecDirs(dir))
	if err != nil {
		t.Fatalf("캐시 재조회 실패: %v", err)
	}
	dev := cache.GetDevice(deviceID)
	if dev == nil {
		t.Fatalf("기록된 CDI 장치를 찾을 수 없습니다: %s", deviceID)
	}
	for _, expected := range []string{
		"OPENAI_BASE_URL=http://host.orb.internal:9443/v1/proxy/lease-ms/v1",
		"OPENAI_API_KEY=tok-ms",
		"OLLAMA_HOST=http://host.orb.internal:9443/v1/proxy/lease-ms",
	} {
		if !slices.Contains(dev.ContainerEdits.Env, expected) {
			t.Fatalf("metal-service CDI 환경변수 누락: %q not in %v", expected, dev.ContainerEdits.Env)
		}
	}
}
