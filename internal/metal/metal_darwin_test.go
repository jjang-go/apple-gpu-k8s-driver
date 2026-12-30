//go:build darwin && cgo

package metal

import "testing"

func TestSystemProviderDeviceInfo(t *testing.T) {
	info, err := NewSystemProvider().DeviceInfo()
	if err != nil {
		t.Fatalf("Metal 디바이스 조회 실패: %v", err)
	}
	if info.Name == "" {
		t.Fatalf("디바이스 이름이 비어 있습니다: %+v", info)
	}
	if !info.HasUnifiedMemory {
		t.Fatalf("Apple Silicon 통합 메모리 여부를 기대했으나 false였습니다: %+v", info)
	}
	if info.RecommendedMaxWorkingSetBytes == 0 {
		t.Fatalf("recommendedMaxWorkingSetBytes가 0입니다: %+v", info)
	}
	t.Logf("감지된 Metal 디바이스: name=%q registryID=%d unified=%v recommendedMiB=%d currentMiB=%d",
		info.Name, info.RegistryID, info.HasUnifiedMemory, info.RecommendedMaxWorkingSetMiB(), info.CurrentAllocatedMiB())
}
