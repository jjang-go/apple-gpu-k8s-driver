package dra

import (
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/apple-gpu-k8s-driver/apple-gpu-k8s-driver/internal/api"
)

func TestBuildDriverResources(t *testing.T) {
	dev := api.DeviceInfo{
		Name:                        "Apple M4 Pro",
		RegistryID:                  4294968312,
		HasUnifiedMemory:            true,
		RecommendedMaxWorkingSetMiB: 18186,
		AllocatedLeaseMiB:           0,
		AvailableLeaseMiB:           18186,
		SupportedModes:              []api.Mode{api.ModeGGMLRPC, api.ModeMetalService},
	}

	res := BuildDriverResources("k3d-apple-gpu-dev-server-0", dev)
	pool, ok := res.Pools["k3d-apple-gpu-dev-server-0"]
	if !ok || len(pool.Slices) != 1 || len(pool.Slices[0].Devices) != 1 {
		t.Fatalf("풀/슬라이스 구조 오류: %+v", res)
	}

	d := pool.Slices[0].Devices[0]
	if d.Name != DefaultDeviceName {
		t.Fatalf("장치 이름 오류: got=%q want=%q", d.Name, DefaultDeviceName)
	}
	if d.AllowMultipleAllocations == nil || !*d.AllowMultipleAllocations {
		t.Fatalf("AllowMultipleAllocations가 true여야 합니다: %+v", d.AllowMultipleAllocations)
	}
	if got := *d.Attributes["model"].StringValue; got != "Apple M4 Pro" {
		t.Fatalf("model 속성 불일치: got=%q", got)
	}
	if !*d.Attributes["unifiedMemory"].BoolValue {
		t.Fatalf("unifiedMemory 속성이 true여야 합니다")
	}
	if !*d.Attributes["metalService"].BoolValue {
		t.Fatalf("metalService 속성이 true여야 합니다")
	}

	capMem := d.Capacity["memory"]
	// 18186Mi는 256Mi 단위로 내림 -> 18176Mi (71 * 256)
	wantTotal := resource.MustParse("18176Mi")
	if !capMem.Value.Equal(wantTotal) {
		t.Fatalf("총 메모리 내림 계산 불일치: got=%s want=%s", capMem.Value.String(), wantTotal.String())
	}
	if !capMem.RequestPolicy.Default.Equal(resource.MustParse("4096Mi")) {
		t.Fatalf("기본 요청값 불일치: got=%s", capMem.RequestPolicy.Default.String())
	}
	if !capMem.RequestPolicy.ValidRange.Max.Equal(wantTotal) {
		t.Fatalf("Max 불일치: got=%s want=%s", capMem.RequestPolicy.ValidRange.Max.String(), wantTotal.String())
	}
}

func TestBuildDriverResourcesClampsSmallBudget(t *testing.T) {
	dev := api.DeviceInfo{
		Name:                        "Apple M4 Pro",
		HasUnifiedMemory:            true,
		RecommendedMaxWorkingSetMiB: 18186,
		AllocatedLeaseMiB:           1024,
		AvailableLeaseMiB:           1024, // 오버라이드 예산 총합 2048Mi (< 4096Mi)
	}

	res := BuildDriverResources("node-1", dev)
	capMem := res.Pools["node-1"].Slices[0].Devices[0].Capacity["memory"]
	want := resource.MustParse("2048Mi")
	if !capMem.Value.Equal(want) {
		t.Fatalf("오버라이드 총 예산 반영 실패: got=%s want=%s", capMem.Value.String(), want.String())
	}
	if !capMem.RequestPolicy.Default.Equal(want) {
		t.Fatalf("소규모 예산 기본 요청값 클램핑 실패: got=%s want=%s", capMem.RequestPolicy.Default.String(), want.String())
	}
}
