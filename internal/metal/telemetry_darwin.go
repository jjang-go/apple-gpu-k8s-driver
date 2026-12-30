//go:build darwin

package metal

import (
	"context"
	"os/exec"
	"time"
)

const ioregTimeout = 2 * time.Second

type systemTelemetryProvider struct{}

// NewSystemTelemetryProvider는 macOS ioreg IOAccelerator를 조회하는 Provider를 반환한다.
func NewSystemTelemetryProvider() TelemetryProvider {
	return systemTelemetryProvider{}
}

func (systemTelemetryProvider) Telemetry(ctx context.Context) Telemetry {
	qCtx, cancel := context.WithTimeout(ctx, ioregTimeout)
	defer cancel()
	out, err := exec.CommandContext(qCtx, "/usr/sbin/ioreg", "-r", "-d", "1", "-w", "0", "-c", "IOAccelerator").Output()
	if err != nil {
		return Telemetry{}
	}
	return ParseIOAcceleratorOutput(string(out))
}
