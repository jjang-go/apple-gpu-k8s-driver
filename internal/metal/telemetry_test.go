package metal

import (
	"context"
	"runtime"
	"testing"
)

func TestParseIOAcceleratorOutput(t *testing.T) {
	sample := `"PerformanceStatistics" = {"In use system memory (driver)"=0,"Alloc system memory"=2956722176,"Renderer Utilization %"=43,"Device Utilization %"=84,"In use system memory"=1946091520}`
	got := ParseIOAcceleratorOutput(sample)
	if !got.Available {
		t.Fatal("Available이 true여야 합니다")
	}
	if got.DeviceUtilizationPercent != 84 || got.RendererUtilizationPercent != 43 {
		t.Fatalf("사용률 파싱 오류: %+v", got)
	}
	if got.InUseSystemMemoryBytes != 1946091520 || got.AllocSystemMemoryBytes != 2956722176 {
		t.Fatalf("메모리 파싱 오류: %+v", got)
	}

	if empty := ParseIOAcceleratorOutput("no metrics here"); empty.Available {
		t.Fatalf("빈 출력이 Available=true로 파싱되었습니다: %+v", empty)
	}
}

func TestSystemTelemetryProvider(t *testing.T) {
	got := NewSystemTelemetryProvider().Telemetry(context.Background())
	if runtime.GOOS == "darwin" {
		if !got.Available {
			t.Fatalf("macOS에서 IOAccelerator 텔레메트리가 비활성입니다: %+v", got)
		}
		t.Logf("실시간 GPU 지표: device=%d%% renderer=%d%% inUse=%d alloc=%d",
			got.DeviceUtilizationPercent, got.RendererUtilizationPercent, got.InUseSystemMemoryBytes, got.AllocSystemMemoryBytes)
	} else if got.Available {
		t.Fatalf("비-darwin 환경에서는 Available=false여야 합니다: %+v", got)
	}
}
