package metal

import (
	"context"
	"regexp"
	"strconv"
)

// Telemetry는 macOS IOAccelerator에서 수집한 실시간 Metal GPU 지표다.
type Telemetry struct {
	DeviceUtilizationPercent   int
	RendererUtilizationPercent int
	InUseSystemMemoryBytes     uint64
	AllocSystemMemoryBytes     uint64
	Available                  bool
}

// TelemetryProvider는 실시간 Metal GPU 지표를 조회한다.
type TelemetryProvider interface {
	Telemetry(ctx context.Context) Telemetry
}

// FakeTelemetryProvider는 테스트용 고정 Telemetry 제공자다.
type FakeTelemetryProvider struct {
	Value Telemetry
}

// Telemetry는 설정된 고정 지표를 반환한다.
func (f FakeTelemetryProvider) Telemetry(context.Context) Telemetry {
	return f.Value
}

var ioAccelMetricRe = regexp.MustCompile(`"(Device Utilization %|Renderer Utilization %|In use system memory|Alloc system memory)"=(\d+)`)

// ParseIOAcceleratorOutput은 ioreg IOAccelerator 출력에서 GPU 사용률과 메모리 지표를 추출한다.
func ParseIOAcceleratorOutput(raw string) Telemetry {
	var t Telemetry
	matches := ioAccelMetricRe.FindAllStringSubmatch(raw, -1)
	if len(matches) == 0 {
		return t
	}
	t.Available = true
	for _, m := range matches {
		val, err := strconv.ParseUint(m[2], 10, 64)
		if err != nil {
			continue
		}
		switch m[1] {
		case "Device Utilization %":
			t.DeviceUtilizationPercent = int(val)
		case "Renderer Utilization %":
			t.RendererUtilizationPercent = int(val)
		case "In use system memory":
			t.InUseSystemMemoryBytes = val
		case "Alloc system memory":
			t.AllocSystemMemoryBytes = val
		}
	}
	return t
}
